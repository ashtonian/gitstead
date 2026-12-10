package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	PID      int    `json:"pid"`
	Profile  string `json:"profile,omitempty"`
	Command  string `json:"command,omitempty"`
	Launcher string `json:"launcher,omitempty"`
	Session  string `json:"session,omitempty"`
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
	Agent   string    `json:"agent"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
}

// Claim reports whether h is a subagent's claim rather than a run's lease.
func (h Holder) Claim() bool { return h.Parent != nil }

// Is reports whether r is the run other names. A zero other.Started
// matches any start: a run known only by its agent and pid.
func (r RunRef) Is(other RunRef) bool {
	if r.Agent != other.Agent || r.PID != other.PID {
		return false
	}
	return other.Started.IsZero() || r.Started.Equal(other.Started)
}

// Lease is an agent's claim on its replica while it runs: an exclusive
// flock on a file under the state directory. The kernel releases it when
// the holder exits, however it exits, so a held lease always means a live
// run. A subagent's claim is the same file holding a Holder whose Parent
// names a run: held while that run's own lease is.
type Lease struct {
	f *os.File
}

// LeasePath is where the lease of an agent in a workspace lives, under dir
// (the state file's directory).
func LeasePath(dir, workspace, agent string) string {
	return filepath.Join(dir, "runs", workspace, agent+".lease")
}

// Acquire takes the lease at path for holder, without waiting. It returns
// ErrRunning, with what the lease says of the run holding it, when another
// run holds it, and ErrClaimed when a live run claimed it for a subagent.
func Acquire(path string, holder Holder) (*Lease, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := lockFile(path)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			if h, ok := Read(path); ok {
				err = fmt.Errorf("%w (pid %d, since %s)", ErrRunning, h.PID, h.Started.Local().Format(time.DateTime))
				return nil, err
			}
			return nil, ErrRunning
		}
		err = fmt.Errorf("locking %s: %w", path, err)
		return nil, err
	}
	current, recorded := decode(f)
	if recorded && current.Claim() && runHolds(path, *current.Parent) {
		f.Close()
		err = fmt.Errorf("%w of %s since %s", ErrClaimed, current.Parent.Agent, current.Started.Local().Format(time.DateTime))
		return nil, err
	}
	if err := write(f, holder); err != nil {
		f.Close()
		err = fmt.Errorf("writing %s: %w", path, err)
		return nil, err
	}
	lease := &Lease{f: f}
	return lease, nil
}

// Claim takes the lease at path for a subagent of the run holder.Parent
// names, as Acquire takes it, and leaves it held on that run's behalf. It
// returns ErrRunEnded, holding nothing, when that run has already ended:
// such a claim would be over as it was written.
func Claim(path string, holder Holder) error {
	if holder.Parent == nil {
		return errors.New("a claim needs the run it is taken for")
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
	if err := flockRetry(f); err != nil {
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
	return f.Truncate(0)
}

// lockFile opens the lease at path, creating it, and locks it. A lease
// Forget unlinked between the open and the lock is a file no one else will
// lock again, so it opens the one at path afresh.
func lockFile(path string) (*os.File, error) {
	for range 5 {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		if err := flockRetry(f); err != nil {
			f.Close()
			return nil, err
		}
		if isFileAt(f, path) {
			return f, nil
		}
		f.Close()
	}
	return nil, fmt.Errorf("%s keeps being replaced", path)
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
	return os.SameFile(opened, current)
}

// flockRetry takes an exclusive lock on f, retrying briefly: a Read checking
// whether the lease is held takes it for a moment.
func flockRetry(f *os.File) error {
	var err error
	for range 5 {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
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
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.WriteAt(data, 0)
	return err
}

// decode reads the holder f records; false when it records none.
func decode(f *os.File) (Holder, bool) {
	var h Holder
	data, err := io.ReadAll(io.NewSectionReader(f, 0, 1<<20))
	if err != nil || len(data) == 0 || json.Unmarshal(data, &h) != nil {
		return Holder{}, false
	}
	return h, true
}

// Release gives the lease up.
func (l *Lease) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Truncate(0)
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
	l.f = nil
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
	// A lease we can share is held by no run, and no Acquire or Unclaim is
	// halfway through writing it.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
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
	own := filepath.Join(filepath.Dir(path), run.Agent+".lease")
	if own == path {
		return false
	}
	h, locked, _ := inspect(own)
	return locked && h.PID == run.PID && h.Started.Equal(run.Started)
}

// Wait waits up to timeout for the lease at path to be released, checking
// every poll. It reports whether it was.
func Wait(path string, timeout, poll time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, held := Read(path); !held {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(poll)
	}
}

// Forget removes the lease file of an agent no longer running, such as one
// whose replica was removed. It unlinks the file under its lock, so an
// Acquire that opened it meanwhile finds it gone (lockFile) rather than
// holding a lease no one else can see.
func Forget(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return
	}
	if h, recorded := decode(f); recorded && h.Claim() && runHolds(path, *h.Parent) {
		return
	}
	if !isFileAt(f, path) {
		return
	}
	if err := os.Remove(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		_ = os.Remove(filepath.Dir(path)) // the workspace's, once empty
	}
}
