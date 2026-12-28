package cmd

import (
	"strings"
	"testing"
)

// One repo by URL or a selection, never both, and a selection needs a
// selector, not just filters.
func TestCloneCmd_ArgumentsCheckedFirst(t *testing.T) {
	tests := []struct {
		name string
		cmd  CloneCmd
		want string
	}{
		{name: "nothing", cmd: CloneCmd{}, want: "give a repo URL"},
		{name: "filters without a selector", cmd: CloneCmd{Language: []string{"go"}}, want: "give a repo URL"},
		{name: "URL and selection", cmd: CloneCmd{URL: "git@github.com:a/b.git", Org: "acme"}, want: "not both"},
		{name: "URL and a filter", cmd: CloneCmd{URL: "git@github.com:a/b.git", Topic: []string{"x"}}, want: "not both"},
		{name: "path with a selection", cmd: CloneCmd{Org: "acme", Path: "/tmp/x"}, want: "--path places one repo"},
		{name: "save and no-save", cmd: CloneCmd{Org: "acme", Save: "x", NoSave: true}, want: "contradict"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cmd.Run(t.Context(), testRuntime(t))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Run = %v, want an error about %q", err, tt.want)
			}
		})
	}
}

func TestSplitList(t *testing.T) {
	for in, want := range map[string]string{"": "", "Go": "Go", " Go , Rust,,": "Go|Rust", ",": ""} {
		got := strings.Join(splitList(in), "|")
		if got != want {
			t.Errorf("splitList(%q) = %q, want %q", in, got, want)
		}
	}
}
