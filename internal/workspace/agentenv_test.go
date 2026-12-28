package workspace

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/state"
)

func TestAllocatePorts(t *testing.T) {
	st := &state.State{Workspaces: map[string]*state.WorkspaceState{
		"a": {Name: "a", Replicas: []state.ReplicaState{{Agent: "agent-1", Port: 41000, Ports: 10}, {Agent: "agent-2", Port: 41010, Ports: 10}}},
		"b": {Name: "b", Replicas: []state.ReplicaState{{Agent: "agent-1", Port: 41025, Ports: 5}}},
	}}
	all := func(int) bool { return true }
	// 41020-41024 fits nothing of 10 before b's block at 41025; 41030 is next.
	got, err := AllocatePorts(st, 41000, 10, all)
	if err != nil || got != 41030 {
		t.Errorf("AllocatePorts = %d, %v; want 41030", got, err)
	}
	got, _ = AllocatePorts(st, 41000, 5, all)
	if got != 41020 {
		t.Errorf("a block of 5 fits at 41020, got %d", got)
	}
	// A port something else listens on is skipped, and the block after it used.
	busy := func(p int) bool {
		taken := p != 41033
		return taken
	}
	got, _ = AllocatePorts(st, 41000, 10, busy)
	if got != 41034 {
		t.Errorf("past a busy port: %d, want 41034", got)
	}
	_, err = AllocatePorts(st, 65530, 10, all)
	if err == nil {
		t.Error("no room past 65535 must be an error")
	}
}

func TestAgentEnv(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Load(filepath.Join(dir, "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	st.Workspaces = map[string]*state.WorkspaceState{"app": {Name: "app", Replicas: []state.ReplicaState{
		{Agent: "agent-2", Path: "/w/app/agent-2"}, {Agent: "agent-1", Path: "/w/app/agent-1"},
	}}}
	err = st.Save()
	if err != nil {
		t.Fatal(err)
	}
	update := func(ctx context.Context, change func(*state.State) error) error {
		err := st.Update(ctx, time.Second, change)
		return err
	}
	s := AgentSettings{
		Env:      map[string]string{"PORT": "{{.Port}}", "DB": "app_{{.N}}"},
		PortBase: 41000, PortCount: 10,
		CacheDir: filepath.Join(dir, "cache", "app"),
		Names:    []string{"agent-1", "agent-2"},
	}
	env, err := AgentEnv(t.Context(), st, update, s, "app", "agent-2")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"GITSTEAD_AGENT=agent-2", "GITSTEAD_AGENT_N=2", "DB=app_2", "GITSTEAD_REPLICA=/w/app/agent-2", "GITSTEAD_CACHE=" + s.CacheDir} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s in\n%s", want, joined)
		}
	}
	port := st.Workspaces["app"].Replica("agent-2").Port
	if port < 41000 || !slices.Contains(env, "PORT="+strconv.Itoa(port)) || !slices.Contains(env, "GITSTEAD_PORT="+strconv.Itoa(port)) {
		t.Errorf("port %d not given or not told:\n%s", port, joined)
	}
	_, err = os.Stat(s.CacheDir)
	if err != nil {
		t.Errorf("the cache dir wasn't made: %v", err)
	}

	// The agent keeps its block; the next agent gets another.
	again, _ := AgentEnv(t.Context(), st, update, s, "app", "agent-2")
	if !slices.Contains(again, "GITSTEAD_PORT="+strconv.Itoa(port)) {
		t.Errorf("the port changed:\n%s", strings.Join(again, "\n"))
	}
	_, err = AgentEnv(t.Context(), st, update, s, "app", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	other := st.Workspaces["app"].Replica("agent-1").Port
	if other == port || other < port+10 && other > port-10 {
		t.Errorf("agent-1's block %d overlaps agent-2's %d", other, port)
	}
	reloaded, _ := state.Load(filepath.Join(dir, "state.yaml"))
	if reloaded.Workspaces["app"].Replica("agent-2").Port != port {
		t.Error("the port must be saved")
	}
}

func TestPortFree(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	busy := l.Addr().(*net.TCPAddr).Port
	if portFree(busy) {
		t.Errorf("port %d has a listener", busy)
	}
	l.Close()
	if !portFree(busy) {
		t.Errorf("port %d is free once its listener closes", busy)
	}
}
