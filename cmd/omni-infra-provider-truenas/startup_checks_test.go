package main

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	truenasclient "github.com/bearbinary/omni-infra-provider-truenas/internal/client"
)

func connectTrueNAS(t *testing.T, answer func(method string, params []any) any) *truenasclient.Client {
	t.Helper()

	client, err := truenasclient.New(truenasclient.Config{
		Host:               startTrueNAS(t, answer),
		APIKey:             "1-testkey",
		InsecureSkipVerify: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	return client
}

// connectThenLoseTrueNAS returns a client whose first call loses the connection.
// Every login after the first gets relogin as its answer.
func connectThenLoseTrueNAS(t *testing.T, relogin any) *truenasclient.Client {
	t.Helper()

	var logins atomic.Int32

	return connectTrueNAS(t, func(method string, _ []any) any {
		if method != "auth.login_with_api_key" {
			return nil
		}

		if logins.Add(1) == 1 {
			return true
		}

		return relogin
	})
}

func TestTrueNASChecks_DistinguishRefusedLoginFromUnreachable(t *testing.T) {
	t.Parallel()

	const refusal = "TrueNAS rejected the login (key refused): the API key was not accepted, check TRUENAS_API_KEY"

	refused := map[string]string{"startup": "startup check failed: " + refusal, "health": refusal}

	checks := map[string]func(*testing.T, *truenasclient.Client) error{
		"startup": func(t *testing.T, client *truenasclient.Client) error {
			return runStartupChecks(context.Background(), zaptest.NewLogger(t), client, "default", "")
		},
		"health": func(_ *testing.T, client *truenasclient.Client) error {
			return newHealthCheck(client, "default", "")(context.Background())
		},
	}

	for name, check := range checks {
		t.Run(name+" login refused", func(t *testing.T) {
			t.Parallel()

			err := check(t, connectThenLoseTrueNAS(t, false))

			require.EqualError(t, err, refused[name])
			assert.True(t, truenasclient.IsLoginError(err))
		})

		t.Run(name+" connection lost", func(t *testing.T) {
			t.Parallel()

			err := check(t, connectThenLoseTrueNAS(t, nil))

			require.ErrorContains(t, err, "TrueNAS API unreachable")
			assert.False(t, truenasclient.IsLoginError(err))
		})
	}
}

func TestStartupChecks_RefuseUnsupportedTrueNAS(t *testing.T) {
	t.Parallel()

	client := connectTrueNAS(t, func(method string, _ []any) any {
		switch method {
		case "system.version":
			return "TrueNAS-SCALE-24.10.0"
		case "system.info":
			return map[string]any{}
		default:
			return true
		}
	})

	err := runStartupChecks(context.Background(), zaptest.NewLogger(t), client, "default", "")

	require.ErrorContains(t, err, `TrueNAS 25.04 or later is required, found "TrueNAS-SCALE-24.10.0"`)
}

func TestDefaultProviderDescription(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "TrueNAS infrastructure provider", defaultProviderDescription)
}

func TestTrueNASLogin_RefusalIsNotAConnectionFailure(t *testing.T) {
	startRefusingTrueNAS(t)
	t.Setenv("TRUENAS_API_USERNAME", "omni-provider")

	err := run()

	require.Error(t, err)
	assert.Regexp(t, `^TrueNAS (rejected the login|login failed) \(`, err.Error())
	assert.True(t, truenasclient.IsLoginError(err))
}

func TestAutoscaler_RefusedLoginIsNotAClientFailure(t *testing.T) {
	startRefusingTrueNAS(t)

	err := truenasClientBuilders["autoscaler"]()

	require.EqualError(t, err, "autoscaler: TrueNAS rejected the login (key refused): the API key was not accepted, check TRUENAS_API_KEY")
	assert.True(t, truenasclient.IsLoginError(err))
}

func TestAutoscaler_ConnectionFailureNamesTheClient(t *testing.T) {
	startRefusingTrueNAS(t)
	t.Setenv("TRUENAS_HOST", "127.0.0.1:1")

	require.ErrorContains(t, truenasClientBuilders["autoscaler"](),
		"autoscaler: build TrueNAS client: failed to connect via websocket: failed to connect to 127.0.0.1:1")
}

func TestTrueNASLogin_ConnectionFailureIsReportedAsOne(t *testing.T) {
	startRefusingTrueNAS(t)
	t.Setenv("TRUENAS_HOST", "127.0.0.1:1")

	err := run()

	require.ErrorContains(t, err, "failed to create TrueNAS client: failed to connect via websocket: failed to connect to 127.0.0.1:1")
	assert.ErrorContains(t, err, ", is this TrueNAS 25.04 or later?")
	assert.False(t, truenasclient.IsLoginError(err))
}
