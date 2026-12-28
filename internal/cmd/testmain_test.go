package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// testRuntime is a complete Runtime of a test's own: a state file of its own
// and the default config. A test sets the fields it is about.
func testRuntime(t *testing.T) *Runtime {
	t.Helper()
	rt := &Runtime{
		State: filepath.Join(t.TempDir(), "state.yaml"),
	}
	return rt
}
