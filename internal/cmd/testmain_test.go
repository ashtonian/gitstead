package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// testRuntime is a complete Runtime of a test's own: a state file of its own,
// the default config, nothing on stdin and output discarded. A test sets the
// fields it is about.
func testRuntime(t *testing.T) *Runtime {
	t.Helper()
	rt := &Runtime{
		State:  filepath.Join(t.TempDir(), "state.yaml"),
		In:     strings.NewReader(""),
		Out:    io.Discard,
		Err:    io.Discard,
		Doc:    io.Discard,
		Getenv: os.Getenv,
		Now:    time.Now,
	}
	return rt
}
