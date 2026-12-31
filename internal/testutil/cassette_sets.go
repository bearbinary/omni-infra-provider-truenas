package testutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	cassetteDir   = "testdata/cassettes"
	replay27Test  = "TestReplay27"
	envLiveHost   = "TRUENAS_TEST_HOST"
	envLiveSocket = "TRUENAS_TEST_SOCKET"
)

// CassetteDir27 holds the TrueNAS 27 cassettes. The ones directly in its
// parent are the frozen 25.x set, which no 25.x system is left to refresh.
const CassetteDir27 = cassetteDir + "/27"

// InReplay27 reports whether t runs under a package's TestReplay27 wrapper.
func InReplay27(t *testing.T) bool {
	return strings.HasPrefix(t.Name(), replay27Test+"/")
}

// ReplayDir returns the directory of the cassette set that t replays.
func ReplayDir(t *testing.T) string {
	if InReplay27(t) {
		return CassetteDir27
	}

	return cassetteDir
}

// CassetteName returns the cassette file name of t, the same in both sets.
func CassetteName(t *testing.T) string {
	return strings.ReplaceAll(strings.TrimPrefix(t.Name(), replay27Test+"/"), "/", "__") + ".json"
}

// Replay27 reruns tests, keyed by cassette name, against their TrueNAS 27
// recordings. Call it from a test named TestReplay27.
func Replay27(t *testing.T, tests map[string]func(*testing.T)) {
	if os.Getenv(envLiveHost) != "" || os.Getenv(envLiveSocket) != "" {
		t.Skip("replays recordings only")
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(CassetteDir27, name+".json")
			if _, err := os.Stat(path); os.IsNotExist(err) {
				t.Skip("no TrueNAS 27 recording at " + path)
			}

			test(t)
		})
	}
}

// Every27RecordingListed fails for each TrueNAS 27 recording that Replay27
// would not replay because tests has no entry for it.
func Every27RecordingListed(t *testing.T, tests map[string]func(*testing.T)) {
	paths, _ := filepath.Glob(CassetteDir27 + "/*.json")

	for _, path := range paths {
		if _, ok := tests[strings.TrimSuffix(filepath.Base(path), ".json")]; !ok {
			t.Errorf("%s is never replayed: add its test to the TestReplay27 list", path)
		}
	}
}
