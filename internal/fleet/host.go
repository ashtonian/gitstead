package fleet

import (
	"bytes"
	"cmp"
	"context"
	"os/exec"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/shellutil"
)

// Host is the gitstead of a fleet on another machine, reached over ssh.
type Host struct {
	name, command string
	terminal      Terminal
}

// NewHost returns the gitstead on f's host, which talks to terminal.
func NewHost(f *config.Fleet, terminal Terminal) *Host {
	host := &Host{name: f.Host, command: cmp.Or(f.RemoteCommand, "gitstead"), terminal: terminal}
	return host
}

// Run runs gitstead with args there, on this terminal.
func (h *Host) Run(ctx context.Context, args ...string) error {
	ssh := h.ssh(ctx, args, "-t")
	ssh.Stdout = h.terminal.Out
	err := ssh.Run()
	return err
}

// Document runs gitstead with args and --json there, and returns what it
// printed, also when it failed.
func (h *Host) Document(ctx context.Context, args ...string) ([]byte, error) {
	args = append(args, "--json")
	// Without -t: a terminal would mix the remote's stderr into its JSON.
	ssh := h.ssh(ctx, args)
	var out bytes.Buffer
	ssh.Stdout = &out
	err := ssh.Run()
	doc := out.Bytes()
	return doc, err
}

// ssh runs gitstead with args on the host. It ends when the connection does,
// not with ctx: killed, ssh would leave a terminal it has in raw mode so.
func (h *Host) ssh(ctx context.Context, args []string, options ...string) *exec.Cmd {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellutil.Quote(a)
	}
	line := h.command + " " + strings.Join(quoted, " ")
	sshArgs := append(options, h.name, line)
	cmd := exec.CommandContext(context.WithoutCancel(ctx), "ssh", sshArgs...)
	cmd.Stdin, cmd.Stderr = h.terminal.In, h.terminal.Err
	return cmd
}
