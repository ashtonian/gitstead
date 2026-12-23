package workspace_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Copies are inspected several at a time, and each result stays where its
// copy is in what was asked for.
func TestHealth_SeveralAtOnceKeepTheirOrder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote := bareRemote(t, root, "app")
	source := filepath.Join(root, "src")
	mustGit(t, root, "clone", "-q", remote, source)

	spec := &workspace.Spec{Name: "ws", Isolation: config.IsolationWorktree, Concurrency: 4}
	const copies = 9
	for i := range copies {
		agent := fmt.Sprintf("agent-%d", i+1)
		path := filepath.Join(root, "ws", agent)
		branch := "agents/ws/" + agent
		// Every third copy is never created.
		if i%3 != 2 {
			err := gitops.AddWorktree(ctx, source, path, branch, "", gitops.CloneOptions{})
			if err != nil {
				t.Fatal(err)
			}
		}
		// Each copy that exists is ahead of its base by its own number of commits.
		for n := range i {
			if i%3 == 2 {
				break
			}
			mustGit(t, path, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("commit %d", n))
		}
		replica := workspace.Replica{Agent: agent, Path: path, Copies: []workspace.Copy{{Path: path, Branch: branch, Source: source}}}
		spec.Replicas = append(spec.Replicas, replica)
	}
	targets := spec.Targets()

	hs := workspace.Health(ctx, spec, targets)

	if len(hs) != copies {
		t.Fatalf("got %d results for %d copies", len(hs), copies)
	}
	for i, h := range hs {
		if h.Path != targets[i].Path {
			t.Errorf("result %d is of %s, want %s", i, h.Path, targets[i].Path)
		}
		if i%3 == 2 {
			if h.State() != "missing" {
				t.Errorf("copy %d was never created: %+v", i, h)
			}
			continue
		}
		if h.Branch != targets[i].Branch || h.Ahead != i || h.Behind != 0 {
			t.Errorf("copy %d: branch %q ahead %d behind %d, want %q ahead %d", i, h.Branch, h.Ahead, h.Behind, targets[i].Branch, i)
		}
	}
}

// A branch with an upstream is counted against it, by the same look that
// reads the copy's changes.
func TestHealth_CountsAgainstTheUpstream(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote := bareRemote(t, root, "app")
	copyPath := filepath.Join(root, "ws", "agent-1")
	mustGit(t, root, "clone", "-q", remote, copyPath)
	mustGit(t, copyPath, "checkout", "-q", "-b", "feature")
	mustGit(t, copyPath, "push", "-q", "-u", "origin", "feature")
	mustGit(t, copyPath, "commit", "-q", "--allow-empty", "-m", "mine")
	mustGit(t, copyPath, "commit", "-q", "--allow-empty", "-m", "mine too")

	other := filepath.Join(root, "other")
	mustGit(t, root, "clone", "-q", "-b", "feature", remote, other)
	mustGit(t, other, "commit", "-q", "--allow-empty", "-m", "theirs")
	mustGit(t, other, "push", "-q", "origin", "feature")
	mustGit(t, copyPath, "fetch", "-q", "origin")

	spec := &workspace.Spec{Name: "ws", Isolation: config.IsolationClone, Replicas: []workspace.Replica{
		{Agent: "agent-1", Path: copyPath, Copies: []workspace.Copy{{Path: copyPath, Branch: "feature"}}},
	}}

	hs := workspace.Health(ctx, spec, spec.Targets())

	h := hs[0]
	if h.Upstream != "origin/feature" || h.Ahead != 2 || h.Behind != 1 {
		t.Errorf("upstream %q ahead %d behind %d, want origin/feature ahead 2 behind 1", h.Upstream, h.Ahead, h.Behind)
	}
	if len(h.Issues) != 1 || h.Issues[0] != "behind origin/feature by 1" {
		t.Errorf("issues %q, want the one saying it is behind origin/feature by 1", h.Issues)
	}
}
