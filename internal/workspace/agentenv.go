package workspace

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// AgentSettings are what config says of a workspace's agents' commands.
type AgentSettings struct {
	// Env are the env templates, the workspace's over workspace_defaults'.
	Env map[string]string
	// PortBase and PortCount say where agents' port blocks start and how big
	// each is; a count of 0 hands out none.
	PortBase, PortCount int
	// CacheDir is the directory the workspace's agents share for build
	// caches.
	CacheDir string
	// Names are every agent the workspace can have, in order, which numbers
	// them.
	Names []string
}

// maxAgents is how many agents a workspace can have (workspace agents' max).
const maxAgents = 64

// SettingsFor resolves workspace name's agent settings: its declaration over
// workspace_defaults, or the defaults for a workspace made from flags.
func SettingsFor(cfg *config.Config, name string) AgentSettings {
	decl := config.Workspace{Name: name}
	d := cfg.FindWorkspace(name)
	if d != nil {
		decl = *d
	} else {
		// Made from flags: its agents are named as defaults name them.
		decl.Agents = maxAgents
	}
	w := cfg.WithDefaults(decl)
	base, count := w.PortBlock()
	// Every name it can have, so a replica made on demand keeps its number.
	names, _ := w.ClaimNames()
	cache := cfg.WorkspaceCacheDir(name)
	settings := AgentSettings{Env: w.Env, PortBase: base, PortCount: count, CacheDir: cache, Names: names}
	return settings
}

// Update saves a change to the state under its lock, as state.Update and
// reconcile.Env.Update do.
type Update func(ctx context.Context, change func(*state.State) error) error

// AgentEnv returns the environment agent's commands in workspace ws run
// with: its GITSTEAD_* variables, then the workspace's env. An agent without
// ports is given its block first, through update, which keeps it for the
// replica's life; the shared cache directory is made.
func AgentEnv(ctx context.Context, st *state.State, update Update, s AgentSettings, ws, agent string) ([]string, error) {
	vars, err := agentVars(st, s, ws, agent)
	if err != nil {
		return nil, err
	}
	if vars.Port == 0 && s.PortCount > 0 {
		givePorts := func(locked *state.State) error {
			var r *state.ReplicaState
			w := locked.Workspaces[ws]
			if w != nil {
				r = w.Replica(agent)
			}
			if r == nil {
				gone := fmt.Errorf("%s/%s is no longer recorded", ws, agent)
				return gone
			}
			if r.Port == 0 {
				port, allocErr := AllocatePorts(locked, s.PortBase, s.PortCount, portFree)
				if allocErr != nil {
					return allocErr
				}
				r.Port, r.Ports = port, s.PortCount
			}
			vars.Port, vars.Ports = r.Port, r.Ports
			return nil
		}
		err = update(ctx, givePorts)
		if err != nil {
			err = fmt.Errorf("giving %s/%s its ports: %w", ws, agent, err)
			return nil, err
		}
	}
	err = os.MkdirAll(vars.Cache, 0o755)
	if err != nil {
		err = fmt.Errorf("making the shared cache dir: %w", err)
		return nil, err
	}
	env, err := config.RenderEnv(s.Env, vars)
	if err != nil {
		err = fmt.Errorf("workspace %s: %w", ws, err)
		return nil, err
	}
	environ := append(vars.Environ(), env...)
	return environ, nil
}

// RemoveCache deletes a workspace's shared cache directory, if there is one
// and guard allows it.
func RemoveCache(guard pathutil.Guard, dir string) error {
	if dir == "" {
		return nil
	}
	err := guard.RemoveAll(dir)
	if err != nil {
		err = fmt.Errorf("deleting the workspace's cache %s: %w", dir, err)
		return err
	}
	return nil
}

// agentVars is what st records of agent in workspace ws.
func agentVars(st *state.State, s AgentSettings, ws, agent string) (config.AgentVars, error) {
	w := st.Workspaces[ws]
	if w == nil {
		err := fmt.Errorf("workspace %q is not created", ws)
		return config.AgentVars{}, err
	}
	r := w.Replica(agent)
	if r == nil {
		err := fmt.Errorf("no agent %q in workspace %q", agent, ws)
		return config.AgentVars{}, err
	}
	number := agentNumber(s.Names, w, agent)
	vars := config.AgentVars{
		Workspace: ws, Agent: agent, N: number, Replica: r.Path,
		Port: r.Port, Ports: r.Ports, Cache: s.CacheDir,
	}
	return vars, nil
}

// agentNumber numbers agent from 1: by its place among the names config
// gives, else among the workspace's agents in name order.
func agentNumber(names []string, w *state.WorkspaceState, agent string) int {
	i := slices.Index(names, agent)
	if i < 0 {
		var recorded []string
		for _, r := range w.Replicas {
			recorded = append(recorded, r.Agent)
		}
		slices.SortFunc(recorded, state.CompareAgents)
		i = slices.Index(recorded, agent)
	}
	number := i + 1
	return number
}

// AllocatePorts finds count ports from base up that no agent's block in st
// overlaps and that free says are free, and returns the first.
func AllocatePorts(st *state.State, base, count int, free func(port int) bool) (int, error) {
	type block struct{ start, end int } // end exclusive
	var taken []block
	for _, ws := range st.Workspaces {
		for _, r := range ws.Replicas {
			if r.Port > 0 {
				size := max(r.Ports, 1)
				taken = append(taken, block{r.Port, r.Port + size})
			}
		}
	}
	for start := base; start+count-1 <= 65535; {
		end := start + count
		overlaps := func(b block) bool {
			overlap := b.start < end && start < b.end
			return overlap
		}
		i := slices.IndexFunc(taken, overlaps)
		if i >= 0 {
			start = taken[i].end
			continue
		}
		busy := -1
		for p := start; p < end; p++ {
			if !free(p) {
				busy = p
				break
			}
		}
		if busy < 0 {
			return start, nil
		}
		start = busy + 1
	}
	err := fmt.Errorf("no %d free ports left from %d", count, base)
	return 0, err
}

// portProbe bounds each connection attempt; a closed loopback port refuses
// at once.
const portProbe = 200 * time.Millisecond

// portFree reports whether nothing on this machine listens on port. It
// connects rather than binds: binding would make macOS's firewall ask
// whether gitstead may accept incoming connections.
func portFree(port int) bool {
	number := strconv.Itoa(port)
	for _, host := range []string{"127.0.0.1", "::1"} {
		address := net.JoinHostPort(host, number)
		c, err := net.DialTimeout("tcp", address, portProbe)
		if err == nil {
			_ = c.Close()
			return false
		}
	}
	return true
}
