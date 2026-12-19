package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// landedWorld is a workspace of one agent that can grow to three, beside a
// forge where pull requests are merged.
type landedWorld struct {
	env                  *testEnv
	root, archive, forge string
	results              string // where scripts run inside an agent's run write
}

func newLandedWorld(t *testing.T, isolation string) *landedWorld {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	tmp := t.TempDir()
	w := &landedWorld{
		env:     newLocalEnv(t),
		root:    filepath.Join(tmp, "workspaces", "app"),
		archive: filepath.Join(tmp, "archive"),
		forge:   filepath.Join(tmp, "forge"),
		results: t.TempDir(),
	}
	remote := filepath.Join(tmp, "remotes", "app.git")
	gitCmd(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	gitCmd(t, tmp, "clone", "-q", remote, w.forge)
	w.commit(t, w.forge, "README.md")
	gitCmd(t, w.forge, "push", "-q", "origin", "HEAD:main")
	cfg := fmt.Sprintf(`base_dir: %s
agents:
  - name: sh
    command: "true"
backup:
  archive_dir: %s
workspace_defaults:
  root: %s
  isolation: %s
repos:
  - url: %s
workspaces:
  - name: app
    repos: [local/remotes/app]
    agents: 1
    max_agents: 3
`, w.env.baseDir, w.archive, filepath.Dir(w.root), isolation, remote)
	err := os.WriteFile(w.env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	w.run(t, "sync")
	w.run(t, "ws", "ensure")
	return w
}

func (w *landedWorld) run(t *testing.T, args ...string) string {
	t.Helper()
	out, code := w.env.run(t, args...)
	if code != 0 {
		t.Fatalf("%v exit %d:\n%s", args, code, out)
	}
	return out
}

// inRun runs script, where $G is gitstead and $R the results, inside a run
// of agent-1.
func (w *landedWorld) inRun(t *testing.T, script string) string {
	t.Helper()
	file := filepath.Join(w.results, "script.sh")
	vars := fmt.Sprintf("G=%q\nR=%q\n", w.env.bin, w.results)
	err := os.WriteFile(file, []byte(vars+script), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	out := w.run(t, "ws", "run", "app", "agent-1", "--no-check", "--no-shell", "--command", "sh "+file)
	return out
}

func (w *landedWorld) result(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(w.results, name))
	if err != nil {
		t.Fatal(err)
	}
	result := strings.TrimSpace(string(data))
	return result
}

func (w *landedWorld) commit(t *testing.T, dir, file string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", ".")
	gitCmd(t, dir, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "commit", "-qm", file)
}

// work commits twice in agent's replica, pushes that as branch and returns
// the last commit.
func (w *landedWorld) work(t *testing.T, agent, branch string) string {
	t.Helper()
	replica := filepath.Join(w.root, agent)
	w.commit(t, replica, "first-"+agent)
	w.commit(t, replica, "second-"+agent)
	gitCmd(t, replica, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	head := gitCmd(t, replica, "rev-parse", "HEAD")
	return head
}

// squash merges branch into main by squash, main having moved on, and
// deletes it.
func (w *landedWorld) squash(t *testing.T, branch string) {
	t.Helper()
	gitCmd(t, w.forge, "fetch", "-q", "origin")
	w.commit(t, w.forge, "meanwhile")
	gitCmd(t, w.forge, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "merge", "-q", "--squash", "origin/"+branch)
	gitCmd(t, w.forge, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "commit", "-qm", branch+" (#1)")
	gitCmd(t, w.forge, "push", "-q", "origin", "HEAD:main", ":refs/heads/"+branch)
}

// archived checks that one archive of agent's replica exists and has commit.
func (w *landedWorld) archived(t *testing.T, agent, commit string) {
	t.Helper()
	bundles, err := filepath.Glob(filepath.Join(w.archive, "*"+agent+"*.bundle"))
	if err != nil || len(bundles) != 1 {
		t.Fatalf("archives of %s = %v (%v), want one", agent, bundles, err)
	}
	heads := gitCmd(t, w.forge, "bundle", "list-heads", bundles[0])
	if !strings.Contains(heads, commit) {
		t.Errorf("the archive has %q, not %s's commit %s", heads, agent, commit)
	}
	id := strings.TrimSuffix(filepath.Base(bundles[0]), ".bundle")
	list := w.run(t, "archives", "ls")
	if !strings.Contains(list, id) {
		t.Errorf("gitstead archives ls doesn't list %s:\n%s", id, list)
	}
}

// TestE2E_PruneLandedWork: a subagent's branch is merged by squash and
// deleted, so no remote has its commits but main has their work. Its replica
// is pruned, unlike one whose branch was deleted without being merged, and
// the original commits are archived all the same. Neither was fetched since
// its branch was deleted: prune does that.
func TestE2E_PruneLandedWork(t *testing.T) {
	w := newLandedWorld(t, "clone")
	w.inRun(t, `"$G" ws claim --label merged && "$G" ws claim --label open`)
	work := w.work(t, "agent-2", "feature")
	w.work(t, "agent-3", "dropped")
	w.squash(t, "feature")
	gitCmd(t, w.forge, "push", "-q", "origin", ":refs/heads/dropped")

	out := w.run(t, "ws", "prune", "app", "--yes")
	if !strings.Contains(out, "keeping app/agent-3: 2 unpushed commits") {
		t.Errorf("prune should say agent-3 holds two commits:\n%s", out)
	}
	_, err := os.Stat(filepath.Join(w.root, "agent-3"))
	if err != nil {
		t.Errorf("prune removed agent-3, whose work isn't merged: %v", err)
	}
	_, err = os.Stat(filepath.Join(w.root, "agent-2"))
	if !os.IsNotExist(err) {
		t.Errorf("prune kept agent-2, whose work was squashed onto main (%v):\n%s", err, out)
	}
	w.archived(t, "agent-2", work)
}

// TestE2E_ClaimLandedWork: two subagents' branches are gone from the remote,
// one merged by squash and one not, and neither replica has been fetched
// since, so both still look pushed. A claim's own fetch tells them apart: it
// reuses the first, archiving its commits, which outlive the replica's
// release, and keeps the second for its work.
func TestE2E_ClaimLandedWork(t *testing.T) {
	w := newLandedWorld(t, "clone")
	w.inRun(t, `"$G" ws claim --label merged && "$G" ws claim --label dropped`)
	merged := w.work(t, "agent-2", "feature")
	dropped := w.work(t, "agent-3", "dropped")
	w.squash(t, "feature")
	gitCmd(t, w.forge, "push", "-q", "origin", ":refs/heads/dropped")

	w.inRun(t, `P=$("$G" ws claim --label next 2> "$R/next.err"); echo "$P" > "$R/next"
git -C "$P" rev-parse HEAD > "$R/next.head"
"$G" ws claim --label last > "$R/last" 2> "$R/last.err"; echo $? > "$R/last.code"
"$G" ws release "$P" > "$R/release" 2>&1`)
	reused := w.result(t, "next")
	if filepath.Base(reused) != "agent-2" {
		t.Fatalf("the claim took %q, want agent-2, whose work is merged:\n%s", reused, w.result(t, "next.err"))
	}
	main := gitCmd(t, w.forge, "rev-parse", "HEAD")
	head := w.result(t, "next.head")
	if head != main {
		t.Errorf("agent-2 started at %s, not main's %s", head, main)
	}
	_, err := os.Stat(filepath.Join(w.root, "agent-2"))
	if !os.IsNotExist(err) {
		t.Errorf("agent-2, released with nothing in it, should be gone (%v):\n%s", err, w.result(t, "release"))
	}
	w.archived(t, "agent-2", merged)

	refused := w.result(t, "last.err")
	if w.result(t, "last.code") == "0" || !strings.Contains(refused, "holding unfinished work (agent-3)") {
		t.Errorf("a claim took %q over agent-3's work:\n%s", w.result(t, "last"), refused)
	}
	if !strings.Contains(refused, "agent-3 has commits origin doesn't have any more; kept it for that work") {
		t.Errorf("the claim didn't say why it kept agent-3:\n%s", refused)
	}
	head = gitCmd(t, filepath.Join(w.root, "agent-3"), "rev-parse", "HEAD")
	if head != dropped {
		t.Errorf("agent-3 is at %s, want its own commit %s", head, dropped)
	}
}

// TestE2E_ClaimFetchesBeforeItRefuses: at max_agents every replica holds
// commits it knows on no remote. One's were merged since its last fetch, which
// a claim finds out before it refuses; the other's weren't, and hold it. A ref
// to a commit the replica doesn't have, which the fetch prunes, doesn't change
// that. It all happens in one run, since starting one fetches.
func TestE2E_ClaimFetchesBeforeItRefuses(t *testing.T) {
	tests := []struct{ name, isolation, damage string }{
		{"clone", "clone", ""},
		{"worktree", "worktree", ""},
		{"clone with a damaged ref", "clone", `echo 1111111111111111111111111111111111111111 > "$MERGED/.git/refs/remotes/origin/gone"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLandedWorld(t, tt.isolation)
			// The forge takes the branch itself: a push, by URL too, would leave
			// a remote-tracking branch in the replica.
			w.inRun(t, fmt.Sprintf(`set -e
FORGE=%q
commit() { git -C "$1" -c user.name=e2e -c user.email=e2e@test.local commit -qm "$2"; }
MERGED=$("$G" ws claim --label merged)
OPEN=$("$G" ws claim --label open)
for P in "$MERGED" "$OPEN"; do
  echo work > "$P/$(basename "$P").txt"
  git -C "$P" add .
  commit "$P" work
done
git -C "$FORGE" fetch -q "$MERGED" HEAD:refs/heads/feature
git -C "$FORGE" merge -q --squash feature
commit "$FORGE" "feature (#1)"
git -C "$FORGE" push -q origin HEAD:main
"$G" ws release --keep "$MERGED"
"$G" ws release --keep "$OPEN"
%s
set +e
"$G" ws claim --label next > "$R/next" 2> "$R/next.err"
"$G" ws claim --label last > "$R/last" 2> "$R/last.err"; echo $? > "$R/last.code"`, w.forge, tt.damage))
			next := w.result(t, "next")
			if filepath.Base(next) != "agent-2" {
				t.Errorf("the claim took %q, want agent-2, whose work is merged:\n%s", next, w.result(t, "next.err"))
			}
			refused := w.result(t, "last.err")
			if w.result(t, "last.code") == "0" || !strings.Contains(refused, "holding unfinished work (agent-3)") {
				t.Errorf("a claim took %q over agent-3's work:\n%s", w.result(t, "last"), refused)
			}
		})
	}
}

// TestE2E_ClaimLeavesAReplicaBeingRetired: while a claim is at work, a replica
// it could take begins to be retired. A worktree linked to that one keeps it
// there, still being retired, so the claim doesn't take it. A command git runs
// for the claim starts the retire: the one that serves its fetch, or the one
// git status asks what changed.
func TestE2E_ClaimLeavesAReplicaBeingRetired(t *testing.T) {
	const (
		onFetch  = `git -C "$(git -C "$SECOND" remote get-url gitstead)" config remote.origin.uploadpack`
		onStatus = `git -C "$SECOND" config core.fsmonitor`
	)
	tests := []struct{ name, replicas, retire, when string }{
		// Both hold commits; agent-2's are merged, which the fetch shows.
		{"as it looks for merged work", `work "$SECOND"
work "$THIRD"
git -C "$FORGE" fetch -q "$SECOND" HEAD:refs/heads/feature
git -C "$FORGE" merge -q --squash feature
commit "$FORGE" "feature (#1)"
git -C "$FORGE" push -q origin HEAD:main`, "agent-2", onFetch},
		// agent-2's branch is gone from origin, so the claim moves on to agent-3.
		{"as it readies another", `work "$SECOND"
git -C "$SECOND" push -q origin HEAD:refs/heads/dropped
git -C "$FORGE" push -q origin :refs/heads/dropped`, "agent-3", onFetch},
		// agent-2 holds a draft, so the claim looks at agent-3 next.
		{"as it inspects another", `echo draft > "$SECOND/draft.txt"`, "agent-3", onStatus},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLandedWorld(t, "clone")
			w.inRun(t, fmt.Sprintf(`set -e
FORGE=%q
RETIRE=%s
commit() { git -C "$1" -c user.name=e2e -c user.email=e2e@test.local commit -qm "$2"; }
work() {
  echo work > "$1/$(basename "$1").txt"
  git -C "$1" add .
  commit "$1" work
}
SECOND=$("$G" ws claim --label second)
THIRD=$("$G" ws claim --label third)
%s
git -C "$(dirname "$SECOND")/$RETIRE" worktree add -q --detach "$R/linked"
"$G" ws release --keep "$SECOND"
"$G" ws release --keep "$THIRD"
cat > "$R/serve" <<END
#!/bin/sh
unset \$(git rev-parse --local-env-vars)
"$G" ws retire app $RETIRE --yes > "$R/retire" 2>&1
[ \$# = 1 ] && exec git-upload-pack "\$1"
exit 1 # git status looks for itself
END
chmod +x "$R/serve"
%s "$R/serve"
set +e
"$G" ws claim --label next > "$R/next" 2> "$R/next.err"; echo $? > "$R/next.code"`, w.forge, tt.retire, tt.replicas, tt.when))
			retired := w.result(t, "retire")
			if !strings.Contains(retired, tt.retire) {
				t.Fatalf("nothing tried to retire %s:\n%s", tt.retire, retired)
			}
			refused := w.result(t, "next.err")
			if w.result(t, "next.code") == "0" || !strings.Contains(refused, "2 holding unfinished work") {
				t.Errorf("a claim took %q, though %s is being retired:\n%s\nretire:\n%s", w.result(t, "next"), tt.retire, refused, retired)
			}
		})
	}
}

// TestE2E_ReleaseKeepsWorkNoRemoteHas: a subagent's branch is deleted from
// the remote it was pushed to -- origin, or the repo its clone was made from --
// without being merged before its replica is released. The replica still looks
// pushed, but releasing it keeps it. A branch on a fork the agent added keeps
// it either way, and so does one the repo only fetched from the clone, which
// can have come without its LFS objects.
func TestE2E_ReleaseKeepsWorkNoRemoteHas(t *testing.T) {
	deleted := func(remote string) string {
		return `git push -q ` + remote + ` HEAD:refs/heads/dropped
git -C "$(git remote get-url ` + remote + `)" update-ref -d refs/heads/dropped`
	}
	tests := []struct{ name, script string }{
		{"origin", deleted("origin")},
		{"fork", deleted("fork")},
		{"gitstead", deleted("gitstead")},
		{"fetched by the repo", `git -C "$(git remote get-url gitstead)" fetch -q "$P" HEAD:refs/heads/taken`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLandedWorld(t, "clone")
			w.inRun(t, `set -e
P=$("$G" ws claim --label dropped)
cd "$P"
git init -q --bare "$R/fork.git"
git remote add fork "$R/fork.git"
echo work > work.txt
git add work.txt
git -c user.name=e2e -c user.email=e2e@test.local commit -qm work
git rev-parse HEAD > "$R/work"
`+tt.script+`
"$G" ws release "$P" > "$R/release" 2>&1`)
			replica := filepath.Join(w.root, "agent-2")
			_, err := os.Stat(replica)
			if err != nil {
				t.Fatalf("release removed the only copy of the work: %v\n%s", err, w.result(t, "release"))
			}
			head := gitCmd(t, replica, "rev-parse", "HEAD")
			if head != w.result(t, "work") {
				t.Errorf("agent-2 is at %s, want its own commit %s", head, w.result(t, "work"))
			}
		})
	}
}

// TestE2E_ClaimPassesOverAReplicaItCannotReady: a free replica has something
// wrong that lasts until someone puts it right. Claims say so and take the
// next one.
func TestE2E_ClaimPassesOverAReplicaItCannotReady(t *testing.T) {
	tests := []struct{ name, broken, said string }{
		{"a lock a crash left", `touch "$P/.git/index.lock"`, "index.lock exists"},
		{"a lock a crashed fetch left", `touch "$P/.git/packed-refs.lock"; git -C "$P" update-ref refs/remotes/origin/gone HEAD`, "packed-refs.lock"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLandedWorld(t, "clone")
			w.inRun(t, `set -e
P=$("$G" ws claim --label first)
"$G" ws release --keep "$P"
`+tt.broken+`
"$G" ws claim --label second > "$R/second" 2> "$R/second.err"`)
			said := w.result(t, "second.err")
			second := w.result(t, "second")
			if filepath.Base(second) != "agent-3" {
				t.Errorf("the claim took %q, want agent-3:\n%s", second, said)
			}
			if !strings.Contains(said, "passing over app/agent-2: ") || !strings.Contains(said, tt.said) {
				t.Errorf("the claim didn't say why it passed over agent-2:\n%s", said)
			}
		})
	}
}

// TestE2E_ClaimIgnoresOtherRemotes: a remote an agent added doesn't stop the
// next claim, gone or not, though every worktree of the repo shares it.
func TestE2E_ClaimIgnoresOtherRemotes(t *testing.T) {
	for _, isolation := range []string{"clone", "worktree"} {
		t.Run(isolation, func(t *testing.T) {
			w := newLandedWorld(t, isolation)
			w.inRun(t, `set -e
P=$("$G" ws claim --label first)
git -C "$P" remote add fork "$R/gone.git"
"$G" ws release --keep "$P"
"$G" ws claim --label second > "$R/second" 2> "$R/second.err"`)
			second := w.result(t, "second")
			if filepath.Base(second) != "agent-2" {
				t.Errorf("the claim took %q, want agent-2 again:\n%s", second, w.result(t, "second.err"))
			}
		})
	}
}

// TestE2E_ClaimStopsAtSubmodulesItCannotCheckOut: the base records a submodule
// no one can fetch, which fails every replica alike. The claim fails with the
// first rather than start the others over too.
func TestE2E_ClaimStopsAtSubmodulesItCannotCheckOut(t *testing.T) {
	w := newLandedWorld(t, "clone")
	w.inRun(t, `set -e
P=$("$G" ws claim --label first)
Q=$("$G" ws claim --label second)
"$G" ws release --keep "$P"
"$G" ws release --keep "$Q"`)
	before := gitCmd(t, filepath.Join(w.root, "agent-3"), "rev-parse", "HEAD")
	gone := filepath.Join(w.results, "gone.git")
	modules := fmt.Sprintf("[submodule \"sub\"]\n\tpath = sub\n\turl = %s\n", gone)
	err := os.WriteFile(filepath.Join(w.forge, ".gitmodules"), []byte(modules), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, w.forge, "update-index", "--add", "--cacheinfo", "160000,"+before+",sub")
	gitCmd(t, w.forge, "add", ".gitmodules")
	gitCmd(t, w.forge, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "commit", "-qm", "sub")
	gitCmd(t, w.forge, "push", "-q", "origin", "HEAD:main")

	w.inRun(t, `"$G" ws claim --label third > "$R/third" 2>&1 && echo claimed >> "$R/third"; true`)
	said := w.result(t, "third")
	if !strings.Contains(said, "not all of its submodules") || strings.Contains(said, "passing over") {
		t.Errorf("the claim should have failed for the submodules of one replica:\n%s", said)
	}
	after := gitCmd(t, filepath.Join(w.root, "agent-3"), "rev-parse", "HEAD")
	if after != before {
		t.Errorf("the failing claim started agent-3 over too: %s, was %s", after, before)
	}
}

// TestE2E_ClaimWithBaseOnAnotherRemote: a fork's workspace starts its branches
// from the upstream, which is ahead of origin. Claims take the same replica
// again, at where the upstream is by then, and archive nothing.
func TestE2E_ClaimWithBaseOnAnotherRemote(t *testing.T) {
	w := newLandedWorld(t, "worktree")
	upstream := filepath.Join(w.results, "upstream.git")
	gitCmd(t, w.forge, "init", "-q", "--bare", "-b", "main", upstream)
	ahead := func(file string) string {
		w.commit(t, w.forge, file)
		gitCmd(t, w.forge, "push", "-q", upstream, "HEAD:main")
		head := gitCmd(t, w.forge, "rev-parse", "HEAD")
		return head
	}
	ahead("upstream-1")
	gitCmd(t, filepath.Join(w.root, "agent-1"), "remote", "add", "upstream", upstream)
	gitCmd(t, filepath.Join(w.root, "agent-1"), "fetch", "-q", "upstream")
	cfg, err := os.ReadFile(w.env.configFile)
	if err != nil {
		t.Fatal(err)
	}
	based := strings.Replace(string(cfg), "  isolation: worktree\n", "  isolation: worktree\n  base_ref: upstream/main\n", 1)
	err = os.WriteFile(w.env.configFile, []byte(based), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	w.run(t, "ws", "ensure")

	for _, file := range []string{"upstream-2", "upstream-3"} {
		want := ahead(file)
		w.inRun(t, `set -e
P=$("$G" ws claim --label task 2> "$R/claim.err")
echo "$P" > "$R/claim"
git -C "$P" rev-parse HEAD > "$R/head"
"$G" ws release --keep "$P"`)
		claimed := w.result(t, "claim")
		if filepath.Base(claimed) != "agent-2" {
			t.Errorf("the claim took %q, want agent-2:\n%s", claimed, w.result(t, "claim.err"))
		}
		if w.result(t, "head") != want {
			t.Errorf("the claim starts at %s, want the upstream's %s", w.result(t, "head"), want)
		}
	}
	archives, err := os.ReadDir(w.archive)
	if err == nil && len(archives) > 0 {
		t.Errorf("claims archived %d files of the upstream's own commits", len(archives))
	}
}

// TestE2E_TrackedCloneAsACopyKeepsItsWork: a directory of checkouts adopted as
// a workspace has the tracked clone among them, so the repo that copy is made
// from is the copy. Its own branches are no second copy of its commits: prune
// keeps it, beside a linked worktree and once that is gone, and retiring it
// archives them in a bundle that needs no other repository.
func TestE2E_TrackedCloneAsACopyKeepsItsWork(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("worktree=%v", linked), func(t *testing.T) {
			tmp := t.TempDir()
			w := &landedWorld{
				env:     newLocalEnv(t),
				root:    filepath.Join(tmp, "work"),
				archive: filepath.Join(tmp, "archive"),
				forge:   filepath.Join(tmp, "forge"),
			}
			remote := filepath.Join(tmp, "app.git")
			gitCmd(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
			gitCmd(t, tmp, "clone", "-q", remote, w.forge)
			w.commit(t, w.forge, "README.md")
			gitCmd(t, w.forge, "push", "-q", "origin", "HEAD:main")
			cfg := fmt.Sprintf("base_dir: %s\nbackup:\n  archive_dir: %s\n", w.env.baseDir, w.archive)
			err := os.WriteFile(w.env.configFile, []byte(cfg), 0o600)
			if err != nil {
				t.Fatal(err)
			}
			clone := filepath.Join(w.root, "app-main")
			gitCmd(t, tmp, "clone", "-q", remote, clone)
			gitCmd(t, clone, "switch", "-qc", "feature")
			w.commit(t, clone, "only-here")
			commit := gitCmd(t, clone, "rev-parse", "HEAD")
			gitCmd(t, clone, "switch", "-q", "main")
			worktree := filepath.Join(w.root, "app-2")
			if linked {
				gitCmd(t, clone, "worktree", "add", "-q", "-b", "second", worktree)
			}
			w.run(t, "adopt", clone)
			w.run(t, "ws", "adopt", "app", w.root)

			kept := func(when string) {
				t.Helper()
				out, _ := w.env.run(t, "ws", "prune", "app", "--yes")
				if !strings.Contains(out, "keeping app/app-main: 1 unpushed commit") {
					t.Errorf("%s, prune should say app-main holds a commit:\n%s", when, out)
				}
				_, err := os.Stat(clone)
				if err != nil {
					t.Fatalf("%s, prune removed the only copy of %s: %v\n%s", when, commit, err, out)
				}
			}
			kept("at first")
			if linked {
				_, err = os.Stat(worktree)
				if err == nil {
					gitCmd(t, clone, "worktree", "remove", worktree)
				}
				kept("without the worktree")
			}

			w.run(t, "ws", "retire", "app", "app-main", "--yes")
			_, err = os.Stat(clone)
			if !os.IsNotExist(err) {
				t.Fatalf("retire kept app-main (%v)", err)
			}
			w.archived(t, "app-main", commit)
			bundles, err := filepath.Glob(filepath.Join(w.archive, "*app-main*.bundle"))
			if err != nil || len(bundles) != 1 {
				t.Fatalf("archives = %v (%v), want one", bundles, err)
			}
			restored := filepath.Join(tmp, "restored.git")
			gitCmd(t, tmp, "clone", "-q", "--mirror", bundles[0], restored)
			gitCmd(t, restored, "cat-file", "-e", commit+"^{tree}")
		})
	}
}
