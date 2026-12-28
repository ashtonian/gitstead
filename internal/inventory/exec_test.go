package inventory

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/reconcile"
)

// A command runs in every clone, each with its own output and exit status;
// failing fast, the first that fails stops the rest.
func TestExec(t *testing.T) {
	m := newMachine(t, "concurrency: 1\n")
	m.cloned(t, m.remote(t, "app"))
	m.cloned(t, m.remote(t, "lib"))
	everything := reconcile.Selection{}
	command := []string{"sh", "-c", `basename "$PWD"; case "$PWD" in *app) exit 3;; esac`}

	results, err := m.Exec(t.Context(), everything, command, ExecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].ExitCode != 3 || results[0].Err == nil || results[1].ExitCode != 0 {
		t.Errorf("Exec = %+v", results)
	}
	if string(results[0].Output) != "app\n" || string(results[1].Output) != "lib\n" {
		t.Errorf("wrote %q and %q", results[0].Output, results[1].Output)
	}

	results, err = m.Exec(t.Context(), everything, command, ExecOptions{FailFast: true})
	if err != nil {
		t.Fatal(err)
	}
	if results[0].ExitCode != 3 || results[1].Err == nil || results[1].ExitCode != -1 {
		t.Errorf("failing fast: %+v, want lib's not run", results)
	}

	_, err = m.Exec(t.Context(), reconcile.Selection{Tag: "none"}, command, ExecOptions{})
	if err == nil {
		t.Error("no matching repo is no error")
	}
}

// Hooks run again where there is a clone; one that is gone is passed over.
func TestRunPostClone(t *testing.T) {
	m := newMachine(t, "")
	app, lib := m.remote(t, "app"), m.remote(t, "lib")
	m.cloned(t, app)
	gone := m.cloned(t, lib)
	err := os.RemoveAll(gone)
	if err != nil {
		t.Fatal(err)
	}
	m.configure(t, "hooks: {post_clone: ['echo hooked; exit 5']}\n")
	var out bytes.Buffer

	results, err := m.RunPostClone(t.Context(), reconcile.Selection{}, &out, m)

	if err != nil || len(results) != 1 || results[0].Target != appKey || results[0].Err == nil {
		t.Fatalf("RunPostClone = %+v, %v, want app's failure", results, err)
	}
	if !strings.Contains(out.String(), "hooked") {
		t.Errorf("its output didn't come through: %q", out.String())
	}
	want := []string{
		"hooks of " + appKey, "ran " + appKey + ": false",
		"not cloned: " + libKey + " at " + strings.TrimPrefix(gone, m.root+"/"),
	}
	if !slices.Equal(m.heard, want) {
		t.Errorf("heard %q, want %q", m.heard, want)
	}
}
