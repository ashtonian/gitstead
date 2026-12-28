package gitops

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A partial clone answers for the objects it has and calls those it left with
// its remote missing, each in the place it was asked about.
func TestObjectInfo_PartialClone(t *testing.T) {
	ctx := context.Background()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := Git(ctx, dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	source := t.TempDir()
	git(source, "init", "-q", "-b", "main")
	git(source, "config", "uploadpack.allowFilter", "true")
	for _, name := range []string{"first.txt", "second.txt"} {
		err := os.WriteFile(filepath.Join(source, name), []byte(name+"\n"), 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	git(source, "add", ".")
	git(source, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "files")
	commit := git(source, "rev-parse", "HEAD")
	tree := git(source, "rev-parse", "HEAD^{tree}")
	first := git(source, "rev-parse", "HEAD:first.txt")
	second := git(source, "rev-parse", "HEAD:second.txt")
	partial := filepath.Join(t.TempDir(), "partial")
	git(source, "clone", "-q", "--filter=blob:none", "--no-checkout", "file://"+source, partial)

	const unknown = "0123456789abcdef0123456789abcdef01234567"
	ids := []string{commit, first, tree, second, unknown}
	var got []string
	for line, err := range objectInfo(ctx, partial, "%(objectname) %(objecttype)", ids) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	want := []string{commit + " commit", first + " missing", tree + " tree", second + " missing", unknown + " missing"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	// A caller that stops at the first object missing is told of no other.
	var until []string
	for line, err := range objectInfo(ctx, partial, "%(objectname) %(objecttype)", ids) {
		if err != nil {
			t.Fatal(err)
		}
		until = append(until, line)
		if line == first+" missing" {
			break
		}
	}
	if !slices.Equal(until, want[:2]) {
		t.Errorf("stopping at the first missing object: got %q, want %q", until, want[:2])
	}
}

func TestObjectInfo_NothingAsked(t *testing.T) {
	for line, err := range objectInfo(context.Background(), t.TempDir(), "%(objectname)", nil) {
		t.Errorf("got %q, %v; want nothing", line, err)
	}
}

// A repository git can't read ends the asking with git's error.
func TestObjectInfo_NotARepository(t *testing.T) {
	var failed error
	for line, err := range objectInfo(context.Background(), t.TempDir(), "%(objectname)", []string{"HEAD"}) {
		if err == nil {
			t.Errorf("got %q from a folder that is no repository", line)
		}
		failed = err
	}
	if failed == nil {
		t.Error("asking a folder that is no repository gave no error")
	}
}
