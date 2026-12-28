package cmd

import (
	"fmt"
	"io"

	"charm.land/huh/v2"
	"golang.org/x/term"
)

// descriptor is a stream that is a file, as the process's own are. One that
// isn't, such as a test's buffer, is no terminal.
type descriptor interface {
	Fd() uintptr
}

// isTerminal reports whether stream, a reader or a writer, is a terminal.
func isTerminal(stream any) bool {
	file, ok := stream.(descriptor)
	if !ok {
		return false
	}
	terminal := term.IsTerminal(int(file.Fd()))
	return terminal
}

// terminalWidth is how many columns the terminal out writes to has, 0 when
// it is not one.
func terminalWidth(out io.Writer) int {
	file, ok := out.(descriptor)
	if !ok {
		return 0
	}
	width, _, err := term.GetSize(int(file.Fd()))
	if err != nil {
		return 0
	}
	return width
}

// readYes reads the answer to a yes/no question. Anything but y is no.
func readYes(in io.Reader) bool {
	var answer string
	// An answer that can't be read stays empty, which is a no.
	_, _ = fmt.Fscanln(in, &answer)
	yes := answer == "y" || answer == "Y"
	return yes
}

// runForm asks form's questions on the terminal. huh draws a form on stderr,
// and where it can't draw (TERM=dumb) asks line by line on stdout.
func (rt *Runtime) runForm(form *huh.Form) error {
	out := rt.Err
	if rt.Getenv("TERM") == "dumb" {
		out = rt.Out
	}
	err := form.WithInput(rt.In).WithOutput(out).Run()
	return err
}

// runField asks one question on the terminal.
func (rt *Runtime) runField(field huh.Field) error {
	form := huh.NewForm(huh.NewGroup(field)).WithShowHelp(false)
	err := rt.runForm(form)
	return err
}
