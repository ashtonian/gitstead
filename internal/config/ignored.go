package config

import (
	"fmt"
	"strings"
)

// IgnoredConfig is what becomes of the files git ignores in a repo's
// workspace copies, and in its clone when that is deleted: which of them a
// copy is given, which an archive keeps, and whether a replica handed on is
// cleaned of them. Patterns are gitignore's, matched from the root of the
// repo and of each of its submodules.
type IgnoredConfig struct {
	// Carry names files a new or claimed copy is given from the repo's clone
	// when it lacks them, besides those the repo's own .worktreeinclude names.
	Carry []string `koanf:"carry" yaml:"carry,omitempty"`
	// Keep names the files an archive keeps when the folder holding them is
	// deleted, in place of those carried. Nil keeps those carried; an empty
	// list keeps none.
	Keep *[]string `koanf:"keep" yaml:"keep,omitempty"`
	// KeepMaxMB is how much of them one archive keeps, the smallest files
	// first; the rest are left out, and reported. 0 is no limit.
	KeepMaxMB int `koanf:"keep_max_mb" yaml:"keep_max_mb" default:"100" validate:"min=0"`
	// Clean deletes the ignored files of a replica handed to a new run or
	// subagent, those Keep names archived first, and runs its post_create
	// hooks again, so it starts as a new one does. Without it they stay.
	Clean bool `koanf:"clean" yaml:"clean"`
}

// IgnoredOverride sets IgnoredConfig fields for repos. A nil pointer means
// "not set"; an empty list names no files.
type IgnoredOverride struct {
	Carry     *[]string `koanf:"carry"       yaml:"carry,omitempty"`
	Keep      *[]string `koanf:"keep"        yaml:"keep,omitempty"`
	KeepMaxMB *int      `koanf:"keep_max_mb" yaml:"keep_max_mb,omitempty" validate:"omitempty,min=0"`
	Clean     *bool     `koanf:"clean"       yaml:"clean,omitempty"`
}

func (o *IgnoredOverride) apply(c *IgnoredConfig) {
	if o == nil {
		return
	}
	setIf(&c.Carry, o.Carry)
	if o.Keep != nil {
		c.Keep = o.Keep
	}
	setIf(&c.KeepMaxMB, o.KeepMaxMB)
	setIf(&c.Clean, o.Clean)
}

// IgnoredFor resolves what becomes of a repo's ignored files: the top-level
// settings, then each matching override's, each replacing what it sets.
func (c *Config) IgnoredFor(repoKey string) IgnoredConfig {
	resolved := c.IgnoredFiles
	for _, o := range c.Overrides {
		if matchesOverride(repoKey, o.Repos) {
			o.IgnoredFiles.apply(&resolved)
		}
	}
	return resolved
}

// validateIgnored rejects patterns that name nothing wherever they are set.
func validateIgnored(cfg *Config) error {
	check := func(where, list string, patterns []string) error {
		for i, p := range patterns {
			if strings.TrimSpace(p) == "" || strings.ContainsAny(p, "\n\x00") {
				err := fmt.Errorf("%s: ignored_files.%s[%d] is not one gitignore pattern", where, list, i)
				return err
			}
		}
		return nil
	}
	err := check("config", "carry", cfg.IgnoredFiles.Carry)
	if err != nil {
		return err
	}
	if cfg.IgnoredFiles.Keep != nil {
		err = check("config", "keep", *cfg.IgnoredFiles.Keep)
		if err != nil {
			return err
		}
	}
	for _, o := range cfg.Overrides {
		if o.IgnoredFiles == nil {
			continue
		}
		where := fmt.Sprintf("override %v", o.Repos)
		if o.IgnoredFiles.Carry != nil {
			err = check(where, "carry", *o.IgnoredFiles.Carry)
			if err != nil {
				return err
			}
		}
		if o.IgnoredFiles.Keep != nil {
			err = check(where, "keep", *o.IgnoredFiles.Keep)
			if err != nil {
				return err
			}
		}
	}
	return nil
}
