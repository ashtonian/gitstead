package jump

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"runtime"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// EditorFor is the editor to open things in: config's editor, else visual,
// else editor, which are $VISUAL and $EDITOR; "" when none is set. cfg may be
// nil.
func EditorFor(cfg *config.Config, visual, editor string) string {
	if cfg != nil && cfg.Editor != "" {
		return cfg.Editor
	}
	if visual != "" {
		return visual
	}
	return editor
}

// Streams are the terminal an editor runs on.
type Streams struct {
	In       io.Reader
	Out, Err io.Writer
}

// RunEditor runs editor on path, from dir, on the terminal streams are. The
// editor is a shell command, so "code -n" works; the path goes in as an
// argument of its own, never read by the shell.
func RunEditor(ctx context.Context, streams Streams, editor, path, dir string) error {
	// An interrupt typed into the editor is the editor's: ending ctx must not
	// kill it with unsaved work.
	lasting := context.WithoutCancel(ctx)
	cmd := exec.CommandContext(lasting, "/bin/sh", "-c", editor+` "$1"`, "gitstead-edit", path)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = streams.In, streams.Out, streams.Err
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s: %w", editor, err)
		return err
	}
	return nil
}

// OpenWeb opens the page of target's repo, one of st's, on its host in a
// browser.
func OpenWeb(ctx context.Context, st *state.State, target Target) error {
	repo := st.Repos[target.Repo]
	if repo == nil || repo.Host == "" || repo.FullName == "" {
		err := fmt.Errorf("%s isn't one tracked repo, so it has no page to open", target.Label)
		return err
	}
	url := "https://" + repo.Host + "/" + repo.FullName
	if repourl.HasCredentials(url) {
		err := fmt.Errorf("%s's URL can't be opened", target.Label)
		return err
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	err := exec.CommandContext(ctx, opener, url).Run()
	if err != nil {
		err = fmt.Errorf("%s %s: %w", opener, url, err)
		return err
	}
	return nil
}
