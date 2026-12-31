package client

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest/observer"
)

const (
	rateLimited        = `"error":{"error":16,"errname":"EBUSY","reason":"[EBUSY] Rate Limit Exceeded"}`
	rateLimitGuidance  = "TrueNAS is rate-limiting logins: too many logins from this address"
	rateLimitWarning   = "TrueNAS is rate-limiting logins, waiting before the next attempt"
	truenasLimitWindow = 60 * time.Second
)

func recordWaits(cfg *Config) *[]time.Duration {
	waits := &[]time.Duration{}
	cfg.sleep = func(d time.Duration) { *waits = append(*waits, d) }
	return waits
}

func loggedWaits(t *testing.T, logs *observer.ObservedLogs) []time.Duration {
	t.Helper()

	var waits []time.Duration
	for _, entry := range logs.FilterMessage(rateLimitWarning).All() {
		wait, ok := entry.ContextMap()["wait"].(time.Duration)
		require.True(t, ok)
		waits = append(waits, wait)
	}
	return waits
}

func TestLogin_RateLimitedFirstConnectWaitsAndSucceeds(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		username  string
		mechanism LoginMechanism
		limited   string
		steps     []string
	}{
		"old login": {"", LoginAuto, "auth.login_with_api_key", []string{"auth.login_with_api_key", "auth.login_with_api_key"}},
		"plain":     {"omni", LoginPlain, "API_KEY_PLAIN", []string{"API_KEY_PLAIN", "API_KEY_PLAIN"}},
		"mechanism query, auto": {"omni", LoginAuto, "auth.mechanism_choices", []string{
			"auth.mechanism_choices",
			"auth.mechanism_choices", "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE",
		}},
		"mechanism query, scram": {"omni", LoginSCRAM, "auth.mechanism_choices", []string{
			"auth.mechanism_choices",
			"auth.mechanism_choices", "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE",
		}},
		"first message": {"omni", LoginAuto, "first p=tls-server-end-point", []string{
			"auth.mechanism_choices", "first p=tls-server-end-point",
			"auth.mechanism_choices", "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE",
		}},
		"final message": {"omni", LoginAuto, "CLIENT_FINAL_MESSAGE", []string{
			"auth.mechanism_choices", "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE",
			"auth.mechanism_choices", "first p=tls-server-end-point", "CLIENT_FINAL_MESSAGE",
		}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
				if frame.connection == 1 && frame.step() == tc.limited {
					return rateLimited
				}
				return ""
			}}
			cfg, logs := scramConfig(server.serve(t, (*httptest.Server).StartTLS))
			cfg.Username = tc.username
			cfg.LoginMechanism = tc.mechanism
			waits := recordWaits(&cfg)

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()

			assert.Equal(t, tc.steps, steps(server.received()))
			assert.Len(t, *waits, 1)
			assert.Equal(t, *waits, loggedWaits(t, logs))
			assertNoKeyLeak(t, nil, logs)
		})
	}
}

func TestLogin_RateLimitedPastTheBoundSaysSo(t *testing.T) {
	t.Parallel()

	server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
		if frame.step() == "CLIENT_FINAL_MESSAGE" {
			return `"error":{"error":16,"reason":"[EBUSY] Rate Limit Exceeded ` + loginTestAPIKey + `"}`
		}
		return ""
	}}
	cfg, logs := scramConfig(server.serve(t, (*httptest.Server).StartTLS))
	waits := recordWaits(&cfg)

	_, err := New(cfg)
	require.Error(t, err)
	assert.False(t, IsLoginError(err))
	for _, msg := range []string{err.Error(), UserFriendlyError(err)} {
		assert.Contains(t, msg, rateLimitGuidance)
		assert.NotContains(t, msg, "check the account")
		assert.NotContains(t, msg, "unreachable")
	}

	var total time.Duration
	for _, wait := range *waits {
		total += wait
	}
	assert.Greater(t, total, truenasLimitWindow)
	assert.Less(t, total, 2*truenasLimitWindow)
	assert.Equal(t, *waits, loggedWaits(t, logs))
	assert.NotContains(t, steps(server.received()), "API_KEY_PLAIN")
	assertNoKeyLeak(t, err, logs)
}

func TestLogin_OtherBusyErrorIsStillFatal(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"busy for another reason":   `"error":{"error":16,"reason":"[EBUSY] pool is busy"}`,
		"same words, another error": `"error":{"error":13,"reason":"Rate Limit Exceeded"}`,
	}

	for name, refusal := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host, logins := startLoginServer(t, refusal)
			cfg, _ := scramConfig(host)
			waits := recordWaits(&cfg)

			_, err := New(cfg)
			assert.True(t, IsLoginError(err))
			assert.Empty(t, *waits)
			assert.Len(t, logins, 1)
		})
	}
}

func TestLogin_RateLimitedReconnectIsRetried(t *testing.T) {
	t.Parallel()

	for name, lastLimited := range map[string]int{"recovers": 2, "persists": 50} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := &scramServer{mechanisms: scramOffered, reply: func(frame authFrame) string {
				if frame.connection > 1 && frame.connection <= lastLimited && frame.step() == "CLIENT_FINAL_MESSAGE" {
					return rateLimited
				}
				return ""
			}}
			cfg, logs := scramConfig(server.serve(t, (*httptest.Server).StartTLS))

			c, err := New(cfg)
			require.NoError(t, err)
			defer c.Close()
			server.received()

			err = c.Ping(t.Context())
			if lastLimited == 2 {
				require.NoError(t, err)
				assert.Equal(t, []time.Duration{time.Second}, loggedWaits(t, logs))
			} else {
				require.Error(t, err)
				assert.False(t, IsLoginError(err))
				assert.Contains(t, UserFriendlyError(err), rateLimitGuidance)
				assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, loggedWaits(t, logs))
			}
			assert.NotContains(t, steps(server.received()), "API_KEY_PLAIN")
			assertNoKeyLeak(t, err, logs)
		})
	}
}
