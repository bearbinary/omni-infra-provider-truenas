package cleanup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources/meta"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/testutil"
)

func init() {
	if os.Getenv("RECORD_CASSETTES") != "" || os.Getenv("TRUENAS_TEST_HOST") != "" || os.Getenv("TRUENAS_TEST_SOCKET") != "" {
		_ = godotenv.Load("../../.env")
		_ = godotenv.Load("../../.env.test")
	}
}

func testClient(t *testing.T) *client.Client {
	t.Helper()

	host := os.Getenv("TRUENAS_TEST_HOST")
	apiKey := os.Getenv("TRUENAS_TEST_API_KEY")

	// Live or Record mode
	if host != "" {
		username := os.Getenv("TRUENAS_TEST_API_USERNAME")
		if username == "" && os.Getenv("RECORD_CASSETTES") != "" {
			t.Fatal("TRUENAS_TEST_API_USERNAME must be set to record cassettes")
		}

		c, err := client.New(client.Config{
			Host:               host,
			Username:           username,
			APIKey:             apiKey,
			InsecureSkipVerify: true,
		})
		require.NoError(t, err)

		if os.Getenv("RECORD_CASSETTES") != "" {
			rec := client.NewRecordingTransport(client.TransportOf(c))
			client.ReplaceTransport(c, rec)

			t.Cleanup(func() {
				if t.Failed() || t.Skipped() {
					return
				}

				path := filepath.Join(testutil.CassetteDir27, testutil.CassetteName(t))
				if err := rec.Save(path); err != nil {
					t.Errorf("failed to save cassette: %v", err)
				} else {
					t.Logf("Cassette saved: %s", path)
				}
			})
		}

		t.Cleanup(func() { c.Close() })

		return c
	}

	// Replay mode
	path := filepath.Join(testutil.ReplayDir(t), testutil.CassetteName(t))
	if _, err := os.Stat(path); err == nil {
		replay := client.NewReplayTransport(t, path)
		c := client.NewReplayClient(replay)

		t.Cleanup(func() { replay.AssertAllConsumed(t) })

		return c
	}

	if os.Getenv("CI_REQUIRE_CASSETTES") != "" {
		t.Fatalf("frozen cassette missing and CI_REQUIRE_CASSETTES is set: %s; restore the file or delete the test (`make test-record` writes only TrueNAS 27 recordings)", path)
	}

	t.Skip("no TrueNAS connection and no cassette at " + path)

	return nil
}

func testPool(t *testing.T) string {
	t.Helper()

	pool := os.Getenv("TRUENAS_TEST_POOL")
	if pool == "" {
		pool = "default"
	}

	return pool
}

func testLogger(t *testing.T) *zap.Logger {
	t.Helper()

	logger, _ := zap.NewDevelopment()

	return logger
}

// --- ISO Cleanup ---

func TestIntegration_ISOCleanup_AllStale(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	pool := testPool(t)

	// Create a temporary ISO dataset for this test (don't use the real one)
	isoDataset := pool + "/talos-iso-test-" + time.Now().Format("150405")
	_, err := c.CreateDataset(ctx, client.CreateDatasetRequest{Name: isoDataset, Type: "FILESYSTEM"})
	require.NoError(t, err)

	t.Cleanup(func() {
		c.DeleteDataset(context.Background(), isoDataset) //nolint:errcheck
	})

	// Upload two fake stale ISOs
	iso1 := "/mnt/" + isoDataset + "/stale1.iso"
	iso2 := "/mnt/" + isoDataset + "/stale2.iso"
	require.NoError(t, c.UploadFile(ctx, iso1, strings.NewReader("fake"), 4))
	require.NoError(t, c.UploadFile(ctx, iso2, strings.NewReader("fake"), 4))

	// Verify they exist
	exists, err := c.FileExists(ctx, iso1)
	require.NoError(t, err)
	assert.True(t, exists)

	// Test RecreateDataset directly — this is the core mechanism used by ISO cleanup
	// when all ISOs are stale.
	err = c.RecreateDataset(ctx, isoDataset)
	require.NoError(t, err, "RecreateDataset should succeed")

	// ISOs should be gone
	exists, err = c.FileExists(ctx, iso1)
	require.NoError(t, err)
	assert.False(t, exists, "ISO should be gone after dataset recreate")

	exists, err = c.FileExists(ctx, iso2)
	require.NoError(t, err)
	assert.False(t, exists, "ISO should be gone after dataset recreate")

	// Dataset should still exist (recreated empty)
	dsExists, err := c.FileExists(ctx, "/mnt/"+isoDataset)
	require.NoError(t, err)
	assert.True(t, dsExists, "dataset should exist after recreate")
}

func TestIntegration_ISOCleanup_SkipsWhenActive(t *testing.T) {
	if os.Getenv("TRUENAS_TEST_HOST") == "" && !testutil.InReplay27(t) {
		t.Skip("frozen cassette predates the temporary ISO dataset")
	}

	c := testClient(t)
	ctx := context.Background()
	pool := testPool(t)
	logger := testLogger(t)

	// The cleaner sweeps <Pool>/talos-iso, so a temporary parent as Pool keeps it off the shared dataset.
	tempPool := pool + "/talos-iso-test-" + time.Now().Format("150405")
	isoDataset := tempPool + "/talos-iso"

	_, err := c.CreateDataset(ctx, client.CreateDatasetRequest{Name: tempPool, Type: "FILESYSTEM"})
	require.NoError(t, err)

	t.Cleanup(func() {
		c.DeleteDataset(context.Background(), isoDataset) //nolint:errcheck
		c.DeleteDataset(context.Background(), tempPool)   //nolint:errcheck
	})

	_, err = c.CreateDataset(ctx, client.CreateDatasetRequest{Name: isoDataset, Type: "FILESYSTEM"})
	require.NoError(t, err)

	// Upload a test ISO
	testISO := "/mnt/" + isoDataset + "/active_test_keep.iso"
	require.NoError(t, c.UploadFile(ctx, testISO, strings.NewReader("keep me"), 7))

	// Run cleanup with "active_test_keep" as active — should skip cleanup
	cleaner := New(c, Config{Pool: tempPool}, logger,
		func() map[string]bool {
			return map[string]bool{"active_test_keep": true}
		},
		nil,
	)

	cleaner.cleanupISOs(ctx)

	// ISO should still exist
	exists, err := c.FileExists(ctx, testISO)
	require.NoError(t, err)
	assert.True(t, exists, "active ISO should not be deleted")
}

// --- Orphan VM Cleanup ---

func vmsExcept(vms []client.VM, id int) []client.VM {
	return slices.DeleteFunc(vms, func(vm client.VM) bool { return vm.ID == id })
}

func trackedZvolsForVMs(vms []client.VM) []client.ManagedZvol {
	var requestIDs []string
	for _, vm := range vms {
		requestIDs = append(requestIDs, meta.ParseRequestIDFromDescription(vm.Description))
	}

	return managedZvols(requestIDs...)
}

func TestIntegration_OrphanVMCleanup(t *testing.T) {
	// v0.15.3: cleanup now reads request-id from the VM description
	// ("Managed by Omni infra provider (request-id: X)") rather than
	// deriving it from the VM name. The cassette for this test was
	// recorded before that change and no longer matches the call sequence.
	// That frozen recording cannot be refreshed, so only TrueNAS 27
	// recordings replay (TRUENAS_TEST_HOST unset = replay mode).
	if os.Getenv("TRUENAS_TEST_HOST") == "" && !testutil.InReplay27(t) {
		t.Skip("frozen cassette predates the v0.15.3 description-based cleanup")
	}

	c := testClient(t)
	ctx := context.Background()
	logger := testLogger(t)
	pool := testPool(t)

	// Create an "orphan" VM with omni_ prefix (not tracked by the provider)
	orphanName := "omni_cleanup_test_orphan"

	vm, err := c.CreateVM(ctx, client.CreateVMRequest{
		Name:        orphanName,
		Description: "Managed by Omni infra provider (request-id: cleanup-test-orphan)",
		VCPUs:       1,
		Memory:      512,
		Bootloader:  "UEFI",
		Autostart:   false,
		CPUMode:     "HOST-PASSTHROUGH",
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		c.StopVM(context.Background(), vm.ID, true) //nolint:errcheck
		c.DeleteVM(context.Background(), vm.ID)     //nolint:errcheck
	})

	// Create a "tracked" VM with omni_ prefix
	trackedName := "omni_cleanup_test_tracked"

	trackedVM, err := c.CreateVM(ctx, client.CreateVMRequest{
		Name:        trackedName,
		Description: "Managed by Omni infra provider (request-id: cleanup-test-tracked)",
		VCPUs:       1,
		Memory:      512,
		Bootloader:  "UEFI",
		Autostart:   false,
		CPUMode:     "HOST-PASSTHROUGH",
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		c.StopVM(context.Background(), trackedVM.ID, true) //nolint:errcheck
		c.DeleteVM(context.Background(), trackedVM.ID)     //nolint:errcheck
	})

	// Run cleanup with every VM except the orphan tracked
	cleaner := New(c, Config{Pool: pool}, logger,
		func() map[string]bool { return map[string]bool{} },
		nil,
	)

	// The sweep covers the whole NAS: any VM left out of the tracked set is deleted.
	vmsBeforeSweep, err := c.ListVMs(ctx)
	require.NoError(t, err)

	mustSurvive := vmsExcept(vmsBeforeSweep, vm.ID)

	cleaner.cleanupOrphanVMs(ctx, trackedZvolsForVMs(mustSurvive), nil)

	// Orphan VM should be gone
	found, err := c.FindVMByName(ctx, orphanName)
	require.NoError(t, err)
	assert.Nil(t, found, "orphan VM should be deleted by cleanup")

	// Tracked VM should remain
	found, err = c.FindVMByName(ctx, trackedName)
	require.NoError(t, err)
	assert.NotNil(t, found, "tracked VM should not be deleted")

	remainingVMs, err := c.ListVMs(ctx)
	require.NoError(t, err)

	var remainingIDs []int
	for _, remaining := range remainingVMs {
		remainingIDs = append(remainingIDs, remaining.ID)
	}

	for _, survivor := range mustSurvive {
		assert.Contains(t, remainingIDs, survivor.ID, "VM %q should not be deleted", survivor.Name)
	}
}

// --- Orphan Zvol Cleanup ---

func TestIntegration_OrphanZvolCleanup(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	logger := testLogger(t)
	pool := testPool(t)

	// Ensure parent dataset
	parentDS := pool + "/omni-vms"
	err := c.EnsureDataset(ctx, parentDS)
	require.NoError(t, err)

	// Fixed suffix: deterministic for replay, unique enough for serial test runs
	suffix := "fixed"

	// Create an orphan zvol (request ID with hyphens)
	orphanRequestID := "cleanup-test-orphan-" + suffix
	orphanZvol := parentDS + "/" + orphanRequestID

	_, err = c.CreateZvol(ctx, orphanZvol, 1)
	require.NoError(t, err)

	t.Cleanup(func() {
		c.DeleteDataset(context.Background(), orphanZvol) //nolint:errcheck
	})

	// Create a tracked zvol with a corresponding VM (so it won't be cleaned up)
	trackedRequestID := "cleanup-test-tracked-" + suffix
	trackedZvol := parentDS + "/" + trackedRequestID
	trackedVMName := "omni_" + strings.ReplaceAll(trackedRequestID, "-", "_")

	_, err = c.CreateZvol(ctx, trackedZvol, 1)
	require.NoError(t, err)

	t.Cleanup(func() {
		c.DeleteDataset(context.Background(), trackedZvol) //nolint:errcheck
	})

	// Create a VM matching the tracked zvol so cleanup won't treat it as orphan
	trackedVM, err := c.CreateVM(ctx, client.CreateVMRequest{
		Name:       trackedVMName,
		VCPUs:      1,
		Memory:     512,
		Bootloader: "UEFI",
		Autostart:  false,
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		c.DeleteVM(context.Background(), trackedVM.ID) //nolint:errcheck
	})

	// Run cleanup — the tracked zvol has a corresponding VM, the orphan does not
	cleaner := New(c, Config{Pool: pool}, logger,
		func() map[string]bool { return map[string]bool{} },
		nil,
	)

	// Build managed zvols list: both zvols appear as managed.
	// cleanupOrphanZvols checks if the corresponding VM exists — only orphan's VM is missing.
	managedZvols := []client.ManagedZvol{
		{Path: orphanZvol, RequestID: orphanRequestID},
		{Path: trackedZvol, RequestID: trackedRequestID},
	}

	cleaner.cleanupOrphanZvols(ctx, managedZvols, nil)

	// Orphan zvol should be gone — listing child datasets should not include it
	datasets, err := c.ListChildDatasets(ctx, parentDS)
	require.NoError(t, err)

	var foundOrphan, foundTracked bool
	for _, ds := range datasets {
		if strings.HasSuffix(ds.ID, orphanRequestID) {
			foundOrphan = true
		}
		if strings.HasSuffix(ds.ID, trackedRequestID) {
			foundTracked = true
		}
	}

	assert.False(t, foundOrphan, "orphan zvol should be deleted by cleanup")
	assert.True(t, foundTracked, "tracked zvol should not be deleted")
}
