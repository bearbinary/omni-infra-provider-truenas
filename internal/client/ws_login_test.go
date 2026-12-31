package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const loginTestAPIKey = "1-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

type receivedLogin struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// startLoginServer answers the Nth login with replies[N], or the last reply once
// they run out, and drops the connection on any other method. A reply is a
// `"result":...` or `"error":...` JSON member. The server does not offer SCRAM.
func startLoginServer(t *testing.T, replies ...string) (string, <-chan receivedLogin) {
	t.Helper()

	logins := make(chan receivedLogin, 10)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		for {
			var req struct {
				Msg string `json:"msg"`
				receivedLogin
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}

			switch {
			case req.Msg == "connect":
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"msg":"connected","session":"s"}`))
			case req.Method == "auth.mechanism_choices":
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"msg":"result","id":"auth","result":["API_KEY_PLAIN"]}`))
			case strings.HasPrefix(req.Method, "auth."):
				reply := replies[min(len(logins), len(replies)-1)]
				logins <- req.receivedLogin
				_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"msg":"result","id":"auth",%s}`, reply))
			default:
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	return strings.TrimPrefix(server.URL, "http://"), logins
}

func TestLogin_WithUsernameUsesAPIKeyPlain(t *testing.T) {
	t.Parallel()

	host, logins := startLoginServer(t, `"result":{"response_type":"SUCCESS"}`)

	c, err := New(Config{Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true})
	require.NoError(t, err)
	defer c.Close()

	login := <-logins
	assert.Equal(t, "auth.login_ex", login.Method)
	assert.JSONEq(t, `[{"mechanism":"API_KEY_PLAIN","username":"omni","api_key":"`+loginTestAPIKey+`"}]`, string(login.Params))
}

func TestLogin_RejectionsCarryDistinctGuidance(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"AUTH_ERR":     "check TRUENAS_API_USERNAME and TRUENAS_API_KEY",
		"EXPIRED":      "create a new key",
		"DENIED":       "the credential lacks API access, grant the credential",
		"OTP_REQUIRED": "the account requires 2FA, the provider does not support 2FA logins",
		"REDIRECT":     "point TRUENAS_HOST at the active node",
	}

	for responseType, guidance := range tests {
		t.Run(responseType, func(t *testing.T) {
			t.Parallel()

			host, _ := startLoginServer(t, `"result":{"response_type":"`+responseType+`"}`)

			_, err := New(Config{Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true})
			require.Error(t, err)
			assert.Contains(t, err.Error(), guidance)
			assert.NotContains(t, err.Error(), loginTestAPIKey)
			assert.Contains(t, UserFriendlyError(err), guidance)
		})
	}
}

func TestLogin_RejectionDuringReconnectIsNotRetried(t *testing.T) {
	t.Parallel()

	host, logins := startLoginServer(t,
		`"result":{"response_type":"SUCCESS"}`,
		`"result":{"response_type":"EXPIRED"}`,
	)

	c, err := New(Config{Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true})
	require.NoError(t, err)
	defer c.Close()

	err = c.Ping(t.Context())
	require.Error(t, err)
	assert.Contains(t, UserFriendlyError(err), "create a new key")
	assert.Len(t, logins, 2, "TrueNAS must see the initial login and one rejected login, not a retry burst")
}

func TestLogin_RemovedOldLoginAsksForUsername(t *testing.T) {
	t.Parallel()

	refusals := map[string]string{
		"middleware code": `"error":{"error":201,"errname":"ENOMETHOD","reason":"[ENOMETHOD] Method 'login_with_api_key' not found in 'auth'"}`,
		"JSON-RPC code":   `"error":{"error":-32601,"reason":"Method does not exist"}`,
	}

	for name, refusal := range refusals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host, _ := startLoginServer(t, refusal)

			_, err := New(Config{Host: host, APIKey: loginTestAPIKey, InsecureSkipVerify: true})
			require.Error(t, err)
			assert.Contains(t, UserFriendlyError(err), "set TRUENAS_API_USERNAME")
		})
	}
}

func TestLogin_UnknownResponseTypeIsNamedOnlyWhenTypeShaped(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		responseType string
		shown        string
	}{
		"type-shaped":   {"PASSWORD_CHANGE_REQUIRED", "PASSWORD_CHANGE_REQUIRED"},
		"longest shown": {strings.Repeat("A", 64), strings.Repeat("A", 64)},
		"too long":      {strings.Repeat("A", 65), "unrecognized"},
		"key-shaped":    {loginTestAPIKey, "unrecognized"},
		"prose":         {"call 555 now", "unrecognized"},
		"trailing line": {"EXPIRED\\n", "unrecognized"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host, _ := startLoginServer(t, `"result":{"response_type":"`+tc.responseType+`","urls":["https://nas-b.local"]}`)

			_, err := New(Config{Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true})
			require.Error(t, err)
			assert.Contains(t, UserFriendlyError(err), "TrueNAS rejected the login ("+tc.shown+"): the provider does not know this response type")
			assert.NotContains(t, err.Error(), "nas-b.local")
		})
	}
}

func TestLogin_EveryServerRefusalIsFatal(t *testing.T) {
	t.Parallel()

	const (
		granted    = `"result":{"response_type":"SUCCESS"}`
		oldGranted = `"result":true`
	)

	tests := map[string]struct {
		username string
		granted  string
		refusal  string
		cause    string
	}{
		"RPC error": {
			"omni", granted, `"error":{"error":13,"reason":"key login forbidden for ` + loginTestAPIKey + `"}`,
			"key login forbidden for [REDACTED]",
		},
		"RPC error on old login":  {"", oldGranted, `"error":{"error":13,"reason":"not allowed"}`, "not allowed"},
		"undecodable result":      {"omni", granted, `"result":"` + loginTestAPIKey + `"`, "check that TRUENAS_HOST points at a supported TrueNAS version"},
		"missing result":          {"omni", granted, `"session":"s"`, "undecodable response"},
		"null result":             {"omni", granted, `"result":null`, "unrecognized"},
		"missing response type":   {"omni", granted, `"result":{}`, "unrecognized"},
		"old login answers false": {"", oldGranted, `"result":false`, "check TRUENAS_API_KEY"},
		"old login undecodable":   {"", oldGranted, `"result":{"a":1}`, "check TRUENAS_API_KEY"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host, logins := startLoginServer(t, tc.granted, tc.refusal)

			c, err := New(Config{Host: host, Username: tc.username, APIKey: loginTestAPIKey, InsecureSkipVerify: true})
			require.NoError(t, err)
			defer c.Close()

			err = c.Ping(t.Context())
			require.Error(t, err)

			for _, msg := range []string{err.Error(), UserFriendlyError(err)} {
				assert.Contains(t, msg, "TrueNAS rejected the login (")
				assert.Contains(t, msg, tc.cause)
				assert.NotContains(t, msg, loginTestAPIKey)
			}
			assert.Len(t, logins, 2, "a refused login must not be retried")
		})
	}
}

func TestLogin_RedirectWithoutServersEndsAfterTheAdvice(t *testing.T) {
	t.Parallel()

	host, _ := startLoginServer(t, `"result":{"response_type":"REDIRECT","urls":[]}`)

	_, err := New(Config{Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true})
	require.Error(t, err)
	assert.Equal(t, "TrueNAS rejected the login (REDIRECT): this node does not accept logins, point TRUENAS_HOST at the active node",
		UserFriendlyError(err))
}

func TestLogin_RedirectNamesTheServersToUse(t *testing.T) {
	t.Parallel()

	host, _ := startLoginServer(t,
		`"result":{"response_type":"REDIRECT","urls":["https://nas-b.local","https://nas-c.local/`+loginTestAPIKey+`"]}`)

	_, err := New(Config{Host: host, Username: "omni", APIKey: loginTestAPIKey, InsecureSkipVerify: true})
	require.Error(t, err)
	assert.Contains(t, UserFriendlyError(err),
		"point TRUENAS_HOST at the active node: https://nas-b.local, https://nas-c.local/[REDACTED]")
	assert.NotContains(t, err.Error(), loginTestAPIKey)
}
