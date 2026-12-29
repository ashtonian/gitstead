package layers

import (
	"slices"
	"strings"
	"testing"
)

// The rules are only as good as what they notice, so each is shown source
// that breaks it and source that comes close.

func TestViolations(t *testing.T) {
	const command = "internal/cmd/example.go"
	tests := []struct {
		name   string
		file   string
		source string
		want   []string
	}{
		{
			name:   "a stream is named",
			file:   "internal/agent/example.go",
			source: `import "os"; func f() { use(os.Stdin, os.Stdout, os.Stderr) }`,
			want:   []string{"os.Stdin", "os.Stdout", "os.Stderr"},
		},
		{
			name:   "the clock is read and a context started",
			file:   "internal/agent/example.go",
			source: `import ("context"; "time"); func f() { use(time.Now(), context.Background(), context.TODO()) }`,
			want:   []string{"time.Now", "context.Background", "context.TODO"},
		},
		{
			name:   "a global in a package's variable",
			file:   "internal/agent/example.go",
			source: `import "os"; var out = os.Stdout`,
			want:   []string{"os.Stdout"},
		},
		{
			name:   "a clock defaults to the function",
			file:   "internal/agent/example.go",
			source: `import "time"; func f() clock { return clock{now: time.Now} }`,
		},
		{
			name:   "main.go names them all",
			file:   "main.go",
			source: `import ("context"; "os"; "time"); func main() { use(os.Stdout, time.Now(), context.Background()) }`,
		},
		{
			name:   "config.Defaults has nothing to cancel",
			file:   "internal/config/load.go",
			source: `import "context"; func Defaults() { load(context.Background()) }; func Load() { load(context.Background()) }`,
			want:   []string{"context.Background"},
		},
		{
			name:   "a renamed import keeps its name in the report",
			file:   "internal/agent/example.go",
			source: `import clock "time"; func f() { use(clock.Now()) }`,
			want:   []string{"time.Now"},
		},
		{
			name:   "a variable shadows a package",
			file:   "internal/agent/example.go",
			source: `import "time"; func f(time watch) { use(time.Now()) }; var _ time.Time`,
		},
		{
			name:   "a command prints, reads the environment and removes a file",
			file:   command,
			source: `import ("fmt"; "os"); func f() { fmt.Println(os.Getenv("HOME")); os.Remove("x") }`,
			want:   []string{"fmt.Println", "os.Getenv", "os.Remove"},
		},
		{
			name:   "a command prints to a writer and reads a file",
			file:   command,
			source: `import ("fmt"; "os"); func f(w writer) { fmt.Fprintln(w, "x"); os.ReadFile("x") }`,
		},
		{
			name:   "another package prints to the process's stdout",
			file:   "internal/agent/example.go",
			source: `import "fmt"; func f(w writer) { fmt.Println("x"); fmt.Fprintln(w, "x") }`,
			want:   []string{"fmt.Println"},
		},
		{
			name:   "a command starts a process",
			file:   command,
			source: `import ("os/exec"; "syscall"); func f() { exec.Command("ls").Run(); syscall.Exec("ls", nil, nil) }`,
			want:   []string{"os/exec", "syscall.Exec"},
		},
		{
			name:   "a command writes state and takes its lock",
			file:   command,
			source: `func f(st store) { st.RunLock(); st.Lock(); defer st.ReleaseLock(); st.inner().Update(nil) }`,
			want:   []string{".RunLock", ".Lock", ".ReleaseLock", ".Update"},
		},
		{
			name:   "a command calls below the use cases",
			file:   command,
			source: `import "github.com/ashtonian/gitstead/internal/gitops"; func f() { gitops.Fetch(); gitops.Collect[int](nil) }`,
			want:   []string{"gitops.Fetch", "gitops.Collect"},
		},
		{
			name:   "a command calls a use case, a pure package and a conversion",
			file:   command,
			source: `import ("github.com/ashtonian/gitstead/internal/repourl"; "github.com/ashtonian/gitstead/internal/scheduler"; "github.com/ashtonian/gitstead/internal/view"); func f() { view.Collect(); repourl.Parse("x"); use(scheduler.Kind("cron")) }`,
		},
		{
			name:   "wire.go builds what commands call",
			file:   wireFile,
			source: `import "github.com/ashtonian/gitstead/internal/state"; func f() { state.Load("x") }`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := parseExample(t, tt.file, tt.source)
			var got []string
			for _, v := range violations(file) {
				got = append(got, v.name)
			}
			slices.Sort(got)
			slices.Sort(tt.want)
			if !slices.Equal(got, tt.want) {
				t.Errorf("violations = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImportProblems(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		imports string
		want    string // in the one problem reported; "" for none
	}{
		{name: "a lower layer", file: "internal/workspace/x.go", imports: "internal/reconcile"},
		{name: "its own layer", file: "internal/workspace/x.go", imports: "internal/agent"},
		{name: "a higher layer", file: "internal/reconcile/x.go", imports: "internal/workspace", want: "a higher layer"},
		{name: "the CLI from a use case", file: "internal/setup/x.go", imports: "internal/cmd", want: "a higher layer"},
		{name: "a leaf reaching up", file: "internal/pathutil/x.go", imports: "internal/config", want: "a higher layer"},
		{name: "config from gitops", file: "internal/gitops/x.go", imports: "internal/config", want: "never imports"},
		{name: "state from config", file: "internal/config/x.go", imports: "internal/state", want: "never imports"},
		{name: "config from state", file: "internal/state/x.go", imports: "internal/config", want: "never imports"},
		{name: "a package with no layer", file: "internal/state/x.go", imports: "internal/unplaced", want: "has no layer"},
		{name: "from a package with no layer", file: "internal/unplaced/x.go", imports: "internal/state", want: "has no layer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := parseExample(t, tt.file, `import _ "`+modulePath+`/`+tt.imports+`"`)
			problems := importProblems(file)
			if tt.want == "" {
				if len(problems) != 0 {
					t.Errorf("problems = %q, want none", problems)
				}
				return
			}
			if len(problems) != 1 || !strings.Contains(problems[0], tt.want) {
				t.Errorf("problems = %q, want one saying %q", problems, tt.want)
			}
		})
	}
}

func parseExample(t *testing.T, name, source string) *sourceFile {
	t.Helper()
	file, err := parseSource(name, []byte("package example; "+source))
	if err != nil {
		t.Fatalf("parsing the example: %v", err)
	}
	return file
}
