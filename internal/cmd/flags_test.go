package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/ashtonian/pkg/config/kongprovider"
)

// --concurrency sets config's concurrency as the loader's highest source:
// over the file, validated with it, and masking nothing when left out.
func TestConfigFlags_Concurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	err := os.WriteFile(path, []byte("concurrency: 2\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	load := func(args ...string) (int, error) {
		parser, parserErr := kong.New(&CLI{}, kong.Vars{"version": "test"})
		if parserErr != nil {
			t.Fatal(parserErr)
		}
		kctx, parseErr := parser.Parse(args)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		rt := testRuntime(t)
		rt.Config, rt.Flags = path, kongprovider.New(kctx, ConfigFlags)
		s, loadErr := openConfig(t.Context(), rt)
		if loadErr != nil {
			return 0, loadErr
		}
		return s.cfg.Concurrency, nil
	}

	n, err := load("version")
	if err != nil || n != 2 {
		t.Errorf("without the flag: %d, %v; want the file's 2", n, err)
	}
	n, err = load("-j", "3", "version")
	if err != nil || n != 3 {
		t.Errorf("-j 3: %d, %v; want 3", n, err)
	}
	n, err = load("version", "--concurrency=5")
	if err != nil || n != 5 {
		t.Errorf("--concurrency=5: %d, %v; want 5", n, err)
	}
	_, err = load("-j", "0", "version")
	if err == nil || !strings.Contains(err.Error(), "concurrency must be >= 1") {
		t.Errorf("-j 0: %v, want it refused", err)
	}
}
