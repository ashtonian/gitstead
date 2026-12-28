package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// printIgnored says, before copies are removed, which ignored files go with
// each: how many and how large, and with names, where they are. With discard
// none is kept in an archive.
func printIgnored(ctx context.Context, out io.Writer, spec *workspace.Spec, copies []workspace.Located, discard, names bool) {
	for i, in := range archives.InspectCopies(ctx, spec, copies) {
		label := copies[i].Label(spec)
		if in.Err != nil {
			fmt.Fprintf(out, "  %s: its ignored files can't be listed: %v\n", label, in.Err)
			continue
		}
		if in.Found.Files == 0 {
			continue
		}
		if discard {
			in.Found.Keep, in.Found.Over = nil, nil
		}
		printGoing(out, label, in.Found)
		if names {
			printIgnoredNames(out, in.Found)
		}
	}
}

func printIgnoredNames(out io.Writer, found gitops.IgnoredFiles) {
	for _, e := range found.Entries {
		size := human.Bytes(e.Bytes)
		if strings.HasSuffix(e.Path, "/") {
			files := "files"
			if e.Files == 1 {
				files = "file"
			}
			size = fmt.Sprintf("%d %s, %s", e.Files, files, size)
		}
		fmt.Fprintf(out, "      %s (%s)\n", e.Path, size)
	}
	if len(found.Keep) > 0 {
		fmt.Fprintf(out, "    kept in its archive: %s\n", strings.Join(found.Keep, ", "))
	}
	if len(found.Over) > 0 {
		fmt.Fprintf(out, "    over ignored_files.keep_max_mb, not kept: %s\n", strings.Join(found.Over, ", "))
	}
}

// wouldRemove describes, for --dry-run, the copies a command would remove,
// and prints the ignored files each holds.
func wouldRemove(ctx context.Context, out io.Writer, spec *workspace.Spec, copies []workspace.Located, discard bool) []copyRefJSON {
	refs := []copyRefJSON{}
	for i, in := range archives.InspectCopies(ctx, spec, copies) {
		l := copies[i]
		label := l.Label(spec)
		fmt.Fprintf(out, "  would remove %s\n", label)
		ref := copyRefJSON{Copy: label, Path: l.Path}
		switch {
		case in.Err != nil:
			fmt.Fprintf(out, "    its ignored files can't be listed, which would keep it: %v\n", in.Err)
		case in.Found.Files > 0:
			if discard {
				in.Found.Keep, in.Found.Over = nil, nil
			}
			ref.Ignored = &in.Found
			fmt.Fprintf(out, "    with %s:\n", in.Found)
			printIgnoredNames(out, in.Found)
		}
		refs = append(refs, ref)
	}
	return refs
}

// reportIgnoredDeleted says on stderr which ignored files went with the
// copies a claim, a release or a sync retired, where no one was asked.
func reportIgnoredDeleted(rt *Runtime, spec *workspace.Spec, r workspace.Retired) {
	if rt.Quiet {
		return
	}
	for _, l := range r.Removed {
		found, held := r.Ignored[l.Path]
		if held {
			fmt.Fprintf(rt.Err, "gitstead: removing %s deleted %s%s\n", l.Label(spec), found, found.Fate())
		}
	}
}

// printReposIgnored says, before the clones of the repos keys name are
// deleted, which ignored files go with each.
func printReposIgnored(ctx context.Context, out io.Writer, service *archives.Service, st *state.State, keys []string) {
	for _, key := range keys {
		found, err := service.InspectRepo(ctx, key, st.Repos[key].LocalPath)
		if err != nil {
			fmt.Fprintf(out, "  %s: its ignored files can't be listed: %v\n", key, err)
			continue
		}
		if found.Files > 0 {
			printGoing(out, key, found)
		}
	}
}

func printGoing(out io.Writer, label string, found gitops.IgnoredFiles) {
	fmt.Fprintf(out, "  %s holds %s, which go with it%s\n", label, found, found.Fate())
}
