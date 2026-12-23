package cmd

import (
	"errors"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestIdleView(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	held := func(idleFor time.Duration) workspace.IdleReplica {
		h := workspace.HeldReplica{Agent: "agent-2", LastActive: now.Add(-idleFor)}
		idle := workspace.IdleReplica{HeldReplica: h, Holds: []string{"1 commit"}}
		return idle
	}
	withWorktree := held(30 * 24 * time.Hour)
	withWorktree.Worktrees = []string{"/ws/app/agent-2/scratch"}
	unreadable := held(30 * 24 * time.Hour)
	unreadable.Err = errors.New("listing the worktrees: exit status 128\nfatal: not a git repository")
	unknown := workspace.IdleReplica{HeldReplica: workspace.HeldReplica{Agent: "agent-2"}, Holds: []string{"1 commit"}}
	retiring := workspace.IdleReplica{HeldReplica: workspace.HeldReplica{Agent: "agent-2", Retiring: now.Add(-time.Hour)}}
	due := now.Add(4 * 24 * time.Hour).Local().Format("2006-01-02 15:04")
	tests := []struct {
		name  string
		idle  workspace.IdleReplica
		after time.Duration
		want  string
	}{
		{"free", workspace.IdleReplica{HeldReplica: workspace.HeldReplica{Agent: "agent-1"}, Free: true}, week, "free"},
		{"not yet idle for reclaim_after", held(3 * 24 * time.Hour), week, "holds work, last active 3d ago; a claim finding none free may reclaim it from " + due},
		{"idle past reclaim_after", held(9 * 24 * time.Hour), week, "holds work, last active 9d ago; a claim finding none free reclaims it"},
		{"reclaim_after 0", held(9 * 24 * time.Hour), 0, "holds work, last active 9d ago; no claim reclaims it: reclaim_after is 0"},
		{"a linked worktree", withWorktree, week, "holds work, last active 30d ago; no claim reclaims it: linked worktree /ws/app/agent-2/scratch depends on it"},
		{"what it holds can't be told", unreadable, week, "holds work, last active 30d ago; no claim reclaims it: listing the worktrees: exit status 128"},
		{"last active unknown", unknown, week, "holds work; no claim reclaims it: how long it has been idle can't be told"},
		{"being retired", retiring, week, "being retired; 'gitstead ws retire' finishes it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			view := idleViewOf(tt.idle, tt.after)
			got := view.text(now)
			if got != tt.want {
				t.Errorf("text = %q\nwant   %q", got, tt.want)
			}
		})
	}
}
