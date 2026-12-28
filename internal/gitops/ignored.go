package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/pathutil"
)

// IncludeFile is the file, in gitignore syntax, by which a repository names
// the ignored files a new checkout of it needs: an .env, a local config.
// Other tools that make worktrees read it too.
const IncludeFile = ".worktreeinclude"

// IgnoredRules say which of the files git ignores in a checkout are worth
// having: which a new copy is given, and which an archive keeps. Patterns are
// gitignore's, matched from the root of the repository and of each of its
// submodules. The zero value goes by IncludeFile alone, without a limit.
type IgnoredRules struct {
	// Carry are patterns besides those in the repository's IncludeFile.
	Carry []string
	// Keep are the patterns of what an archive keeps; nil for those of what
	// is carried.
	Keep *[]string
	// KeepMaxBytes is how much one archive keeps; 0 means no limit.
	KeepMaxBytes int64
}

// carried are the patterns of what a copy of the repository checked out at
// repoPath is given.
func (r IgnoredRules) carried(repoPath string) ([]byte, error) {
	patterns, err := os.ReadFile(filepath.Join(repoPath, IncludeFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	patterns = append(patterns, '\n')
	patterns = append(patterns, strings.Join(r.Carry, "\n")...)
	return patterns, nil
}

// kept are the patterns of what an archive of the repository checked out at
// repoPath keeps.
func (r IgnoredRules) kept(repoPath string) ([]byte, error) {
	if r.Keep != nil {
		patterns := []byte(strings.Join(*r.Keep, "\n"))
		return patterns, nil
	}
	patterns, err := r.carried(repoPath)
	return patterns, err
}

// IgnoredFiles are the files git ignores in a checkout and its submodules.
// They are no work of the repository's (see UniqueWork), and deleting the
// checkout deletes them.
type IgnoredFiles struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
	// Entries are where they are: each a file, or a directory git ignores
	// whole.
	Entries []IgnoredEntry `json:"entries,omitempty"`
	// Keep names, by path below the checkout, the files an archive keeps:
	// those the rules name, less those the repository it was made from has
	// alike.
	Keep []string `json:"keep,omitempty"`
	// Over names those it would keep but for the limit.
	Over []string `json:"over_limit,omitempty"`
}

// IgnoredEntry is an ignored file, or a directory git ignores whole, whose
// Path then ends in "/".
type IgnoredEntry struct {
	Path  string `json:"path"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
}

func (f IgnoredFiles) String() string {
	if f.Files == 0 {
		return "no ignored files"
	}
	text := fmt.Sprintf("%s (%s)", countIgnored(f.Files), human.Bytes(f.Bytes))
	return text
}

// Fate says which of the files deleting their checkout keeps: a clause that
// follows a sentence naming them, "" when it deletes them all.
func (f IgnoredFiles) Fate() string {
	var parts []string
	if len(f.Keep) > 0 {
		parts = append(parts, fmt.Sprintf("%d kept in its archive", len(f.Keep)))
	}
	if len(f.Over) > 0 {
		const named = 3
		names := strings.Join(f.Over[:min(named, len(f.Over))], ", ")
		if len(f.Over) > named {
			names += fmt.Sprintf(" and %d more", len(f.Over)-named)
		}
		parts = append(parts, fmt.Sprintf("%d over ignored_files.keep_max_mb not kept: %s", len(f.Over), names))
	}
	if len(parts) == 0 {
		return ""
	}
	fate := "; " + strings.Join(parts, "; ")
	return fate
}

func countIgnored(n int) string {
	if n == 1 {
		return "1 ignored file"
	}
	counted := fmt.Sprintf("%d ignored files", n)
	return counted
}

// InspectIgnored lists the ignored files of the checkout at repoPath and of
// its submodules, and which of them rules has an archive keep. base is the
// repository it was made from, or "": a file base has alike, at the same
// path, needs no keeping.
func InspectIgnored(ctx context.Context, repoPath, base string, rules IgnoredRules) (IgnoredFiles, error) {
	var found IgnoredFiles
	repos, err := withSubmodules(ctx, repoPath)
	if err != nil {
		return found, err
	}
	for _, sub := range repos {
		entries, err := ignoredEntries(ctx, repoPath, sub)
		if err != nil {
			return found, err
		}
		for _, e := range entries {
			found.Files += e.Files
			found.Bytes += e.Bytes
		}
		found.Entries = append(found.Entries, entries...)
	}
	if found.Files == 0 {
		return found, nil
	}
	found.Keep, found.Over, err = chooseIgnored(ctx, repoPath, base, repos, rules)
	return found, err
}

// ignoredToKeep lists the ignored files of the checkout at repoPath and its
// submodules that rules has an archive keep; see InspectIgnored.
func ignoredToKeep(ctx context.Context, repoPath, base string, rules IgnoredRules) ([]string, error) {
	repos, err := withSubmodules(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	keep, _, err := chooseIgnored(ctx, repoPath, base, repos, rules)
	return keep, err
}

// chooseIgnored splits the ignored files that rules names, in the
// repositories at repos below repoPath, into those an archive keeps and those
// over its limit.
func chooseIgnored(ctx context.Context, repoPath, base string, repos []string, rules IgnoredRules) (keep, over []string, err error) {
	var candidates []sizedFile
	for _, sub := range repos {
		files, err := keepable(ctx, repoPath, base, sub, rules)
		if err != nil {
			return nil, nil, err
		}
		candidates = append(candidates, files...)
	}
	keep, over = withinLimit(candidates, rules.KeepMaxBytes)
	return keep, over, nil
}

// withSubmodules lists the repositories checked out at and below repoPath, by
// path below it: "." for its own, then its submodules'.
func withSubmodules(ctx context.Context, repoPath string) ([]string, error) {
	subs, err := Submodules(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	all := append([]string{"."}, subs...)
	return all, nil
}

// ignoredEntries lists what git ignores in the repository at sub below
// repoPath, a directory it ignores whole as one entry.
func ignoredEntries(ctx context.Context, repoPath, sub string) ([]IgnoredEntry, error) {
	dir := filepath.Join(repoPath, sub)
	out, err := GitOutput(ctx, dir, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		err = fmt.Errorf("listing the ignored files of %s: %w", dir, err)
		return nil, err
	}
	names := splitNul(out)
	slices.Sort(names)
	var entries []IgnoredEntry
	for i, name := range names {
		// A directory that isn't ignored itself is listed too when all it
		// holds is, besides what it holds, which sorts right after it.
		listedWithin := i+1 < len(names) && strings.HasSuffix(name, "/") && strings.HasPrefix(names[i+1], name)
		if listedWithin {
			continue
		}
		files, size, err := countFiles(ctx, filepath.Join(dir, name))
		if err != nil {
			err = fmt.Errorf("reading ignored files: %w", err)
			return nil, err
		}
		if files == 0 {
			continue
		}
		path := filepath.Join(sub, name)
		if strings.HasSuffix(name, "/") {
			path += "/"
		}
		entries = append(entries, IgnoredEntry{Path: path, Files: files, Bytes: size})
	}
	return entries, nil
}

// countFiles counts the files at path, a file or a directory, and their
// bytes. What goes meanwhile, or can't be read, isn't counted.
func countFiles(ctx context.Context, path string) (files int, size int64, err error) {
	err = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		stopped := ctx.Err()
		if stopped != nil {
			return stopped
		}
		if err != nil || d.IsDir() {
			return nil
		}
		files++
		info, err := d.Info()
		if err == nil && info.Mode().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	return files, size, err
}

// sizedFile is a file by its path below a checkout.
type sizedFile struct {
	path string
	size int64
}

// keepable lists the ignored files, of the repository at sub below repoPath,
// that rules has an archive keep and base doesn't have alike.
func keepable(ctx context.Context, repoPath, base, sub string, rules IgnoredRules) ([]sizedFile, error) {
	dir := filepath.Join(repoPath, sub)
	patterns, err := rules.kept(dir)
	if err != nil {
		return nil, err
	}
	named, err := untrackedMatching(ctx, dir, patterns)
	if err != nil {
		return nil, err
	}
	names, err := onlyIgnored(ctx, dir, named)
	if err != nil {
		return nil, err
	}
	var files []sizedFile
	for _, name := range names {
		path := filepath.Join(sub, name)
		info, err := os.Lstat(filepath.Join(repoPath, path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !copyable(info) {
			continue
		}
		if base != "" {
			same, err := sameFile(filepath.Join(repoPath, path), filepath.Join(base, path))
			if err != nil {
				return nil, err
			}
			if same {
				continue
			}
		}
		files = append(files, sizedFile{path: path, size: info.Size()})
	}
	return files, nil
}

// copyable reports whether a file can be kept or carried: sockets and pipes
// belong to running processes.
func copyable(info fs.FileInfo) bool {
	kind := info.Mode().Type()
	can := kind == 0 || kind == fs.ModeSymlink
	return can
}

// withinLimit splits files into those that fit limit bytes together, the
// smallest first, so a large one doesn't crowd out a config, and the rest. A
// limit of 0 fits all.
func withinLimit(files []sizedFile, limit int64) (keep, over []string) {
	slices.SortFunc(files, func(a, b sizedFile) int {
		order := cmp.Or(cmp.Compare(a.size, b.size), cmp.Compare(a.path, b.path))
		return order
	})
	var total int64
	for _, f := range files {
		if limit > 0 && total+f.size > limit {
			over = append(over, f.path)
			continue
		}
		total += f.size
		keep = append(keep, f.path)
	}
	slices.Sort(keep)
	slices.Sort(over)
	return keep, over
}

// sameFile reports whether a and b, files or symlinks, hold the same.
func sameFile(a, b string) (bool, error) {
	infoA, err := os.Lstat(a)
	if err != nil {
		return false, err
	}
	infoB, err := os.Lstat(b)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if infoA.Mode().Type() != infoB.Mode().Type() {
		return false, nil
	}
	if infoA.Mode()&fs.ModeSymlink != 0 {
		targetA, errA := os.Readlink(a)
		targetB, errB := os.Readlink(b)
		err = errors.Join(errA, errB)
		same := err == nil && targetA == targetB
		return same, err
	}
	if infoA.Size() != infoB.Size() {
		return false, nil
	}
	same, err := sameContent(a, b)
	return same, err
}

func sameContent(a, b string) (bool, error) {
	fileA, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer fileA.Close()
	fileB, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer fileB.Close()
	const chunk = 64 << 10
	bufA, bufB := make([]byte, chunk), make([]byte, chunk)
	for {
		nA, errA := io.ReadFull(fileA, bufA)
		nB, errB := io.ReadFull(fileB, bufB)
		if !bytes.Equal(bufA[:nA], bufB[:nB]) {
			return false, nil
		}
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		if endA && endB {
			return true, nil
		}
		err = errors.Join(errA, errB)
		if err != nil {
			return false, err
		}
	}
}

// untrackedMatching lists the files of the repository at repoPath, submodules
// aside, that git doesn't track there and patterns, gitignore's, name.
func untrackedMatching(ctx context.Context, repoPath string, patterns []byte) ([]string, error) {
	if len(bytes.TrimSpace(patterns)) == 0 {
		return nil, nil
	}
	file, err := os.CreateTemp("", "gitstead-patterns-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(patterns)
	closeErr := file.Close()
	err = errors.Join(writeErr, closeErr)
	if err != nil {
		return nil, err
	}
	out, err := GitOutput(ctx, repoPath, "ls-files", "-z", "--others", "--ignored", "--exclude-from="+file.Name())
	if err != nil {
		err = fmt.Errorf("matching the untracked files of %s: %w", repoPath, err)
		return nil, err
	}
	named := splitNul(out)
	// A nested repository is listed as its directory; it is a repository of
	// its own, not a file of this one's.
	named = slices.DeleteFunc(named, func(name string) bool {
		nested := strings.HasSuffix(name, "/")
		return nested
	})
	return named, nil
}

// onlyIgnored returns those of names, paths below the repository at repoPath
// that needn't exist, that git ignores there. A tracked file isn't ignored,
// whatever patterns match it.
func onlyIgnored(ctx context.Context, repoPath string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	stdin := strings.Join(names, "\x00") + "\x00"
	args := []string{"check-ignore", "-z", "--stdin"}
	cmd := gitCommand(ctx, repoPath, nil, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := runGit(cmd, args)
	const noneIgnored = 1
	if err != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == noneIgnored {
		return nil, nil
	}
	if err != nil {
		err = fmt.Errorf("asking git what it ignores in %s: %w", repoPath, err)
		return nil, err
	}
	ignored := splitNul(out)
	return ignored, nil
}

func splitNul(out []byte) []string {
	text := strings.TrimSuffix(string(out), "\x00")
	if text == "" {
		return nil
	}
	names := strings.Split(text, "\x00")
	return names
}

// CarryError reports ignored files a copy, made otherwise, couldn't be given
// from the repository it is made from.
type CarryError struct {
	Path string // the copy
	Err  error
}

func (e *CarryError) Error() string {
	text := fmt.Sprintf("carrying ignored files into %s: %v", e.Path, e.Err)
	return text
}

func (e *CarryError) Unwrap() error { return e.Err }

// CarryIgnored gives the copy at dest, checked out from the repository at
// source, the ignored files rules has it carry, as they are in source's
// checkout, and returns them by path below it. What the copy has already is
// left as it is. Only files git ignores in the copy are carried: any other
// would show as a change nobody made. Whether source ignores them doesn't
// matter: its checkout is often of an older commit, with older rules, than the
// copy's. A submodule's come from the same submodule checked out in source. An
// error is a *CarryError.
func CarryIgnored(ctx context.Context, source, dest string, rules IgnoredRules) ([]string, error) {
	repos, err := withSubmodules(ctx, dest)
	if err != nil {
		err = &CarryError{Path: dest, Err: err}
		return nil, err
	}
	var carried []string
	for _, sub := range repos {
		from := filepath.Join(source, sub)
		if !HasGitDir(from) {
			continue
		}
		names, err := carryInto(ctx, from, filepath.Join(dest, sub), rules)
		for _, name := range names {
			carried = append(carried, filepath.Join(sub, name))
		}
		if err != nil {
			err = &CarryError{Path: dest, Err: err}
			return carried, err
		}
	}
	return carried, nil
}

func carryInto(ctx context.Context, source, dest string, rules IgnoredRules) ([]string, error) {
	patterns, err := rules.carried(dest)
	if err != nil {
		return nil, err
	}
	names, err := untrackedMatching(ctx, source, patterns)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	names = slices.DeleteFunc(names, func(name string) bool {
		taken := hasPath(root, name)
		return taken
	})
	names, err = onlyIgnored(ctx, dest, names)
	if err != nil {
		return nil, err
	}
	var carried []string
	for _, name := range names {
		err = ctx.Err()
		if err != nil {
			return carried, err
		}
		info, err := os.Lstat(filepath.Join(source, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return carried, err
		}
		if !copyable(info) {
			continue
		}
		err = pathutil.CopyInto(root, source, name)
		if err != nil {
			return carried, err
		}
		carried = append(carried, name)
	}
	return carried, nil
}

// hasPath reports whether root has something at name, or something other than
// a directory above it, such as a symlink, which leaves name no place there.
func hasPath(root *os.Root, name string) bool {
	above := ""
	parts := strings.Split(filepath.ToSlash(name), "/")
	for _, part := range parts {
		above = filepath.Join(above, part)
		info, err := root.Lstat(above)
		if errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if err != nil || !info.IsDir() {
			return true
		}
	}
	return true
}

// cleanIgnored deletes what git ignores in the checkout at repoPath and its
// submodules. A repository nested in an ignored directory, such as a linked
// worktree, is left: it may hold work.
func cleanIgnored(ctx context.Context, repoPath string) error {
	repos, err := withSubmodules(ctx, repoPath)
	if err != nil {
		return err
	}
	for _, sub := range repos {
		dir := filepath.Join(repoPath, sub)
		_, err = Git(ctx, dir, "clean", "--quiet", "-d", "-X", "--force")
		if err != nil {
			err = fmt.Errorf("deleting the ignored files of %s: %w", dir, err)
			return err
		}
	}
	return nil
}

// keepIgnored copies the files at names below src to the same names below dst,
// a new directory only the user can read, durably.
func keepIgnored(ctx context.Context, src, dst string, names []string) error {
	err := os.Mkdir(dst, 0o700)
	if err != nil {
		return err
	}
	err = copyIgnored(ctx, src, dst, names)
	if err != nil {
		return err
	}
	err = pathutil.SyncTree(dst)
	return err
}

// restoreIgnored puts the ignored files an archive keeps at kept back in dest,
// at their paths there.
func restoreIgnored(ctx context.Context, kept, dest string) error {
	names, err := filesBelow(kept)
	if err != nil {
		return err
	}
	err = copyIgnored(ctx, kept, dest, names)
	return err
}

// splitBelow splits paths into those below dir, made relative to it, and the
// rest.
func splitBelow(paths []string, dir string) (below, rest []string) {
	for _, path := range paths {
		name, inside := strings.CutPrefix(path, dir+"/")
		if inside {
			below = append(below, name)
			continue
		}
		rest = append(rest, path)
	}
	return below, rest
}

// copyIgnored copies the files at names below src to the same names below
// dst, an existing directory.
func copyIgnored(ctx context.Context, src, dst string, names []string) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, name := range names {
		err = ctx.Err()
		if err != nil {
			return err
		}
		err = pathutil.CopyInto(root, src, name)
		if err != nil {
			return err
		}
	}
	return nil
}

// filesBelow lists the files below dir, by path below it.
func filesBelow(dir string) ([]string, error) {
	var names []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		names = append(names, name)
		return nil
	})
	return names, err
}
