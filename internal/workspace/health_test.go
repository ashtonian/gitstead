package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// A copy is flagged when it falls behind what it started from, sits on
// another branch than its agent's, or is missing.
func TestHealth(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote := bareRemote(t, root, "app")
	source := filepath.Join(root, "src")
	mustGit(t, root, "clone", "-q", remote, source)
	copyPath := filepath.Join(root, "ws", "agent-1")
	err := gitops.AddWorktree(ctx, source, copyPath, "agents/ws/agent-1", "", gitops.CloneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := &workspace.Spec{Name: "ws", Isolation: config.IsolationWorktree, Replicas: []workspace.Replica{
		{Agent: "agent-1", Path: copyPath, Copies: []workspace.Copy{{Path: copyPath, Branch: "agents/ws/agent-1", Source: source}}},
		{Agent: "agent-2", Path: filepath.Join(root, "ws", "agent-2"), Copies: []workspace.Copy{{Path: filepath.Join(root, "ws", "agent-2"), Branch: "agents/ws/agent-2"}}},
	}}
	health := func() []workspace.CopyHealth {
		all := workspace.Health(ctx, spec, spec.Targets())
		return all
	}

	hs := health()
	if len(hs[0].Issues) != 0 || hs[0].State() != "clean" {
		t.Errorf("a fresh copy: %+v", hs[0])
	}
	if hs[1].State() != "missing" || len(hs[1].Issues) != 1 {
		t.Errorf("a missing copy: %+v", hs[1])
	}

	work := filepath.Join(root, "work")
	mustGit(t, root, "clone", "-q", remote, work)
	err = os.WriteFile(filepath.Join(work, "new"), []byte("x\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-qm", "new")
	mustGit(t, work, "push", "-q", "origin", "HEAD:main")
	mustGit(t, source, "fetch", "-q", "origin")
	hs = health()
	if hs[0].Behind != 1 || len(hs[0].Issues) != 0 || !slices.Equal(hs[0].Notes, []string{"behind origin/HEAD by 1"}) {
		t.Errorf("a copy behind its base, which is noted and nobody's to look at: %+v", hs[0])
	}

	mustGit(t, copyPath, "checkout", "-q", "-b", "elsewhere")
	hs = health()
	if len(hs[0].Issues) != 0 || !slices.Contains(hs[0].Notes, `on branch "elsewhere", not "agents/ws/agent-1"`) {
		t.Errorf("a copy on another branch, which is noted and nobody's to look at: %+v", hs[0])
	}
	hs = health()
	if workspace.OK(hs) {
		t.Error("OK with a copy missing and another behind")
	}
	flagged := workspace.Flagged(hs)
	remarked := workspace.Remarked(hs)
	if flagged != 1 || remarked != 2 {
		t.Errorf("%d flagged and %d remarked, want the missing copy flagged and both remarked", flagged, remarked)
	}
}

// Without origin's default branch on record, a copy is compared with the
// branch its repo's checkout tracks; a base ref that doesn't resolve is
// flagged rather than read as level.
func TestHealth_ComparesWithWhatItWasBranchedFrom(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote := bareRemote(t, root, "app")
	source := filepath.Join(root, "src")
	mustGit(t, root, "clone", "-q", remote, source)
	mustGit(t, source, "remote", "set-head", "origin", "--delete")
	mustGit(t, source, "config", "remote.origin.followRemoteHEAD", "never") // git 2.48+ fetches it back
	copyPath := filepath.Join(root, "ws", "agent-1")
	err := gitops.AddWorktree(ctx, source, copyPath, "agents/ws/agent-1", "", gitops.CloneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := &workspace.Spec{Name: "ws", Isolation: config.IsolationWorktree, Replicas: []workspace.Replica{
		{Agent: "agent-1", Path: copyPath, Copies: []workspace.Copy{{Path: copyPath, Branch: "agents/ws/agent-1", Source: source}}},
	}}

	work := filepath.Join(root, "work")
	mustGit(t, root, "clone", "-q", remote, work)
	mustGit(t, work, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "new")
	mustGit(t, work, "push", "-q", "origin", "HEAD:main")
	mustGit(t, source, "fetch", "-q", "origin")
	hs := workspace.Health(ctx, spec, spec.Targets())
	if hs[0].Behind != 1 || !slices.Contains(hs[0].Notes, "behind origin/main by 1") {
		t.Errorf("compared with the source's upstream: %+v", hs[0])
	}

	spec.BaseRef = "no-such-branch"
	hs = workspace.Health(ctx, spec, spec.Targets())
	if !strings.Contains(strings.Join(hs[0].Issues, ";"), "can't compare with no-such-branch") {
		t.Errorf("an unresolvable base ref: %+v", hs[0])
	}
}
