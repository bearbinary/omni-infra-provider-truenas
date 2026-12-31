package client

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/scram"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/telemetry"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/truenasrpc"
)

const (
	maxReconnectAttempts = 3
	initialBackoff       = time.Second
	maxBackoff           = 30 * time.Second
	closeTimeout         = 10 * time.Second
	reconnectCooldown    = 30 * time.Second // Minimum time between reconnect bursts

	// TrueNAS counts logins per address in 60s windows. Six waits of the
	// reconnect backoff add up to 61s, which outlasts one window.
	maxRateLimitWaits = 6

	// wsMaxMessageBytes caps a single WebSocket frame. TrueNAS replies (even
	// large `pool.dataset.query` results) fit well under this ceiling; the cap
	// is a DoS guard against a malicious or compromised server that returns
	// multi-GiB frames to OOM the provider.
	wsMaxMessageBytes = 16 << 20
)

// ErrTransportClosed is returned by Call and UploadFile when the transport
// has been shut down. Exposed as a sentinel so callers can errors.Is()
// rather than substring-matching on the error message — the three sites
// (Close reentry, Call, UploadFile) previously all built the same string
// via fmt.Errorf and were one keystroke away from drifting apart.
var ErrTransportClosed = errors.New("transport is closed")

// isLoopbackHost / validateHost / normalizeParams previously lived here
// and were copy-pasted into the operator probe (scripts/verify-api-key-roles)
// with comments saying "Mirrors internal/client/ws.go". They moved to
// internal/truenasrpc so both binaries share one source of truth — the
// probe handles the same Bearer token as production and must not have a
// weaker host validator than production.

func isLoopbackHost(host string) bool { return truenasrpc.IsLoopbackHost(host) }
func validateHost(host string) error  { return truenasrpc.ValidateHost(host) }
func normalizeParams(params any) any  { return truenasrpc.NormalizeParams(params) }

// wsTransport implements Transport over a WebSocket connection to TrueNAS.
// Used for all deployments (local and remote) since TrueNAS 25.10.
// Requires an API key for authentication.
//
// TrueNAS uses a DDP-like WebSocket protocol (not pure JSON-RPC 2.0):
//   - Initial "connect" handshake required
//   - Messages use "msg" field ("method", "result", "connected")
//   - Method calls wrapped with "msg": "method"
//
// Concurrency model (v0.15+):
//   - A single reader goroutine owns all reads from the websocket.Conn and
//     demultiplexes responses to per-request channels keyed by request ID.
//   - writeMu serializes writes (gorilla/websocket forbids concurrent writes).
//   - connMu guards connection swap on reconnect; read-held for call path,
//     write-held for reconnect.
//
// This replaces the earlier design where one big mutex wrapped both the
// write and read, causing cascading timeouts when one slow call blocked
// others, and leaving context cancellation unable to unblock waiters.
type wsTransport struct {
	connMu sync.RWMutex
	conn   *websocket.Conn
	authed bool

	// connGen counts successful reconnects (guarded by connMu). Callers
	// snapshot it before a call; reconnect() no-ops when the snapshot is
	// stale, i.e. another caller already replaced the connection since the
	// failure was observed. Without this, N calls failing on the same dead
	// conn queue N sequential reconnects, and every one after the first
	// sleeps the ~30s circuit-breaker cooldown while holding connMu's write
	// lock — freezing the whole transport for N×cooldown (observed as a
	// 180s "deadlock" in TestWS_ConcurrentCallRaceStress on loaded runners).
	connGen uint64

	// writeSem is a 1-slot semaphore gating writes to conn (gorilla/websocket
	// forbids concurrent writes). Implemented as a channel rather than a
	// sync.Mutex so acquisition can honor ctx cancellation in a single
	// select without spawning a goroutine per Call.
	writeSem chan struct{}

	// Pending-call registry. Keyed by request ID; each entry is a buffered
	// (cap=1) channel that the reader goroutine sends the full response on.
	pendingMu sync.Mutex
	pending   map[string]chan *wsResponse

	// Reader goroutine lifecycle. Re-initialized on every reconnect.
	readerDone chan struct{}
	readerErr  error // guarded by pendingMu

	username           string
	apiKey             SecretString
	mechanism          LoginMechanism
	scramSucceeded     bool // guarded by connMu
	logger             *zap.Logger
	host               string
	insecureSkipVerify bool
	wg                 sync.WaitGroup
	lastReconnect      time.Time    // Circuit breaker: minimum time between reconnect bursts
	uploadClient       *http.Client // Reused for file uploads to benefit from connection pooling
	closed             bool         // guarded by connMu (write side)

	// closeCh is closed by Close() BEFORE it blocks on connMu, so that
	// reconnect() — which holds connMu's write lock across its cooldown and
	// backoff sleeps (up to ~67s worst case) — can observe the shutdown and
	// release the lock early instead of making Close wait out the full
	// reconnect budget. closeOnce guards only the close(closeCh) call;
	// idempotent-Close semantics still live on the closed flag (sync.Once
	// alone is not a close gate — see docs/concurrency-patterns.md).
	closeCh   chan struct{}
	closeOnce sync.Once
}

// TrueNAS WebSocket message types.
type wsRequest struct {
	Msg     string   `json:"msg"`
	Method  string   `json:"method,omitempty"`
	ID      string   `json:"id,omitempty"`
	Params  any      `json:"params,omitempty"`
	Version string   `json:"version,omitempty"`
	Support []string `json:"support,omitempty"`
}

type wsResponse struct {
	Msg     string          `json:"msg"`
	ID      string          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wsError        `json:"error,omitempty"`
	Session string          `json:"session,omitempty"`

	// connLost marks a synthetic response fabricated by readLoop's fan-out
	// when the connection drops. It must surface as a retryable connection
	// error, never as an *APIError — otherwise the same conn-drop event
	// yields retryable or non-retryable errors depending on whether the
	// waiter's select wakes on respCh or readerDone (both become ready
	// within microseconds of each other). Unexported, so JSON decoding of
	// real middleware responses can never set it.
	connLost bool
}

type wsError struct {
	Error  int    `json:"error"`
	Reason string `json:"reason"`
}

// dialWebSocket establishes a WebSocket connection to TrueNAS, trying TLS first.
func dialWebSocket(host string, insecureSkipVerify bool) (*websocket.Conn, error) {
	if err := validateHost(host); err != nil {
		return nil, err
	}

	dialer := websocket.Dialer{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: insecureSkipVerify, //nolint:gosec
		},
		HandshakeTimeout: 10 * time.Second,
	}

	wsURL := fmt.Sprintf("wss://%s/websocket", host)

	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		// TLS verification on → refuse cleartext fallback; operator never opted in.
		if !insecureSkipVerify {
			statusInfo := ""
			if resp != nil {
				statusInfo = fmt.Sprintf(" (HTTP %d)", resp.StatusCode)
			}
			return nil, fmt.Errorf("failed to connect to %s%s: %w — if TrueNAS uses a self-signed cert, set TRUENAS_INSECURE_SKIP_VERIFY=true", host, statusInfo, err)
		}

		// Operator opted in but TLS still failed. Re-dial cleartext after warning.
		warnCleartextFallback(host)
		wsURL = fmt.Sprintf("ws://%s/websocket", host)
		conn, resp, err = dialer.Dial(wsURL, nil)
		if err != nil {
			statusInfo := ""
			if resp != nil {
				statusInfo = fmt.Sprintf(" (HTTP %d)", resp.StatusCode)
			}
			return nil, fmt.Errorf("failed to connect to %s%s: %w, is this TrueNAS 25.04 or later?", host, statusInfo, err)
		}
	}

	if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()

		return nil, fmt.Errorf("unexpected HTTP status %d from %s", resp.StatusCode, wsURL)
	}

	conn.SetReadLimit(wsMaxMessageBytes)

	return conn, nil
}

// warnCleartextFallback emits the security-critical warning before a login that
// may expose the API key on an unencrypted ws:// connection. Loopback is suppressed
// because dev/CI setups legitimately hit ws://127.0.0.1.
func warnCleartextFallback(host string) {
	if isLoopbackHost(host) {
		return
	}
	slog.Warn("truenas websocket falling back to unencrypted ws://, API key may be sent in cleartext depending on the login mechanism",
		slog.String("host", host),
		slog.String("remediation", "unset TRUENAS_INSECURE_SKIP_VERIFY or fix the TLS cert"),
	)
}

// newWSTransport creates a WebSocket transport and authenticates.
func newWSTransport(cfg Config) (*wsTransport, error) {
	conn, err := dialWebSocket(cfg.Host, cfg.InsecureSkipVerify)
	if err != nil {
		return nil, err
	}

	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	t := &wsTransport{
		conn:               conn,
		username:           cfg.Username,
		apiKey:             NewSecretString(cfg.APIKey),
		mechanism:          cfg.LoginMechanism,
		logger:             logger,
		host:               cfg.Host,
		insecureSkipVerify: cfg.InsecureSkipVerify,
		pending:            make(map[string]chan *wsResponse),
		writeSem:           make(chan struct{}, 1),
		closeCh:            make(chan struct{}),
		uploadClient: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec
				},
			},
			// Never auto-follow redirects: a malicious or misconfigured server
			// could 3xx us into re-sending the Bearer token to a different host.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Timeout: 5 * time.Minute,
		},
	}

	// Handshake + auth use synchronous reads under deadline before the reader
	// goroutine takes over. Once the reader is started, all reads go through
	// the demultiplexer.
	if err := t.firstLogin(cfg.sleep); err != nil {
		_ = t.conn.Close()

		return nil, err
	}

	t.startReader()

	return t, nil
}

func (t *wsTransport) firstLogin(sleep func(time.Duration)) error {
	if sleep == nil {
		sleep = time.Sleep
	}

	backoff := initialBackoff

	for range maxRateLimitWaits {
		err := t.handshakeAndAuth()
		if !errors.Is(err, errLoginRateLimited) {
			return err
		}

		_ = t.conn.Close()

		t.warnRateLimited(backoff)
		sleep(backoff)
		backoff = min(backoff*2, maxBackoff)

		conn, err := dialWebSocket(t.host, t.insecureSkipVerify)
		if err != nil {
			return err
		}

		t.conn = conn
	}

	return t.handshakeAndAuth()
}

func (t *wsTransport) warnRateLimited(wait time.Duration) {
	t.logger.Warn("TrueNAS is rate-limiting logins, waiting before the next attempt", zap.Duration("wait", wait))
}

// handshakeAndAuth runs the initial DDP connect + login
// sequence on a freshly-dialed connection. Must be called before the reader
// goroutine is started.
func (t *wsTransport) handshakeAndAuth() error {
	if err := t.connect(); err != nil {
		return fmt.Errorf("connect handshake failed: %w", err)
	}

	if err := t.authenticate(); err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}

	return nil
}

// startReader launches the goroutine that owns all reads on the current
// connection. Responses are demuxed to pending entries by request ID;
// connection errors fail every in-flight caller and set readerErr. Must be
// called after a successful handshake, with no prior reader running.
func (t *wsTransport) startReader() {
	t.readerDone = make(chan struct{})

	go t.readLoop(t.conn, t.readerDone)
}

// readLoop is the reader goroutine. It exits when the connection returns an
// error (typically: peer closed, Close() called, or network fault) and fails
// all pending calls with that error. A new reader is started on reconnect.
func (t *wsTransport) readLoop(conn *websocket.Conn, done chan struct{}) {
	defer close(done)
	defer func() {
		if r := recover(); r != nil {
			slog.Error("truenas websocket goroutine panic",
				slog.String("event", "goroutine_panic"),
				slog.String("site", "read_loop"),
				slog.String("host", t.host),
				slog.Any("panic", r),
				slog.String("stack", string(debug.Stack())))
			if telemetry.WSGoroutinePanics != nil {
				telemetry.WSGoroutinePanics.Add(context.Background(), 1,
					metric.WithAttributes(attribute.String("site", "read_loop")))
			}
			// Re-panic to preserve fail-fast crash-loop behavior. The log +
			// metric above make the next same-class regression diagnosable
			// from Grafana instead of a raw pod log.
			panic(r)
		}
	}()

	for {
		var resp wsResponse
		if err := conn.ReadJSON(&resp); err != nil {
			readerErr := errors.New(redactLikelySecrets(err.Error()))

			t.pendingMu.Lock()
			t.readerErr = readerErr

			for id, ch := range t.pending {
				// Non-blocking send: the cap-1 channel guarantees delivery
				// unless a response was already delivered, in which case the
				// waiter has already consumed it.
				select {
				case ch <- &wsResponse{ID: id, connLost: true, Error: &wsError{Error: -1, Reason: "connection lost: " + readerErr.Error()}}:
				default:
				}
			}

			t.pendingMu.Unlock()

			return
		}

		t.pendingMu.Lock()
		ch, ok := t.pending[resp.ID]
		t.pendingMu.Unlock()

		if !ok {
			// Orphan response (late arrival after ctx-cancel); drop silently.
			continue
		}

		select {
		case ch <- &resp:
		default:
			// Channel full means a duplicate response for this ID — drop.
		}
	}
}

// registerPending allocates a channel for a request ID and adds it to the
// pending map. Returns the channel + a cleanup closure.
func (t *wsTransport) registerPending(reqID string) (<-chan *wsResponse, func()) {
	ch := make(chan *wsResponse, 1)

	t.pendingMu.Lock()
	t.pending[reqID] = ch
	t.pendingMu.Unlock()

	return ch, func() {
		t.pendingMu.Lock()
		delete(t.pending, reqID)
		t.pendingMu.Unlock()
	}
}

func (t *wsTransport) Name() string {
	return "websocket"
}

// Close waits for in-flight calls to complete (up to 10s), then closes the connection.
// The final close itself is bounded so a half-open TCP (no RST, no FIN) can't wedge
// shutdown — we set SO_LINGER=0 and then run Close under a short deadline.
//
// closed is flipped under connMu's write lock BEFORE wg.Wait() runs, and
// Call/UploadFile check closed under connMu's read lock before wg.Add(1).
// This ordering matters: sync.WaitGroup forbids a positive Add from
// starting concurrently with a Wait that observes the counter at zero.
// Previously closed was set only after Wait() returned, so a Call/UploadFile
// could Add(1) at the exact moment Wait's internal counter reached zero —
// "panic: sync: WaitGroup is reused before previous Wait has returned".
// Serializing the closed-check-then-Add against the closed-flip-then-Wait
// via the same mutex makes that interleaving impossible: any Add that's
// already past the check holds the read lock, so Close's write lock (and
// therefore its Wait) can't proceed until that Add has landed.
//
// Idempotency + concurrent-Close semantic: the FIRST Close (the one that
// wins the connMu.Lock and flips t.closed to true) owns the drain — it
// runs wg.Wait, applies SO_LINGER=0, and calls conn.Close. Subsequent
// Close callers (sequential or concurrent) hit the t.closed short-circuit
// and return nil immediately without waiting. This is intentional: the
// drain contract belongs to one caller, and racing goroutines should not
// each pay a 10s grace budget. Pinned by TestWS_CloseIsIdempotent and
// TestWS_ConcurrentCloseAllWaitForDrain.
func (t *wsTransport) Close() error {
	ctx := context.Background()

	// Signal reconnect (which holds connMu's write lock across its sleeps)
	// to abort BEFORE blocking on that same lock. Nil check: tests that
	// construct wsTransport literals without newWSTransport never reconnect.
	if t.closeCh != nil {
		t.closeOnce.Do(func() { close(t.closeCh) })
	}

	t.connMu.Lock()
	if t.closed {
		t.connMu.Unlock()
		if telemetry.WSCloseOutcome != nil {
			telemetry.WSCloseOutcome.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", "already_closed")))
		}
		slog.Debug("truenas websocket Close short-circuited (already closed)",
			slog.String("host", t.host))
		return nil
	}
	t.closed = true
	conn := t.conn
	t.connMu.Unlock()

	slog.Info("truenas websocket Close initiated",
		slog.String("host", t.host),
		slog.Duration("budget", closeTimeout))

	done := make(chan struct{})

	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("truenas websocket goroutine panic",
					slog.String("event", "goroutine_panic"),
					slog.String("site", "close_wait"),
					slog.String("host", t.host),
					slog.Any("panic", r),
					slog.String("stack", string(debug.Stack())))
				if telemetry.WSGoroutinePanics != nil {
					telemetry.WSGoroutinePanics.Add(context.Background(), 1,
						metric.WithAttributes(attribute.String("site", "close_wait")))
				}
				// Re-panic — the WaitGroup-reuse panic that motivated the fix
				// was here; keep crash-loop semantics so a same-class regression
				// is still loud, but leave a Grafana breadcrumb this time.
				panic(r)
			}
		}()
		t.wg.Wait()
		close(done)
	}()

	inflightTimedOut := false
	select {
	case <-done:
	case <-time.After(closeTimeout):
		inflightTimedOut = true
		slog.Warn("truenas websocket Close in-flight drain timed out",
			slog.String("host", t.host),
			slog.Duration("budget", closeTimeout))
	}

	// Drop unsent bytes immediately (SO_LINGER=0) on the underlying TCP socket
	// so a dead peer doesn't block the Close call.
	if underlying := conn.UnderlyingConn(); underlying != nil {
		if tcpConn, ok := underlying.(*net.TCPConn); ok {
			_ = tcpConn.SetLinger(0)
		}
	}

	closeDone := make(chan error, 1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("truenas websocket goroutine panic",
					slog.String("event", "goroutine_panic"),
					slog.String("site", "close_conn"),
					slog.String("host", t.host),
					slog.Any("panic", r),
					slog.String("stack", string(debug.Stack())))
				if telemetry.WSGoroutinePanics != nil {
					telemetry.WSGoroutinePanics.Add(context.Background(), 1,
						metric.WithAttributes(attribute.String("site", "close_conn")))
				}
				panic(r)
			}
		}()
		closeDone <- conn.Close()
	}()

	select {
	case err := <-closeDone:
		outcome := "clean"
		if inflightTimedOut {
			outcome = "inflight_timeout"
		}
		if telemetry.WSCloseOutcome != nil {
			telemetry.WSCloseOutcome.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
		}
		return err
	case <-time.After(closeTimeout):
		slog.Warn("truenas websocket Close underlying conn close timed out",
			slog.String("host", t.host),
			slog.Duration("budget", closeTimeout))
		if telemetry.WSCloseOutcome != nil {
			telemetry.WSCloseOutcome.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", "close_timeout")))
		}
		return fmt.Errorf("websocket close timed out after %s", closeTimeout)
	}
}

// sleepInterruptible sleeps for d unless Close signals shutdown first (via
// closeCh) or the caller's ctx expires. Returns nil after a full sleep,
// ErrTransportClosed on shutdown, or the ctx error. reconnect holds connMu's
// write lock across its sleeps and Close closes closeCh before blocking on
// that lock — this select is the only way the sleep can observe the shutdown
// and let reconnect release the lock early. The ctx arm matters just as
// much: without it, a caller with a short deadline sleeps the full
// circuit-breaker cooldown while holding the write lock, and every other
// Call (RLock) queues behind the pending writer for up to 30s per failed
// caller.
func (t *wsTransport) sleepInterruptible(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-t.closeCh:
		return ErrTransportClosed
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// reconnect closes the current connection, waits for the reader goroutine to
// drain (failing all pending calls), and establishes a new connection with
// exponential backoff. Takes connMu write lock for the duration so no caller
// can observe a half-transition. All sleeps (cooldown + backoff) go through
// sleepInterruptible so a concurrent Close (or the caller's own ctx expiry)
// aborts the reconnect and gets the lock released promptly. A dial, handshake
// or login already under way is not interrupted: the lock stays held until that
// attempt ends, including every login round trip and SCRAM key derivation.
// observedGen is the connGen snapshot the caller took before its failed
// call; when it is stale the connection has already been replaced by a
// concurrent reconnect and this call returns nil immediately so the caller
// retries against the fresh conn (see connGen field comment).
func (t *wsTransport) reconnect(ctx context.Context, observedGen uint64) error {
	t.connMu.Lock()
	defer t.connMu.Unlock()

	if t.closed {
		return ErrTransportClosed
	}

	if t.connGen != observedGen {
		return nil
	}

	slog.Info("truenas websocket reconnect initiated",
		slog.String("host", t.host),
		slog.Int("max_attempts", maxReconnectAttempts))

	// Circuit breaker: prevent rapid reconnect cycling under persistent failures.
	if sinceLastReconnect := time.Since(t.lastReconnect); sinceLastReconnect < reconnectCooldown {
		wait := reconnectCooldown - sinceLastReconnect
		if err := t.sleepInterruptible(ctx, wait); err != nil {
			return err
		}
	}

	t.lastReconnect = time.Now()

	if telemetry.WSReconnects != nil {
		telemetry.WSReconnects.Add(context.Background(), 1)
	}

	// Close old conn. The reader goroutine will observe the error, fail all
	// pending calls, and exit.
	oldConn := t.conn
	oldReaderDone := t.readerDone
	_ = oldConn.Close()
	t.authed = false

	if oldReaderDone != nil {
		<-oldReaderDone
	}

	var lastErr error
	backoff := initialBackoff

	for attempt := range maxReconnectAttempts {
		if attempt > 0 {
			if errors.Is(lastErr, errLoginRateLimited) {
				t.warnRateLimited(backoff)
			}

			if err := t.sleepInterruptible(ctx, backoff); err != nil {
				return err
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}

		slog.Debug("truenas websocket reconnect attempt",
			slog.String("host", t.host),
			slog.Int("attempt", attempt+1),
			slog.Int("max_attempts", maxReconnectAttempts))

		conn, err := dialWebSocket(t.host, t.insecureSkipVerify)
		if err != nil {
			lastErr = err

			continue
		}

		t.conn = conn

		if err := t.handshakeAndAuth(); err != nil {
			_ = t.conn.Close()

			var loginErr loginError
			if errors.As(err, &loginErr) {
				return err
			}

			lastErr = err

			continue
		}

		// Reset the reader error before starting a fresh reader so new calls
		// don't inherit the previous connection's failure.
		t.pendingMu.Lock()
		t.readerErr = nil
		t.pendingMu.Unlock()

		t.startReader()
		t.connGen++

		return nil
	}

	return fmt.Errorf("reconnect failed after %d attempts: %w", maxReconnectAttempts, lastErr)
}

// connect sends the initial DDP connect handshake.
func (t *wsTransport) connect() error {
	t.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck

	if err := t.conn.WriteJSON(wsRequest{
		Msg:     "connect",
		Version: "1",
		Support: []string{"1"},
	}); err != nil {
		return fmt.Errorf("failed to send connect: %w", err)
	}

	t.conn.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck

	var resp wsResponse
	if err := t.conn.ReadJSON(&resp); err != nil {
		return fmt.Errorf("failed to read connect response: %s", redactLikelySecrets(err.Error()))
	}

	if resp.Msg != "connected" {
		return fmt.Errorf("unexpected connect response: %s", redactLikelySecrets(resp.Msg))
	}

	return nil
}

// loginError is a failed login that reconnect does not retry, whether TrueNAS
// refused it or the client gave up.
type loginError string

func (e loginError) Error() string { return string(e) }

var errLoginRateLimited = errors.New("TrueNAS is rate-limiting logins: too many logins from this address, wait a minute before trying again and check for other clients that log in repeatedly")

func (t *wsTransport) authenticate() error {
	if err := t.login(); err != nil {
		return err
	}

	t.authed = true

	return nil
}

func (t *wsTransport) login() error {
	if t.username == "" {
		if t.mechanism == LoginSCRAM {
			return loginError("TrueNAS login failed (username missing): TRUENAS_AUTH_MECHANISM selects SCRAM, which needs TRUENAS_API_USERNAME, set it to the account that owns TRUENAS_API_KEY")
		}

		return t.loginWithoutUsername()
	}

	if t.mechanism == LoginPlain {
		return t.loginPlain()
	}

	offered, err := t.offersSCRAM()
	if err != nil && (t.mechanism == LoginSCRAM || t.scramSucceeded || errors.Is(err, errLoginRateLimited)) {
		return err
	}

	if offered {
		if err := t.loginSCRAM(); err != nil {
			return err
		}

		t.scramSucceeded = true

		return nil
	}

	if t.mechanism == LoginSCRAM {
		return loginError("TrueNAS login failed (SCRAM not offered): TRUENAS_AUTH_MECHANISM selects SCRAM, which requires TrueNAS 27 or later, upgrade TrueNAS or change TRUENAS_AUTH_MECHANISM")
	}

	if t.scramSucceeded {
		return loginError("TrueNAS login failed (SCRAM no longer offered): an earlier login used SCRAM, so the provider did not send the API key, check that TRUENAS_HOST is the intended server, or restart the provider if TrueNAS was downgraded")
	}

	return t.loginPlain()
}

func (t *wsTransport) offersSCRAM() (bool, error) {
	resp, err := t.loginRequest(wsRequest{
		Method: "auth.mechanism_choices",
		Params: []any{},
	})
	if err != nil {
		return false, err
	}

	if resp.Error != nil {
		if resp.Error.isNoMethod() {
			return false, nil
		}

		return false, mechanismQueryFailure(fmt.Sprintf("error %d: %s", resp.Error.Error, redactLikelySecrets(resp.Error.Reason)))
	}

	var mechanisms []string
	if err := json.Unmarshal(resp.Result, &mechanisms); err != nil {
		return false, mechanismQueryFailure("undecodable response: " + err.Error())
	}

	return slices.Contains(mechanisms, "SCRAM"), nil
}

func mechanismQueryFailure(cause string) error {
	return loginError(fmt.Sprintf("TrueNAS login failed (mechanism query failed): %s, the provider requires SCRAM here and did not send the API key, check that TRUENAS_HOST is the intended server", cause))
}

func (t *wsTransport) loginSCRAM() error {
	tlsConn, ok := t.conn.NetConn().(*tls.Conn)
	if !ok {
		return t.warnAndExchangeUnbound("no TLS")
	}

	binding, err := scram.ChannelBinding(tlsConn.ConnectionState().PeerCertificates[0])
	if err != nil {
		return t.warnAndExchangeUnbound("unsupported certificate type")
	}

	return t.exchangeSCRAMWithFallback(binding)
}

func (t *wsTransport) warnAndExchangeUnbound(reason string) error {
	t.logger.Warn("TrueNAS login is not bound to the server certificate", zap.String("reason", reason))

	return t.exchangeSCRAMWithFallback(nil)
}

func (t *wsTransport) exchangeSCRAMWithFallback(binding []byte) error {
	nonce := make([]byte, 32)
	rand.Read(nonce)

	exchange := scram.Exchange{
		Username:       t.username,
		APIKey:         t.apiKey.Reveal(),
		Nonce:          nonce,
		ChannelBinding: binding,
	}

	clientFirst, err := exchange.ClientFirst()
	if err != nil {
		return loginError(fmt.Sprintf("TrueNAS login failed (malformed API key): %s, check TRUENAS_API_KEY", scramCause(err)))
	}

	serverFirst, err := t.sendSCRAMMessage("CLIENT_FIRST_MESSAGE", clientFirst)
	if err != nil {
		return err
	}

	if binding != nil && serverFirst.ResponseType == "AUTH_ERR" {
		if t.insecureSkipVerify {
			return loginError("TrueNAS login failed (AUTH_ERR): the server did not accept a login bound to its certificate, either the account or key is wrong (check TRUENAS_API_USERNAME and TRUENAS_API_KEY) or the server refused the binding, and the provider will not retry unbound because certificate verification is disabled, check that TRUENAS_HOST is the intended server, then enable verification with TRUENAS_INSECURE_SKIP_VERIFY=false, or select TRUENAS_AUTH_MECHANISM=plain only if you trust the connection, since plain sends the API key")
		}

		return t.warnAndExchangeUnbound("server refused binding")
	}

	if serverFirst.ResponseType != "SCRAM_RESPONSE" {
		return serverFirst.refusal()
	}

	clientFinal, expected, err := exchange.ClientFinal(serverFirst.RFCStr)
	if err != nil {
		return loginError(fmt.Sprintf("TrueNAS login failed (unusable SCRAM challenge): %s, the provider cannot answer this challenge, check that this TrueNAS version is supported", scramCause(err)))
	}

	serverFinal, err := t.sendSCRAMMessage("CLIENT_FINAL_MESSAGE", clientFinal)
	if err != nil {
		return err
	}

	if serverFinal.ResponseType != "SCRAM_RESPONSE" {
		return serverFinal.refusal()
	}

	if err := scram.VerifyServerFinal(expected, serverFinal.RFCStr); err != nil {
		return loginError("TrueNAS login failed (server not verified): the server did not prove that it knows the API key, check that TRUENAS_HOST is the intended server")
	}

	return nil
}

func (t *wsTransport) sendSCRAMMessage(scramType, message string) (loginReply, error) {
	return t.sendLoginEx(map[string]string{
		"mechanism":  "SCRAM",
		"scram_type": scramType,
		"rfc_str":    message,
	})
}

func scramCause(err error) string {
	return redactLikelySecrets(strings.TrimPrefix(err.Error(), "scram: "))
}

// loginWithoutUsername uses a method that TrueNAS 28 removes.
func (t *wsTransport) loginWithoutUsername() error {
	resp, err := t.loginRequest(wsRequest{
		Method: "auth.login_with_api_key",
		Params: []any{t.apiKey.Reveal()},
	})
	if err != nil {
		return err
	}

	if resp.Error != nil {
		if resp.Error.isNoMethod() {
			return loginError("TrueNAS rejected the login (method not found): this TrueNAS version does not support login without a username, set TRUENAS_API_USERNAME to the account that owns TRUENAS_API_KEY")
		}

		return resp.Error.loginRefusal()
	}

	var result bool
	if err := json.Unmarshal(resp.Result, &result); err != nil || !result {
		return loginError("TrueNAS rejected the login (key refused): the API key was not accepted, check TRUENAS_API_KEY")
	}

	return nil
}

func (t *wsTransport) loginPlain() error {
	reply, err := t.sendLoginEx(map[string]string{
		"mechanism": "API_KEY_PLAIN",
		"username":  t.username,
		"api_key":   t.apiKey.Reveal(),
	})
	if err != nil {
		return err
	}

	if reply.ResponseType != "SUCCESS" {
		return reply.refusal()
	}

	return nil
}

type loginReply struct {
	ResponseType string   `json:"response_type"` //nolint:tagliatelle
	URLs         []string `json:"urls"`
	RFCStr       string   `json:"rfc_str"` //nolint:tagliatelle
}

func (t *wsTransport) sendLoginEx(params map[string]string) (loginReply, error) {
	resp, err := t.loginRequest(wsRequest{
		Method: "auth.login_ex",
		Params: []any{params},
	})
	if err != nil {
		return loginReply{}, err
	}

	if resp.Error != nil {
		return loginReply{}, resp.Error.loginRefusal()
	}

	var reply loginReply
	if err := json.Unmarshal(resp.Result, &reply); err != nil {
		return loginReply{}, loginError(truenasrpc.UndecodableLogin)
	}

	return reply, nil
}

func (r loginReply) refusal() error {
	return loginError(truenasrpc.LoginRefusal(r.ResponseType, r.URLs))
}

func (e *wsError) isNoMethod() bool {
	return e.Error == ErrCodeNoMethod || e.Error == ErrCodeRPCNoMethod
}

func (e *wsError) isRateLimit() bool {
	return e.Error == ErrCodeBusy && strings.Contains(e.Reason, "Rate Limit Exceeded")
}

func (e *wsError) loginRefusal() error {
	return loginError(truenasrpc.LoginRPCError(e.Error, e.Reason))
}

// loginRequest reads the reply itself, so it must run before the reader goroutine starts.
func (t *wsTransport) loginRequest(req wsRequest) (*wsResponse, error) {
	req.Msg = "method"
	req.ID = "auth"

	t.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck

	if err := t.conn.WriteJSON(req); err != nil {
		return nil, fmt.Errorf("failed to send auth request: %w", err)
	}

	t.conn.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck

	var resp wsResponse
	if err := t.conn.ReadJSON(&resp); err != nil {
		return nil, fmt.Errorf("failed to read auth response: %s", redactLikelySecrets(err.Error()))
	}

	t.conn.SetReadDeadline(time.Time{})  //nolint:errcheck
	t.conn.SetWriteDeadline(time.Time{}) //nolint:errcheck

	if resp.Error != nil && resp.Error.isRateLimit() {
		return nil, errLoginRateLimited
	}

	return &resp, nil
}

// wsRequestCounter is the monotonic source of JSON-RPC request IDs. Uses
// atomic.Int64 instead of a mutex because each Call issues exactly one
// increment — the mutex-plus-counter form was a net loss under the race
// detector and a wash in production.
var wsRequestCounter atomic.Int64

func nextWSRequestID() string {
	return strconv.FormatInt(wsRequestCounter.Add(1), 10)
}

// Call sends a method call over the WebSocket and awaits the response.
// On connection failure, attempts to reconnect and retry once.
//
// Unlike the pre-v0.15 implementation, this Call blocks only on its own
// pending channel + its own ctx — it does NOT serialize behind a call-global
// mutex, so a slow call on one goroutine can't stall unrelated calls on
// other goroutines, and ctx cancellation unblocks the waiter immediately.
func (t *wsTransport) Call(ctx context.Context, method string, params any, result any) error {
	t.connMu.RLock()
	if t.closed {
		t.connMu.RUnlock()
		slog.Warn("truenas websocket call rejected",
			slog.String("event", "call_rejected"),
			slog.String("reason", "closed"),
			slog.String("op", "call"),
			slog.String("method", method),
			slog.String("host", t.host))
		if telemetry.WSCallRejected != nil {
			telemetry.WSCallRejected.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", "closed")))
		}
		return ErrTransportClosed
	}
	t.wg.Add(1)
	gen := t.connGen
	t.connMu.RUnlock()
	defer t.wg.Done()

	// Fast-path: try once, reconnect + retry on connection errors.
	err := t.doCall(ctx, method, params, result)
	if err == nil {
		return nil
	}

	// API errors (from TrueNAS middleware) are not retryable.
	var apiErr *APIError
	if isAPIError(err, &apiErr) {
		return err
	}

	// ctx cancellations are not retryable either.
	if ctx.Err() != nil {
		return err
	}

	if reconnErr := t.reconnect(ctx, gen); reconnErr != nil {
		return errors.Join(
			fmt.Errorf("call failed: %w", err),
			fmt.Errorf("reconnect failed: %w", reconnErr),
		)
	}

	return t.doCall(ctx, method, params, result)
}

// doCall performs a single WebSocket call against the currently-held
// connection without reconnect logic. Writes are serialized by writeMu;
// reads are demultiplexed by the reader goroutine.
func (t *wsTransport) doCall(ctx context.Context, method string, params any, result any) error {
	reqID := nextWSRequestID()

	respCh, cleanup := t.registerPending(reqID)
	defer cleanup()

	req := wsRequest{
		Msg:    "method",
		Method: method,
		ID:     reqID,
		Params: normalizeParams(params),
	}

	if err := t.writeRequest(ctx, req); err != nil {
		return err
	}

	// Default deadline mirrors the legacy behavior so callers without a ctx
	// deadline still get a 30s ceiling instead of hanging indefinitely.
	var timeoutCh <-chan time.Time
	if _, ok := ctx.Deadline(); !ok {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	// Snapshot the current reader's done channel. If reconnect happens while
	// we're waiting, the snapshot closes and we return promptly (with the
	// reader error) so the caller can retry against the new connection.
	t.connMu.RLock()
	readerDone := t.readerDone
	t.connMu.RUnlock()

	select {
	case resp := <-respCh:
		// Synthetic fan-out from readLoop after a conn drop: return the same
		// retryable connection error the readerDone branch below produces, so
		// Call's reconnect+retry fires regardless of which branch wins the
		// select race.
		if resp.connLost {
			return fmt.Errorf("connection lost during call: %s", resp.Error.Reason)
		}

		return t.handleResponse(resp, result)
	case <-ctx.Done():
		return ctx.Err()
	case <-timeoutCh:
		return fmt.Errorf("call %q timed out after 30s", method)
	case <-readerDone:
		t.pendingMu.Lock()
		readerErr := t.readerErr
		t.pendingMu.Unlock()

		if readerErr != nil {
			return fmt.Errorf("connection lost during call: %w", readerErr)
		}

		return fmt.Errorf("connection lost during call")
	}
}

// writeRequest serializes a JSON-RPC request onto the current connection
// using a 1-slot semaphore (writeSem). Acquisition honors ctx cancellation
// via a single select — no goroutine spawned, no heap allocation for the
// common uncontended path. Release is a single channel receive.
func (t *wsTransport) writeRequest(ctx context.Context, req wsRequest) error {
	select {
	case t.writeSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}

	defer func() { <-t.writeSem }()

	t.connMu.RLock()
	conn := t.conn
	authed := t.authed
	t.connMu.RUnlock()

	if !authed {
		return fmt.Errorf("not authenticated")
	}

	writeDeadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(writeDeadline) {
		writeDeadline = d
	}

	_ = conn.SetWriteDeadline(writeDeadline)

	if err := conn.WriteJSON(req); err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}

	return nil
}

func (t *wsTransport) handleResponse(resp *wsResponse, result any) error {
	if resp.Error != nil {
		return &APIError{
			Code:    resp.Error.Error,
			Message: resp.Error.Reason,
		}
	}

	if result != nil && resp.Result != nil {
		if err := json.Unmarshal(resp.Result, result); err != nil {
			return fmt.Errorf("failed to unmarshal result: %w", err)
		}
	}

	return nil
}

// isAPIError checks if the error is a TrueNAS API error (not a connection error).
func isAPIError(err error, target **APIError) bool {
	if err == nil {
		return false
	}

	var apiErr *APIError

	if errors.As(err, &apiErr) { //nolint:govet
		if target != nil {
			*target = apiErr
		}

		return true
	}

	return false
}

// UploadFile uploads a file via the REST upload endpoint.
// filesystem.put requires pipe-based upload which isn't available over WebSocket calls,
// so we fall back to the HTTP multipart upload endpoint.
func (t *wsTransport) UploadFile(ctx context.Context, destPath string, data io.Reader, size int64) error {
	// Start the span BEFORE the closed-check. Upload-during-shutdown must
	// still produce a trace with codes.Error so the failure is not invisible
	// on the dashboard — the RLock+closed-check path is exactly where an
	// unlucky-timed shutdown surfaces to the caller.
	ctx, span := tracer.Start(ctx, "truenas.upload_file",
		trace.WithAttributes(
			attribute.String("file.path", destPath),
			attribute.Int64("file.size", size),
		),
	)
	defer span.End()

	t.connMu.RLock()
	if t.closed {
		t.connMu.RUnlock()
		span.RecordError(ErrTransportClosed)
		span.SetStatus(codes.Error, ErrTransportClosed.Error())
		slog.Warn("truenas websocket call rejected",
			slog.String("event", "call_rejected"),
			slog.String("reason", "closed"),
			slog.String("op", "upload_file"),
			slog.String("dest_path", destPath),
			slog.String("host", t.host))
		if telemetry.WSCallRejected != nil {
			telemetry.WSCallRejected.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", "closed")))
		}
		return ErrTransportClosed
	}
	t.wg.Add(1)
	t.connMu.RUnlock()
	defer t.wg.Done()

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)

	go writeUploadMultipart(pw, writer, destPath, data)

	// Build the URL via net/url to make structural guarantees explicit —
	// Host was checked by validateHost at construction so this is redundant,
	// but hand-formatted URLs have bitten us before (fmt.Sprintf + unvalidated
	// host = bearer exfil). Never again.
	uploadURL := (&url.URL{Scheme: "https", Host: t.host, Path: "/_upload/"}).String()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, pr)
	if err != nil {
		return fmt.Errorf("failed to create upload request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+t.apiKey.Reveal())
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := t.uploadClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("upload failed: %w", ctx.Err())
		}

		return fmt.Errorf("upload failed: %s", redactLikelySecrets(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Limit error body read to 1MB to prevent OOM from malicious/broken server
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		err := fmt.Errorf("upload failed: status %d: %s", resp.StatusCode, redactLikelySecrets(string(body)))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())

		return err
	}

	if size > 0 && telemetry.ISOUploadBytes != nil {
		telemetry.ISOUploadBytes.Add(ctx, size)
	}

	span.SetStatus(codes.Ok, "")

	return nil
}

// writeUploadMultipart streams the filesystem.put envelope + file body into
// the upload pipe. Any error closes the pipe with that error so the HTTP
// client surfaces it. Extracted from UploadFile to keep the caller's
// complexity bounded.
func writeUploadMultipart(pw *io.PipeWriter, writer *multipart.Writer, destPath string, data io.Reader) {
	defer func() { _ = pw.Close() }()

	dataPart, err := writer.CreateFormField("data")
	if err != nil {
		pw.CloseWithError(err)
		return
	}

	// Build the filesystem.put envelope via json.Marshal rather than
	// string formatting; %q produces Go-quoted strings which diverge from
	// JSON string rules for some Unicode code points. destPath is
	// provisioner-sourced today, but belt-and-braces — never hand-roll JSON.
	dataJSON, err := json.Marshal(map[string]any{
		"method": "filesystem.put",
		"params": []any{destPath, map[string]any{"mode": 493}},
	})
	if err != nil {
		pw.CloseWithError(err)
		return
	}

	if _, err = dataPart.Write(dataJSON); err != nil {
		pw.CloseWithError(err)
		return
	}

	filePart, err := writer.CreateFormFile("file", "upload")
	if err != nil {
		pw.CloseWithError(err)
		return
	}

	if _, err = io.Copy(filePart, data); err != nil {
		pw.CloseWithError(err)
		return
	}

	_ = writer.Close()
}
