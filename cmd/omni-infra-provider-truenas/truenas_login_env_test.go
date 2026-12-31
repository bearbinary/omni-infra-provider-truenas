package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var truenasClientBuilders = map[string]func() error{
	"provisioner": run,
	"autoscaler": func() error {
		logger, err := newLogger()
		if err != nil {
			return err
		}

		_, err = buildAutoscalerCapacityGate(logger)

		return err
	},
}

// startTrueNAS serves the TrueNAS websocket protocol and returns its host. A nil
// answer drops the connection.
func startTrueNAS(t *testing.T, answer func(method string, params []any) any) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			var req struct {
				Msg    string `json:"msg"`
				ID     string `json:"id"`
				Method string `json:"method"`
				Params []any  `json:"params"`
			}
			if conn.ReadJSON(&req) != nil {
				return
			}

			reply := map[string]any{"msg": "connected", "session": "test"}

			if req.Msg == "method" {
				result := answer(req.Method, req.Params)
				if result == nil {
					return
				}

				reply = map[string]any{"msg": "result", "id": req.ID, "result": result}
			}

			if conn.WriteJSON(reply) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	return strings.TrimPrefix(srv.URL, "http://")
}

// startRefusingTrueNAS points the environment at a TrueNAS that offers SCRAM
// and refuses every login, and returns the login attempts it received.
func startRefusingTrueNAS(t *testing.T) <-chan map[string]string {
	t.Helper()

	logins := make(chan map[string]string, 10)

	host := startTrueNAS(t, func(method string, params []any) any {
		switch method {
		case "auth.mechanism_choices":
			return []string{"API_KEY_PLAIN", "SCRAM"}
		case "auth.login_ex":
			login := map[string]string{}
			for k, v := range params[0].(map[string]any) {
				login[k] = v.(string)
			}
			logins <- login

			return map[string]string{"response_type": "AUTH_ERR"}
		default:
			logins <- map[string]string{"mechanism": method}

			return false
		}
	})

	t.Setenv("OMNI_ENDPOINT", "https://localhost:9000")
	t.Setenv("PROVIDER_ID", "")
	t.Setenv("TRUENAS_HOST", host)
	t.Setenv("TRUENAS_API_KEY", "1-testkey")
	t.Setenv("TRUENAS_INSECURE_SKIP_VERIFY", "true")
	t.Setenv("TRUENAS_API_USERNAME", "")
	t.Setenv("TRUENAS_AUTH_MECHANISM", "")

	return logins
}

func TestTrueNASLogin_UsesConfiguredUsername(t *testing.T) {
	for name, build := range truenasClientBuilders {
		t.Run(name, func(t *testing.T) {
			logins := startRefusingTrueNAS(t)
			t.Setenv("TRUENAS_API_USERNAME", "omni-provider")

			require.Error(t, build())
			require.NotEmpty(t, logins)
			assert.Contains(t, (<-logins)["rfc_str"], "n=omni-provider:1,")
		})
	}
}

func captureProcessLogs(t *testing.T) func() string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "stderr")
	file, err := os.Create(path)
	require.NoError(t, err)

	original := os.Stderr
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = original
		_ = file.Close()
	})

	return func() string {
		logs, err := os.ReadFile(path)
		require.NoError(t, err)

		return string(logs)
	}
}

func TestTrueNASLogin_WarnsOnceWhenUsernameUnset(t *testing.T) {
	const warning = `"level":"warn"[^\n]*TRUENAS_API_USERNAME is not set[^\n]*TRUENAS_API_KEY[^\n]*TrueNAS 28`

	for name, build := range truenasClientBuilders {
		t.Run(name, func(t *testing.T) {
			logins := startRefusingTrueNAS(t)
			logs := captureProcessLogs(t)

			require.Error(t, build())
			assert.NotEmpty(t, logins, "startup must continue to the login")
			assert.Len(t, regexp.MustCompile(warning).FindAllString(logs(), -1), 1)
		})

		t.Run(name+" with username", func(t *testing.T) {
			startRefusingTrueNAS(t)
			t.Setenv("TRUENAS_API_USERNAME", "omni-provider")
			logs := captureProcessLogs(t)

			require.Error(t, build())
			assert.NotRegexp(t, warning, logs())
		})
	}
}

func TestTrueNASLogin_UsesConfiguredMechanism(t *testing.T) {
	loginMechanisms := map[string]string{
		"":      "SCRAM",
		"auto":  "SCRAM",
		"plain": "API_KEY_PLAIN",
		"scram": "SCRAM",
	}

	for name, build := range truenasClientBuilders {
		for configured, want := range loginMechanisms {
			t.Run(name+"/"+configured, func(t *testing.T) {
				logins := startRefusingTrueNAS(t)
				t.Setenv("TRUENAS_API_USERNAME", "omni-provider")
				t.Setenv("TRUENAS_AUTH_MECHANISM", configured)

				require.Error(t, build())
				require.NotEmpty(t, logins)
				assert.Equal(t, want, (<-logins)["mechanism"])
			})
		}

		t.Run(name+"/scram never falls back", func(t *testing.T) {
			logins := startRefusingTrueNAS(t)
			t.Setenv("TRUENAS_AUTH_MECHANISM", "scram")

			require.Error(t, build())
			assert.Empty(t, logins)
		})
	}
}

func TestTrueNASLogin_RefusesUnknownMechanism(t *testing.T) {
	for name, build := range truenasClientBuilders {
		t.Run(name, func(t *testing.T) {
			logins := startRefusingTrueNAS(t)
			t.Setenv("TRUENAS_API_USERNAME", "omni-provider")
			t.Setenv("TRUENAS_AUTH_MECHANISM", "scarm")

			require.ErrorContains(t, build(), `TRUENAS_AUTH_MECHANISM is "scarm"; accepted values are auto, plain, scram`)
			assert.Empty(t, logins, "no login may be attempted")
		})
	}
}

func TestTrueNASLogin_SCRAMWithoutUsernameFailsBeforeConnecting(t *testing.T) {
	for name, build := range truenasClientBuilders {
		t.Run(name, func(t *testing.T) {
			startRefusingTrueNAS(t)
			t.Setenv("TRUENAS_HOST", "127.0.0.1:1")
			t.Setenv("TRUENAS_AUTH_MECHANISM", "scram")

			require.ErrorContains(t, build(), `TRUENAS_AUTH_MECHANISM is "scram"; it needs TRUENAS_API_USERNAME, the account that owns TRUENAS_API_KEY`)
		})
	}
}

func TestTrueNASLogin_ClientWarningsReachProcessLogs(t *testing.T) {
	for name, build := range truenasClientBuilders {
		t.Run(name, func(t *testing.T) {
			startRefusingTrueNAS(t)
			t.Setenv("TRUENAS_API_USERNAME", "omni-provider")
			logs := captureProcessLogs(t)

			require.Error(t, build())
			assert.Contains(t, logs(), `"level":"warn"`)
		})
	}
}
