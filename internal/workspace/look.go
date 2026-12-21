package workspace

import (
	"context"
	"fmt"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
)

// look is what one inspection of a replica tells a claim, copy by copy. A
// claim looks at each replica once a pass and decides from that whether it
// is untouched, whether a fetch might free it, and -- once settle adds the
// landed checks for those holding commits -- whether it is vacant and what
// holds it. Each git command an inspection runs is a process of its own,
// and a copy's run one after another, so the claim's time goes by the
// longest chain: each replica is looked at once, not once per question, and
// every copy of every replica at once, Concurrency at a time.
type look struct {
	agent  string
	copies []copyLook
	// err is why a copy couldn't be read: the replica counts as holding work.
	err error
}

// copyLook is what a look tells of one copy.
type copyLook struct {
	at      Located
	missing bool
	work    gitops.UniqueWork
	// lost is whether removing the copy would lose work (UniqueWorkOf).
	lost bool
	// only counts the commits only its agent branch has (gitops.CommitsOnlyOn),
	// once onlyKnown.
	only      int
	onlyKnown bool
	// settled marks unfinished and unlanded as told, and settleErr why they
	// couldn't be.
	settled   bool
	settleErr error
	// unfinished is lost, the commits whose work the base has set aside
	// (UnfinishedWork); unlanded is only, likewise (UnfinishedOnBranch).
	unfinished bool
	unlanded   int
}

// lookAt inspects the copies of replica r (see lookAll).
func (s *Spec) lookAt(ctx context.Context, r Replica) look {
	looks := s.lookAll(ctx, []Replica{r})
	l := looks[0]
	return l
}

// lookCopy inspects copy c of agent's replica: what removing it would lose,
// and, where that is nothing, the commits only its agent branch has.
func (s *Spec) lookCopy(ctx context.Context, agent string, c Copy) (copyLook, error) {
	cl := copyLook{at: Located{Workspace: s.Name, Agent: agent, Copy: c}}
	if !gitops.HasGitDir(c.Path) {
		cl.missing = true
		return cl, nil
	}
	work, lost, err := UniqueWorkOf(ctx, s.Isolation, c)
	if err != nil {
		err = fmt.Errorf("inspecting %s: %w", c.Path, err)
		return cl, err
	}
	cl.work = work
	cl.lost = lost
	if lost {
		return cl, nil
	}
	err = s.countOnlyOnBranch(ctx, &cl)
	return cl, err
}

func (s *Spec) countOnlyOnBranch(ctx context.Context, cl *copyLook) error {
	c := cl.at.Copy
	only, err := gitops.CommitsOnlyOn(ctx, c.Path, KeeperOf(ctx, c), c.Branch)
	if err != nil {
		err = fmt.Errorf("counting the commits only %s has in %s: %w", c.Branch, c.Path, err)
		return err
	}
	cl.only = only
	cl.onlyKnown = true
	return nil
}

// untouched reports whether every copy is there and holds nothing of an
// agent's: nothing removing it would lose, and no commit only its agent
// branch reaches, which starting it afresh would orphan -- under worktree
// isolation the branch lives on in the repo, so removal alone doesn't count
// it.
func (l look) untouched() bool {
	if l.err != nil {
		return false
	}
	for _, cl := range l.copies {
		if cl.missing || cl.lost || cl.only > 0 {
			return false
		}
	}
	return true
}

// mayFreeOnFetch reports whether a fetch could show the replica vacant:
// commits alone hold it, which a remote may have since, or it couldn't be
// read. A missing copy or other work, such as uncommitted files, holds it
// whatever a fetch shows.
func (s *Spec) mayFreeOnFetch(l look) bool {
	if l.err != nil {
		return true
	}
	for _, cl := range l.copies {
		if cl.missing {
			return false
		}
		_, lost := s.besidesCommits(cl.work)
		if lost {
			return false
		}
	}
	return true
}

// settle adds to look l what telling vacancy and describing the work need
// beyond it: whether the commits it holds have landed in each copy's base.
// Commits a clone counts as unpushed already say what the branch's own do,
// so those copies' branches aren't asked about.
func (s *Spec) settle(ctx context.Context, l *look) {
	looks := []look{*l}
	s.settleAll(ctx, looks, []int{0})
	*l = looks[0]
}

func (s *Spec) settleCopy(ctx context.Context, cl *copyLook) error {
	cl.unfinished = cl.lost
	if cl.lost {
		unfinished, err := s.unfinishedBeyondLanded(ctx, cl.at, cl.work)
		if err != nil {
			return err
		}
		cl.unfinished = unfinished
	}
	if !cl.asksBranch() {
		return nil
	}
	if !cl.onlyKnown {
		err := s.countOnlyOnBranch(ctx, cl)
		if err != nil {
			return err
		}
	}
	cl.unlanded = cl.only
	if cl.only == 0 {
		return nil
	}
	landed, err := s.landed(ctx, cl.at, []string{"refs/heads/" + cl.at.Branch})
	if err != nil {
		return err
	}
	if landed {
		cl.unlanded = 0
	}
	return nil
}

// asksBranch reports whether the commits only the copy's agent branch has
// count beside its unfinished work: not when they are among the unpushed
// commits a clone counts already.
func (cl copyLook) asksBranch() bool {
	counted := cl.unfinished && cl.work.UnpushedCommits > 0
	asks := !counted
	return asks
}

// vacant reports, of a settled look, whether the replica holds nothing an
// agent still has to finish (see Vacant).
func (l look) vacant() bool {
	if l.err != nil {
		return false
	}
	for _, cl := range l.copies {
		if cl.missing || cl.settleErr != nil || cl.unfinished || cl.unlanded > 0 {
			return false
		}
	}
	return true
}

// holds says, of a settled look, what work replica r holds, copy by copy,
// as ws prune does: the unfinished work removing a copy would lose, then the
// commits only its agent branch has.
func (s *Spec) holds(r Replica, l look) []string {
	if l.err != nil {
		line := fmt.Sprintf("can't tell what it holds: %v", l.err)
		held := []string{line}
		return held
	}
	var out []string
	for _, cl := range l.copies {
		prefix := copyPrefix(s, r, cl.at)
		switch {
		case cl.missing:
			out = append(out, prefix+"missing")
		case cl.settleErr != nil:
			out = append(out, fmt.Sprintf("%scan't tell what it holds: %v", prefix, cl.settleErr))
		default:
			out = append(out, cl.describe(prefix)...)
		}
	}
	return out
}

func (cl copyLook) describe(prefix string) []string {
	var out []string
	if cl.unfinished {
		out = append(out, prefix+cl.work.String())
	}
	if cl.asksBranch() && cl.unlanded > 0 {
		out = append(out, fmt.Sprintf("%s%d commits only %s has", prefix, cl.unlanded, cl.at.Branch))
	}
	return out
}

// copyPrefix names copy l of replica r within it ahead of what it holds,
// "api: ", when r has more than one.
func copyPrefix(s *Spec, r Replica, l Located) string {
	if len(r.Copies) < 2 {
		return ""
	}
	label := l.Label(s)
	name := strings.TrimPrefix(label, s.Name+"/"+r.Agent+"/")
	prefix := name + ": "
	return prefix
}

// unfinishedBeyondLanded is UnfinishedWork's lost, from copy l's unique work.
func (s *Spec) unfinishedBeyondLanded(ctx context.Context, l Located, work gitops.UniqueWork) (bool, error) {
	_, lost := s.besidesCommits(work)
	if lost {
		return true, nil
	}
	revs := gitops.LocalWork()
	if s.Isolation == config.IsolationWorktree {
		// The repo keeps the branches of a worktree that is removed.
		revs = []string{"HEAD"}
	}
	landed, err := s.landed(ctx, l, revs)
	if err != nil {
		return true, err
	}
	beyond := !landed
	return beyond, nil
}

// lookAll looks at each of replicas, all their copies at once, Concurrency
// at a time; looks[i] is replicas[i]'s. A replica whose copy can't be read
// has the first such copy's error.
func (s *Spec) lookAll(ctx context.Context, replicas []Replica) []look {
	looks := make([]look, len(replicas))
	errs := make([][]error, len(replicas))
	var g errgroup.Group
	g.SetLimit(max(s.Concurrency, 1))
	for i, r := range replicas {
		looks[i] = look{agent: r.Agent, copies: make([]copyLook, len(r.Copies))}
		errs[i] = make([]error, len(r.Copies))
		for j, c := range r.Copies {
			g.Go(func() error {
				looks[i].copies[j], errs[i][j] = s.lookCopy(ctx, r.Agent, c)
				return nil
			})
		}
	}
	_ = g.Wait()
	for i := range looks {
		for _, err := range errs[i] {
			if err != nil {
				looks[i].err = err
				break
			}
		}
	}
	return looks
}

// settleAll settles the looks at the indexes named, all their copies at
// once, Concurrency at a time.
func (s *Spec) settleAll(ctx context.Context, looks []look, indexes []int) {
	var g errgroup.Group
	g.SetLimit(max(s.Concurrency, 1))
	for _, i := range indexes {
		l := &looks[i]
		if l.err != nil {
			continue
		}
		for j := range l.copies {
			cl := &l.copies[j]
			if cl.missing || cl.settled {
				continue
			}
			g.Go(func() error {
				cl.settleErr = s.settleCopy(ctx, cl)
				cl.settled = true
				return nil
			})
		}
	}
	_ = g.Wait()
}
