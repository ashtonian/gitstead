package discovery

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
)

// tokenCommandTimeout bounds token_command, which may prompt or hang.
const tokenCommandTimeout = 30 * time.Second

// ResolveToken returns the token gitstead would use for a provider's API, or
// "" for none. Exported for diagnostics (gitstead doctor).
func ResolveToken(ctx context.Context, cfg config.Provider) (string, error) {
	token, err := resolveToken(ctx, cfg, defaultTokenEnvs(cfg.Type)...)
	return token, err
}

func defaultTokenEnvs(providerType string) []string {
	switch config.NormalizeProviderType(providerType) {
	case "github":
		names := []string{"GITHUB_TOKEN"}
		return names
	case "gitlab":
		names := []string{"GITLAB_TOKEN"}
		return names
	case "gitea":
		names := []string{"GITEA_TOKEN", "FORGEJO_TOKEN"}
		return names
	}
	return nil
}

// resolveToken returns a provider's token from the one source it configures:
// token, token_env or token_command. A configured source that yields nothing
// is an error -- never a reason to try another source, which would send one
// account's token to another account's API. Only a provider configuring none
// falls back to the type's default env vars, and then to no token, which is
// enough for public repos.
func resolveToken(ctx context.Context, cfg config.Provider, defaultEnvs ...string) (string, error) {
	switch {
	case cfg.Token != "":
		return cfg.Token, nil
	case cfg.TokenEnv != "":
		v := os.Getenv(cfg.TokenEnv)
		if v != "" {
			return v, nil
		}
		err := fmt.Errorf("provider %q: token_env %s is not set", cfg.Name, cfg.TokenEnv)
		return "", err
	case cfg.TokenCommand != "":
		token, err := runTokenCommand(ctx, cfg)
		return token, err
	}
	for _, env := range defaultEnvs {
		v := os.Getenv(env)
		if v != "" {
			return v, nil
		}
	}
	return "", nil
}

func runTokenCommand(ctx context.Context, cfg config.Provider) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", cfg.TokenCommand)
	// Killing sh leaves what it started; don't wait on it for the output.
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		i := strings.IndexByte(msg, '\n')
		if i >= 0 {
			msg = msg[:i]
		}
		err = fmt.Errorf("provider %q: token_command %q failed: %w: %s", cfg.Name, cfg.TokenCommand, err, msg)
		return "", err
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		err = fmt.Errorf("provider %q: token_command %q printed nothing", cfg.Name, cfg.TokenCommand)
		return "", err
	}
	return tok, nil
}
