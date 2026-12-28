package jump

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

func TestEditorFor(t *testing.T) {
	configured := config.Defaults()
	configured.Editor = "code -n"
	tests := []struct {
		name                 string
		cfg                  *config.Config
		visual, editor, want string
	}{
		{"config's comes first", configured, "vim", "ed", "code -n"},
		{"then $VISUAL", config.Defaults(), "vim", "ed", "vim"},
		{"then $EDITOR", config.Defaults(), "", "ed", "ed"},
		{"none set", config.Defaults(), "", "", ""},
		{"no config", nil, "vim", "", "vim"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EditorFor(tt.cfg, tt.visual, tt.editor)
			if got != tt.want {
				t.Errorf("editor = %q, want %q", got, tt.want)
			}
		})
	}
}

// The editor is a command line, and the path one argument of it whatever is
// in its name; it reads and writes the streams it is given.
func TestRunEditor(t *testing.T) {
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	streams := Streams{In: strings.NewReader("typed\n"), Out: &out, Err: &errOut}
	const editor = `f() { read -r line; echo "$line in $(pwd -P) [$1] [$2]"; echo problem >&2; }; f flag`

	err = RunEditor(t.Context(), streams, editor, "a $(b) c", dir)

	if err != nil {
		t.Fatal(err)
	}
	want := "typed in " + resolved + " [flag] [a $(b) c]\n"
	if out.String() != want || errOut.String() != "problem\n" {
		t.Errorf("out = %q, want %q; err = %q", out.String(), want, errOut.String())
	}

	err = RunEditor(t.Context(), streams, "exit 3 #", "x", dir)
	if err == nil || err.Error() != "exit 3 #: exit status 3" {
		t.Errorf("err = %v, want the editor and its status", err)
	}
}

// An interrupt typed into the editor cancels gitstead's context; the editor
// and what isn't saved in it stay.
func TestRunEditor_Interrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	streams := Streams{Out: &out}
	err := RunEditor(ctx, streams, "echo", "x", t.TempDir())
	if err != nil || out.String() != "x\n" {
		t.Errorf("out = %q, %v; want the editor to run", out.String(), err)
	}
}

func TestOpenWeb(t *testing.T) {
	bin := t.TempDir()
	opened := filepath.Join(bin, "opened")
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	script := "#!/bin/sh\necho \"$*\" >> '" + opened + "'\ncase $* in *broken*) exit 4;; esac\n"
	err := os.WriteFile(filepath.Join(bin, opener), []byte(script), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	st := &state.State{Repos: map[string]*state.RepoState{
		"example.com/me/app":    {Host: "example.com", FullName: "me/app"},
		"example.com/me/broken": {Host: "example.com", FullName: "me/broken"},
		"example.com/me/token":  {Host: "me:secret@example.com", FullName: "me/token"},
		"local/x":               {FullName: "x"},
	}}
	tests := []struct {
		repo, want, fails string
	}{
		{repo: "example.com/me/app", want: "https://example.com/me/app\n"},
		{repo: "example.com/me/broken", want: "https://example.com/me/broken\n", fails: opener + " https://example.com/me/broken: exit status 4"},
		{repo: "example.com/me/token", fails: "it's URL can't be opened"},
		{repo: "local/x", fails: "it isn't one tracked repo, so it has no page to open"},
		{repo: "", fails: "it isn't one tracked repo, so it has no page to open"},
	}
	for _, tt := range tests {
		t.Run(tt.repo, func(t *testing.T) {
			writeErr := os.WriteFile(opened, nil, 0o600)
			if writeErr != nil {
				t.Fatal(writeErr)
			}

			openErr := OpenWeb(t.Context(), st, Target{Label: "it", Repo: tt.repo})

			said := ""
			if openErr != nil {
				said = openErr.Error()
			}
			if said != tt.fails {
				t.Errorf("err = %q, want %q", said, tt.fails)
			}
			got, readErr := os.ReadFile(opened)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(got) != tt.want {
				t.Errorf("opened %q, want %q", got, tt.want)
			}
		})
	}
}
