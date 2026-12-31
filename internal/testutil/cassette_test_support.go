package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// RunTestsIn runs this package's tests matching pattern in a child process
// with dir as its working directory, so that an expected failure can be
// observed. It returns the verbose output and whether the run passed.
func RunTestsIn(t *testing.T, dir, pattern string, env ...string) (output string, passed bool) {
	t.Helper()

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// #nosec G204 -- reruns the current test binary.
	cmd := exec.Command(binary, "-test.v", "-test.run", pattern)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		envLiveHost+"=", envLiveSocket+"=", "RECORD_CASSETTES=", "CASSETTE_MAX_AGE_DAYS=", "CI_REQUIRE_CASSETTES=1")
	cmd.Env = append(cmd.Env, env...)

	out, err := cmd.CombinedOutput()

	return string(out), err == nil
}

// WriteCassettes writes files, keyed by path relative to the cassette
// directory, below dir and returns dir.
func WriteCassettes(t *testing.T, dir string, files map[string]string) string {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(dir, cassetteDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// StartRefusingTrueNAS accepts every login and answers every other call with
// an error. Login params are sent to the returned channel.
func StartRefusingTrueNAS(t *testing.T) (string, <-chan string) {
	t.Helper()

	logins := make(chan string, 10)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck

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

			reply := `"error":{"error":22,"reason":"refused"}`

			switch {
			case req.Msg == "connect":
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"msg":"connected","session":"s"}`))
				continue
			case req.Method == "auth.login_with_api_key":
				logins <- string(req.Params)
				reply = `"result":true`
			case req.Method == "auth.login_ex":
				logins <- string(req.Params)
				reply = `"result":{"response_type":"SUCCESS"}`
			}

			_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"msg":"result","id":%q,%s}`, req.ID, reply))
		}
	}))
	t.Cleanup(server.Close)

	return strings.TrimPrefix(server.URL, "http://"), logins
}
