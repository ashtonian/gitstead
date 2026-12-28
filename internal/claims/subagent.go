package claims

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Request is a running agent's claim for its subagent.
type Request struct {
	// For is the agent to claim for, as workspace/agent; "" for Caller's, or
	// else the one whose replica At is in.
	For string
	// At is the folder the claimer is in.
	At string
	// Label is what the claim is for.
	Label string
	// Caller is the run the claim is made from inside.
	Caller agents.Caller
}

// Claimed is the replica a subagent got.
type Claimed struct {
	Workspace, Agent string
	// Parent is the agent it was claimed for.
	Parent string
	// Path is the folder in Replica that corresponds to where the claimer was.
	Path, Replica string
	// New marks a replica made for this claim.
	New bool
}

// ClaimForSubagent claims a replica for a subagent of the run req names. The
// claim lasts until it is released or that run ends.
func (s *Service) ClaimForSubagent(ctx context.Context, req Request, report Reporter) (Claimed, error) {
	name, parent, err := s.parent(req)
	if err != nil {
		return Claimed{}, err
	}
	holder := agents.Holder{Started: s.now(), Parent: &parent, Label: req.Label}
	picked, err := s.Claim(ctx, name, holder, report)
	if err != nil {
		return Claimed{}, err
	}
	ws := s.st.Workspaces[name]
	r := ws.Replica(picked.Agent)
	path := counterpart(ws, parent.Agent, req.At, r)
	claimed := Claimed{Workspace: name, Agent: picked.Agent, Parent: parent.Agent, Path: path, Replica: r.Path, New: picked.New}
	return claimed, nil
}

// parent is the run a claim is for, and its workspace: req.For, else the
// agent 'ws run' started the caller under, else the one whose replica req.At
// is in. A claim made from a subagent's replica is its parent run's: every
// claim lasts as long as a run does. Started under a run (GITSTEAD_RUN) that
// has since ended, it claims for no later run of the same agent. In a replica
// several profiles' runs share, the run is the one it was started under;
// without one, it must be the only run there.
func (s *Service) parent(req Request) (string, agents.RunRef, error) {
	name, agent, found := strings.Cut(req.For, "/")
	if req.For != "" && !found {
		err := fmt.Errorf("--for %q: give workspace/agent", req.For)
		return "", agents.RunRef{}, err
	}
	if req.For == "" {
		name, agent = req.Caller.Workspace, req.Caller.Agent
	}
	if name == "" || agent == "" {
		name, agent = workspace.PlaceOf(s.st, req.At)
	}
	if name == "" || agent == "" {
		err := fmt.Errorf("%s is in no agent's replica, and no agent is named: claim from inside a run 'gitstead ws run' started, or pass --for workspace/agent", req.At)
		return "", agents.RunRef{}, err
	}
	path := agents.LeasePath(s.st.Dir(), name, agent)
	held := agents.Holders(path)
	switch {
	case len(held) == 0:
		err := fmt.Errorf("%s/%s isn't running: a claim lasts as long as the run that takes it, so only a running agent can take one", name, agent)
		return "", agents.RunRef{}, err
	case held[0].Claim():
		parent := *held[0].Parent
		return name, parent, nil
	}
	under := req.Caller.RunOf(name, agent)
	if under != nil {
		for _, h := range held {
			run := h.Ref(agent)
			if run.Is(*under) {
				return name, run, nil
			}
		}
		err := fmt.Errorf("the run of %s/%s this was started under (pid %d) has ended", name, agent, under.PID)
		return "", agents.RunRef{}, err
	}
	if len(held) > 1 {
		err := fmt.Errorf("%d runs share %s/%s; claim from inside the one the claim is for", len(held), name, agent)
		return "", agents.RunRef{}, err
	}
	run := held[0].Ref(agent)
	return name, run, nil
}

// counterpart is r's folder that corresponds to at, in parent's replica:
// the same copy's, or wherever at is within the replica, else r's own.
func counterpart(ws *state.WorkspaceState, parent, at string, r *state.ReplicaState) string {
	from := ws.Replica(parent)
	if from == nil {
		return r.Path
	}
	root := pathutil.Resolved(from.Path)
	rel, inside := pathutil.Below(root, at)
	if !inside || rel == "." {
		return r.Path
	}
	path := filepath.Join(r.Path, rel)
	_, err := os.Stat(path)
	if err != nil {
		return r.Path
	}
	return path
}
