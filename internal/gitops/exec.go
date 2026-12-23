package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/procutil"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/shellutil"
)

// batchEnv keeps git and its helpers from waiting on a person: gitstead runs
// git in parallel and unattended, where a prompt can only hang the run.
var batchEnv = []string{
	"GIT_TERMINAL_PROMPT=0",     // git's own username/password prompt
	"GCM_INTERACTIVE=never",     // Git Credential Manager's dialogs
	"SSH_ASKPASS_REQUIRE=never", // ssh's graphical passphrase prompt
}

// BatchEnv is the environment that keeps git and its helpers from prompting,
// for other programs gitstead runs unattended.
func BatchEnv() []string {
	env := slices.Clone(batchEnv)
	return env
}

// killGrace bounds how long Wait waits for output after git is killed; a
// helper git started (ssh, git-remote-https) can hold the pipes open.
const killGrace = 5 * time.Second

// newGit builds a git command that cannot prompt. It runs in a session of
// its own, without a controlling terminal, so ssh fails instead of asking for
// a passphrase or to trust a host key; when ctx ends, the whole session --
// ssh and credential helpers included -- is killed.
func newGit(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	environ := append(os.Environ(), batchEnv...)
	cmd.Env = append(environ, env...)
	procutil.Detach(cmd, killGrace)
	return cmd
}

// gitCommand builds a git invocation in repoPath with env appended to the
// process environment. --no-optional-locks keeps read-only commands such as
// status from refreshing the index under an agent's running git command.
func gitCommand(ctx context.Context, repoPath string, env []string, args ...string) *exec.Cmd {
	inRepo := append([]string{"--no-optional-locks", "-C", repoPath}, args...)
	cmd := newGit(ctx, env, inRepo...)
	return cmd
}

// runGit runs cmd and returns its stdout, folding stderr into the error.
func runGit(cmd *exec.Cmd, args []string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		command := repourl.Redact("git " + strings.Join(args, " "))
		said := repourl.Redact(strings.TrimSpace(stderr.String()))
		err = &CommandError{Command: command, Err: err, Stderr: said, Output: stdout.Bytes()}
		return nil, err
	}
	out := stdout.Bytes()
	return out, nil
}

// CommandError is a git command that failed: what ran, how it ended and
// what it wrote to stderr, the first and last with credentials redacted.
// Output is what it had written to stdout by then, as it wrote it.
type CommandError struct {
	Command string
	Err     error
	Stderr  string
	Output  []byte
}

func (e *CommandError) Error() string {
	text := fmt.Sprintf("%s: %v\n%s", e.Command, e.Err, e.Stderr)
	return text
}

func (e *CommandError) Unwrap() error { return e.Err }

// Reason is the line of what git wrote that says why it failed: the first
// it marks fatal: or error:, else the first; "" when it wrote nothing.
func (e *CommandError) Reason() string {
	lines := strings.Split(e.Stderr, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "fatal:") || strings.HasPrefix(trimmed, "error:") {
			return trimmed
		}
	}
	first := strings.TrimSpace(lines[0])
	return first
}

// Git executes a git command in the given repo directory and returns stdout
// with surrounding whitespace trimmed. Use GitOutput when the bytes matter.
func Git(ctx context.Context, repoPath string, args ...string) (string, error) {
	out, err := GitOutput(ctx, repoPath, args...)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(out))
	return trimmed, nil
}

// GitOutput executes a git command in the given repo directory and returns
// stdout unchanged. Patches need this: trimming drops the final newline and
// leaves a patch git refuses to apply.
func GitOutput(ctx context.Context, repoPath string, args ...string) ([]byte, error) {
	cmd := gitCommand(ctx, repoPath, nil, args...)
	out, err := runGit(cmd, args)
	return out, err
}

// GitWithSSHKey executes a git command with a custom SSH key.
func GitWithSSHKey(ctx context.Context, repoPath, sshKeyPath string, args ...string) (string, error) {
	var env []string
	if sshKeyPath != "" {
		env = []string{gitSSHCommandEnv(sshKeyPath)}
	}
	cmd := gitCommand(ctx, repoPath, env, args...)
	out, err := runGit(cmd, args)
	trimmed := strings.TrimSpace(string(out))
	return trimmed, err
}

// gitWithEnv executes a git command with env appended to the process
// environment and returns stdout trimmed of surrounding whitespace.
func gitWithEnv(ctx context.Context, repoPath string, env []string, args ...string) (string, error) {
	cmd := gitCommand(ctx, repoPath, env, args...)
	out, err := runGit(cmd, args)
	trimmed := strings.TrimSpace(string(out))
	return trimmed, err
}

// gitWithStdin is gitWithEnv with stdin fed to the command.
func gitWithStdin(ctx context.Context, repoPath string, env []string, stdin []byte, args ...string) (string, error) {
	cmd := gitCommand(ctx, repoPath, env, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := runGit(cmd, args)
	trimmed := strings.TrimSpace(string(out))
	return trimmed, err
}

// GitExitCode runs a git command and returns just the exit code.
func GitExitCode(ctx context.Context, repoPath string, args ...string) int {
	cmd := gitCommand(ctx, repoPath, nil, args...)
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if cmd.ProcessState == nil {
		return -1
	}
	code := cmd.ProcessState.ExitCode()
	return code
}

// gitSSHCommandEnv builds the GIT_SSH_COMMAND env entry pointing git at a
// specific SSH key. The key path is shell-quoted because git runs
// GIT_SSH_COMMAND through the shell, so an unquoted path containing spaces
// would otherwise be split into separate arguments.
func gitSSHCommandEnv(sshKeyPath string) string {
	entry := fmt.Sprintf(
		"GIT_SSH_COMMAND=ssh -i %s -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new",
		shellutil.Quote(sshKeyPath),
	)
	return entry
}
