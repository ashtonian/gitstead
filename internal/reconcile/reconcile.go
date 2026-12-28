// Package reconcile plans what brings tracked repos on disk in line with
// config, as actions of a plan.Plan.
//
// Every run compares three views of each object:
//
//   - desired: derived from config and this run's discovery (see Repos);
//   - applied: what gitstead last set, kept in state (path, origin URL, tags,
//     managed git config);
//   - actual: what is on disk now (see Observe).
//
// Desired against applied gives the actions of a plan. Actual against applied
// gives drift: a value gitstead set was changed by hand, which is reported and
// left alone unless drift is set to overwrite.
//
// Every action checks the disk before acting, so an interrupted apply is
// resumed by planning again: a clone whose directory already holds the repo is
// adopted, a move whose destination already holds the copy is recorded.
package reconcile

import "github.com/ashtonian/gitstead/internal/plan"

// Kinds of repo actions.
const (
	KindClone  plan.Kind = "clone"  // clone a repo, or re-clone one gone from disk
	KindAdopt  plan.Kind = "adopt"  // track a clone already at the desired path
	KindRename plan.Kind = "rename" // the provider renamed or transferred the repo
	KindURL    plan.Kind = "url"    // change the origin URL
	KindConfig plan.Kind = "config" // set or unset a managed git config key
	KindTags   plan.Kind = "tags"   // change tags or discovering rule (state only)
	KindMove   plan.Kind = "move"   // move a repo to its desired path
)
