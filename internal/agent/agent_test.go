package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
)

func TestProfiles_DetectedWhenNoneDeclared(t *testing.T) {
	bin := t.TempDir()
	err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\n"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	got := Profiles(&config.Config{})
	if len(got) != 1 || got[0].Name != "codex" || got[0].Resume != "codex resume --last" {
		t.Errorf("detected = %+v; want codex, the one on PATH", got)
	}
	declared := &config.Config{Agents: []config.AgentProfile{{Name: "mine", Command: "claude-wrapper"}}}
	p, err := Profile(declared, "")
	if err != nil || p.Name != "mine" {
		t.Errorf("default profile = %+v, %v; declared profiles replace detected ones", p, err)
	}
	_, err = Profile(declared, "codex")
	if err == nil {
		t.Error("an undeclared profile resolved")
	}
	t.Setenv("PATH", t.TempDir())
	_, err = Profile(&config.Config{}, "")
	if !errors.Is(err, ErrNoProfile) {
		t.Errorf("err = %v, want ErrNoProfile", err)
	}
}

func TestCommandFor(t *testing.T) {
	p := config.AgentProfile{Command: "claude", Resume: "claude --continue"}
	for _, tt := range []struct {
		ranBefore, fresh bool
		want             string
	}{
		{false, false, "claude"},
		{true, false, "claude --continue"},
		{true, true, "claude"},
	} {
		got := CommandFor(p, tt.ranBefore, tt.fresh)
		if got != tt.want {
			t.Errorf("CommandFor(ran %v, fresh %v) = %q", tt.ranBefore, tt.fresh, got)
		}
	}
	got := CommandFor(config.AgentProfile{Command: "x"}, true, false)
	if got != "x" {
		t.Errorf("without a resume command = %q", got)
	}
}

func TestLease(t *testing.T) {
	path := LeasePath(t.TempDir(), "app", "agent-1")
	_, held := Read(path)
	if held {
		t.Fatal("a lease no one took is held")
	}
	l, err := Acquire(path, Holder{PID: 42, Profile: "claude", Started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	h, held := Read(path)
	if !held || h.PID != 42 || h.Profile != "claude" {
		t.Errorf("Read = %+v, %v", h, held)
	}
	_, err = Acquire(path, Holder{PID: 43})
	if !errors.Is(err, ErrRunning) {
		t.Errorf("a second Acquire = %v, want ErrRunning", err)
	}
	l.Release()
	_, held = Read(path)
	if held {
		t.Error("a released lease is held")
	}
	l2, err := Acquire(path, Holder{PID: 44})
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	l2.Release()
	Forget(path)
	_, err = os.Stat(path)
	if !os.IsNotExist(err) {
		t.Error("Forget left the lease file")
	}
}

// TestHelperRun is not a test: run as a subprocess, it holds a lease as
// `ws run` does, optionally ignoring SIGTERM, and runs a long command.
func TestHelperRun(t *testing.T) {
	path := os.Getenv("GITSTEAD_TEST_LEASE")
	if path == "" {
		t.Skip("helper process")
	}
	l, err := Acquire(path, Holder{PID: os.Getpid(), Started: time.Now()})
	if err != nil {
		os.Exit(2)
	}
	defer l.Release()
	if os.Getenv("GITSTEAD_TEST_STUBBORN") != "" {
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Minute)
	}
	_, _ = Run(RunOptions{Dir: os.TempDir(), Command: "exec sleep 60", Shell: "/bin/sh", Lease: l})
	os.Exit(0)
}

func startHelper(t *testing.T, path string, stubborn bool) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperRun$")
	cmd.Env = append(os.Environ(), "GITSTEAD_TEST_LEASE="+path)
	if stubborn {
		cmd.Env = append(cmd.Env, "GITSTEAD_TEST_STUBBORN=1")
	}
	err := cmd.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, held := Read(path)
		if held {
			return cmd
		}
		if time.Now().After(deadline) {
			t.Fatal("the helper never took the lease")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStop(t *testing.T) {
	path := LeasePath(t.TempDir(), "app", "agent-1")
	startHelper(t, path, false)
	ended, err := Stop(context.Background(), path, 10*time.Second, false)
	if err != nil || !ended {
		t.Fatalf("Stop = %v, %v", ended, err)
	}
	ended, err = Stop(context.Background(), path, time.Second, false)
	if !ended || err != nil {
		t.Errorf("stopping what isn't running = %v, %v", ended, err)
	}
}

func TestStop_KillsWhatWontEnd(t *testing.T) {
	path := LeasePath(t.TempDir(), "app", "agent-1")
	startHelper(t, path, true)
	ended, err := Stop(context.Background(), path, 300*time.Millisecond, false)
	if ended || err != nil {
		t.Fatalf("without --kill, Stop = %v, %v; want it still running", ended, err)
	}
	ended, err = Stop(context.Background(), path, 300*time.Millisecond, true)
	if !ended || err != nil {
		t.Fatalf("with --kill, Stop = %v, %v", ended, err)
	}
}

// A status probe gives its first line, says why it gave none, and is ended
// with what it started when its context does.
func TestProbe(t *testing.T) {
	dir := t.TempDir()
	got := Probe(context.Background(), dir, `echo "fixing the parser"; echo second`, []string{"X=1"})
	if got != "fixing the parser" {
		t.Errorf("Probe = %q", got)
	}
	got = Probe(context.Background(), dir, `echo "$X in $PWD"`, []string{"X=env"})
	if !strings.HasPrefix(got, "env in ") {
		t.Errorf("Probe with env = %q", got)
	}
	got = Probe(context.Background(), dir, "exit 3", nil)
	if !strings.Contains(got, "status probe failed") {
		t.Errorf("a failing probe = %q", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	got = Probe(ctx, dir, "sleep 30 & wait", nil)
	if !strings.Contains(got, "status probe failed") {
		t.Errorf("a probe past its deadline = %q", got)
	}
	elapsed := time.Since(start)
	if elapsed > 10*time.Second {
		t.Errorf("the probe outlived its deadline by %s", elapsed)
	}
}

// TestClaim: a subagent's claim is held exactly while the run that took it
// holds its own lease, refuses other runs and claims meanwhile, and ends at
// its release or when that run ends; a new run of the same agent doesn't
// inherit it.
func TestClaim(t *testing.T) {
	dir := t.TempDir()
	parentPath, claimPath := LeasePath(dir, "app", "agent-1"), LeasePath(dir, "app", "agent-2")
	started := time.Now()
	parent, err := Acquire(parentPath, Holder{PID: 42, Started: started})
	if err != nil {
		t.Fatal(err)
	}
	ref := RunRef{Agent: "agent-1", PID: 42, Started: started}
	err = Claim(claimPath, Holder{Started: time.Now(), Parent: &ref, Label: "review"})
	if err != nil {
		t.Fatal(err)
	}
	h, held := Read(claimPath)
	if !held || !h.Claim() || h.Parent.Agent != "agent-1" || h.Label != "review" {
		t.Fatalf("Read = %+v, %v; want agent-1's claim", h, held)
	}
	_, err = Acquire(claimPath, Holder{PID: 43})
	if !errors.Is(err, ErrClaimed) {
		t.Errorf("a run on a claimed replica = %v, want ErrClaimed", err)
	}
	other := RunRef{Agent: "agent-3", PID: 44, Started: time.Now()}
	err = Claim(claimPath, Holder{Parent: &other})
	if !errors.Is(err, ErrClaimed) {
		t.Errorf("a second claim = %v, want ErrClaimed", err)
	}
	ended, err := Stop(context.Background(), claimPath, time.Second, true)
	if ended || !errors.Is(err, ErrClaimed) {
		t.Errorf("Stop on a claim = %v, %v; it must refuse rather than signal the parent", ended, err)
	}
	err = Unclaim(claimPath, &other)
	if !errors.Is(err, ErrNotClaimed) {
		t.Errorf("another run released the claim: %v", err)
	}
	earlier := RunRef{Agent: "agent-1", PID: 42, Started: started.Add(-time.Hour)}
	err = Unclaim(claimPath, &earlier)
	if !errors.Is(err, ErrNotClaimed) {
		t.Errorf("an earlier run of agent-1 released the claim: %v", err)
	}
	err = Unclaim(claimPath, &RunRef{Agent: "agent-1", PID: 42})
	if err != nil {
		t.Fatalf("Unclaim by the run, known by its pid: %v", err)
	}
	_, held = Read(claimPath)
	if held {
		t.Error("a released claim is held")
	}
	err = Unclaim(claimPath, nil)
	if !errors.Is(err, ErrNotClaimed) {
		t.Errorf("releasing again = %v, want ErrNotClaimed", err)
	}
	err = Unclaim(parentPath, nil)
	if !errors.Is(err, ErrRunning) {
		t.Errorf("releasing a run's lease = %v, want ErrRunning", err)
	}

	// The claim ends with the run that took it.
	err = Claim(claimPath, Holder{Parent: &ref})
	if err != nil {
		t.Fatal(err)
	}
	parent.Release()
	_, held = Read(claimPath)
	if held {
		t.Error("a claim outlived its run")
	}
	// A later run of the same agent is another run: the old claim stays ended.
	again, err := Acquire(parentPath, Holder{PID: 42, Started: started.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Release()
	_, held = Read(claimPath)
	if held {
		t.Error("a new run of agent-1 revived its last run's claim")
	}
	l, err := Acquire(claimPath, Holder{PID: 45})
	if err != nil {
		t.Fatalf("a run on a replica whose claim ended: %v", err)
	}
	l.Release()
	err = Claim(claimPath, Holder{Started: time.Now()})
	if err == nil {
		t.Error("a claim with no run behind it was taken")
	}
	// A claim for a run that has ended is over before it is written.
	err = Claim(claimPath, Holder{Parent: &ref})
	if !errors.Is(err, ErrRunEnded) {
		t.Errorf("a claim for an ended run = %v, want ErrRunEnded", err)
	}
	_, held = Read(claimPath)
	if held {
		t.Error("a claim for an ended run is held")
	}
}

// Forget removes only a lease no one holds, and a lease file it removed
// is never one a run holds: Acquire locks the file at the path.
func TestForget(t *testing.T) {
	dir := t.TempDir()
	parentPath, claimPath := LeasePath(dir, "app", "agent-1"), LeasePath(dir, "app", "agent-2")
	started := time.Now()
	parent, err := Acquire(parentPath, Holder{PID: 42, Started: started})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Release()
	ref := RunRef{Agent: "agent-1", PID: 42, Started: started}
	err = Claim(claimPath, Holder{Parent: &ref})
	if err != nil {
		t.Fatal(err)
	}
	Forget(parentPath)
	Forget(claimPath)
	for _, path := range []string{parentPath, claimPath} {
		_, err := os.Stat(path)
		if err != nil {
			t.Errorf("Forget removed %s, which is held: %v", path, err)
		}
	}
	err = Unclaim(claimPath, &ref)
	if err != nil {
		t.Fatal(err)
	}
	Forget(claimPath)
	_, err = os.Stat(claimPath)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Forget left a free lease: %v", err)
	}

	// An Acquire that opened the file before Forget unlinked it.
	stale, err := os.OpenFile(parentPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	parent.Release()
	Forget(parentPath)
	if isFileAt(stale, parentPath) {
		t.Fatal("an unlinked lease file passes for the one at its path")
	}
	l, err := Acquire(parentPath, Holder{PID: 46, Started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	h, held := Read(parentPath)
	if !held || h.PID != 46 {
		t.Errorf("Read = %+v, %v; want the run that acquired the new file", h, held)
	}
}

// Profiles sharing a replica each run once; nothing takes the replica
// whole while any runs, and a claim keeps them all out.
func TestAcquireShared(t *testing.T) {
	dir := t.TempDir()
	path := LeasePath(dir, "app", "agent-1")
	now := time.Now()
	claude, err := AcquireShared(path, Holder{PID: 41, Profile: "claude", Started: now})
	if err != nil {
		t.Fatal(err)
	}
	codex, err := AcquireShared(path, Holder{PID: 42, Profile: "codex", Started: now})
	if err != nil {
		t.Fatalf("a second profile beside the first: %v", err)
	}
	command, err := AcquireShared(path, Holder{PID: 43, Started: now})
	if err != nil {
		t.Fatalf("a command beside the profiles: %v", err)
	}
	_, err = AcquireShared(path, Holder{PID: 44, Profile: "claude", Started: now})
	if !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "pid 41") {
		t.Errorf("the same profile twice = %v, want ErrRunning naming pid 41", err)
	}
	_, err = Acquire(path, Holder{PID: 45, Started: now})
	if !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "claude: pid 41") || !strings.Contains(err.Error(), "codex: pid 42") {
		t.Errorf("the whole replica while profiles share it = %v, want ErrRunning naming both", err)
	}
	parent := RunRef{Agent: "agent-2", PID: 46, Started: now}
	err = Claim(path, Holder{Parent: &parent})
	if !errors.Is(err, ErrRunning) {
		t.Errorf("a claim on a shared replica = %v, want ErrRunning", err)
	}
	_, heldWhole := Read(path)
	if heldWhole {
		t.Error("the replica's own lease reads as held while only profiles share it")
	}
	held := Holders(path)
	var got []string
	for _, h := range held {
		got = append(got, fmt.Sprintf("%s/%s/%d", h.Profile, h.ProfileLease, h.PID))
	}
	want := []string{"/_command/43", "claude/claude/41", "codex/codex/42"}
	if !slices.Equal(got, want) {
		t.Errorf("Holders = %v, want %v", got, want)
	}
	lease := LeaseOf(path, held[1])
	if lease != ProfileLeasePath(path, "claude") {
		t.Errorf("LeaseOf claude's run = %s", lease)
	}

	// A claim taken by a run sharing a replica ends with that run.
	other := LeasePath(dir, "app", "agent-2")
	ref := held[1].Ref("agent-1")
	err = Claim(other, Holder{Parent: &ref, Label: "review"})
	if err != nil {
		t.Fatalf("a claim for claude's run: %v", err)
	}
	h, ok := Read(other)
	if !ok || h.Parent.ProfileLease != "claude" {
		t.Errorf("Read the claim = %+v, %v", h, ok)
	}
	claude.Release()
	_, ok = Read(other)
	if ok {
		t.Error("a claim outlived the shared run that took it")
	}

	codex.Release()
	command.Release()
	held = Holders(path)
	if len(held) != 0 {
		t.Errorf("Holders after every run ended = %v", held)
	}
	whole, err := Acquire(path, Holder{PID: 47, Profile: "claude", Started: now})
	if err != nil {
		t.Fatalf("the whole replica once its profiles ended: %v", err)
	}
	_, err = AcquireShared(path, Holder{PID: 48, Profile: "codex", Started: now})
	if !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "pid 47") {
		t.Errorf("a profile beside a run holding the replica whole = %v, want ErrRunning naming pid 47", err)
	}
	whole.Release()

	// A live claim on the replica keeps every profile out.
	runPath := LeasePath(dir, "app", "agent-3")
	run, err := Acquire(runPath, Holder{PID: 49, Started: now})
	if err != nil {
		t.Fatal(err)
	}
	defer run.Release()
	claimer := RunRef{Agent: "agent-3", PID: 49, Started: now}
	err = Claim(path, Holder{Parent: &claimer})
	if err != nil {
		t.Fatal(err)
	}
	_, err = AcquireShared(path, Holder{PID: 50, Profile: "codex", Started: now})
	if !errors.Is(err, ErrClaimed) {
		t.Errorf("a profile on a claimed replica = %v, want ErrClaimed", err)
	}
	err = Unclaim(path, &claimer)
	if err != nil {
		t.Fatal(err)
	}

	Forget(path)
	for _, p := range []string{path, ProfileLeasePath(path, "claude"), profilesDir(path)} {
		_, err := os.Stat(p)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Forget left %s: %v", p, err)
		}
	}
}
