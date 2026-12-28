package config

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"text/template"

	pkgconfig "github.com/ashtonian/pkg/config"
	"github.com/go-playground/validator/v10"

	"github.com/ashtonian/gitstead/internal/repourl"
)

// tagValidator checks the struct tags, naming each field by its config key
// (providers[0].type, not Providers[0].Type). One is shared: it caches
// struct metadata and is safe for concurrent use.
var tagValidator = sync.OnceValue(func() *validator.Validate {
	v := validator.New()
	v.RegisterTagNameFunc(pkgconfig.FieldName)
	validRegex := func(fl validator.FieldLevel) bool {
		_, err := regexp.Compile(fl.Field().String())
		return err == nil
	}
	err := v.RegisterValidation("valid_regex", validRegex)
	if err != nil {
		panic(err)
	}
	return v
})

// Check validates a config built in memory as Load validates one it reads:
// the struct tags, then Validate.
func Check(cfg *Config) error {
	err := tagValidator().Struct(cfg)
	if err != nil {
		var fields validator.ValidationErrors
		if errors.As(err, &fields) {
			return describeFields(fields)
		}
		return err
	}
	err = cfg.validate()
	return err
}

// Validate checks the rules no struct tag states: names that must be
// unique, references that must resolve, settings that exclude each other.
// Load runs it after the tags pass (pkgconfig.Validatable).
func (c *Config) Validate() error {
	err := c.validate()
	if err != nil {
		return &invalidError{err}
	}
	return nil
}

func (c *Config) validate() error {
	err := validatePatterns(c)
	if err != nil {
		return err
	}
	_, err = template.New("path_template").Parse(c.PathTemplate)
	if err != nil {
		err = fmt.Errorf("invalid path_template %q: %w", c.PathTemplate, err)
		return err
	}

	// Check duplicate provider names, capturing each provider's type.
	provType := make(map[string]string)
	for _, p := range c.Providers {
		_, ok := provType[p.Name]
		if ok {
			err = fmt.Errorf("duplicate provider name: %q", p.Name)
			return err
		}
		sources := 0
		for _, s := range []string{p.Token, p.TokenEnv, p.TokenCommand} {
			if s != "" {
				sources++
			}
		}
		if sources > 1 {
			err = fmt.Errorf("provider %q: set one of token, token_env and token_command, not %d", p.Name, sources)
			return err
		}
		provType[p.Name] = NormalizeProviderType(p.Type)
	}

	// Check discovery rules reference valid providers and use selectors that are
	// valid for the provider's type.
	for _, r := range c.Discovery {
		typ, ok := provType[r.Provider]
		if !ok {
			err = fmt.Errorf("discovery rule %q references unknown provider %q (available: %v)",
				r.Name, r.Provider, providerNames(c.Providers))
			return err
		}
		err = validateSelector(r, typ)
		if err != nil {
			return err
		}
	}

	err = validateAccounts(c)
	if err != nil {
		return err
	}
	err = validateRemoteSync(c)
	if err != nil {
		return err
	}
	for i, mr := range c.Repos {
		err = checkManualRepo(i+1, mr)
		if err != nil {
			return err
		}
	}
	err = validateWorkspaces(c)
	if err != nil {
		return err
	}
	err = validateClone(c)
	if err != nil {
		return err
	}
	err = validateHooks(c)
	if err != nil {
		return err
	}
	err = validateIgnored(c)
	if err != nil {
		return err
	}
	err = validateFleets(c)
	return err
}

// filterRE matches the partial clone filters gitstead accepts.
var filterRE = regexp.MustCompile(`^(blob:none|blob:limit=[0-9]+[kmg]?|tree:[0-9]+)$`)

// validateClone checks clone filters and sparse directories wherever they
// are set.
func validateClone(cfg *Config) error {
	check := func(where string, filter *string, sparse *[]string) error {
		if filter != nil && *filter != "" && !filterRE.MatchString(*filter) {
			err := fmt.Errorf("%s: clone.filter %q: use blob:none, blob:limit=<size> or tree:<depth>", where, *filter)
			return err
		}
		if sparse != nil {
			for _, dir := range *sparse {
				err := checkSparseDir(dir)
				if err != nil {
					err = fmt.Errorf("%s: clone.sparse: %w", where, err)
					return err
				}
			}
		}
		return nil
	}
	err := check("config", &cfg.Clone.Filter, &cfg.Clone.Sparse)
	if err != nil {
		return err
	}
	for _, a := range cfg.Accounts {
		if a.Clone != nil {
			err = check(fmt.Sprintf("account %q", a.Name), a.Clone.Filter, a.Clone.Sparse)
			if err != nil {
				return err
			}
		}
	}
	for _, o := range cfg.Overrides {
		if o.Clone != nil {
			err = check(fmt.Sprintf("override %v", o.Repos), o.Clone.Filter, o.Clone.Sparse)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// checkSparseDir accepts a directory a cone-mode sparse checkout can name:
// relative to the repo's top, in clean form, with no wildcards.
func checkSparseDir(dir string) error {
	switch {
	case dir == "" || dir == ".":
		err := errors.New("an empty directory checks out everything; leave it out")
		return err
	case strings.HasPrefix(dir, "/"):
		err := fmt.Errorf("%q: give the directory relative to the repo's top, without a leading /", dir)
		return err
	case dir == ".." || strings.HasPrefix(dir, "../"):
		err := fmt.Errorf("%q is outside the repo", dir)
		return err
	case strings.ContainsAny(dir, "*?[]\\!"):
		err := fmt.Errorf("%q: name directories, without wildcards", dir)
		return err
	case path.Clean(dir) != dir:
		err := fmt.Errorf("%q: write it as %q", dir, path.Clean(dir))
		return err
	}
	return nil
}

// describeFields lists the struct-tag rules the config breaks, each on a
// line of its own, naming fields by their config keys.
func describeFields(errs validator.ValidationErrors) error {
	var msgs []string
	for _, e := range errs {
		_, field, _ := strings.Cut(e.Namespace(), ".") // drop the root type's name
		switch e.Tag() {
		case "required":
			msgs = append(msgs, fmt.Sprintf("%s is required", field))
		case "oneof":
			msgs = append(msgs, fmt.Sprintf("%s must be one of [%s] (got %q)", field, e.Param(), e.Value()))
		case "min":
			msgs = append(msgs, fmt.Sprintf("%s must be >= %s (got %v)", field, e.Param(), e.Value()))
		case "max":
			msgs = append(msgs, fmt.Sprintf("%s must be <= %s (got %v)", field, e.Param(), e.Value()))
		case "valid_regex":
			msgs = append(msgs, fmt.Sprintf("%s contains invalid regex %q", field, e.Value()))
		default:
			msgs = append(msgs, fmt.Sprintf("%s: failed %s validation", field, e.Tag()))
		}
	}
	err := fmt.Errorf("\n  %s", strings.Join(msgs, "\n  "))
	return err
}

func providerNames(providers []Provider) []string {
	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.Name
	}
	return names
}

// NormalizeProviderType maps provider type aliases to their canonical form
// ("forgejo" -> "gitea"). Unknown types are returned unchanged.
func NormalizeProviderType(t string) string {
	if t == "forgejo" {
		return "gitea"
	}
	return t
}

// validateSelector ensures a discovery rule uses selectors valid for the
// provider type: github/gitea use user/org; gitlab uses user/group. At most one
// selector may be set (empty = the authenticated user's own repos).
func validateSelector(r DiscoveryRule, typ string) error {
	// A raw search query owns the whole request: it is mutually exclusive with
	// scope selectors and with the structured filters (which it expresses itself).
	if r.Query != "" {
		if r.User != "" || r.Org != "" || r.Group != "" {
			err := fmt.Errorf("discovery rule %q: 'query' cannot be combined with user/org/group", r.Name)
			return err
		}
		if r.Visibility != "" || len(r.Languages) > 0 || len(r.Topics) > 0 || r.NamePattern != "" || len(r.Names) > 0 {
			err := fmt.Errorf("discovery rule %q: 'query' cannot be combined with visibility/languages/topics/name_pattern/names", r.Name)
			return err
		}
		return nil
	}
	set := 0
	for _, s := range []string{r.User, r.Org, r.Group} {
		if s != "" {
			set++
		}
	}
	if set > 1 {
		err := fmt.Errorf("discovery rule %q: set at most one of user/org/group", r.Name)
		return err
	}
	if len(r.Affiliation) > 0 && (typ != "github" || set > 0) {
		err := fmt.Errorf("discovery rule %q: 'affiliation' only applies to a github rule without user/org/group", r.Name)
		return err
	}
	switch typ {
	case "gitlab":
		if r.Org != "" {
			err := fmt.Errorf("discovery rule %q: 'org' is not valid for a gitlab provider (use 'group')", r.Name)
			return err
		}
	case "github", "gitea":
		if r.Group != "" {
			err := fmt.Errorf("discovery rule %q: 'group' is not valid for a %s provider (use 'org')", r.Name, typ)
			return err
		}
	}
	return nil
}

// validateAccounts checks account names are unique, every `account:`
// reference names one, and no two accounts claim the same owner on a host.
func validateAccounts(cfg *Config) error {
	names := map[string]bool{}
	claims := map[string]string{} // host + "\x00" + lower-case owner ("" for the whole host) -> account
	for _, a := range cfg.Accounts {
		if names[a.Name] {
			err := fmt.Errorf("duplicate account name: %q", a.Name)
			return err
		}
		if a.Signing.Mode == "required" && a.Signing.Key == "" && a.Signing.SigningFormat() != "openpgp" {
			err := fmt.Errorf("account %q: signing.mode required with format %s needs signing.key", a.Name, a.Signing.SigningFormat())
			return err
		}
		names[a.Name] = true
		owners := a.Owners
		if len(owners) == 0 {
			owners = []string{""}
		}
		for _, h := range a.Hosts {
			for _, o := range owners {
				claim := h + "\x00" + strings.ToLower(o)
				other, ok := claims[claim]
				if ok {
					what := "all of " + h
					if o != "" {
						what = h + "/" + o
					}
					err := fmt.Errorf("accounts %q and %q both cover %s", other, a.Name, what)
					return err
				}
				claims[claim] = a.Name
			}
		}
	}
	check := func(where, name string) error {
		if name != "" && !names[name] {
			err := fmt.Errorf("%s names unknown account %q", where, name)
			return err
		}
		return nil
	}
	for _, p := range cfg.Providers {
		err := check("provider "+p.Name, p.Account)
		if err != nil {
			return err
		}
	}
	for _, r := range cfg.Discovery {
		err := check("discovery rule "+r.Name, r.Account)
		if err != nil {
			return err
		}
	}
	for _, mr := range cfg.Repos {
		err := check("repos entry "+mr.Ref(), mr.Account)
		if err != nil {
			return err
		}
	}
	for _, o := range cfg.Overrides {
		err := check(fmt.Sprintf("override %v", o.Repos), o.Account)
		if err != nil {
			return err
		}
	}
	for _, s := range cfg.Sets {
		for _, name := range s.Accounts {
			err := check("set "+s.Name, name)
			if err != nil {
				return err
			}
		}
		for _, rule := range s.Rules {
			if !slices.ContainsFunc(cfg.Discovery, func(r DiscoveryRule) bool { return r.Name == rule }) {
				err := fmt.Errorf("set %s names unknown discovery rule %q", s.Name, rule)
				return err
			}
		}
	}
	return nil
}

// validatePatterns checks every glob config holds: over repo keys --
// overrides', sets', workspaces' and excludes' (see repourl.MatchKey) -- and
// over repo names, rules' and excludes'.
func validatePatterns(cfg *Config) error {
	check := func(where string, patterns []string) error {
		for _, p := range patterns {
			err := repourl.ValidatePattern(p)
			if err != nil {
				err = fmt.Errorf("%s: %w", where, err)
				return err
			}
		}
		return nil
	}
	for i, o := range cfg.Overrides {
		err := check(fmt.Sprintf("overrides[%d].repos", i), o.Repos)
		if err != nil {
			return err
		}
	}
	for _, s := range cfg.Sets {
		err := check("set "+s.Name, s.Repos)
		if err != nil {
			return err
		}
	}
	for _, w := range cfg.Workspaces {
		err := check("workspace "+w.Name, w.Repos)
		if err != nil {
			return err
		}
	}
	for i, e := range cfg.Exclude {
		where := fmt.Sprintf("exclude[%d]", i)
		err := check(where+".repos", e.Repos)
		if err != nil {
			return err
		}
		err = checkNameGlobs(where, "names", e.Names)
		if err != nil {
			return err
		}
	}
	for _, r := range cfg.Discovery {
		where := fmt.Sprintf("discovery rule %q", r.Name)
		err := checkNameGlobs(where, "names", r.Names)
		if err != nil {
			return err
		}
		if slices.Contains(r.Skip, "") {
			err = fmt.Errorf("%s: skip: an empty name skips nothing; leave it out", where)
			return err
		}
	}
	return nil
}
