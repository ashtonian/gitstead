package launch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/ashtonian/gitstead/internal/config"
)

// Launcher opens a plan's terminals.
type Launcher interface {
	Name() string
	Open(ctx context.Context, p Plan) error
}

// Env is what launchers take from the process they run in.
type Env struct {
	Getenv   func(string) string
	LookPath func(string) (string, error)
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	// Confirm asks a yes/no question; false when there is no one to ask.
	Confirm func(question string) bool
	// Exec replaces this process with argv, to hand the terminal over (a
	// tmux attach).
	Exec func(argv []string) error
}

// ProcessEnv is the Env of this process, whose environment and streams the
// caller passes; confirm asks on its terminal.
func ProcessEnv(getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, confirm func(string) bool) Env {
	env := Env{
		Getenv: getenv, LookPath: exec.LookPath,
		Stdin: stdin, Stdout: stdout, Stderr: stderr,
		Confirm: confirm,
		Exec: func(argv []string) error {
			path, err := exec.LookPath(argv[0])
			if err != nil {
				return err
			}
			err = syscall.Exec(path, argv, os.Environ())
			return err
		},
	}
	return env
}

// PluginPrefix starts the name of a launcher plugin's executable.
const PluginPrefix = "gitstead-launch-"

// ErrNoLauncher reports that auto found no launcher to use.
var ErrNoLauncher = errors.New("no launcher found: install tmux, or set launchers.default to iterm, muxy or a plugin")

// New returns the named launcher: tmux, iterm, muxy, auto, or a plugin.
func New(name string, cfg config.LaunchersConfig, env Env) (Launcher, error) {
	if name == "" {
		name = cfg.Default
	}
	switch name {
	case "auto", "":
		launcher, err := auto(cfg, env)
		return launcher, err
	case "tmux":
		tmux := &Tmux{Opts: cfg.Tmux, Env: env}
		return tmux, nil
	case "iterm":
		iterm := &ITerm{Opts: cfg.ITerm, Env: env}
		return iterm, nil
	case "muxy":
		muxy := &Muxy{Opts: cfg.Muxy, Env: env}
		return muxy, nil
	}
	path, err := env.LookPath(PluginPrefix + name)
	if err != nil {
		err = fmt.Errorf("launcher %q: no %s%s on PATH", name, PluginPrefix, name)
		return nil, err
	}
	plugin := &Plugin{Launcher: name, Path: path, Options: cfg.Plugins[name], Env: env}
	return plugin, nil
}

// auto picks the launcher for the terminal gitstead runs in: tmux inside
// tmux, Muxy inside Muxy, iTerm inside iTerm, else tmux when installed. tmux
// comes first, since it runs inside the others' terminals.
func auto(cfg config.LaunchersConfig, env Env) (Launcher, error) {
	switch {
	case env.Getenv("TMUX") != "":
		launcher, err := New("tmux", cfg, env)
		return launcher, err
	case env.Getenv("MUXY_SESSION_ID") != "" || env.Getenv("TERM_PROGRAM") == "muxy":
		launcher, err := New("muxy", cfg, env)
		return launcher, err
	case env.Getenv("TERM_PROGRAM") == "iTerm.app" || env.Getenv("LC_TERMINAL") == "iTerm2":
		launcher, err := New("iterm", cfg, env)
		return launcher, err
	}
	_, err := env.LookPath("tmux")
	if err != nil {
		return nil, ErrNoLauncher
	}
	launcher, err := New("tmux", cfg, env)
	return launcher, err
}
