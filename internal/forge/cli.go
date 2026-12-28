package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// CLI is how gh or glab is run: in a copy of the repository, in an environment
// that says as whom.
type CLI struct {
	Dir string
	Env []string
}

// run runs name and returns what it prints on stdout. An error has what it
// said.
func (c CLI) run(ctx context.Context, name string, args ...string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		err = fmt.Errorf("%s isn't installed", name)
		return "", err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	out := strings.TrimSpace(stdout.String())
	if err == nil {
		return out, nil
	}
	stopped := ctx.Err()
	if stopped != nil {
		err = fmt.Errorf("%s %s: %w", name, strings.Join(args[:2], " "), stopped)
		return out, err
	}
	said := strings.TrimSpace(stderr.String() + "\n" + out)
	if said == "" {
		said = err.Error()
	}
	err = &cliError{command: name + " " + strings.Join(args[:2], " "), said: said}
	return out, err
}

// runJSON runs name and decodes the JSON it prints into v.
func (c CLI) runJSON(ctx context.Context, v any, name string, args ...string) error {
	out, err := c.run(ctx, name, args...)
	if err != nil {
		return err
	}
	err = json.Unmarshal([]byte(out), v)
	if err != nil {
		err = fmt.Errorf("reading the answer of %s %s: %w", name, strings.Join(args[:2], " "), err)
	}
	return err
}

// cliError is gh or glab failing, with what it said.
type cliError struct {
	command, said string
}

func (e *cliError) Error() string {
	said := strings.Join(strings.Fields(e.said), " ")
	text := e.command + ": " + said
	return text
}

// existing is the URL a failed command to open a request names as the one
// already open, and whether there is one.
func existing(err error) (url string, exists bool) {
	var failed *cliError
	if !errors.As(err, &failed) || !strings.Contains(failed.said, "already exists") {
		return "", false
	}
	url = lastURL(failed.said)
	return url, true
}

// lastURL is the last http(s) URL in text.
func lastURL(text string) string {
	fields := strings.Fields(text)
	for i := len(fields) - 1; i >= 0; i-- {
		if strings.HasPrefix(fields[i], "https://") || strings.HasPrefix(fields[i], "http://") {
			url := strings.TrimRight(fields[i], ".,)")
			return url
		}
	}
	return ""
}
