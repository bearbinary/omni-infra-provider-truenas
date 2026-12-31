package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAPIKey = "1-test-secret-key-0123456789"

func TestMain(m *testing.M) {
	if os.Getenv("PROBE_TEST_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}

	os.Exit(m.Run())
}

type receivedCall struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type fakeReplies struct {
	login    string
	probe    string
	upload   string
	byMethod map[string]string
}

// closeNamingKey makes the server close the connection with the API key in the close reason.
const closeNamingKey = "close"

type probeRun struct {
	calls    []receivedCall
	output   string
	exitCode int
}

func runProbe(t *testing.T, replies fakeReplies, extraEnv ...string) probeRun {
	t.Helper()

	received := make(chan receivedCall, 100)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_upload/" {
			if replies.upload != "" {
				http.Error(w, replies.upload, http.StatusForbidden)
			}
			return
		}
		defer close(received)

		upgrader := websocket.Upgrader{}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			var call receivedCall
			if conn.ReadJSON(&call) != nil {
				return
			}
			received <- call

			reply := replies.probe
			if strings.HasPrefix(call.Method, "auth.") {
				reply = replies.login
			}
			if methodReply, ok := replies.byMethod[call.Method]; ok {
				reply = methodReply
			}

			if reply == closeNamingKey {
				_ = conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, testAPIKey))
				return
			}

			frame := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,%s}`, call.ID, reply)
			if conn.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
				return
			}
		}
	}))
	defer server.Close()

	var output bytes.Buffer

	cmd := exec.CommandContext(t.Context(), os.Args[0])
	cmd.Env = append([]string{
		"PROBE_TEST_RUN_MAIN=1",
		"TRUENAS_HOST=" + server.Listener.Addr().String(),
		"TRUENAS_API_KEY=" + testAPIKey,
		"TRUENAS_POOL=tank",
		"TRUENAS_INSECURE_SKIP_VERIFY=true",
	}, extraEnv...)
	cmd.Stdout = &output
	cmd.Stderr = &output

	_ = cmd.Run()

	var calls []receivedCall
	for call := range received {
		calls = append(calls, call)
	}

	require.NotContains(t, output.String(), testAPIKey)

	return probeRun{calls: calls, output: output.String(), exitCode: cmd.ProcessState.ExitCode()}
}

func TestLogin_WithoutUsernameUsesLegacyMethod(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"result":true`, probe: `"result":null`})

	require.Greater(t, len(run.calls), 1, "probe must continue past login")
	assert.Equal(t, "auth.login_with_api_key", run.calls[0].Method)
	assert.JSONEq(t, `["`+testAPIKey+`"]`, string(run.calls[0].Params))
}

func TestLogin_WithUsernameUsesLoginEx(t *testing.T) {
	t.Parallel()

	run := runProbe(t,
		fakeReplies{login: `"result":{"response_type":"SUCCESS"}`, probe: `"result":null`},
		"TRUENAS_API_USERNAME=omni")

	require.Greater(t, len(run.calls), 1, "probe must continue past login")
	assert.Equal(t, "auth.login_ex", run.calls[0].Method)
	assert.JSONEq(t,
		`[{"mechanism":"API_KEY_PLAIN","username":"omni","api_key":"`+testAPIKey+`"}]`,
		string(run.calls[0].Params))
}

func TestLogin_NonSuccessResponseTypeFailsWithHint(t *testing.T) {
	t.Parallel()

	for responseType, hint := range map[string]string{
		"AUTH_ERR":                 "unknown account or wrong credentials, check TRUENAS_API_USERNAME and TRUENAS_API_KEY",
		"EXPIRED":                  "the API key has expired, create a new key and set TRUENAS_API_KEY",
		"DENIED":                   "the credential lacks API access, grant the credential API access on TrueNAS",
		"OTP_REQUIRED":             "the account requires 2FA, the provider does not support 2FA logins",
		"REDIRECT":                 "this node does not accept logins, point TRUENAS_HOST at the active node",
		"PASSWORD_CHANGE_REQUIRED": "the provider does not know this response type, check the account and API key settings on TrueNAS",
	} {
		t.Run(responseType, func(t *testing.T) {
			t.Parallel()

			run := runProbe(t,
				fakeReplies{login: `"result":{"response_type":"` + responseType + `"}`},
				"TRUENAS_API_USERNAME=omni")

			assert.Equal(t, 1, run.exitCode)
			assert.Len(t, run.calls, 1, "probe must stop after a failed login")
			assert.Contains(t, run.output, "auth failed: TrueNAS rejected the login ("+responseType+"): "+hint+"\n")
		})
	}
}

func TestLogin_ResponseTypeNotTypeShapedIsNotPrinted(t *testing.T) {
	t.Parallel()

	for name, responseType := range map[string]string{
		"empty":       "",
		"echoed key":  testAPIKey,
		"lower case":  "auth_err",
		"over length": strings.Repeat("A", 65),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			run := runProbe(t,
				fakeReplies{login: `"result":{"response_type":"` + responseType + `"}`},
				"TRUENAS_API_USERNAME=omni")

			assert.Equal(t, 1, run.exitCode)
			assert.Contains(t, run.output, "auth failed: TrueNAS rejected the login (unrecognized): the provider does not know this response type, check the account and API key settings on TrueNAS\n")
		})
	}
}

func TestLogin_LegacyFalseIsAFailure(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"result":false`, probe: `"result":null`})

	assert.Equal(t, 1, run.exitCode)
	assert.Len(t, run.calls, 1, "probe must stop after a failed login")
	assert.Contains(t, run.output, "auth failed: TrueNAS rejected the login (key refused): the API key was not accepted, check TRUENAS_API_KEY\n")
}

func TestLogin_LegacyFailureKeepsGenericHint(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"error":{"code":-32000,"message":"rejected"}`})

	assert.Equal(t, 1, run.exitCode)
	assert.Contains(t, run.output, "auth failed: rejected; the API key is invalid or the user is disabled\n")
}

func TestLogin_LoginExFailuresReadLikeTheProvider(t *testing.T) {
	t.Parallel()

	const advice = ", check the account and API key settings on TrueNAS\n"

	for name, tc := range map[string]struct{ reply, want string }{
		"RPC error": {
			`"error":{"code":-32000,"message":"key ` + testAPIKey + ` rejected"}`,
			"auth failed: TrueNAS rejected the login (error -32000): key [REDACTED] rejected" + advice,
		},
		"RPC error with reason": {
			`"error":{"code":-32001,"message":"Method call error","data":{"reason":"[EACCES] key ` + testAPIKey + ` forbidden"}}`,
			"auth failed: TrueNAS rejected the login (error -32001): [EACCES] key [REDACTED] forbidden" + advice,
		},
		"undecodable": {
			`"result":"` + testAPIKey + `"`,
			"auth failed: TrueNAS rejected the login (undecodable response): the provider cannot read the answer to auth.login_ex, check that TRUENAS_HOST points at a supported TrueNAS version\n",
		},
		"redirect with servers": {
			`"result":{"response_type":"REDIRECT","urls":["https://nas-b.local","https://nas-c.local"]}`,
			"auth failed: TrueNAS rejected the login (REDIRECT): this node does not accept logins, point TRUENAS_HOST at the active node: https://nas-b.local, https://nas-c.local\n",
		},
		"close reason": {closeNamingKey, "auth failed: websocket: close 1008 (policy violation): [REDACTED]\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			run := runProbe(t, fakeReplies{login: tc.reply}, "TRUENAS_API_USERNAME=omni")

			assert.Equal(t, 1, run.exitCode)
			assert.Contains(t, run.output, tc.want)
		})
	}
}

func TestLogin_LegacyErrorIsRedacted(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"error":{"code":-32000,"message":"key ` + testAPIKey + ` rejected"}`})

	assert.Contains(t, run.output, "auth failed: key [REDACTED] rejected; the API key is invalid or the user is disabled\n")
}

func TestReport_ServerTextIsRedacted(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		replies fakeReplies
		want    string
	}{
		"reason": {
			fakeReplies{probe: `"error":{"code":-32001,"message":"Method call error","data":{"reason":"` + testAPIKey + ` refused"}}`},
			`pool\.query +POOL_READ +FAIL: \[REDACTED\] refused\n`,
		},
		"message": {
			fakeReplies{probe: `"error":{"code":-32001,"message":"` + testAPIKey + ` refused"}`},
			`pool\.query +POOL_READ +FAIL: \[REDACTED\] refused\n`,
		},
		"upload body": {
			fakeReplies{probe: `"result":null`, upload: testAPIKey + " refused"},
			`FILESYSTEM_DATA_WRITE +FAIL: upload HTTP 403: \[REDACTED\] refused\n`,
		},
		"close reason": {
			fakeReplies{probe: closeNamingKey},
			`system\.version +READONLY_ADMIN +FAIL: websocket: close 1008 \(policy violation\): \[REDACTE`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tc.replies.login = `"result":true`
			run := runProbe(t, tc.replies)

			assert.Equal(t, 1, run.exitCode)
			assert.Regexp(t, tc.want, run.output)
		})
	}
}

func TestLogin_WarnsOnceOnlyWhenUsernameIsUnset(t *testing.T) {
	t.Parallel()

	const warning = "TRUENAS_API_USERNAME is not set, set it to the account that owns TRUENAS_API_KEY: TrueNAS 28 removes the login that works without it\n"

	unset := runProbe(t, fakeReplies{login: `"result":true`, probe: `"result":null`})
	assert.Equal(t, 0, unset.exitCode, unset.output)
	assert.Equal(t, 1, strings.Count(unset.output, warning), unset.output)

	set := runProbe(t,
		fakeReplies{login: `"result":{"response_type":"SUCCESS"}`, probe: `"result":null`},
		"TRUENAS_API_USERNAME=omni")
	assert.NotContains(t, set.output, warning)
}

func TestLogin_LegacyMethodRemovedAsksForUsername(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"error":{"code":-32601,"message":"Method does not exist"}`})

	assert.Equal(t, 1, run.exitCode)
	assert.Contains(t, run.output, "auth failed: this TrueNAS version no longer supports login without a username, set TRUENAS_API_USERNAME to the account that owns TRUENAS_API_KEY\n")
}

func TestReport_AllPermissionsPresent(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"result":true`, probe: `"result":null`})

	assert.Equal(t, 0, run.exitCode, run.output)
	assert.Contains(t, run.output, "All required permissions present. This API key works for the provider.\n")
}

const deniedReply = `"error":{"code":-32001,"message":"Method call error","data":{"error":13,"errname":"EACCES","reason":"[EACCES] Not authorized"}}`

func TestReport_RefusedCallIsDeniedWithServerReason(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"result":true`, probe: deniedReply})

	assert.Regexp(t, `pool\.query +POOL_READ +DENIED: \[EACCES\] Not authorized\n`, run.output)
}

func TestReport_FailuresWithoutDenialsDoNotClaimSuccess(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"result":true`, probe: `"error":{"code":-32001,"message":"Method call error","data":{"error":22,"errname":"EINVAL","reason":"[EINVAL] bad value"}}`})

	assert.Equal(t, 1, run.exitCode)
	assert.Regexp(t, `pool\.query +POOL_READ +FAIL`, run.output)
	assert.NotContains(t, run.output, "All required permissions present")
}

func TestReport_MissingRolesExplainsFixPerTrueNASVersion(t *testing.T) {
	t.Parallel()

	run := runProbe(t, fakeReplies{login: `"result":true`, probe: deniedReply})

	assert.Equal(t, 1, run.exitCode)
	assert.Contains(t, run.output, "MISSING ROLES:\n")
	assert.Contains(t, run.output, "  - POOL_READ\n")
	assert.Contains(t, run.output, "TrueNAS 27 and later: add the provider user to the builtin_administrators group.\n")
	assert.Contains(t, run.output, "TrueNAS 25.x only: add the roles above to the custom privilege.\n")
}

func TestNICDeviceProbes_AttachToATargetTheServerOffers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		choices string
		offered []string
	}{
		"TrueNAS 27 grouped by type": {
			`{"BRIDGE": ["br100"], "MACVLAN": ["vlan666", "vlan100", "vlan50"]}`,
			[]string{"br100", "vlan666", "vlan100", "vlan50"},
		},
		"TrueNAS 27 with an empty type": {
			`{"BRIDGE": [], "MACVLAN": ["vlan50"]}`,
			[]string{"vlan50"},
		},
		"TrueNAS 25.x name to label": {
			`{"br1": "br1", "vlan50": "vlan50: DMZ"}`,
			[]string{"br1", "vlan50"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			run := runProbe(t, fakeReplies{
				login: `"result":true`,
				probe: `"result":null`,
				byMethod: map[string]string{
					"vm.create":                    `"result":{"id":7}`,
					"vm.device.create":             `"result":{"id":9}`,
					"vm.device.nic_attach_choices": `"result":` + tc.choices,
				},
			})

			created := nicAttachSentTo(t, run, "vm.device.create", 0)
			assert.Contains(t, tc.offered, created)
			assert.Equal(t, created, nicAttachSentTo(t, run, "vm.device.update", 1))
		})
	}
}

func nicAttachSentTo(t *testing.T, run probeRun, method string, paramIndex int) string {
	t.Helper()

	for _, call := range run.calls {
		if call.Method != method {
			continue
		}

		var params []json.RawMessage
		require.NoError(t, json.Unmarshal(call.Params, &params))

		var device struct {
			Attributes map[string]string `json:"attributes"`
		}
		require.NoError(t, json.Unmarshal(params[paramIndex], &device))

		return device.Attributes["nic_attach"]
	}

	require.Fail(t, "probe never called "+method, run.output)

	return ""
}

// TestValidateProbeHost_RejectsSmugglingShapes covers the bearer-exfil
// vectors documented in the SAST finding. Anything that would let
// fmt.Sprintf("https://%s/_upload/", host) target a different host than
// the operator typed must be rejected before the request goes out.
func TestValidateProbeHost_RejectsSmugglingShapes(t *testing.T) {
	t.Parallel()

	bad := []string{
		"",                       // empty
		"good.tld@evil.tld",      // userinfo-as-host
		"evil.tld/x",             // embedded path
		"evil.tld?x",             // query
		"evil.tld#x",             // fragment
		"https://evil.tld",       // scheme prefix
		"good.tld good.tld",      // whitespace
		"good.tld\nLocation: /x", // CRLF injection
	}

	for _, h := range bad {
		t.Run(h, func(t *testing.T) {
			err := validateProbeHost(h)
			require.Error(t, err, "host %q must be rejected", h)
		})
	}
}

func TestValidateProbeHost_AcceptsBareHostAndHostPort(t *testing.T) {
	t.Parallel()

	ok := []string{
		"truenas.local",
		"truenas.local:8443",
		"192.168.1.10",
		"192.168.1.10:8443",
		"[::1]:443",
	}

	for _, h := range ok {
		t.Run(h, func(t *testing.T) {
			require.NoError(t, validateProbeHost(h))
		})
	}
}

// TestUploadClient_RefusesRedirect proves that the production-path
// Bearer token does not get re-sent to a redirect target across every
// 3xx class. The original SAST report cited 302 as the exemplar; 307
// and 308 are the dangerous classes — they preserve method AND body, so
// a compromised TrueNAS returning a 307 not only re-emits the
// Authorization header but re-POSTs the multipart payload to the
// attacker's host. CheckRedirect returns ErrUseLastResponse
// unconditionally so all of these short-circuit before Go's default
// re-emit, but pinning each class keeps the regression guard honest.
func TestUploadClient_RefusesRedirect(t *testing.T) {
	t.Parallel()

	for _, code := range []int{
		http.StatusMovedPermanently,  // 301
		http.StatusFound,             // 302
		http.StatusSeeOther,          // 303
		http.StatusTemporaryRedirect, // 307 — preserves method + body
		http.StatusPermanentRedirect, // 308 — preserves method + body
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()

			var sawAuthOnRedirectTarget bool
			var sawBodyOnRedirectTarget bool

			redirectTarget := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
					sawAuthOnRedirectTarget = true
				}
				if r.ContentLength > 0 {
					sawBodyOnRedirectTarget = true
				}
			}))
			defer redirectTarget.Close()

			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, redirectTarget.URL+"/captured", code)
			}))
			defer origin.Close()

			req, err := http.NewRequest(http.MethodPost, origin.URL+"/_upload/", strings.NewReader("payload"))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer test-secret-key")

			resp, err := newProbeUploadClient(false).Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			assert.Equal(t, code, resp.StatusCode,
				"client must surface the %d itself, not auto-follow", code)
			assert.False(t, sawAuthOnRedirectTarget,
				"CheckRedirect failed: Bearer token leaked to redirect target on %d", code)
			assert.False(t, sawBodyOnRedirectTarget,
				"CheckRedirect failed: request body re-emitted to redirect target on %d", code)
		})
	}
}
