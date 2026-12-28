package gitops_test

import (
	"testing"

	"github.com/ashtonian/gitstead/internal/gitops"
)

func TestParseVersion(t *testing.T) {
	tests := []struct {
		said string
		want gitops.Version
		bad  bool
	}{
		{said: "git version 2.39.5", want: gitops.Version{Major: 2, Minor: 39}},
		{said: "git version 2.39.5 (Apple Git-154)", want: gitops.Version{Major: 2, Minor: 39}},
		{said: "git version 2.47.1.windows.1", want: gitops.Version{Major: 2, Minor: 47}},
		{said: "git version 3.0", want: gitops.Version{Major: 3, Minor: 0}},
		{said: "git version 2.50.0-rc1\n", want: gitops.Version{Major: 2, Minor: 50}},
		{said: "git version 2", bad: true},
		{said: "git version two.one", bad: true},
		{said: "version 2.39.5", bad: true},
		{said: "", bad: true},
	}
	for _, tt := range tests {
		t.Run(tt.said, func(t *testing.T) {
			got, err := gitops.ParseVersion(tt.said)
			if tt.bad {
				if err == nil {
					t.Errorf("got %s, want an error", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %s, %v; want %s", got, err, tt.want)
			}
		})
	}
}

func TestVersion_Before(t *testing.T) {
	tests := []struct {
		name  string
		v     gitops.Version
		other gitops.Version
		want  bool
	}{
		{name: "an older minor", v: gitops.Version{Major: 2, Minor: 38}, other: gitops.MinVersion, want: true},
		{name: "the same release", v: gitops.MinVersion, other: gitops.MinVersion, want: false},
		{name: "a newer minor", v: gitops.Version{Major: 2, Minor: 98}, other: gitops.MinVersion, want: false},
		{name: "an older major with a higher minor", v: gitops.Version{Major: 1, Minor: 99}, other: gitops.MinVersion, want: true},
		{name: "a newer major with a lower minor", v: gitops.Version{Major: 3, Minor: 0}, other: gitops.MinVersion, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.v.Before(tt.other)
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSaidVersion(t *testing.T) {
	path, err := gitops.Find()
	if err != nil {
		t.Fatal(err)
	}
	said, err := gitops.SaidVersion(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	version, err := gitops.ParseVersion(said)
	if err != nil || version == (gitops.Version{}) {
		t.Errorf("%s says %q, which reads as %s, %v", path, said, version, err)
	}

	t.Setenv("PATH", t.TempDir())
	path, err = gitops.Find()
	if err == nil {
		t.Errorf("found %s on an empty PATH", path)
	}
	_, err = gitops.SaidVersion(t.Context(), "/usr/bin/false")
	if err == nil {
		t.Error("no error from a git that fails")
	}
}
