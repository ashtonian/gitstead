// Package layers holds the module's package boundaries. It has no code of
// its own: its tests read the source of every package and fail on whatever
// breaks one of the rules below.
//
// # Layers
//
// The packages form seven layers, top to bottom: main, the CLI, use cases,
// workspaces, repositories, foundation, leaves. A package imports its own
// layer or a lower one, never a higher one, so repositories know nothing of
// workspaces and only main imports internal/cmd. Three bans hold inside the
// foundation: internal/plan imports nothing of gitstead but internal/state,
// internal/gitops imports neither internal/config nor internal/state, and
// internal/config and internal/state don't import each other.
//
// # The CLI adapts and changes nothing
//
// internal/cmd parses flags, asks questions, renders results and maps them
// to an exit status. It takes no lock, writes no state, config or file,
// changes no repository and starts no process of its own. Below the use
// cases it calls only what the allowlist names: functions that read, or are
// pure. It reads the clock and the environment through its Runtime. The one
// exempt file is wire.go, which builds the services commands call.
//
// # Streams, clock and context come from main
//
// Only main.go names the process's streams or prints to them, and only it
// starts a context.
// Nothing else calls time.Now: a unit takes a clock, and a constructor's
// clock may default to the function time.Now.
package layers
