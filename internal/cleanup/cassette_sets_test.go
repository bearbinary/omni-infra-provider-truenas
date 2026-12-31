package cleanup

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

	t.Run("run", func(t *testing.T) { testClient(t) })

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
	output, passed := testutil.RunTestsIn(t, dir, "^TestIntegration_ISOCleanup_AllStale$",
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
		testClient(t)
		t.Skip("skipped while recording")
	})

	kept, err := os.ReadFile(filepath.Join("testdata", "cassettes", "27", recording))
	require.NoError(t, err)
	assert.Equal(t, "good", string(kept))
}

func TestCassettes_FailedRecordingIsNotSaved(t *testing.T) {
	host, _ := testutil.StartRefusingTrueNAS(t)

	dir := t.TempDir()
	output, passed := testutil.RunTestsIn(t, dir, "^TestIntegration_ISOCleanup_AllStale$",
		"TRUENAS_TEST_HOST="+host, "TRUENAS_TEST_API_KEY=1-key", "TRUENAS_TEST_API_USERNAME=recorder", "RECORD_CASSETTES=1")

	require.False(t, passed, output)
	require.Contains(t, output, "refused")
	assert.NoDirExists(t, filepath.Join(dir, "testdata"))
}

func TestCassettes_OrphanVMCleanupSkipsOnlyFrozenRecording(t *testing.T) {
	t.Parallel()

	recording := `{"interactions":[{"method":"pool.query"}]}`

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"TestIntegration_OrphanVMCleanup.json":    recording,
		"27/TestIntegration_OrphanVMCleanup.json": recording,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^(TestIntegration_OrphanVMCleanup|TestReplay27)$")

	assert.False(t, passed)
	assert.Contains(t, output, "--- SKIP: TestIntegration_OrphanVMCleanup ")
	assert.Contains(t, output, "--- FAIL: TestReplay27/TestIntegration_OrphanVMCleanup ")
	assert.Contains(t, output, `expected method "pool.query", got "vm.create"`)
}

var replay27Tests = map[string]func(*testing.T){
	"TestIntegration_ISOCleanup_AllStale":        TestIntegration_ISOCleanup_AllStale,
	"TestIntegration_ISOCleanup_SkipsWhenActive": TestIntegration_ISOCleanup_SkipsWhenActive,
	"TestIntegration_OrphanVMCleanup":            TestIntegration_OrphanVMCleanup,
	"TestIntegration_OrphanZvolCleanup":          TestIntegration_OrphanZvolCleanup,
}

func TestReplay27(t *testing.T) {
	testutil.Replay27(t, replay27Tests)
}

func TestReplay27ListsEveryRecording(t *testing.T) {
	testutil.Every27RecordingListed(t, replay27Tests)
}
