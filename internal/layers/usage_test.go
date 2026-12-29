package layers

import (
	"fmt"
	"go/ast"
	"path"
	"slices"
	"testing"
)

const (
	cliPackage = "internal/cmd"
	wireFile   = "internal/cmd/wire.go"
)

// violation is a name a file uses against the rules.
type violation struct {
	name   string // "fmt.Println", ".Update", "os/exec"
	line   int
	reason string
}

// processStreams are the process's own streams, which only main.go names.
var processStreams = []string{"os.Stderr", "os.Stdin", "os.Stdout"}

// ambientCalls read the clock, start a context or use the process's streams
// without naming them, all of which only main.go does.
var ambientCalls = []string{
	"context.Background", "context.TODO", "time.Now",
	"fmt.Print", "fmt.Printf", "fmt.Println", "fmt.Scan", "fmt.Scanf", "fmt.Scanln",
}

// cliCalls are the standard library calls the CLI makes none of, and why.
var cliCalls = map[string]string{
	"os.Environ":   "reads the environment past the Runtime",
	"os.Getenv":    "reads the environment past the Runtime",
	"os.LookupEnv": "reads the environment past the Runtime",

	"os.Chdir":      "changes the process",
	"os.Create":     "changes the filesystem",
	"os.CreateTemp": "changes the filesystem",
	"os.Mkdir":      "changes the filesystem",
	"os.MkdirAll":   "changes the filesystem",
	"os.MkdirTemp":  "changes the filesystem",
	"os.OpenFile":   "changes the filesystem",
	"os.Remove":     "changes the filesystem",
	"os.RemoveAll":  "changes the filesystem",
	"os.Rename":     "changes the filesystem",
	"os.WriteFile":  "changes the filesystem",
	"syscall.Exec":  "replaces the process",
}

// stateMethods write state or take its locks. Nothing here knows types, so
// the CLI gives none of its own methods these names.
var stateMethods = []string{"Lock", "ReleaseLock", "Reload", "RunLock", "Save", "Update", "WaitRunLock"}

// purePackages are the packages whose every export is pure, so the CLI may
// call any of them.
var purePackages = map[string]string{
	"internal/ctxutil":      "derives contexts and words their errors",
	"internal/human":        "writes values as people read them",
	"internal/pathtemplate": "resolves a template to a string",
	"internal/repourl":      "parses and prints remote URLs",
	"internal/shellutil":    "quotes strings",
}

// allowedCalls are the functions below the use cases the CLI may call, and
// why: each only reads, or is pure.
var allowedCalls = map[string]string{
	"config.CheckNameGlob":          "pure",
	"config.DefaultScheduleLogPath": "names a file in the data directory",
	"config.ExpandHome":             "pure but for the home directory",
	"config.FilesFor":               "lists the files a config is read from",
	"config.NameMatches":            "pure",
	"pathutil.Resolved":             "reads one path's symlinks",
	"plan.AutoFilter":               "pure",
	"plan.Safe":                     "pure",
	"scheduler.CaptureEnv":          "pure: reads the variables it is given",
	"scheduler.DefaultKind":         "which scheduler this system has",
	"scheduler.Kind":                "a conversion to a string type",
	"state.RequestText":             "pure",
	"workspace.AgentRuns":           "reads the leases of a workspace's agents",
	"workspace.Flagged":             "pure",
	"workspace.FromState":           "reads config and state already loaded",
	"workspace.Health":              "reads each copy's status through git",
	"workspace.InUse":               "pure",
	"workspace.LabelOf":             "pure",
	"workspace.OK":                  "pure",
	"workspace.PlaceOf":             "compares a path with those in state",
	"workspace.Remarked":            "pure",
	"workspace.ReplicaAt":           "compares a path with those in state",
	"workspace.WaitingFor":          "pure",
}

func TestSourceUsesOnlyWhatItsLayerMay(t *testing.T) {
	for _, file := range moduleSource(t) {
		for _, v := range violations(file) {
			t.Errorf("%s:%d: %s %s", file.path, v.line, v.name, v.reason)
		}
	}
}

// The CLI may call no more than it uses, by calling it or by passing it on: a
// function that comes back is weighed again.
func TestAllowedCallsAreUsed(t *testing.T) {
	used := map[string]bool{}
	for _, file := range moduleSource(t) {
		if !adapts(file) {
			continue
		}
		inspect := func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if ok {
				name := file.qualifiedName(selector)
				used[name] = true
			}
			return true
		}
		ast.Inspect(file.syntax, inspect)
	}
	for name := range allowedCalls {
		if !used[name] {
			t.Errorf("the CLI uses %s nowhere: take it off the allowlist", name)
		}
	}
}

// adapts reports whether file is of the CLI and not the one file that builds
// the services commands call.
func adapts(file *sourceFile) bool {
	inCLI := file.dir() == cliPackage && file.path != wireFile
	return inCLI
}

func violations(file *sourceFile) []violation {
	problems := processGlobals(file)
	if adapts(file) {
		changes := cliChanges(file)
		problems = append(problems, changes...)
	}
	return problems
}

// processGlobals finds the process's streams, clock and root context outside
// main.go.
func processGlobals(file *sourceFile) []violation {
	if file.path == "main.go" {
		return nil
	}
	// It stands in for the machine in every other package's tests.
	if file.dir() == "internal/testenv" {
		return nil
	}
	var problems []violation
	inspect := func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			name := file.qualifiedName(node)
			if slices.Contains(processStreams, name) {
				found := violation{name: name, line: file.line(node), reason: "is named outside main.go"}
				problems = append(problems, found)
			}
		case *ast.CallExpr:
			name := file.qualifiedName(called(node))
			if slices.Contains(ambientCalls, name) {
				found := violation{name: name, line: file.line(node), reason: "is called outside main.go"}
				problems = append(problems, found)
			}
		}
		return true
	}
	for _, decl := range file.syntax.Decls {
		// It loads the built-in defaults: nothing is read, so there is
		// nothing a caller's context could cancel.
		function, ok := decl.(*ast.FuncDecl)
		if ok && file.dir() == "internal/config" && function.Name.Name == "Defaults" {
			continue
		}
		ast.Inspect(decl, inspect)
	}
	return problems
}

// cliChanges finds what a command does itself instead of asking a use case.
func cliChanges(file *sourceFile) []violation {
	var problems []violation
	for _, spec := range file.syntax.Imports {
		if importPathOf(spec) == "os/exec" {
			found := violation{name: "os/exec", line: file.line(spec), reason: "is imported by the CLI, which starts no process"}
			problems = append(problems, found)
		}
	}
	inspect := func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, reason := cliCallProblem(file, call)
		if reason != "" {
			found := violation{name: name, line: file.line(call), reason: reason}
			problems = append(problems, found)
		}
		return true
	}
	ast.Inspect(file.syntax, inspect)
	return problems
}

// cliCallProblem names what call calls and says why the CLI may not, or
// returns no reason when it may.
func cliCallProblem(file *sourceFile, call *ast.CallExpr) (name, reason string) {
	selector, ok := called(call).(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	importPath := file.packageOf(selector.X)
	if importPath == "" {
		method := selector.Sel.Name
		if !slices.Contains(stateMethods, method) {
			return "", ""
		}
		name = "." + method
		return name, "writes state or takes its lock"
	}
	name = file.qualifiedName(selector)
	pkg, ours := inModule(importPath)
	if !ours {
		return name, cliCalls[name]
	}
	own, placed := layerOf[pkg]
	if !placed || own >= useCases {
		return name, ""
	}
	_, pure := purePackages[pkg]
	_, allowed := allowedCalls[name]
	if pure || allowed {
		return name, ""
	}
	reason = fmt.Sprintf("is below the use cases (%s) and not on the allowlist", own)
	return name, reason
}

// qualifiedName names a package's member by the package's own name, whatever
// the file calls it, or returns "" when expr is not one.
func (f *sourceFile) qualifiedName(expr ast.Expr) string {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	importPath := f.packageOf(selector.X)
	if importPath == "" {
		return ""
	}
	name := path.Base(importPath) + "." + selector.Sel.Name
	return name
}

// called is the expression a call calls, without parentheses or type
// arguments.
func called(call *ast.CallExpr) ast.Expr {
	function := call.Fun
	for {
		switch wrapped := function.(type) {
		case *ast.ParenExpr:
			function = wrapped.X
		case *ast.IndexExpr:
			function = wrapped.X
		case *ast.IndexListExpr:
			function = wrapped.X
		default:
			return function
		}
	}
}
