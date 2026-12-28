package cmd

import (
	"context"
	"os"

	"charm.land/huh/v2"
	"golang.org/x/term"
)

// Picker puts a choice to whoever is at the terminal: title, and note
// below it when there is one, over options. It returns the index of the
// option chosen; huh.ErrUserAborted when they leave without choosing.
type Picker func(ctx context.Context, title, note string, options []string) (int, error)

// picker is how c asks whoever is at the terminal to choose (Context.Pick);
// nil when no one is there to ask: --json, or stdin or stderr not a
// terminal, as in a script or under an agent.
func (rt *Runtime) picker() Picker {
	if rt.Pick != nil {
		return rt.Pick
	}
	if rt.JSON {
		return nil
	}
	stdin := term.IsTerminal(int(os.Stdin.Fd()))
	stderr := term.IsTerminal(int(os.Stderr.Fd()))
	if !stdin || !stderr {
		return nil
	}
	return terminalPicker
}

// terminalPicker asks with a huh select drawn on stderr: stdout may carry a
// command's answer, often into $(...).
func terminalPicker(ctx context.Context, title, note string, options []string) (int, error) {
	opts := make([]huh.Option[int], 0, len(options))
	for i, o := range options {
		opt := huh.NewOption(o, i)
		opts = append(opts, opt)
	}
	chosen := 0
	sel := huh.NewSelect[int]().Title(title).Options(opts...).Value(&chosen)
	if note != "" {
		sel = sel.Description(note)
	}
	form := huh.NewForm(huh.NewGroup(sel)).WithOutput(os.Stderr)
	err := form.RunWithContext(ctx)
	if err != nil {
		return 0, err
	}
	return chosen, nil
}
