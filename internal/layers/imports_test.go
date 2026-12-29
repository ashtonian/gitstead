package layers

import (
	"fmt"
	"slices"
	"testing"
)

type layer int

const (
	leaf layer = iota
	foundation
	repositories
	workspaces
	useCases
	commandLine
	entrypoint
)

func (l layer) String() string {
	names := [...]string{"leaf", "foundation", "repositories", "workspaces", "use cases", "CLI", "main"}
	return names[l]
}

// layerOf places every package of the module.
var layerOf = map[string]layer{
	".": entrypoint,

	"internal/cmd": commandLine,

	"internal/claims":     useCases,
	"internal/converge":   useCases,
	"internal/archives":   useCases,
	"internal/copies":     useCases,
	"internal/fleet":      useCases,
	"internal/health":     useCases,
	"internal/inventory":  useCases,
	"internal/jump":       useCases,
	"internal/mirror":     useCases,
	"internal/requests":   useCases,
	"internal/retirement": useCases,
	"internal/runs":       useCases,
	"internal/schedules":  useCases,
	"internal/setup":      useCases,
	"internal/syncrun":    useCases,
	"internal/view":       useCases,

	"internal/activity":  workspaces,
	"internal/agent":     workspaces,
	"internal/forge":     workspaces,
	"internal/launch":    workspaces,
	"internal/workspace": workspaces,

	"internal/discovery": repositories,
	"internal/reconcile": repositories,

	"internal/config":    foundation,
	"internal/gitops":    foundation,
	"internal/hook":      foundation,
	"internal/logfile":   foundation,
	"internal/notify":    foundation,
	"internal/oplog":     foundation,
	"internal/plan":      foundation,
	"internal/scheduler": foundation,
	"internal/state":     foundation,

	"internal/ctxutil":      leaf,
	"internal/filelock":     leaf,
	"internal/gitenv":       leaf,
	"internal/human":        leaf,
	"internal/layers":       leaf,
	"internal/pathtemplate": leaf,
	"internal/pathutil":     leaf,
	"internal/proclist":     leaf,
	"internal/procutil":     leaf,
	"internal/repourl":      leaf,
	"internal/shellutil":    leaf,
	"internal/testenv":      leaf,
}

// neverImports lists what a package may not import though its layer allows it.
var neverImports = map[string][]string{
	"internal/config": {"internal/state"},
	"internal/gitops": {"internal/config", "internal/state"},
	"internal/state":  {"internal/config"},
}

// onlyImports lists all of gitstead a package may import, where that is less
// than its layer allows.
var onlyImports = map[string][]string{
	"internal/plan": {"internal/state"},
}

func TestImportsFollowTheLayers(t *testing.T) {
	seen := map[string]bool{}
	for _, file := range moduleSource(t) {
		seen[file.dir()] = true
		for _, problem := range importProblems(file) {
			t.Error(problem)
		}
	}
	for pkg := range layerOf {
		if !seen[pkg] {
			t.Errorf("%s is in the layer table and holds no Go file: remove it from layerOf", pkg)
		}
	}
}

func importProblems(file *sourceFile) []string {
	pkg := file.dir()
	own, placed := layerOf[pkg]
	if !placed {
		problem := fmt.Sprintf("%s: package %s has no layer: add it to layerOf", file.path, pkg)
		problems := []string{problem}
		return problems
	}
	var problems []string
	for _, spec := range file.syntax.Imports {
		importPath := importPathOf(spec)
		imported, ours := inModule(importPath)
		if !ours {
			continue
		}
		reason := importProblem(pkg, own, imported)
		if reason == "" {
			continue
		}
		problem := fmt.Sprintf("%s:%d: %s", file.path, file.line(spec), reason)
		problems = append(problems, problem)
	}
	return problems
}

// importProblem says why pkg may not import imported, or "" when it may.
func importProblem(pkg string, own layer, imported string) string {
	target, placed := layerOf[imported]
	if !placed {
		reason := fmt.Sprintf("imports %s, which has no layer: add it to layerOf", imported)
		return reason
	}
	if target > own {
		reason := fmt.Sprintf("%s (%s) imports %s (%s), a higher layer", pkg, own, imported, target)
		return reason
	}
	if slices.Contains(neverImports[pkg], imported) {
		reason := fmt.Sprintf("%s never imports %s", pkg, imported)
		return reason
	}
	only, limited := onlyImports[pkg]
	if limited && !slices.Contains(only, imported) {
		reason := fmt.Sprintf("%s imports %s; of gitstead it may import only %v", pkg, imported, only)
		return reason
	}
	return ""
}
