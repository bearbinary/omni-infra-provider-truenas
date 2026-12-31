package provisioner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/testutil"
)

func TestCassettes_RecordingLogsInWithUsernameAndKeepsFrozenRecording(t *testing.T) {
	host, logins := testutil.StartRefusingTrueNAS(t)
	t.Setenv("TRUENAS_TEST_HOST", host)
	t.Setenv("TRUENAS_TEST_API_KEY", "1-key")
	t.Setenv("TRUENAS_TEST_API_USERNAME", "recorder")
	t.Setenv("RECORD_CASSETTES", "1")
	t.Chdir(t.TempDir())

	frozen := t.Name() + "__run.json"
	testutil.WriteCassettes(t, ".", map[string]string{frozen: "frozen"})

	t.Run("run", func(t *testing.T) { stepTestClient(t) })

	assert.Contains(t, <-logins, `"username":"recorder"`)
	assert.FileExists(t, filepath.Join("testdata", "cassettes", "27", frozen))

	kept, err := os.ReadFile(filepath.Join("testdata", "cassettes", frozen))
	require.NoError(t, err)
	assert.Equal(t, "frozen", string(kept))
}

func TestCassettes_RecordingWithoutUsernameFailsBeforeLogin(t *testing.T) {
	t.Parallel()

	host, logins := testutil.StartRefusingTrueNAS(t)

	dir := t.TempDir()
	output, passed := testutil.RunTestsIn(t, dir, "^TestStepOrchestration_ValidatePool$",
		"TRUENAS_TEST_HOST="+host, "TRUENAS_TEST_API_KEY=1-key", "TRUENAS_TEST_API_USERNAME=", "RECORD_CASSETTES=1")

	assert.False(t, passed)
	assert.Contains(t, output, "TRUENAS_TEST_API_USERNAME must be set")
	assert.Empty(t, logins)
	assert.NoDirExists(t, filepath.Join(dir, "testdata"))
}

func TestCassettes_SkippedRecordingIsNotSaved(t *testing.T) {
	host, _ := testutil.StartRefusingTrueNAS(t)
	t.Setenv("TRUENAS_TEST_HOST", host)
	t.Setenv("TRUENAS_TEST_API_KEY", "1-key")
	t.Setenv("TRUENAS_TEST_API_USERNAME", "recorder")
	t.Setenv("RECORD_CASSETTES", "1")
	t.Chdir(t.TempDir())

	recording := t.Name() + "__run.json"
	testutil.WriteCassettes(t, ".", map[string]string{"27/" + recording: "good"})

	t.Run("run", func(t *testing.T) {
		stepTestClient(t)
		t.Skip("skipped while recording")
	})

	kept, err := os.ReadFile(filepath.Join("testdata", "cassettes", "27", recording))
	require.NoError(t, err)
	assert.Equal(t, "good", string(kept))
}

func TestCassettes_FailedRecordingIsNotSaved(t *testing.T) {
	host, _ := testutil.StartRefusingTrueNAS(t)

	dir := t.TempDir()
	output, passed := testutil.RunTestsIn(t, dir, "^TestStepOrchestration_ValidatePool$",
		"TRUENAS_TEST_HOST="+host, "TRUENAS_TEST_API_KEY=1-key", "TRUENAS_TEST_API_USERNAME=recorder", "RECORD_CASSETTES=1")

	require.False(t, passed, output)
	require.Contains(t, output, "refused")
	assert.NoDirExists(t, filepath.Join(dir, "testdata"))
}

func TestCassettes_Replays27Recording(t *testing.T) {
	t.Parallel()

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"27/TestStepOrchestration_ValidatePool.json": `{"interactions":[{"method":"vm.query"}]}`,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^TestReplay27$")

	assert.False(t, passed)
	assert.Contains(t, output, "--- FAIL: TestReplay27/TestStepOrchestration_ValidatePool ")
	assert.Contains(t, output, `expected method "vm.query", got "pool.query"`)
}

var replay27Tests = map[string]func(*testing.T){
	"TestStepOrchestration_ValidatePool":                TestStepOrchestration_ValidatePool,
	"TestStepOrchestration_MaybeResizeZvol_Integration": TestStepOrchestration_MaybeResizeZvol_Integration,
}

func TestReplay27(t *testing.T) {
	testutil.Replay27(t, replay27Tests)
}

func TestReplay27ListsEveryRecording(t *testing.T) {
	testutil.Every27RecordingListed(t, replay27Tests)
}
