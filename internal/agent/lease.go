package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// ErrRunning reports an agent whose lease another run holds.
var ErrRunning = errors.New("the agent is already running")

// ErrClaimed reports a replica claimed for a running agent's subagent.
var ErrClaimed = errors.New("the replica is claimed for a subagent")

// ErrNotClaimed reports a release of a replica no subagent claim holds.
var ErrNotClaimed = errors.New("the replica isn't claimed for a subagent")

// ErrRunEnded reports a claim for a run that has ended: a claim lasts only
// as long as its run.
var ErrRunEnded = errors.New("the run the claim is for has ended")

// Holder is what a lease file says about the run, or the claim, holding it.
type Holder struct {
	PID     int    `json:"pid"`
	Profile string `json:"profile,omitempty"`
	// ProfileLease is, for a run sharing its replica with other profiles'
	// runs (AcquireShared), the profile lease it holds (ProfileKey); ""
	// for a run holding the replica whole.
	ProfileLease string `json:"profile_lease,omitempty"`
	Command      string `json:"command,omitempty"`
	Launcher     string `json:"launcher,omitempty"`
	Session      string `json:"session,omitempty"`
	// Socket is the tmux server a tmux run's pane is on.
	Socket  string    `json:"socket,omitempty"`
	Started time.Time `json:"started"`
	// Parent is, for a replica claimed for a subagent, the run that claimed
	// it; nil for a run's own lease. Such a claim holds no lock: it lasts
	// for as long as that run holds its own lease, or until it is released.
	Parent *RunRef `json:"parent,omitempty"`
	// Label is what a claim was taken for, such as the name an agent gave
	// its subagent's worktree.
	Label string `json:"label,omitempty"`
}

// RunRef identifies one run of an agent: a new run of the same agent is
// another run.
type RunRef struct {
	Agent string `json:"agent"`
	// ProfileLease is the profile lease the run holds when it shares its
	// replica (Holder.ProfileLease); "" when it holds the replica whole.
	ProfileLease string    `json:"profile_lease,omitempty"`
	PID          int       `json:"pid"`
	Started      time.Time `json:"started"`
}

// RunGone reports whether the process that took the lease h describes has
// exited. For a lease that is still held, that is a run killed outright
// while the agent it started lives on, holding the lease it inherited. A
// pid that was given to another process since reads as alive, so this is
// for telling a person, not for deciding whom to signal.
func (h Holder) RunGone() bool {
	if h.Claim() || h.PID <= 0 {
		return false
	}
	err := syscall.Kill(h.PID, 0)
	gone := errors.Is(err, syscall.ESRCH)
	return gone
}

// Claim reports whether h is a subagent's claim rather than a run's lease.
func (h Holder) Claim() bool {
	claimed := h.Parent != nil
	return claimed
}

// Ref is the run h is, as agent's: what a claim it takes records.
func (h Holder) Ref(agent string) RunRef {
	ref := RunRef{Agent: agent, ProfileLease: h.ProfileLease, PID: h.PID, Started: h.Started}
	return ref
}

// leaseIn is where run's own lease is in runsDir, a workspace's.
func (r RunRef) leaseIn(runsDir string) string {
	if r.ProfileLease != "" {
		profile := filepath.Join(runsDir, r.Agent, r.ProfileLease+".lease")
		return profile
	}
	whole := filepath.Join(runsDir, r.Agent+".lease")
	return whole
}

// Is reports whether r is the run other names. A zero other.Started
// matches any start: a run known only by its agent and pid.
func (r RunRef) Is(other RunRef) bool {
	if r.Agent != other.Agent || r.PID != other.PID {
		return false
	}
	same := other.Started.IsZero() || r.Started.Equal(other.Started)
	return same
}

// Lease is an agent's claim on its replica while it runs: an exclusive
// flock on a file under the state directory. The lock belongs to the open
// file, which the run hands to the agent it starts (Files), so the kernel
// releases it only once the run and everything it started have exited,
// however they exit: a held lease always means something of the run is
// alive, though the run's own process may be gone (Holder.RunGone). A
// subagent's claim is the same file holding a Holder whose Parent names a
// run: held while that run's own lease is.
//
// Runs of different profiles can share a replica (AcquireShared): each
// holds a shared flock on the replica's lease, so nothing takes the replica
// whole while they run, and an exclusive one on its profile's lease, so the
// same profile runs there once.
type Lease struct {
	f *os.File
	// shared is the replica's lease, which a run sharing the replica holds
	// a shared lock on; nil for a run holding it whole.
	shared *os.File
}

// LeasePath is where the lease of an agent in a workspace lives, under dir
// (the state file's directory).
func LeasePath(dir, workspace, agent string) string {
	path := filepath.Join(dir, "runs", workspace, agent+".lease")
	return path
}

// commandKey is the profile lease of a run of a command rather than a
// profile: no profile's name starts with '_'.
const commandKey = "_command"

// ProfileKey names profile's lease in a shared replica: the profile's name,
// or for a run of a command rather than a profile, a name no profile has.
func ProfileKey(profile string) string {
	if profile == "" {
		return commandKey
	}
	return profile
}

// ProfileLeasePath is where the lease of a profile's run lives in a replica
// whose lease is at path and whose profiles share it.
func ProfileLeasePath(path, profile string) string {
	own := filepath.Join(profilesDir(path), ProfileKey(profile)+".lease")
	return own
}

// profilesDir holds the profile leases of the replica whose lease is at
// path.
func profilesDir(path string) string {
	dir := strings.TrimSuffix(path, ".lease")
	return dir
}

// profileLeases lists the profile leases of the replica whose lease is at
// path, sorted.
func profileLeases(path string) []string {
	paths, _ := filepath.Glob(filepath.Join(profilesDir(path), "*.lease"))
	slices.Sort(paths)
	return paths
}

// LeaseOf is the lease h holds of the replica whose lease is at path: that
// one, or its profile's when h shares the replica.
func LeaseOf(path string, h Holder) string {
	if h.ProfileLease != "" {
		own := filepath.Join(profilesDir(path), h.ProfileLease+".lease")
		return own
	}
	return path
}

// Acquire takes the lease at path for holder, holding the replica whole,
// without waiting. It returns ErrRunning, with what the leases say of the
// runs holding it, when other runs do, and ErrClaimed when a live run
// claimed it for a subagent.
func Acquire(path string, holder Holder) (*Lease, error) {
	f, err := lockFile(path, syscall.LOCK_EX)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = runningErr(path)
			return nil, err
		}
		err = fmt.Errorf("locking %s: %w", path, err)
		return nil, err
	}
	err = claimedErr(f, path)
	if err != nil {
		f.Close()
		return nil, err
	}
	err = write(f, holder)
	if err != nil {
		f.Close()
		err = fmt.Errorf("writing %s: %w", path, err)
		return nil, err
	}
	lease := &Lease{f: f}
	return lease, nil
}

// AcquireShared takes, for holder, a run of its profile in the replica
// whose lease is at path, beside other profiles' runs: without waiting, a
// shared lock on the replica's lease and the profile's own lease
// (ProfileLeasePath). It returns ErrRunning when a run holds the replica
// whole or the profile already runs there, and ErrClaimed when a live run
// claimed the replica for a subagent: a claim is the subagent's alone.
func AcquireShared(path string, holder Holder) (*Lease, error) {
	own := ProfileLeasePath(path, holder.Profile)
	replica, err := lockFile(path, syscall.LOCK_SH)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = runningErr(path)
			return nil, err
		}
		err = fmt.Errorf("locking %s: %w", path, err)
		return nil, err
	}
	err = claimedErr(replica, path)
	if err != nil {
		replica.Close()
		return nil, err
	}
	f, err := lockFile(own, syscall.LOCK_EX)
	if err != nil {
		replica.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = runningErr(own)
			return nil, err
		}
		err = fmt.Errorf("locking %s: %w", own, err)
		return nil, err
	}
	holder.ProfileLease = ProfileKey(holder.Profile)
	err = write(f, holder)
	if err != nil {
		f.Close()
		replica.Close()
		err = fmt.Errorf("writing %s: %w", own, err)
		return nil, err
	}
	lease := &Lease{f: f, shared: replica}
	return lease, nil
}

// claimedErr is ErrClaimed when the replica lease f, at path, records a
// claim whose run is live; nil otherwise. f must be locked.
func claimedErr(f *os.File, path string) error {
	current, recorded := decode(f)
	if !recorded || !current.Claim() || !runHolds(path, *current.Parent) {
		return nil
	}
	err := fmt.Errorf("%w of %s since %s", ErrClaimed, current.Parent.Agent, current.Started.Local().Format(time.DateTime))
	return err
}

// runningErr is ErrRunning, with what the leases say of the runs holding
// the lease at path: the replica's, or a profile's.
func runningErr(path string) error {
	held := Holders(path)
	if len(held) == 0 {
		h, ok := Read(path)
		if ok {
			held = []Holder{h}
		}
	}
	if len(held) == 0 {
		return ErrRunning
	}
	runs := make([]string, 0, len(held))
	for _, h := range held {
		run := fmt.Sprintf("pid %d, since %s", h.PID, h.Started.Local().Format(time.DateTime))
		if h.Profile != "" {
			run = h.Profile + ": " + run
		}
		runs = append(runs, run)
	}
	err := fmt.Errorf("%w (%s)", ErrRunning, strings.Join(runs, "; "))
	return err
}

// Holders lists what holds the replica whose lease is at path: the run or
// subagent's claim holding it whole, else each profile's run sharing it,
// by profile.
func Holders(path string) []Holder {
	whole, held := Read(path)
	if held {
		alone := []Holder{whole}
		return alone
	}
	var out []Holder
	for _, p := range profileLeases(path) {
		h, shared := Read(p)
		if shared {
			out = append(out, h)
		}
	}
	return out
}

// Claim takes the lease at path for a subagent of the run holder.Parent
// names, as Acquire takes it, and leaves it held on that run's behalf. It
// returns ErrRunEnded, holding nothing, when that run has already ended:
// such a claim would be over as it was written.
func Claim(path string, holder Holder) error {
	if holder.Parent == nil {
		err := errors.New("a claim needs the run it is taken for")
		return err
	}
	lease, err := Acquire(path, holder)
	if err != nil {
		return err
	}
	// Checked under the lock, so no one takes the replica between the
	// check and the claim.
	if !runHolds(path, *holder.Parent) {
		lease.Release()
		return ErrRunEnded
	}
	// Unlocked, not released: what the file says keeps it held.
	err = lease.f.Close()
	lease.f = nil
	return err
}

// Unclaim releases the subagent's claim at path. With of, only a claim
// that run took (RunRef.Is): never one another run took after it. It
// returns ErrNotClaimed when no such claim is recorded, and ErrRunning when
// a run holds the lease.
func Unclaim(path string, of *RunRef) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotClaimed
	}
	if err != nil {
		return err
	}
	defer f.Close()
	err = flockRetry(f, syscall.LOCK_EX)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrRunning
		}
		err = fmt.Errorf("locking %s: %w", path, err)
		return err
	}
	h, recorded := decode(f)
	if !recorded || !h.Claim() {
		return ErrNotClaimed
	}
	if of != nil && !h.Parent.Is(*of) {
		err = fmt.Errorf("%w by this run: a subagent of %s's run (pid %d) claimed it", ErrNotClaimed, h.Parent.Agent, h.Parent.PID)
		return err
	}
	err = f.Truncate(0)
	return err
}

// lockFile opens the lease at path, creating it and its folder, and locks
// it how (LOCK_EX or LOCK_SH). Forget unlinks unheld leases and removes
// their emptied folders, so the folder may go between the mkdir and the
// open, and a lease unlinked between the open and the lock is a file no
// one else will lock again: either way it tries afresh.
func lockFile(path string, how int) (*os.File, error) {
	var err error
	for range 5 {
		var f *os.File
		f, err = openLease(path)
		if err != nil {
			continue
		}
		err = flockRetry(f, how)
		if err != nil {
			f.Close()
			return nil, err
		}
		if isFileAt(f, path) {
			return f, nil
		}
		f.Close()
		err = fmt.Errorf("%s keeps being replaced", path)
	}
	return nil, err
}

// openLease opens the lease at path, creating it and its folder.
func openLease(path string) (*os.File, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	return f, err
}

// isFileAt reports whether f is the file at path now.
func isFileAt(f *os.File, path string) bool {
	opened, err := f.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(path)
	if err != nil {
		return false
	}
	same := os.SameFile(opened, current)
	return same
}

// flockRetry locks f how (LOCK_EX or LOCK_SH), retrying briefly: a Read
// checking whether the lease is held, or a claim being written, holds it
// for a moment.
func flockRetry(f *os.File, how int) error {
	var err error
	for range 5 {
		err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// write replaces what f says with holder. f must be locked.
func write(f *os.File, holder Holder) error {
	data, err := json.Marshal(holder)
	if err != nil {
		return err
	}
	err = f.Truncate(0)
	if err != nil {
		return err
	}
	_, err = f.WriteAt(data, 0)
	return err
}

// decode reads the holder f records; false when it records none.
func decode(f *os.File) (Holder, bool) {
	var h Holder
	data, err := io.ReadAll(io.NewSectionReader(f, 0, 1<<20))
	if err != nil || len(data) == 0 {
		return Holder{}, false
	}
	err = json.Unmarshal(data, &h)
	if err != nil {
		return Holder{}, false
	}
	return h, true
}

// Files are the lease's open files, for the run to hand to the agent it
// starts (exec.Cmd.ExtraFiles). The lock is on the open file, not the
// process: while the agent, or anything it started, still has one of these
// open, the lease stays held, so a run that is killed doesn't leave a live
// agent in a replica that looks free.
func (l *Lease) Files() []*os.File {
	if l == nil || l.f == nil {
		return nil
	}
	files := []*os.File{l.f}
	if l.shared != nil {
		files = append(files, l.shared)
	}
	return files
}

// Release gives the lease up: its own, then its share of the replica,
// which records nothing of it. Both are unlocked, not just closed: the
// agent's processes may still have them open (Files), and closing this
// process's descriptor alone would leave the lease theirs.
func (l *Lease) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Truncate(0)
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
	l.f = nil
	if l.shared != nil {
		_ = syscall.Flock(int(l.shared.Fd()), syscall.LOCK_UN)
		l.shared.Close()
		l.shared = nil
	}
}

// Read returns the run, or the subagent's claim, holding the lease at path;
// false when none does.
func Read(path string) (Holder, bool) {
	h, locked, recorded := inspect(path)
	if locked {
		return h, true
	}
	if recorded && h.Claim() && runHolds(path, *h.Parent) {
		return h, true
	}
	return Holder{}, false
}

// inspect reads the lease at path. locked reports whether a run holds its
// lock, and h is then what that run wrote; otherwise h is what the file
// records, if anything does (recorded): a subagent's claim, or nothing.
func inspect(path string) (h Holder, locked, recorded bool) {
	f, err := os.Open(path)
	if err != nil {
		return Holder{}, false, false
	}
	defer f.Close()
	// A lease we can share is held by no run -- runs sharing a replica
	// hold their own profiles' -- and no Acquire or Unclaim is halfway
	// through writing it.
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		h, recorded = decode(f)
		return h, true, recorded
	}
	h, recorded = decode(f)
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return h, false, recorded
}

// runHolds reports whether run, which claimed the lease at path for a
// subagent, still holds its own lease beside it.
func runHolds(path string, run RunRef) bool {
	own := run.leaseIn(filepath.Dir(path))
	if own == path {
		return false
	}
	h, locked, _ := inspect(own)
	holds := locked && h.PID == run.PID && h.Started.Equal(run.Started)
	return holds
}

// Wait waits up to timeout for the lease at path to be released, checking
// every poll. It reports whether it was.
func Wait(path string, timeout, poll time.Duration) bool {
	expired := time.After(timeout)
	for {
		_, held := Read(path)
		if !held {
			return true
		}
		select {
		case <-expired:
			return false
		default:
			time.Sleep(poll)
		}
	}
}

// Forget removes the lease files of an agent no longer running, such as one
// whose replica was removed: its profiles' and its own, at path. It unlinks
// each under its lock, so an Acquire that opened one meanwhile finds it
// gone (lockFile) rather than holding a lease no one else can see.
func Forget(path string) {
	for _, p := range profileLeases(path) {
		forget(p)
	}
	_ = os.Remove(profilesDir(path)) // once empty
	if forget(path) {
		_ = os.Remove(filepath.Dir(path)) // the workspace's, once empty
	}
}

// forget unlinks the lease file at path unless it is held, reporting
// whether it is gone.
func forget(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return false
	}
	h, recorded := decode(f)
	if recorded && h.Claim() && runHolds(path, *h.Parent) {
		return false
	}
	if !isFileAt(f, path) {
		return false
	}
	err = os.Remove(path)
	gone := err == nil || errors.Is(err, fs.ErrNotExist)
	return gone
}
