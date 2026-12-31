// Lets trustedCertificate add a root that certificate verification accepts.
//go:debug x509usefallbackroots=1

package client

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	scramTestSecret = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	scramOffered    = `"result":["API_KEY_PLAIN","SCRAM"]`
	scramNotOffered = `"result":["API_KEY_PLAIN"]`
	unboundWarning  = "TrueNAS login is not bound to the server certificate"

	// closeNamingKey makes scramServer close the connection with the API key in the close reason.
	closeNamingKey = "close"
)

type authFrame struct {
	connection int
	method     string
	params     string
	login      map[string]string
}

func (f authFrame) step() string {
	switch {
	case f.method != "auth.login_ex":
		return f.method
	case f.login["mechanism"] != "SCRAM":
		return f.login["mechanism"]
	case f.login["scram_type"] == "CLIENT_FIRST_MESSAGE":
		gs2, _, _ := strings.Cut(f.login["rfc_str"], ",")
		return "first " + gs2
	default:
		return f.login["scram_type"]
	}
}

func (f authFrame) nonce() string {
	_, nonce, _ := strings.Cut(f.login["rfc_str"], ",r=")
	return nonce
}

// scramServer plays the TrueNAS side of the login. It drops the first
// connection when it receives an API call and answers API calls after that. It
// refuses uploads and repeats their Authorization header.
type scramServer struct {
	mechanisms string
	// reply replaces the genuine answer to a login frame when it returns a
	// non-empty `"result":...` or `"error":...` JSON member.
	reply func(authFrame) string
	// closeCalls answers every API call with closeNamingKey.
	closeCalls bool
	// uploadLocation redirects uploads there instead.
	uploadLocation string
	frames         chan authFrame
}

func (s *scramServer) serve(t *testing.T, start func(*httptest.Server)) string {
	t.Helper()

	s.frames = make(chan authFrame, 50)
	connections := make(chan struct{}, 50)

	var server *httptest.Server
	server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_upload/" {
			_, _ = io.Copy(io.Discard, r.Body)
			if s.uploadLocation != "" {
				w.Header().Set("Location", s.uploadLocation)
				w.WriteHeader(http.StatusFound)
				return
			}
			http.Error(w, "refused "+r.Header.Get("Authorization"), http.StatusForbidden)
			return
		}

		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		connections <- struct{}{}
		connection := len(connections)
		session := &scramSession{}
		if r.TLS != nil {
			binding := sha256.Sum256(server.Certificate().Raw)
			session.binding = binding[:]
		}

		for {
			var req struct {
				Msg    string          `json:"msg"`
				ID     string          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}

			if req.Msg == "connect" {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"msg":"connected","session":"s"}`))
				continue
			}

			answer := `"result":{}`
			if strings.HasPrefix(req.Method, "auth.") {
				frame := authFrame{connection: connection, method: req.Method, params: string(req.Params)}
				var logins []map[string]string
				if json.Unmarshal(req.Params, &logins) == nil && len(logins) == 1 {
					frame.login = logins[0]
				}
				s.frames <- frame
				answer = s.answer(session, frame)
			} else if s.closeCalls {
				answer = closeNamingKey
			} else if connection == 1 {
				return
			}
			if answer == closeNamingKey {
				_ = conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "bad key "+loginTestAPIKey))
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"msg":"result","id":%q,%s}`, req.ID, answer))
		}
	}))
	start(server)
	t.Cleanup(server.Close)

	return server.Listener.Addr().String()
}

func (s *scramServer) answer(session *scramSession, frame authFrame) string {
	genuine := `"result":true`
	switch frame.step() {
	case "auth.mechanism_choices":
		genuine = s.mechanisms
	case "API_KEY_PLAIN":
		genuine = `"result":{"response_type":"SUCCESS"}`
	case "CLIENT_FINAL_MESSAGE":
		genuine = session.final(frame.login["rfc_str"])
	default:
		if frame.login != nil {
			genuine = session.first(frame.login["rfc_str"])
		}
	}

	if s.reply != nil {
		if replaced := s.reply(frame); replaced != "" {
			return replaced
		}
	}

	return genuine
}

func (s *scramServer) received() []authFrame {
	var frames []authFrame
	for len(s.frames) > 0 {
		frames = append(frames, <-s.frames)
	}
	return frames
}

func steps(frames []authFrame) []string {
	names := make([]string, 0, len(frames))
	for _, frame := range frames {
		names = append(names, frame.step())
	}
	return names
}

var scramTestSaltedPassword = sync.OnceValue(func() []byte {
	salted, err := pbkdf2.Key(sha512.New, scramTestSecret, []byte("sixteen byte salt"), 50_000, sha512.Size)
	if err != nil {
		panic(err)
	}
	return salted
})

type scramSession struct {
	binding                       []byte
	gs2, clientFirst, serverFirst string
}

const scramRefused = `"result":{"response_type":"AUTH_ERR"}`

func scramReply(scramType, message string) string {
	return fmt.Sprintf(`"result":{"response_type":"SCRAM_RESPONSE","scram_type":%q,"rfc_str":%q}`, scramType, message)
}

func extendedNonce(clientNonce string) string {
	nonce, err := base64.StdEncoding.DecodeString(clientNonce)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(append(nonce, make([]byte, 32)...))
}

func (s *scramSession) first(message string) string {
	parts := strings.SplitN(message, ",", 3)
	s.gs2, s.clientFirst = parts[0]+","+parts[1]+",", parts[2]

	name, nonce, _ := strings.Cut(s.clientFirst, ",r=")
	if name != "n=omni:1" {
		return scramRefused
	}

	s.serverFirst = "r=" + extendedNonce(nonce) + ",s=" + base64.StdEncoding.EncodeToString([]byte("sixteen byte salt")) + ",i=50000"
	return scramReply("SERVER_FIRST_RESPONSE", s.serverFirst)
}

func (s *scramSession) final(message string) string {
	withoutProof, encodedProof, _ := strings.Cut(message, ",p=")

	bindingInput := []byte(s.gs2)
	if strings.HasPrefix(s.gs2, "p=") {
		bindingInput = append(bindingInput, s.binding...)
	}
	serverNonce, _, _ := strings.Cut(s.serverFirst, ",")
	if withoutProof != "c="+base64.StdEncoding.EncodeToString(bindingInput)+","+serverNonce {
		return scramRefused
	}

	salted := scramTestSaltedPassword()
	authMessage := s.clientFirst + "," + s.serverFirst + "," + withoutProof
	clientKey := testHMAC(salted, "Client Key")
	storedKey := sha512.Sum512(clientKey)
	proof := make([]byte, sha512.Size)
	subtle.XORBytes(proof, clientKey, testHMAC(storedKey[:], authMessage))
	if encodedProof != base64.StdEncoding.EncodeToString(proof) {
		return scramRefused
	}

	signature := testHMAC(testHMAC(salted, "Server Key"), authMessage)
	return scramReply("SERVER_FINAL_RESPONSE", "v="+base64.StdEncoding.EncodeToString(signature))
}

func testHMAC(key []byte, message string) []byte {
	mac := hmac.New(sha512.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}

func startEd25519TLS(t *testing.T) func(*httptest.Server) {
	t.Helper()

	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	require.NoError(t, err)

	return func(server *httptest.Server) {
		server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}}
		server.StartTLS()
	}
}

var trustedCertificate = sync.OnceValue(func() tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		panic(err)
	}
	root, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	x509.SetFallbackRoots(roots)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
})

func startTrustedTLS(server *httptest.Server) {
	server.TLS = &tls.Config{Certificates: []tls.Certificate{trustedCertificate()}}
	server.StartTLS()
}

func scramConfig(host string) (Config, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.DebugLevel)
	return Config{
		Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true, Logger: zap.New(core),
	}, logs
}

func assertNoKeyLeak(t *testing.T, err error, logs *observer.ObservedLogs) {
	t.Helper()

	if err != nil {
		assert.NotContains(t, err.Error(), scramTestSecret)
	}
	for _, entry := range logs.All() {
		assert.NotContains(t, fmt.Sprint(entry.Message, entry.ContextMap()), scramTestSecret)
	}
}

func TestSCRAM_OfferedServerGetsBoundExchangeAndNeverTheKey(t *testing.T) {
	t.Parallel()

	for _, mechanism := range []LoginMechanism{"", LoginAuto, LoginSCRAM} {
		t.Run("mechanism "+string(mechanism), func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, logs := scramConfig(host)
			cfg.LoginMechanism = mechanism

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()

			frames := server.received()
			require.Equal(t, []string{"auth.mechanism_choices", "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE"}, steps(frames))
			assert.JSONEq(t, `[]`, frames[0].params)
			for _, frame := range frames {
				assert.NotContains(t, frame.params, scramTestSecret)
			}
			nonce, err := base64.StdEncoding.DecodeString(frames[1].nonce())
			require.NoError(t, err)
			assert.Len(t, nonce, 32)
			assert.Empty(t, logs.All())
		})
	}
}

func TestSCRAM_AutoUsesPlainWhenNotOffered(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"not in the list":               scramNotOffered,
		"method missing, middleware":    `"error":{"error":201,"reason":"no such method"}`,
		"method missing, JSON-RPC code": `"error":{"error":-32601,"reason":"no such method"}`,
		"other RPC error":               `"error":{"error":13,"reason":"not authenticated"}`,
		"not a list":                    `"result":{"SCRAM":true}`,
		"null":                          `"result":null`,
		"missing result":                `"session":"s"`,
	}

	for name, mechanisms := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: mechanisms}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, _ := scramConfig(host)

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()

			assert.Equal(t, []string{"auth.mechanism_choices", "API_KEY_PLAIN"}, steps(server.received()))
		})
	}
}

func TestSCRAM_ExplicitIsNeverDowngraded(t *testing.T) {
	t.Parallel()

	const notOffered = "TrueNAS login failed (SCRAM not offered): TRUENAS_AUTH_MECHANISM selects SCRAM, which requires TrueNAS 27 or later"

	tests := map[string]struct{ mechanisms, cause string }{
		"not in the list": {scramNotOffered, notOffered},
		"null":            {`"result":null`, notOffered},
		"method missing":  {`"error":{"error":201,"reason":"no such method"}`, notOffered},
		"other RPC error": {
			`"error":{"error":13,"reason":"not allowed for ` + loginTestAPIKey + `"}`,
			"TrueNAS login failed (mechanism query failed): error 13: not allowed for [REDACTED]",
		},
		"not a list": {`"result":{"SCRAM":true}`, "TrueNAS login failed (mechanism query failed)"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: tc.mechanisms}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, logs := scramConfig(host)
			cfg.LoginMechanism = LoginSCRAM

			_, err := New(cfg)
			require.Error(t, err)
			assert.Contains(t, UserFriendlyError(err), tc.cause)
			assert.Equal(t, []string{"auth.mechanism_choices"}, steps(server.received()))
			assertNoKeyLeak(t, err, logs)
		})
	}
}

func TestSCRAM_AutoStaysOnSCRAMAfterItSucceeded(t *testing.T) {
	t.Parallel()

	const (
		withdrawn   = "TrueNAS login failed (SCRAM no longer offered)"
		queryFailed = "TrueNAS login failed (mechanism query failed)"
	)

	tests := map[string]struct{ mechanisms, cause string }{
		"not in the list": {scramNotOffered, withdrawn},
		"null":            {`"result":null`, withdrawn},
		"method missing":  {`"error":{"error":201,"reason":"no such method"}`, withdrawn},
		"other RPC error": {`"error":{"error":13,"reason":"not allowed"}`, queryFailed},
		"not a list":      {`"result":{"SCRAM":true}`, queryFailed},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
				if frame.connection > 1 && frame.method == "auth.mechanism_choices" {
					return tc.mechanisms
				}
				return ""
			}}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, logs := scramConfig(host)

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()
			server.received()

			err = c.Ping(t.Context())
			require.Error(t, err)
			assert.Contains(t, UserFriendlyError(err), tc.cause)
			assert.Equal(t, []string{"auth.mechanism_choices"}, steps(server.received()), "the plain key must not be sent")
			assertNoKeyLeak(t, err, logs)
		})
	}
}

func TestSCRAM_ConnectionLostDuringMechanismQueryIsRetried(t *testing.T) {
	t.Parallel()

	const query = "auth.mechanism_choices"
	exchange := []string{query, "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE"}

	for _, mechanism := range []LoginMechanism{LoginAuto, LoginSCRAM} {
		for name, tc := range map[string]struct {
			lastDrop int
			steps    []string
		}{
			"recovers": {2, append([]string{query}, exchange...)},
			"persists": {50, []string{query, query, query}},
		} {
			t.Run(string(mechanism)+" "+name, func(t *testing.T) {
				t.Parallel()

				server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
					if frame.method == query && frame.connection > 1 && frame.connection <= tc.lastDrop {
						return closeNamingKey
					}
					return ""
				}}
				host := server.serve(t, (*httptest.Server).StartTLS)
				cfg, logs := scramConfig(host)
				cfg.LoginMechanism = mechanism

				c, err := New(cfg)
				require.NoError(t, err)
				defer c.Close()
				server.received()

				err = c.Ping(t.Context())
				if tc.lastDrop == 2 {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
					assert.False(t, IsLoginError(err))
					assert.Contains(t, UserFriendlyError(err), "TrueNAS is unreachable")
				}
				assert.Equal(t, tc.steps, steps(server.received()), "the plain key must not be sent")
				assertNoKeyLeak(t, err, logs)
			})
		}
	}
}

func TestSCRAM_ExplicitNeedsUsername(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered}
	host := server.serve(t, (*httptest.Server).StartTLS)
	cfg, logs := scramConfig(host)
	cfg.Username = ""
	cfg.LoginMechanism = LoginSCRAM

	_, err := New(cfg)
	require.Error(t, err)
	assert.Contains(t, UserFriendlyError(err), "TrueNAS login failed (username missing): TRUENAS_AUTH_MECHANISM selects SCRAM, which needs TRUENAS_API_USERNAME")
	assert.Empty(t, server.received())
	assertNoKeyLeak(t, err, logs)
}

func TestSCRAM_OtherMechanismsUseOldLoginWithoutUsername(t *testing.T) {
	t.Parallel()

	for _, mechanism := range []LoginMechanism{LoginAuto, LoginPlain} {
		t.Run(string(mechanism), func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, _ := scramConfig(host)
			cfg.Username = ""
			cfg.LoginMechanism = mechanism

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()

			assert.Equal(t, []string{"auth.login_with_api_key"}, steps(server.received()))
		})
	}
}

func TestSCRAM_PlainIsUsedWhenSelected(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered}
	host := server.serve(t, (*httptest.Server).StartTLS)
	cfg, _ := scramConfig(host)
	cfg.LoginMechanism = LoginPlain

	c, err := New(cfg)
	require.NoError(t, err)
	defer c.Close()

	assert.Equal(t, []string{"API_KEY_PLAIN"}, steps(server.received()))
}

func refuseBound(refusal string) func(authFrame) string {
	return func(frame authFrame) string {
		if strings.HasPrefix(frame.login["rfc_str"], "p=") {
			return refusal
		}
		return ""
	}
}

func TestSCRAM_BoundRefusalOtherThanAuthErrIsFatal(t *testing.T) {
	t.Parallel()

	tests := map[string]struct{ refusal, cause string }{
		"EXPIRED":      {`"result":{"response_type":"EXPIRED"}`, "create a new key"},
		"DENIED":       {`"result":{"response_type":"DENIED"}`, "the credential lacks API access"},
		"OTP_REQUIRED": {`"result":{"response_type":"OTP_REQUIRED"}`, "the account requires 2FA"},
		"REDIRECT":     {`"result":{"response_type":"REDIRECT","urls":["https://nas-b.local"]}`, "active node: https://nas-b.local"},
		"unknown type": {`"result":{"response_type":"SOMETHING_NEW"}`, "TrueNAS rejected the login (SOMETHING_NEW)"},
		"RPC error":    {`"error":{"error":22,"reason":"no binding for ` + loginTestAPIKey + `"}`, "no binding for [REDACTED]"},
		"undecodable":  {`"result":"text"`, "TrueNAS rejected the login (undecodable response)"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered, reply: refuseBound(tc.refusal)}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, logs := scramConfig(host)

			_, err := New(cfg)
			require.Error(t, err)
			assert.Contains(t, UserFriendlyError(err), tc.cause)
			assert.Equal(t, []string{"auth.mechanism_choices", "first p=tls-server-end-point"}, steps(server.received()))
			assert.Empty(t, logs.All())
			assertNoKeyLeak(t, err, logs)
		})
	}
}

func TestSCRAM_FallsBackToUnboundWithWarning(t *testing.T) {
	t.Parallel()

	const (
		choices = "auth.mechanism_choices"
		bound   = "first p=tls-server-end-point"
		unbound = "first n"
		final   = "CLIENT_FINAL_MESSAGE"
	)

	tests := map[string]struct {
		start      func(*httptest.Server)
		verifyCert bool
		reply      func(authFrame) string
		steps      []string
		reason     string
	}{
		"no TLS": {
			start:  (*httptest.Server).Start,
			steps:  []string{choices, unbound, final},
			reason: "no TLS",
		},
		"certificate without a binding hash": {
			start:  startEd25519TLS(t),
			steps:  []string{choices, unbound, final},
			reason: "unsupported certificate type",
		},
		"server refuses binding": {
			start:      startTrustedTLS,
			verifyCert: true,
			reply:      refuseBound(scramRefused),
			steps:      []string{choices, bound, unbound, final},
			reason:     "server refused binding",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered, reply: tc.reply}
			host := server.serve(t, tc.start)
			cfg, logs := scramConfig(host)
			cfg.InsecureSkipVerify = !tc.verifyCert

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()

			require.NoError(t, c.Ping(t.Context()), "the client must log in again after the server drops the connection")

			frames := server.received()
			assert.Equal(t, append(append([]string{}, tc.steps...), tc.steps...), steps(frames))

			nonces := map[string]bool{}
			firsts := 0
			for _, frame := range frames {
				if frame.login["scram_type"] == "CLIENT_FIRST_MESSAGE" {
					firsts++
					nonces[frame.nonce()] = true
				}
			}
			assert.Len(t, nonces, firsts, "every exchange needs its own nonce")

			entries := logs.All()
			require.Len(t, entries, 2, "the initial login and the reconnect must each warn")
			for _, entry := range entries {
				assert.Equal(t, zapcore.WarnLevel, entry.Level)
				assert.Equal(t, unboundWarning, entry.Message)
				assert.Equal(t, map[string]any{"reason": tc.reason}, entry.ContextMap())
			}
			assertNoKeyLeak(t, nil, logs)
		})
	}
}

func TestSCRAM_BindingRefusalIsFatalWithoutCertificateVerification(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered, reply: refuseBound(scramRefused)}
	host := server.serve(t, (*httptest.Server).StartTLS)
	cfg, logs := scramConfig(host)

	_, err := New(cfg)
	require.Error(t, err)
	assert.Contains(t, UserFriendlyError(err), "TrueNAS login failed (AUTH_ERR): ")
	for _, advice := range []string{
		"check TRUENAS_API_USERNAME and TRUENAS_API_KEY", "the server refused the binding",
		"check that TRUENAS_HOST is the intended server", "TRUENAS_INSECURE_SKIP_VERIFY=false",
		"TRUENAS_AUTH_MECHANISM=plain only if you trust the connection, since plain sends the API key",
	} {
		assert.Contains(t, UserFriendlyError(err), advice)
	}
	assert.Equal(t, []string{"auth.mechanism_choices", "first p=tls-server-end-point"}, steps(server.received()))
	assert.Empty(t, logs.All())
	assertNoKeyLeak(t, err, logs)
}

func TestSCRAM_RefusedUnboundAttemptIsFatal(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
		if frame.login["mechanism"] == "SCRAM" {
			return scramRefused
		}
		return ""
	}}
	host := server.serve(t, startTrustedTLS)
	cfg, logs := scramConfig(host)
	cfg.InsecureSkipVerify = false

	_, err := New(cfg)
	require.Error(t, err)
	assert.Contains(t, UserFriendlyError(err), "TrueNAS rejected the login (AUTH_ERR): unknown account or wrong credentials")
	assert.Equal(t, []string{"auth.mechanism_choices", "first p=tls-server-end-point", "first n"}, steps(server.received()))
	assertNoKeyLeak(t, err, logs)
}

func TestSCRAM_WorksWithoutLogger(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered}
	host := server.serve(t, (*httptest.Server).Start)
	cfg, _ := scramConfig(host)
	cfg.Logger = nil

	c, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, c.Close())
}

func TestSCRAM_MalformedKeyIsNeverSent(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered}
	host := server.serve(t, (*httptest.Server).StartTLS)
	cfg, logs := scramConfig(host)
	cfg.APIKey = scramTestSecret

	_, err := New(cfg)
	require.Error(t, err)
	assert.Contains(t, UserFriendlyError(err), `TrueNAS login failed (malformed API key): API key is not in "<id>-<secret>" form, check TRUENAS_API_KEY`)
	assert.Equal(t, []string{"auth.mechanism_choices"}, steps(server.received()))
	assert.Empty(t, logs.All())
	assertNoKeyLeak(t, err, logs)
}

func TestSCRAM_FailureAfterRoundOneIsFatal(t *testing.T) {
	t.Parallel()

	first := func(attributes string) func(authFrame) string {
		return func(frame authFrame) string {
			if frame.login["scram_type"] != "CLIENT_FIRST_MESSAGE" {
				return ""
			}
			return scramReply("SERVER_FIRST_RESPONSE", "r="+extendedNonce(frame.nonce())+attributes)
		}
	}
	final := func(answer string) func(authFrame) string {
		return func(frame authFrame) string {
			if frame.login["scram_type"] != "CLIENT_FINAL_MESSAGE" {
				return ""
			}
			return answer
		}
	}

	tests := map[string]struct {
		reply     func(authFrame) string
		cause     string
		sendsBoth bool
	}{
		"refused": {final(scramRefused), "TrueNAS rejected the login (AUTH_ERR): unknown account or wrong credentials", true},
		"refused with an RPC error": {
			final(`"error":{"error":13,"reason":"forbidden for ` + loginTestAPIKey + `"}`),
			"TrueNAS rejected the login (error 13): forbidden for [REDACTED]", true,
		},
		"refused with an unknown type": {
			final(`"result":{"response_type":"` + loginTestAPIKey + `"}`), "TrueNAS rejected the login (unrecognized)", true,
		},
		"signature mismatch": {
			final(scramReply("SERVER_FINAL_RESPONSE", "v=AAAA")),
			"TrueNAS login failed (server not verified): the server did not prove that it knows the API key, check that TRUENAS_HOST is the intended server", true,
		},
		"weak iteration count": {
			first(",s=c2FsdA==,i=4096"), "TrueNAS login failed (unusable SCRAM challenge): iteration count 4096", false,
		},
		"unreadable iteration count": {
			first(",s=c2FsdA==,i=" + loginTestAPIKey), "TrueNAS login failed (unusable SCRAM challenge): invalid iteration count", false,
		},
	}

	for name, tc := range tests {
		for mode, start := range map[string]func(*httptest.Server){
			"bound": (*httptest.Server).StartTLS, "unbound": (*httptest.Server).Start,
		} {
			t.Run(name+" "+mode, func(t *testing.T) {
				t.Parallel()

				server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
					if frame.connection == 1 {
						return ""
					}
					return tc.reply(frame)
				}}
				host := server.serve(t, start)
				cfg, logs := scramConfig(host)

				c, err := New(cfg)
				require.NoError(t, err)
				defer c.Close()
				server.received()

				err = c.Ping(t.Context())
				require.Error(t, err)
				assert.Contains(t, UserFriendlyError(err), tc.cause)
				assertNoKeyLeak(t, err, logs)

				want := 2
				if tc.sendsBoth {
					want = 3
				}
				assert.Len(t, server.received(), want, "a failed exchange must be neither retried nor downgraded")
			})
		}
	}
}

func TestLogin_CloseReasonIsRedactedAndRetryable(t *testing.T) {
	t.Parallel()

	server := &scramServer{reply: func(authFrame) string { return closeNamingKey }}
	host := server.serve(t, (*httptest.Server).StartTLS)
	cfg, logs := scramConfig(host)
	cfg.LoginMechanism = LoginPlain

	_, err := New(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad key [REDACTED]")
	assert.Contains(t, UserFriendlyError(err), "TrueNAS is unreachable")
	assertNoKeyLeak(t, err, logs)
}

func TestLogin_ConnectAnswersAreRedactedAndRetryable(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		messageType int
		payload     []byte
		shown       string
	}{
		"reply": {
			websocket.TextMessage, []byte(`{"msg":"` + loginTestAPIKey + `"}`),
			"unexpected connect response: [REDACTED]",
		},
		"close reason": {
			websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "bad key "+loginTestAPIKey),
			"failed to read connect response: websocket: close 1008 (policy violation): bad key [REDACTED]",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()

				_ = conn.WriteMessage(tc.messageType, tc.payload)
				_, _, _ = conn.ReadMessage()
			}))
			t.Cleanup(server.Close)
			cfg, logs := scramConfig(server.Listener.Addr().String())

			_, err := New(cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.shown)
			assert.Contains(t, UserFriendlyError(err), "TrueNAS is unreachable")
			assertNoKeyLeak(t, err, logs)
		})
	}
}

func TestCall_CloseReasonIsRedactedAndRetried(t *testing.T) {
	t.Parallel()

	server := &scramServer{closeCalls: true}
	host := server.serve(t, (*httptest.Server).StartTLS)
	cfg, logs := scramConfig(host)
	cfg.LoginMechanism = LoginPlain

	c, err := New(cfg)
	require.NoError(t, err)
	defer c.Close()

	err = c.Ping(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection lost during call")
	assert.Contains(t, err.Error(), "bad key [REDACTED]")
	assert.Equal(t, []string{"API_KEY_PLAIN", "API_KEY_PLAIN"}, steps(server.received()), "the call must be retried on a new connection")
	assertNoKeyLeak(t, err, logs)
}

func TestIsLoginError(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		mechanism LoginMechanism
		answer    string
		want      bool
	}{
		"refused login":     {LoginPlain, scramRefused, true},
		"SCRAM not offered": {LoginSCRAM, scramNotOffered, true},
		"connection closed": {LoginPlain, closeNamingKey, false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{reply: func(authFrame) string { return tc.answer }}
			host := server.serve(t, (*httptest.Server).StartTLS)
			cfg, _ := scramConfig(host)
			cfg.LoginMechanism = tc.mechanism

			_, err := New(cfg)
			require.Error(t, err)
			assert.Equal(t, tc.want, IsLoginError(fmt.Errorf("startup: %w", err)))
		})
	}
}
