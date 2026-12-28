package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/jump"
	"github.com/ashtonian/gitstead/internal/shellutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// targetFlags pick a place gitstead knows from a short query.
type targetFlags struct {
	Query []string `arg:"" help:"Part of a repo, workspace or agent name: app, acme/api, app 2." predictor:"target"`
	Kind  string   `help:"Only consider this kind: repo, workspace, agent or copy." enum:",repo,workspace,agent,copy" default:""`
}

// resolve finds the one target the query means. When several fit equally
// well it asks which, on a terminal, else lists them.
func (f targetFlags) resolve(ctx context.Context, rt *Runtime, st *state.State) (jump.Target, error) {
	query := strings.Join(f.Query, " ")
	best := jump.Best(jump.Find(jump.OfKind(jump.Targets(st), f.Kind), query))
	switch {
	case len(best) == 0:
		err := fmt.Errorf("nothing matches %q; `gitstead status` and `gitstead ws ls` list what gitstead knows", query)
		return jump.Target{}, err
	case len(best) == 1:
		target := best[0].Target
		return target, nil
	}
	pick := rt.picker()
	if pick == nil {
		var labels []string
		for _, m := range best {
			labels = append(labels, m.Label)
		}
		err := fmt.Errorf("%q matches %s; give more of the name", query, strings.Join(labels, ", "))
		return jump.Target{}, err
	}
	var options []string
	for _, m := range best {
		option := fmt.Sprintf("%s  %s", m.Label, rt.tildify(m.Path))
		options = append(options, option)
	}
	chosen, err := pick(ctx, "Which one?", "", options)
	if err != nil {
		return jump.Target{}, err
	}
	target := best[chosen].Target
	return target, nil
}

// PathCmd prints the path of a place gitstead knows.
type PathCmd struct {
	targetFlags
}

func (c *PathCmd) Run(ctx context.Context, rt *Runtime) error {
	s, err := openState(rt)
	if err != nil {
		return err
	}
	t, err := c.resolve(ctx, rt, s.st)
	if err != nil {
		return err
	}
	if rt.JSON {
		err = rt.Emit(targetJSON(t))
		return err
	}
	fmt.Fprintln(rt.Out, t.Path)
	return nil
}

// targetJSON is a place gitstead knows, as path --json prints it.
func targetJSON(t jump.Target) map[string]string {
	fields := map[string]string{"label": t.Label, "kind": t.Kind, "path": t.Path, "repo": t.Repo}
	return fields
}

// CdCmd changes the shell's directory to a place gitstead knows. A program
// can't change its shell's directory, so the function shell-init prints does
// it; without that function this prints the path, and says how to set it up.
type CdCmd struct {
	targetFlags
}

func (c *CdCmd) Run(ctx context.Context, rt *Runtime) error {
	s, err := openState(rt)
	if err != nil {
		return err
	}
	t, err := c.resolve(ctx, rt, s.st)
	if err != nil {
		return err
	}
	if rt.JSON {
		err = rt.Emit(targetJSON(t))
		return err
	}
	fmt.Fprintln(rt.Out, t.Path)
	if isTerminal(rt.Out) {
		fmt.Fprintf(rt.Err, "gitstead can't change your shell's directory itself; add `eval \"$(gitstead shell-init %s)\"` to your shell's rc file and `gitstead cd` will.\n", shellName(rt.Getenv))
	}
	return nil
}

// OpenCmd opens a place gitstead knows in your editor, or its repo's page in
// a browser.
type OpenCmd struct {
	targetFlags
	Web bool `help:"Open the repo's page on its host in a browser instead."`
}

func (c *OpenCmd) Run(ctx context.Context, rt *Runtime) error {
	if rt.JSON {
		err := errNoJSON("open, which hands the folder to your editor or browser,")
		return err
	}
	s, err := openState(rt)
	if err != nil {
		return err
	}
	t, err := c.resolve(ctx, rt, s.st)
	if err != nil {
		return err
	}
	if c.Web {
		err = jump.OpenWeb(ctx, s.st, t)
		return err
	}
	s, err = openConfig(ctx, rt)
	if err != nil {
		return err
	}
	editor := rt.editor(s.cfg)
	if editor == "" {
		err = errors.New("no editor: set editor in config, or $VISUAL or $EDITOR")
		return err
	}
	streams := jump.Streams{In: rt.In, Out: rt.Out, Err: rt.Err}
	err = jump.RunEditor(ctx, streams, editor, t.Path, t.Path)
	return err
}

// editor is the editor to open things in, "" when none is set. cfg may be nil.
func (rt *Runtime) editor(cfg *config.Config) string {
	editor := jump.EditorFor(cfg, rt.Getenv("VISUAL"), rt.Getenv("EDITOR"))
	return editor
}

// ShellInitCmd prints the shell integration: a gitstead function whose cd
// changes the shell's directory, and which hands everything else to the
// program, and tab completion of gitstead's commands, flags and arguments.
type ShellInitCmd struct {
	Shell string `arg:"" help:"Your shell: bash, zsh or fish." enum:"bash,zsh,fish"`
}

func (c *ShellInitCmd) Run(ctx context.Context, rt *Runtime) error {
	if rt.JSON {
		err := errNoJSON("shell-init, which prints shell code,")
		return err
	}
	// Completion runs this binary, by its path, with the command line in
	// COMP_LINE (see kongplete.Complete in main).
	bin, err := os.Executable()
	if err != nil {
		err = fmt.Errorf("finding the gitstead binary for completion: %w", err)
		return err
	}
	bin = shellutil.Quote(bin)
	switch c.Shell {
	case "fish":
		fmt.Fprintf(rt.Out, `# gitstead shell integration: gitstead cd <query> changes directory.
function gitstead
    if test (count $argv) -gt 0; and test $argv[1] = cd
        set -l dir (command gitstead path $argv[2..-1]); and cd $dir
    else
        command gitstead $argv
    end
end
# Tab completion.
function __complete_gitstead
    set -lx COMP_LINE (commandline -cp)
    test -z (commandline -ct)
    and set COMP_LINE "$COMP_LINE "
    %s
end
complete -f -c gitstead -a "(__complete_gitstead)"
`, bin)
	default:
		compinit := ""
		if c.Shell == "zsh" {
			// zsh runs bash completion through bashcompinit, which needs
			// the completion system (compinit) loaded first.
			compinit = "(( $+functions[compdef] )) || { autoload -U +X compinit && compinit }\nautoload -U +X bashcompinit && bashcompinit\n"
		}
		fmt.Fprintf(rt.Out, `# gitstead shell integration: gitstead cd <query> changes directory.
gitstead() {
  if [ "$1" = cd ]; then
    shift
    local dir
    dir=$(command gitstead path "$@") && [ -n "$dir" ] && cd -- "$dir"
  else
    command gitstead "$@"
  fi
}
# Tab completion.
%scomplete -o default -C %s gitstead
`, compinit, bin)
	}
	return nil
}

// shellName is the user's shell's name, for instructions.
func shellName(getenv func(string) string) string {
	sh := getenv("SHELL")
	i := strings.LastIndex(sh, "/")
	if i >= 0 {
		sh = sh[i+1:]
	}
	switch sh {
	case "bash", "zsh", "fish":
		return sh
	}
	return "zsh"
}
