package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/testutil"
)

const (
	pingRecording  = `{"interactions":[{"method":"system.info","params":[],"result":{}}]}`
	wrongRecording = `{"interactions":[{"method":"pool.query","params":[],"result":[]}]}`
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
	output, passed := testutil.RunTestsIn(t, dir, "^TestIntegration_Ping$",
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
	output, passed := testutil.RunTestsIn(t, dir, "^TestIntegration_Ping$",
		"TRUENAS_TEST_HOST="+host, "TRUENAS_TEST_API_KEY=1-key", "TRUENAS_TEST_API_USERNAME=recorder", "RECORD_CASSETTES=1")

	require.False(t, passed, output)
	require.Contains(t, output, "refused")
	assert.NoDirExists(t, filepath.Join(dir, "testdata"))
}

func TestCassettes_ReplaysBothSets(t *testing.T) {
	t.Parallel()

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"TestIntegration_Ping.json":    pingRecording,
		"27/TestIntegration_Ping.json": wrongRecording,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^(TestIntegration_Ping|TestReplay27)$")

	assert.False(t, passed)
	assert.Contains(t, output, "--- PASS: TestIntegration_Ping ")
	assert.Contains(t, output, "--- FAIL: TestReplay27/TestIntegration_Ping ")
	assert.Contains(t, output, `expected method "pool.query", got "system.info"`)
}

func TestCassettes_ReplaysOnlyFrozenWithout27Recording(t *testing.T) {
	t.Parallel()

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"TestIntegration_Ping.json": pingRecording,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^(TestIntegration_Ping|TestReplay27)$")

	assert.True(t, passed, output)
	assert.Contains(t, output, "--- PASS: TestIntegration_Ping ")
	assert.Contains(t, output, "--- SKIP: TestReplay27/TestIntegration_Ping ")
}

func TestCassettes_WrapperDoesNothingLive(t *testing.T) {
	t.Parallel()

	host, logins := testutil.StartRefusingTrueNAS(t)

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"27/TestIntegration_Ping.json": pingRecording,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^TestReplay27$", "TRUENAS_TEST_HOST="+host, "TRUENAS_TEST_API_KEY=1-key")

	assert.True(t, passed, output)
	assert.Contains(t, output, "--- SKIP: TestReplay27 ")
	assert.Empty(t, logins)
}

func TestCassettes_UnlistedRecordingFails(t *testing.T) {
	t.Parallel()

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"27/TestIntegration_Ping.json":     pingRecording,
		"27/TestIntegration_Unlisted.json": pingRecording,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^TestReplay27ListsEveryRecording$")

	assert.False(t, passed)
	assert.Contains(t, output, "TestIntegration_Unlisted")
	assert.NotContains(t, output, "TestIntegration_Ping")
}

func TestCassettes_FreshnessAppliesTo27Only(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		cassette string
		fresh    bool
		report   string
	}{
		"old frozen recording": {
			cassette: "TestIntegration_Ping.json",
			fresh:    true,
			report:   `cassette dir "testdata/cassettes/27" does not exist`,
		},
		"old 27 recording": {
			cassette: "27/TestIntegration_Ping.json",
			fresh:    false,
			report:   `cassettes older than 180 days(.|\n)*Stale:\s+\[testdata/cassettes/27/TestIntegration_Ping\.json \(36[56] days old\)\]`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			repo := t.TempDir()
			testutil.WriteCassettes(t, repo, map[string]string{tc.cassette: pingRecording})

			committed := time.Now().AddDate(-1, 0, 0).Format(time.RFC3339)

			for _, args := range [][]string{
				{"init", "-q"},
				{"add", "."},
				{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "old"},
			} {
				git := exec.Command("git", args...)
				git.Dir = repo
				git.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+committed)
				out, err := git.CombinedOutput()
				require.NoError(t, err, string(out))
			}

			output, passed := testutil.RunTestsIn(t, repo, "^TestCassettesNotStale$")
			assert.Equal(t, tc.fresh, passed, output)
			assert.Regexp(t, tc.report, output)
		})
	}
}

var replay27Tests = map[string]func(*testing.T){
	"TestContract_SystemInfo":                             TestContract_SystemInfo,
	"TestContract_PoolQuery":                              TestContract_PoolQuery,
	"TestContract_VMQuery":                                TestContract_VMQuery,
	"TestContract_VMDeviceNetworkInterfaceChoices":        TestContract_VMDeviceNetworkInterfaceChoices,
	"TestContract_FilesystemStat":                         TestContract_FilesystemStat,
	"TestContract_FilesystemListdir":                      TestContract_FilesystemListdir,
	"TestContract_DatasetQuery":                           TestContract_DatasetQuery,
	"TestContract_DiskQuery":                              TestContract_DiskQuery,
	"TestContract_VMDeviceQuery":                          TestContract_VMDeviceQuery,
	"TestContract_VMUpdate":                               TestContract_VMUpdate,
	"TestContract_VMDeviceUpdate":                         TestContract_VMDeviceUpdate,
	"TestIntegration_Ping":                                TestIntegration_Ping,
	"TestIntegration_PoolExists":                          TestIntegration_PoolExists,
	"TestIntegration_NetworkInterfaceValid":               TestIntegration_NetworkInterfaceValid,
	"TestIntegration_DatasetLifecycle":                    TestIntegration_DatasetLifecycle,
	"TestIntegration_ZvolLifecycle":                       TestIntegration_ZvolLifecycle,
	"TestIntegration_FileExistence":                       TestIntegration_FileExistence,
	"TestIntegration_FileUpload":                          TestIntegration_FileUpload,
	"TestIntegration_VMLifecycle":                         TestIntegration_VMLifecycle,
	"TestIntegration_VMCreateWithUUID":                    TestIntegration_VMCreateWithUUID,
	"TestIntegration_DeviceAttachment":                    TestIntegration_DeviceAttachment,
	"TestIntegration_ZvolResize":                          TestIntegration_ZvolResize,
	"TestIntegration_CreateZvol_PoolFull":                 TestIntegration_CreateZvol_PoolFull,
	"TestIntegration_ResizeZvol_NotFound":                 TestIntegration_ResizeZvol_NotFound,
	"TestIntegration_PoolFreeSpace":                       TestIntegration_PoolFreeSpace,
	"TestIntegration_SystemMemory":                        TestIntegration_SystemMemory,
	"TestIntegration_FullProvisionDeprovision":            TestIntegration_FullProvisionDeprovision,
	"TestIntegration_DeviceDelete":                        TestIntegration_DeviceDelete,
	"TestIntegration_AdditionalDisks_CreateAndAttach":     TestIntegration_AdditionalDisks_CreateAndAttach,
	"TestIntegration_AdditionalDisks_Deprovision":         TestIntegration_AdditionalDisks_Deprovision,
	"TestIntegration_AdditionalDisks_NonExistentPool":     TestIntegration_AdditionalDisks_NonExistentPool,
	"TestIntegration_AdditionalDisks_EncryptedLifecycle":  TestIntegration_AdditionalDisks_EncryptedLifecycle,
	"TestIntegration_AdditionalDisks_DatasetPrefixOnPool": TestIntegration_AdditionalDisks_DatasetPrefixOnPool,
	"TestIntegration_AdditionalDisks_Resize":              TestIntegration_AdditionalDisks_Resize,
	"TestIntegration_AdditionalDisks_PoolFreeSpaceCheck":  TestIntegration_AdditionalDisks_PoolFreeSpaceCheck,
	"TestIntegration_GetHostInfo":                         TestIntegration_GetHostInfo,
	"TestIntegration_ListPools":                           TestIntegration_ListPools,
	"TestIntegration_ListDisks":                           TestIntegration_ListDisks,
	"TestIntegration_ListDevicesAndFindCDROM":             TestIntegration_ListDevicesAndFindCDROM,
	"TestIntegration_PoolSelector":                        TestIntegration_PoolSelector,
	"TestIntegration_VMNamingConvention":                  TestIntegration_VMNamingConvention,
	"TestIntegration_NIC_DeterministicMAC":                TestIntegration_NIC_DeterministicMAC,
}

func TestReplay27(t *testing.T) {
	testutil.Replay27(t, replay27Tests)
}

func TestReplay27ListsEveryRecording(t *testing.T) {
	testutil.Every27RecordingListed(t, replay27Tests)
}
