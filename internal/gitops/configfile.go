package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ConfigEntry is one setting in a git config file.
type ConfigEntry struct{ Key, Value string }

// ConfigText is a git config file holding header (comment lines) and then
// entries in order. git writes it, so its quoting and escaping are git's, and
// reads it back, which must give entries exactly.
func ConfigText(ctx context.Context, header string, entries []ConfigEntry) (string, error) {
	tmp, err := os.CreateTemp("", "gitstead-gitconfig-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(header)
	cerr := tmp.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(tmp.Name())
	for _, e := range entries {
		_, err = Git(ctx, dir, "config", "--file", tmp.Name(), e.Key, e.Value)
		if err != nil {
			err = fmt.Errorf("setting %s: %w", e.Key, err)
			return "", err
		}
	}
	listed, err := GitOutput(ctx, dir, "config", "--file", tmp.Name(), "--list", "-z")
	if err != nil {
		return "", err
	}
	var got []ConfigEntry
	for _, item := range strings.Split(strings.TrimSuffix(string(listed), "\x00"), "\x00") {
		key, value, ok := strings.Cut(item, "\n")
		if ok {
			got = append(got, ConfigEntry{key, value})
		}
	}
	want := make([]ConfigEntry, len(entries))
	for i, e := range entries {
		want[i] = ConfigEntry{canonicalConfigKey(e.Key), e.Value}
	}
	if !slices.Equal(got, want) {
		err = fmt.Errorf("git reads back %q, not %q", got, want)
		return "", err
	}
	data, err := os.ReadFile(tmp.Name())
	written := string(data)
	return written, err
}

// canonicalConfigKey is key as git lists it: section and variable names
// lower-cased, a subsection as it is.
func canonicalConfigKey(key string) string {
	first, last := strings.Index(key, "."), strings.LastIndex(key, ".")
	if first < 0 {
		lowered := strings.ToLower(key)
		return lowered
	}
	canonical := strings.ToLower(key[:first]) + key[first:last] + strings.ToLower(key[last:])
	return canonical
}
