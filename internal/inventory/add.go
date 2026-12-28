package inventory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
)

// AddReporter hears what adding repos does while it goes on with the rest.
type AddReporter interface {
	// AlreadyTracked hears of a repo that is left as it is.
	AlreadyTracked(key string)
	// Previewed hears, on a dry run, what adding a repo would change.
	Previewed(planned *plan.Plan)
	// Planned hears a plan about to be applied.
	Planned(planned *plan.Plan)
	// Applied hears how applying it went.
	Applied(applied converge.Applied)
}

// Added is what tracking repos by hand did: nothing at all when they were
// tracked already.
type Added struct {
	// Preview is what it would change, on a dry run.
	Preview *plan.Plan
	// Applied is what it changed.
	Applied *converge.Applied
	// ManifestErr is why repos it tracked aren't in the shared manifest.
	ManifestErr error
}

// add plans tracking one repo added by hand -- cloning it, or adopting the
// clone already at its path -- and applies the plan unless dryRun. A repo it
// tracks goes in the shared manifest, if config names one, so every machine
// reading it has the repo too.
func (s *Service) add(ctx context.Context, repo reconcile.Repo, dryRun bool, report AddReporter) Added {
	desired := map[string]reconcile.Repo{repo.Key: repo}
	paths := reconcile.RepoPaths(desired, s.st)
	seen := reconcile.Observe(ctx, paths, 1, s.cfg.Sync.InspectTimeout)
	planned := s.repos.PlanRepos(desired, s.st, seen, false)
	if dryRun {
		report.Previewed(planned)
		preview := Added{Preview: planned}
		return preview
	}
	report.Planned(planned)
	applied := s.changes.Apply(ctx, converge.RepoPlan(planned), plan.All)
	report.Applied(applied)
	manifestErr := s.recordInManifest(ctx, repo.Key)
	added := Added{Applied: &applied, ManifestErr: manifestErr}
	return added
}

// CloneRequest is one repo to clone.
type CloneRequest struct {
	URL string
	// Path is where its clone goes; "" for where config puts it.
	Path string
	Tags []string
}

// Clone clones one repo and tracks it, as added by hand.
func (s *Service) Clone(ctx context.Context, req CloneRequest, report AddReporter) (Added, error) {
	err := repourl.CheckNoCredentials(req.URL)
	if err != nil {
		return Added{}, err
	}
	id, err := repourl.Parse(req.URL)
	if err != nil {
		err = fmt.Errorf("parsing URL: %w", err)
		return Added{}, err
	}
	_, tracked := s.st.Repos[id.Key()]
	if tracked {
		err = fmt.Errorf("repo %s is already tracked", id.Key())
		return Added{}, err
	}
	var path string
	if req.Path == "" {
		path, err = reconcile.TemplatePath(s.cfg, id.Key(), id.Host, id.Owner, id.Name, id.FullName)
	} else {
		path, err = filepath.Abs(config.ExpandHome(req.Path))
	}
	if err != nil {
		return Added{}, err
	}
	repo := reconcile.HandAdded(s.cfg, id, path, req.Tags)
	added := s.add(ctx, repo, false, report)
	return added, nil
}

// AdoptOptions are how clones already on disk are adopted.
type AdoptOptions struct {
	Tags []string
	// DryRun plans tracking each clone and changes nothing.
	DryRun bool
}

// Adopt tracks the clone at path where it is, as added by hand. One whose
// repo is tracked already is left alone.
func (s *Service) Adopt(ctx context.Context, path string, opts AdoptOptions, report AddReporter) (Added, error) {
	clone, err := filepath.Abs(path)
	if err != nil {
		err = fmt.Errorf("resolving path: %w", err)
		return Added{}, err
	}
	if !gitops.HasGitDir(clone) {
		err = fmt.Errorf("%s is not a git repository", clone)
		return Added{}, err
	}
	id, err := gitops.ParseRemoteURL(ctx, clone)
	if err != nil {
		err = fmt.Errorf("parsing remote URL: %w", err)
		return Added{}, err
	}
	err = repourl.CheckNoCredentials(id.URL)
	if err != nil {
		err = fmt.Errorf("origin of %s: %w", clone, err)
		return Added{}, err
	}
	_, tracked := s.st.Repos[id.Key()]
	if tracked {
		report.AlreadyTracked(id.Key())
		return Added{}, nil
	}
	repo := reconcile.HandAdded(s.cfg, id, clone, opts.Tags)
	added := s.add(ctx, repo, opts.DryRun, report)
	return added, nil
}

// ScanReporter hears what adopting every clone under a directory does while
// it goes on with the rest.
type ScanReporter interface {
	AddReporter
	// ClonesFound hears how many clones there are, before the first is
	// adopted.
	ClonesFound(n int)
	// CloneAdopted hears how adopting one went.
	CloneAdopted(adopted AdoptedClone)
}

// AdoptedClone is what adopting one clone did. Err is why nothing was tried
// for it, nil when something was.
type AdoptedClone struct {
	Path  string
	Added Added
	Err   error
}

// AdoptAll adopts every clone under dir. One that can't be is left alone and
// the rest go on.
func (s *Service) AdoptAll(ctx context.Context, dir string, opts AdoptOptions, report ScanReporter) ([]AdoptedClone, error) {
	paths, err := s.clonesUnder(dir)
	if err != nil {
		return nil, err
	}
	report.ClonesFound(len(paths))
	clones := make([]AdoptedClone, 0, len(paths))
	for _, path := range paths {
		added, adoptErr := s.Adopt(ctx, path, opts, report)
		adopted := AdoptedClone{Path: path, Added: added, Err: adoptErr}
		report.CloneAdopted(adopted)
		clones = append(clones, adopted)
	}
	return clones, nil
}

// clonesUnder are the paths of the clones under dir, but for one still being
// made and those archived on purpose. What can't be read is passed over.
func (s *Service) clonesUnder(dir string) ([]string, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		err = fmt.Errorf("resolving path: %w", err)
		return nil, err
	}
	var clones []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || !d.IsDir() {
			return nil
		}
		if gitops.IsStaging(d.Name()) || path == s.cfg.Backup.ArchiveDir {
			return filepath.SkipDir
		}
		if d.Name() == ".git" {
			clone := filepath.Dir(path)
			clones = append(clones, clone)
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("scanning directory: %w", err)
		return nil, err
	}
	return clones, nil
}
