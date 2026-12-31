package cleanup

import (
	"testing"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/testutil"
)

// TestCassettesNotStale mirrors the client-package check for the cleanup
// TrueNAS 27 cassettes. See internal/testutil/cassette_age.go for the rationale.
func TestCassettesNotStale(t *testing.T) {
	t.Parallel()

	testutil.CassettesNotStale(t, testutil.CassetteDir27, 0)
}
