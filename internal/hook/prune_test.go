package hook

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestPrune: a log is kept while its checkout is named or it is newer than
// the cut; anything Run didn't name is left alone.
func TestPrune(t *testing.T) {
	dir := t.TempDir()
	cut := time.Date(2030, 1, 10, 0, 0, 0, 0, time.UTC)
	old := cut.Add(-time.Hour)
	recent := cut.Add(time.Hour)
	files := []struct {
		name     string
		modified time.Time
		kept     bool
	}{
		{logName("github.com/me/app", PostClone), old, true},
		{logName("app/agent-1/github.com/me/app", PostCreate), old, true},
		{logName("app/agent-10/github.com/me/app", PostCreate), old, false},
		{logName("github.com/me/gone", PostClone), old, false},
		{logName("gone/agent-1", PostCreate), old, false},
		{logName("gone/agent-2", PostCreate), recent, true},
		{"notes.txt", old, true},
		{"app.post_clone.log.bak", old, true},
	}
	for _, f := range files {
		path := filepath.Join(dir, f.name)
		err := os.WriteFile(path, []byte("x\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
		err = os.Chtimes(path, f.modified, f.modified)
		if err != nil {
			t.Fatal(err)
		}
	}
	err := os.Mkdir(filepath.Join(dir, "folder.post_clone.log"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	runner := Runner{LogDir: dir}
	names := []string{"github.com/me/app", "app/agent-1/github.com/me/app"}
	removed, err := runner.Prune(names, cut)
	if err != nil || removed != 3 {
		t.Fatalf("Prune = %d, %v; want 3 removed", removed, err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	want := []string{"folder.post_clone.log"}
	for _, f := range files {
		if f.kept {
			want = append(want, f.name)
		}
	}
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf("left %q\nwant %q", left, want)
	}

	again, err := runner.Prune(names, cut)
	if err != nil || again != 0 {
		t.Errorf("a second Prune = %d, %v; want nothing left to remove", again, err)
	}
}

// TestPrune_NoLogDir: no hook has run yet, so there is nothing to prune.
func TestPrune_NoLogDir(t *testing.T) {
	runner := Runner{LogDir: filepath.Join(t.TempDir(), "hooks")}
	removed, err := runner.Prune(nil, time.Date(2030, 1, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || removed != 0 {
		t.Errorf("Prune = %d, %v; want 0, nil", removed, err)
	}
}
