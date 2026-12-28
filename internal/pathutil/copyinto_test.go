package pathutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	must(t, err)
	t.Cleanup(func() { root.Close() })
	return root
}

func TestCopyInto(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must(t, os.MkdirAll(filepath.Join(src, "a", "b"), 0o755))
	must(t, os.WriteFile(filepath.Join(src, "a", "b", "secret"), []byte("s3cret"), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\n"), 0o755))
	must(t, os.Symlink("../run.sh", filepath.Join(src, "a", "inside")))
	must(t, os.Symlink("../../shared/env", filepath.Join(src, "a", "outside")))
	root := openRoot(t, dst)
	names := []string{"a/b/secret", "run.sh", "a/inside", "a/outside"}
	for _, name := range names {
		must(t, CopyInto(root, src, name))
	}

	data, err := os.ReadFile(filepath.Join(dst, "a", "b", "secret"))
	must(t, err)
	if string(data) != "s3cret" {
		t.Errorf("secret = %q", data)
	}
	modes := map[string]fs.FileMode{"a/b/secret": 0o600, "run.sh": 0o755}
	for name, want := range modes {
		info, err := os.Stat(filepath.Join(dst, name))
		must(t, err)
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", name, info.Mode().Perm(), want)
		}
	}
	links := map[string]string{
		"a/inside":  "../run.sh",
		"a/outside": filepath.Join(filepath.Dir(src), "shared", "env"),
	}
	for name, want := range links {
		got, err := os.Readlink(filepath.Join(dst, name))
		must(t, err)
		if got != want {
			t.Errorf("%s leads to %s, want %s", name, got, want)
		}
	}

	// A copy is its own file: writing to it leaves the original.
	must(t, os.WriteFile(filepath.Join(dst, "run.sh"), []byte("changed"), 0o755))
	original, err := os.ReadFile(filepath.Join(src, "run.sh"))
	must(t, err)
	if string(original) != "#!/bin/sh\n" {
		t.Errorf("writing to the copy changed the original to %q", original)
	}
}

func TestCopyInto_LeavesWhatIsThere(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(src, ".env"), []byte("theirs"), 0o644))
	must(t, os.WriteFile(filepath.Join(dst, ".env"), []byte("mine"), 0o644))
	err := CopyInto(openRoot(t, dst), src, ".env")
	if !errors.Is(err, fs.ErrExist) {
		t.Errorf("CopyInto over a file = %v, want ErrExist", err)
	}
	data, err := os.ReadFile(filepath.Join(dst, ".env"))
	must(t, err)
	if string(data) != "mine" {
		t.Errorf(".env = %q, overwritten", data)
	}
}

func TestCopyInto_StaysInside(t *testing.T) {
	src, dst, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	must(t, os.MkdirAll(filepath.Join(src, "conf"), 0o755))
	must(t, os.WriteFile(filepath.Join(src, "conf", ".env"), []byte("x"), 0o644))
	must(t, os.Symlink(elsewhere, filepath.Join(dst, "conf")))
	err := CopyInto(openRoot(t, dst), src, "conf/.env")
	if err == nil {
		t.Error("CopyInto followed a symlink out of the destination")
	}
	left, err := os.ReadDir(elsewhere)
	must(t, err)
	if len(left) != 0 {
		t.Errorf("%v was written outside the destination", left)
	}
}
