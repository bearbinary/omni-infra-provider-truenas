package autoscaler

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/testutil"
)

func TestCassettes_Replays27Recording(t *testing.T) {
	t.Parallel()

	dir := testutil.WriteCassettes(t, t.TempDir(), map[string]string{
		"27/TestCapacityGate_PoolFree.json": `{"interactions":[{"method":"vm.query"}]}`,
	})
	output, passed := testutil.RunTestsIn(t, dir, "^TestReplay27$")

	assert.False(t, passed)
	assert.Contains(t, output, "--- FAIL: TestReplay27/TestCapacityGate_PoolFree/Allows ")
	assert.Contains(t, output, "--- FAIL: TestReplay27/TestCapacityGate_PoolFree/Denies ")
	assert.Contains(t, output, `expected method "vm.query", got "pool.query"`)
}

var replay27Tests = map[string]func(*testing.T){
	"TestCapacityGate_PoolFree": func(t *testing.T) {
		t.Run("Allows", TestCapacityGate_Cassette_Allows)
		t.Run("Denies", TestCapacityGate_Cassette_Denies)
	},
}

func TestReplay27(t *testing.T) {
	testutil.Replay27(t, replay27Tests)
}

func TestReplay27ListsEveryRecording(t *testing.T) {
	testutil.Every27RecordingListed(t, replay27Tests)
}
