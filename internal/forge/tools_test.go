package forge

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/state"
)

// tool puts a stand-in for gh or glab on PATH: it prints the answer to each
// command, by its first two words -- a line starting with "!" fails it, saying
// the rest -- and logs its arguments. The answer to a command run again is the
// next of its answers, the last one repeating.
type tool struct {
	dir string
}

func newTool(t *testing.T, name string, answers map[string][]string) *tool {
	t.Helper()
	dir := t.TempDir()
	for command, texts := range answers {
		for i, text := range texts {
			file := filepath.Join(dir, strings.ReplaceAll(command, " ", "-")+"."+string(rune('1'+i)))
			err := os.WriteFile(file, []byte(text), 0o600)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	script := `#!/bin/sh
cd "` + dir + `" || exit 9
printf '%s\n' "$*" >> log
answer="$1-$2"
n=$(cat "$answer.count" 2>/dev/null || echo 0)
n=$((n+1))
[ -f "$answer.$n" ] || n=$((n-1))
echo "$n" > "$answer.count"
case "$(cat "$answer.$n")" in
"!"*) sed 's/^!//' "$answer.$n" >&2; exit 1 ;;
esac
cat "$answer.$n"
`
	err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &tool{dir: dir}
}

// ran are the commands run that start with prefix.
func (f *tool) ran(t *testing.T, prefix string) []string {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(f.dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	commands := strings.Split(strings.TrimSpace(string(log)), "\n")
	other := func(command string) bool {
		skip := !strings.HasPrefix(command, prefix)
		return skip
	}
	matching := slices.DeleteFunc(commands, other)
	return matching
}

const (
	prURL  = "https://github.com/acme/app/pull/7"
	mrURL  = "https://gitlab.com/acme/tools/app/-/merge_requests/7"
	allWay = `{"mergeCommitAllowed":true,"squashMergeAllowed":true,"rebaseMergeAllowed":false,"viewerDefaultMergeMethod":"SQUASH"}`
)

// ghPR is a request as gh prints it, with fields added to an open one that
// nothing holds.
func ghPR(fields string) string {
	pr := `{"url":"` + prURL + `","state":"OPEN","headRefOid":"abc","baseRefName":"main","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"`
	if fields != "" {
		pr += "," + fields
	}
	pr += "}"
	return pr
}

func TestLand_GitHub(t *testing.T) {
	const (
		passed  = `{"name":"test","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-01-01T00:00:02Z"}`
		failed  = `{"name":"test","workflowName":"CI","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-01-01T00:00:01Z"}`
		running = `{"name":"lint","workflowName":"CI","status":"IN_PROGRESS","conclusion":""}`
		posted  = `{"context":"deploy","state":"ERROR"}`
	)
	tests := []struct {
		name   string
		views  []string // what gh pr view says, first and later
		merge  string   // what gh pr merge says
		method Method
		err    string // in the error; "" for none
		want   state.RequestStatus
		ran    string // the merge command run; "" for none
	}{
		{name: "merged by the repo's own default", views: []string{ghPR(`"statusCheckRollup":[` + failed + `,` + passed + `]`), ghPR(`"state":"MERGED"`)},
			want: state.RequestStatus{State: state.RequestMerged}, ran: "pr merge " + prURL + " --squash --match-head-commit abc"},
		{name: "merged by the method asked for", views: []string{ghPR(""), ghPR(`"state":"MERGED"`)}, method: MethodMerge,
			want: state.RequestStatus{State: state.RequestMerged}, ran: "pr merge " + prURL + " --merge --match-head-commit abc"},
		{name: "a method the repo doesn't allow", views: []string{ghPR("")}, method: MethodRebase, err: "doesn't allow merging by rebase",
			want: state.RequestStatus{State: state.RequestOpen}},
		{name: "read again until GitHub knows", views: []string{ghPR(`"mergeable":"UNKNOWN"`), ghPR(""), ghPR(`"state":"MERGED"`)},
			want: state.RequestStatus{State: state.RequestMerged}, ran: "pr merge " + prURL + " --squash --match-head-commit abc"},
		{name: "held by the repo's rules, so merged later", views: []string{ghPR(`"mergeStateStatus":"BLOCKED","reviewDecision":"REVIEW_REQUIRED","statusCheckRollup":[` + running + `]`)},
			want: state.RequestStatus{State: state.RequestOpen, Checks: state.ChecksRunning, Review: state.ReviewRequired, Queued: true},
			ran:  "pr merge " + prURL + " --squash --match-head-commit abc --auto"},
		{name: "held where the repo has no auto-merge", views: []string{ghPR(`"mergeStateStatus":"BLOCKED","reviewDecision":"REVIEW_REQUIRED"`)},
			merge: "!Auto merge is not allowed for this repository", err: "(review required): gh pr merge: Auto merge is not allowed",
			want: state.RequestStatus{State: state.RequestOpen, Review: state.ReviewRequired}, ran: "pr merge " + prURL + " --squash --match-head-commit abc --auto"},
		{name: "checks run that GitHub wouldn't wait for", views: []string{ghPR(`"mergeStateStatus":"UNSTABLE","statusCheckRollup":[` + running + `]`)}, err: "its checks still run",
			want: state.RequestStatus{State: state.RequestOpen, Checks: state.ChecksRunning}},
		{name: "failed checks", views: []string{ghPR(`"statusCheckRollup":[` + failed + `,` + running + `,` + posted + `]`)}, err: "failed checks: test, deploy",
			want: state.RequestStatus{State: state.RequestOpen, Checks: state.ChecksFailed}},
		{name: "a conflict", views: []string{ghPR(`"mergeable":"CONFLICTING"`)}, err: "conflicts with main",
			want: state.RequestStatus{State: state.RequestOpen, Conflict: true}},
		{name: "behind its base, which auto-merge doesn't change", views: []string{ghPR(`"mergeStateStatus":"BEHIND"`)}, err: "is behind main",
			want: state.RequestStatus{State: state.RequestOpen}},
		{name: "a draft", views: []string{ghPR(`"isDraft":true`)}, err: "is a draft", want: state.RequestStatus{State: state.RequestOpen, Draft: true}},
		{name: "closed", views: []string{ghPR(`"state":"CLOSED"`)}, err: "was closed without being merged", want: state.RequestStatus{State: state.RequestClosed}},
		{name: "queued before", views: []string{ghPR(`"mergeStateStatus":"BLOCKED","autoMergeRequest":{"mergeMethod":"SQUASH"}`)},
			want: state.RequestStatus{State: state.RequestOpen, Queued: true}},
		{name: "merged though the answer was lost", views: []string{ghPR(""), ghPR(`"state":"MERGED"`)}, merge: "!connection reset",
			want: state.RequestStatus{State: state.RequestMerged}, ran: "pr merge " + prURL + " --squash --match-head-commit abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gh := newTool(t, "gh", map[string][]string{"pr view": tt.views, "pr merge": {tt.merge}, "repo view": {allWay}})
			f := NewGitHub(CLI{Dir: t.TempDir(), Env: os.Environ()}, "github.com", "acme/app")
			r, err := ReadSettled(t.Context(), f, prURL, 0)
			if err != nil {
				t.Fatal(err)
			}
			after, err := Land(t.Context(), f, r, tt.method)
			checkLanded(t, after, err, tt.want, tt.err)
			checkRan(t, gh, "pr merge", tt.ran)
		})
	}
}

func checkLanded(t *testing.T, after Request, err error, want state.RequestStatus, wantErr string) {
	t.Helper()
	if after.RequestStatus != want {
		t.Errorf("request = %+v, want %+v", after.RequestStatus, want)
	}
	if wantErr == "" && err != nil {
		t.Errorf("landing: %v", err)
	}
	if wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
		t.Errorf("landing: %v, want an error containing %q", err, wantErr)
	}
}

func checkRan(t *testing.T, f *tool, prefix, want string) {
	t.Helper()
	var wanted []string
	if want != "" {
		wanted = []string{want}
	}
	ran := f.ran(t, prefix)
	if !slices.Equal(ran, wanted) {
		t.Errorf("ran %q, want %q", ran, wanted)
	}
}

func TestLand_GitLab(t *testing.T) {
	mr := func(where, status, pipeline string) string {
		view := `{"web_url":"` + mrURL + `","state":"` + where + `","sha":"abc","target_branch":"main","detailed_merge_status":"` + status + `"`
		if where == "merged" {
			view += `,"merge_when_pipeline_succeeds":true`
		}
		if pipeline != "" {
			view += `,"head_pipeline":{"status":"` + pipeline + `"}`
		}
		view += "}"
		return view
	}
	const merging = "mr merge 7 --repo acme/tools/app --sha abc --auto-merge --yes"
	tests := []struct {
		name   string
		views  []string
		merge  string
		method Method
		err    string
		want   state.RequestStatus
		ran    string
	}{
		{name: "merged", views: []string{mr("opened", "mergeable", "success"), mr("merged", "not_open", "success")},
			want: state.RequestStatus{State: state.RequestMerged, Checks: state.ChecksPassed}, ran: merging},
		{name: "squashed, once GitLab has checked it", views: []string{mr("opened", "checking", ""), mr("opened", "mergeable", ""), mr("merged", "not_open", "")}, method: MethodSquash,
			want: state.RequestStatus{State: state.RequestMerged}, ran: merging + " --squash"},
		{name: "its pipeline runs, so merged later", views: []string{mr("opened", "ci_still_running", "running")},
			want: state.RequestStatus{State: state.RequestOpen, Checks: state.ChecksRunning, Queued: true}, ran: merging},
		{name: "not approved", views: []string{mr("opened", "not_approved", "success")}, merge: "!405 Method Not Allowed", err: "(not approved): glab mr merge: 405 Method Not Allowed",
			want: state.RequestStatus{State: state.RequestOpen, Checks: state.ChecksPassed, Review: state.ReviewRequired}, ran: merging},
		{name: "a failed pipeline", views: []string{mr("opened", "mergeable", "failed")}, err: "failed checks: pipeline failed",
			want: state.RequestStatus{State: state.RequestOpen, Checks: state.ChecksFailed}},
		{name: "a conflict", views: []string{mr("opened", "conflict", "")}, err: "conflicts with main", want: state.RequestStatus{State: state.RequestOpen, Conflict: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			glab := newTool(t, "glab", map[string][]string{"mr view": tt.views, "mr merge": {tt.merge}})
			f := NewGitLab(CLI{Dir: t.TempDir(), Env: os.Environ()}, "acme/tools/app")
			r, err := ReadSettled(t.Context(), f, mrURL, 0)
			if err != nil {
				t.Fatal(err)
			}
			after, err := Land(t.Context(), f, r, tt.method)
			checkLanded(t, after, err, tt.want, tt.err)
			checkRan(t, glab, "mr merge", tt.ran)
		})
	}
}

// Opening finds the request that is open for the branch already.
func TestOpen(t *testing.T) {
	n := New{Branch: "agent-1", Base: "main", Title: "a title", Body: "a body", Draft: true}
	tests := []struct {
		name, tool string
		answers    map[string][]string
		want, err  string
	}{
		{name: "gh opens one", tool: "gh", answers: map[string][]string{"pr create": {"Creating draft pull request\n" + prURL}}, want: prURL},
		{name: "gh names the open one", tool: "gh", want: prURL,
			answers: map[string][]string{"pr create": {"!a pull request for branch \"agent-1\" into branch \"main\" already exists:\n" + prURL}}},
		{name: "gh says there is one", tool: "gh", want: prURL,
			answers: map[string][]string{"pr create": {"!already exists"}, "pr view": {prURL}}},
		{name: "gh fails", tool: "gh", answers: map[string][]string{"pr create": {"!no commits between main and agent-1"}}, err: "gh pr create: no commits between main and agent-1"},
		{name: "glab opens one", tool: "glab", answers: map[string][]string{"mr create": {"Creating merge request\n\n #7 a title\n" + mrURL}}, want: mrURL},
		{name: "glab finds the open one", tool: "glab", want: mrURL,
			answers: map[string][]string{"mr create": {"!Another open merge request already exists for this source branch: !7"}, "mr view": {`{"web_url":"` + mrURL + `","state":"opened"}`}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newTool(t, tt.tool, tt.answers)
			cli := CLI{Dir: t.TempDir(), Env: os.Environ()}
			open := NewGitHub(cli, "github.com", "acme/app").Open
			if tt.tool == "glab" {
				open = NewGitLab(cli, "acme/tools/app").Open
			}
			got, err := open(t.Context(), n)
			if got != tt.want {
				t.Errorf("opened %q, want %q", got, tt.want)
			}
			if tt.err == "" && err != nil {
				t.Error(err)
			}
			if tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("opening: %v, want an error containing %q", err, tt.err)
			}
		})
	}
}
