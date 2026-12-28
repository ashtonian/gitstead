package cmd

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/ashtonian/gitstead/internal/activity"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/view"
)

// TopCmd is a live view of everything gitstead manages: each workspace copy
// with its agent's state and terminal activity, and each repo that needs a
// look -- dirty, ahead, behind, or failing to fetch or back up.
type TopCmd struct {
	Every time.Duration `help:"How often to look again." default:"10s"`
	All   bool          `help:"Show every repo, not only those needing attention."`
	Once  bool          `help:"Print one view and exit, instead of refreshing."`
	Repos string        `help:"Only repos matching this glob." predictor:"repo"`
	Tag   string        `help:"Only repos with this tag." predictor:"tag"`
	Set   string        `help:"Only repos in this named set." predictor:"set"`
}

func (c *TopCmd) Run(ctx context.Context, rt *Runtime) error {
	s, err := openConfig(ctx, rt)
	if err != nil {
		return err
	}
	cfg := s.cfg
	pass, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Predicate(cfg)
	if err != nil {
		return err
	}
	if c.Every < time.Second {
		err = fmt.Errorf("--every %s is too often; give at least 1s", c.Every)
		return err
	}
	// The tracker remembers each agent pane's screen between looks.
	tracker := activity.NewTracker()
	collect := func() (view.Snapshot, error) {
		// Read afresh each time, without the lock: runs start and stop, and
		// syncs record, while the view is open.
		st, stateErr := rt.latestState()
		if stateErr != nil {
			return view.Snapshot{}, stateErr
		}
		snapshot := view.Collect(ctx, cfg, st, view.Options{Repos: pass, Concurrency: cfg.Concurrency, Activity: tracker.Read})
		return snapshot, nil
	}

	if rt.JSON {
		snap, collectErr := collect()
		if collectErr != nil {
			return collectErr
		}
		err = rt.Emit(snap)
		return err
	}
	tty := isTerminal(rt.Out)
	if c.Once || !tty {
		snap, collectErr := collect()
		if collectErr != nil {
			return collectErr
		}
		width := 0
		if tty {
			width = terminalWidth(rt.Out)
		}
		fmt.Fprint(rt.Out, view.Render(snap, view.RenderOptions{All: c.All, Width: width, Color: tty}))
		return nil
	}

	m := &topModel{cfg: cfg, every: c.Every, all: c.All, collect: collect, loading: true}
	opts := []tea.ProgramOption{tea.WithContext(ctx), tea.WithOutput(rt.Out)}
	if isTerminal(rt.In) {
		// Left out, the program opens the terminal itself to read keys.
		opts = append(opts, tea.WithInput(rt.In))
	}
	_, err = tea.NewProgram(m, opts...).Run()
	if err != nil && ctx.Err() == nil {
		return err
	}
	return m.err
}

type snapMsg struct {
	snap view.Snapshot
	err  error
}

type tickMsg struct{}

// topModel is the refreshing view. A new look starts only once the last one
// is in, so a slow one never piles up behind itself.
type topModel struct {
	cfg     *config.Config
	every   time.Duration
	all     bool
	collect func() (view.Snapshot, error)

	snap    view.Snapshot
	have    bool
	loading bool
	err     error
	width   int
	height  int
}

func (m *topModel) look() tea.Cmd {
	read := func() tea.Msg {
		snap, err := m.collect()
		message := snapMsg{snap, err}
		return message
	}
	return read
}

func (m *topModel) Init() tea.Cmd {
	first := m.look()
	return first
}

func (m *topModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "ctrl+c", "esc":
			return m, tea.Quit
		case "a":
			m.all = !m.all
		case "r":
			if !m.loading {
				m.loading = true
				next := m.look()
				return m, next
			}
		}
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case snapMsg:
		m.loading = false
		if msg.err != nil {
			m.err = msg.err
			return m, tea.Quit
		}
		m.snap, m.have = msg.snap, true
		next := tea.Tick(m.every, func(time.Time) tea.Msg { return tickMsg{} })
		return m, next
	case tickMsg:
		if !m.loading {
			m.loading = true
			next := m.look()
			return m, next
		}
	}
	return m, nil
}

func (m *topModel) View() tea.View {
	v := tea.NewView("")
	v.AltScreen = true
	v.WindowTitle = "gitstead top"
	if !m.have {
		v.SetContent("Looking at every repo and workspace…")
		return v
	}
	body := view.Render(m.snap, view.RenderOptions{All: m.all, Width: m.width, Color: true})
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	room := m.height - 2
	if room > 0 && len(lines) > room {
		hidden := len(lines) - room + 1
		lines = append(lines[:room-1], fmt.Sprintf("… %d more lines; make the window taller, or use gitstead top --once", hidden))
	}
	toggle := "a show every repo"
	if m.all {
		toggle = "a show only repos needing attention"
	}
	footer := fmt.Sprintf("q quit · r look again · %s · every %s", toggle, m.every)
	if m.loading {
		footer += " · looking…"
	}
	v.SetContent(strings.Join(lines, "\n") + "\n\n" + footer)
	return v
}
