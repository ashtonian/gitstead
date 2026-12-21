package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"charm.land/huh/v2"
	"golang.org/x/term"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/jump"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/shellutil"
)

// targetFlags pick a place gitstead knows from a short query.
type targetFlags struct {
	Query []string `arg:"" help:"Part of a repo, workspace or agent name: app, acme/api, app 2." predictor:"target"`
	Kind  string   `help:"Only consider this kind: repo, workspace, agent or copy." enum:",repo,workspace,agent,copy" default:""`
}

// resolve finds the one target the query means. When several fit equally
// well it asks which, on a terminal, else lists them.
func (f targetFlags) resolve(ctx *Context) (jump.Target, error) {
	st, err := ctx.LoadState()
	if err != nil {
		return jump.Target{}, err
	}
	query := strings.Join(f.Query, " ")
	best := jump.Best(jump.Find(jump.OfKind(jump.Targets(st), f.Kind), query))
	switch {
	case len(best) == 0:
		err = fmt.Errorf("nothing matches %q; `gitstead status` and `gitstead ws ls` list what gitstead knows", query)
		return jump.Target{}, err
	case len(best) == 1:
		target := best[0].Target
		return target, nil
	}
	cantAsk := ctx.JSON || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stderr.Fd()))
	if cantAsk {
		var labels []string
		for _, m := range best {
			labels = append(labels, m.Label)
		}
		err = fmt.Errorf("%q matches %s; give more of the name", query, strings.Join(labels, ", "))
		return jump.Target{}, err
	}
	var opts []huh.Option[int]
	for i, m := range best {
		opts = append(opts, huh.NewOption(fmt.Sprintf("%s  %s", m.Label, tildify(m.Path)), i))
	}
	chosen := 0
	// The picker draws on stderr: stdout carries the answer, often into $(...).
	err = huh.NewForm(huh.NewGroup(huh.NewSelect[int]().Title("Which one?").Options(opts...).Value(&chosen))).
		WithOutput(os.Stderr).Run()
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

func (c *PathCmd) Run(ctx *Context) error {
	t, err := c.resolve(ctx)
	if err != nil {
		return err
	}
	if ctx.JSON {
		err = ctx.Emit(targetJSON(t))
		return err
	}
	fmt.Println(t.Path)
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

func (c *CdCmd) Run(ctx *Context) error {
	t, err := c.resolve(ctx)
	if err != nil {
		return err
	}
	if ctx.JSON {
		err = ctx.Emit(targetJSON(t))
		return err
	}
	fmt.Println(t.Path)
	fd := os.Stdout.Fd()
	if term.IsTerminal(int(fd)) {
		fmt.Fprintf(os.Stderr, "gitstead can't change your shell's directory itself; add `eval \"$(gitstead shell-init %s)\"` to your shell's rc file and `gitstead cd` will.\n", shellName())
	}
	return nil
}

// OpenCmd opens a place gitstead knows in your editor, or its repo's page in
// a browser.
type OpenCmd struct {
	targetFlags
	Web bool `help:"Open the repo's page on its host in a browser instead."`
}

func (c *OpenCmd) Run(ctx *Context) error {
	if ctx.JSON {
		err := errNoJSON("open, which hands the folder to your editor or browser,")
		return err
	}
	t, err := c.resolve(ctx)
	if err != nil {
		return err
	}
	if c.Web {
		err = c.openWeb(ctx, t)
		return err
	}
	cfg, err := ctx.LoadConfig()
	if err != nil {
		return err
	}
	editor := editorFor(cfg)
	if editor == "" {
		err = errors.New("no editor: set editor in config, or $VISUAL or $EDITOR")
		return err
	}
	err = runEditor(editor, t.Path, t.Path)
	return err
}

// editorFor is the editor to open things in: config's editor, else $VISUAL,
// else $EDITOR; "" when none is set. cfg may be nil.
func editorFor(cfg *config.Config) string {
	editor := ""
	if cfg != nil {
		editor = cfg.Editor
	}
	for _, v := range []string{"VISUAL", "EDITOR"} {
		if editor == "" {
			editor = os.Getenv(v)
		}
	}
	return editor
}

// runEditor runs editor on path, from dir, on this terminal. The editor is a
// shell command, so "code -n" works; the path goes in as an argument of its
// own, never read by the shell.
func runEditor(editor, path, dir string) error {
	cmd := exec.Command("/bin/sh", "-c", editor+` "$1"`, "gitstead-edit", path)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s: %w", editor, err)
		return err
	}
	return nil
}

func (c *OpenCmd) openWeb(ctx *Context, t jump.Target) error {
	st, err := ctx.LoadState()
	if err != nil {
		return err
	}
	repo := st.Repos[t.Repo]
	if repo == nil || repo.Host == "" || repo.FullName == "" {
		err = fmt.Errorf("%s isn't one tracked repo, so it has no page to open", t.Label)
		return err
	}
	url := "https://" + repo.Host + "/" + repo.FullName
	if repourl.HasCredentials(url) {
		err = fmt.Errorf("%s's URL can't be opened", t.Label)
		return err
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	err = exec.Command(opener, url).Run()
	if err != nil {
		err = fmt.Errorf("%s %s: %w", opener, url, err)
		return err
	}
	return nil
}

// ShellInitCmd prints the shell integration: a gitstead function whose cd
// changes the shell's directory, and which hands everything else to the
// program, and tab completion of gitstead's commands, flags and arguments.
type ShellInitCmd struct {
	Shell string `arg:"" help:"Your shell: bash, zsh or fish." enum:"bash,zsh,fish"`
}

func (c *ShellInitCmd) Run(ctx *Context) error {
	if ctx.JSON {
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
		fmt.Printf(`# gitstead shell integration: gitstead cd <query> changes directory.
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
		fmt.Printf(`# gitstead shell integration: gitstead cd <query> changes directory.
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
func shellName() string {
	sh := os.Getenv("SHELL")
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
