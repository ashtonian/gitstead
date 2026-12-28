// Package plan is the engine that makes a set of changes: what an action is,
// the plan holding them, and applying one (see Plan.Apply). It knows nothing
// of repos or workspaces; their planners fill a plan with actions of their own
// kinds.
package plan

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/ashtonian/gitstead/internal/state"
)

// Kind names what an action does.
type Kind string

// Action is one change a plan makes.
type Action struct {
	Kind   Kind   `json:"kind"`
	Target string `json:"target"`          // repo key, or what the planner names: workspace/agent
	Field  string `json:"field,omitempty"` // the git config key, for a change to one
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
	Note   string `json:"note,omitempty"`
	// Disruptive actions move or delete directories that a shell, editor or
	// agent may be using; they wait for an explicit `gitstead apply`.
	Disruptive bool `json:"disruptive"`
	// Serial actions run one at a time, in plan order, after all the others.
	// Workspace actions are serial: their copies share records, and the
	// repos they are made from must be in place first.
	Serial bool `json:"-"`

	// Run makes the change on disk and returns what to record of it.
	Run RunFunc `json:"-"`
}

// Identity distinguishes actions that make the same change.
func (a Action) Identity() string {
	identity := strings.Join([]string{string(a.Kind), a.Target, a.Field, a.From, a.To}, "\x00")
	return identity
}

// RunFunc makes an action's change on disk, outside the state lock, and
// returns what to record of it.
type RunFunc func(ctx context.Context) (Outcome, error)

// Outcome is what an action did, and what of it to record.
type Outcome struct {
	// Info reports anything worth showing, such as where removed work was
	// archived.
	Info string
	// Record saves the change in state; nil when there is nothing to save. It
	// runs even when the action failed, for the part that was done. A record
	// that fails must leave the state as it found it, since it shares its
	// write with other actions' records.
	Record func(st *state.State) error
	// After, if set, runs once the record is saved; its info is added to the
	// action's.
	After func(ctx context.Context) (string, error)
	// Release, if set, runs last, whatever happened: it lets go of what Run
	// took for the action's whole course, such as a repo's lock.
	Release func()
}

// Drift is a value gitstead set that was changed by hand.
type Drift struct {
	Target   string `json:"target"`
	What     string `json:"what"`
	Recorded string `json:"recorded"` // what gitstead set
	Found    string `json:"found"`    // what is there now
	Wanted   string `json:"wanted"`   // what config wants
}

// Blocked is a change config asks for that gitstead will not make.
type Blocked struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

// Plan is the set of changes that bring disk and state in line with config.
type Plan struct {
	Actions []Action  `json:"actions"`
	Drift   []Drift   `json:"drift"`
	Blocked []Blocked `json:"blocked"`

	// record updates state with what this run observed (copy IDs, provider
	// IDs, discovery metadata). It changes nothing on disk beyond creating
	// missing copy IDs, so it runs whenever a plan is applied.
	record []Observation
}

// Observation is what a run observed of something tracked: it does what disk
// work recording it needs -- creating a missing copy ID -- before the state
// lock is taken, and returns the change that records it, applied under the
// lock; nil records nothing.
type Observation func(ctx context.Context) func(*state.State)

// AddObservation has o recorded whenever the plan is applied.
func (p *Plan) AddObservation(o Observation) {
	p.record = append(p.record, o)
}

// MarshalJSON writes empty lists as [] rather than null.
func (p *Plan) MarshalJSON() ([]byte, error) {
	type plan Plan
	out := plan(*p)
	if out.Actions == nil {
		out.Actions = []Action{}
	}
	if out.Drift == nil {
		out.Drift = []Drift{}
	}
	if out.Blocked == nil {
		out.Blocked = []Blocked{}
	}
	data, err := json.Marshal(out)
	return data, err
}

// Merge appends other's contents to p.
func (p *Plan) Merge(other *Plan) {
	p.Actions = append(p.Actions, other.Actions...)
	p.Drift = append(p.Drift, other.Drift...)
	p.Blocked = append(p.Blocked, other.Blocked...)
	p.record = append(p.record, other.record...)
}

// Split separates the plan's serial actions from the others. The parallel
// part, which applies first, keeps what this run observed.
func (p *Plan) Split() (parallel, serial *Plan) {
	parallel, serial = &Plan{record: p.record}, &Plan{}
	for _, a := range p.Actions {
		if a.Serial {
			serial.Actions = append(serial.Actions, a)
		} else {
			parallel.Actions = append(parallel.Actions, a)
		}
	}
	return parallel, serial
}

// Empty reports whether the plan changes nothing.
func (p *Plan) Empty() bool {
	empty := len(p.Actions) == 0 && len(p.Drift) == 0 && len(p.Blocked) == 0
	return empty
}

// Disruptive counts the plan's disruptive actions.
func (p *Plan) Disruptive() int {
	n := 0
	for _, a := range p.Actions {
		if a.Disruptive {
			n++
		}
	}
	return n
}

// ErrSkipped marks an action not run because an earlier action on the same
// target failed.
var ErrSkipped = errors.New("skipped: an earlier change to the same target failed")

// Result is the outcome of one action.
type Result struct {
	Action Action
	Info   string
	Err    error
}

// Safe selects the actions that move and delete nothing.
func Safe(a Action) bool {
	safe := !a.Disruptive
	return safe
}

// All selects every action.
func All(Action) bool { return true }

// None selects no action.
func None(Action) bool { return false }

// AutoFilter returns the actions reconcile.auto lets sync apply on its own.
func AutoFilter(auto string) func(Action) bool {
	switch auto {
	case "all":
		return All
	case "none":
		return None
	default:
		return Safe
	}
}
