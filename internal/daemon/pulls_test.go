package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/transcript"
	"fleet/internal/web"
)

// pullAdapter is testAdapter with tool calls in its transcripts:
//
//	tool ID COMMAND     a shell call whose output comes later
//	result ID OUTPUT    its output
//	shell COMMAND => OUTPUT   a shell call with its output
//	user TEXT           a message (titles_test.go)
//	title TEXT          the CLI's title for the session
type pullAdapter struct{ testAdapter }

func (pullAdapter) ID() string { return "pulls" }

func (pullAdapter) ParseTranscript(line []byte) []transcript.Entry {
	s := string(line)
	if rest, ok := strings.CutPrefix(s, "tool "); ok {
		id, cmd, _ := strings.Cut(rest, " ")
		return []transcript.Entry{{Kind: transcript.Tool, ID: id, Name: "Bash", Text: cmd}}
	}
	if rest, ok := strings.CutPrefix(s, "result "); ok {
		id, out, _ := strings.Cut(rest, " ")
		return []transcript.Entry{{Kind: transcript.Result, ID: id, Output: out}}
	}
	if rest, ok := strings.CutPrefix(s, "shell "); ok {
		cmd, out, _ := strings.Cut(rest, " => ")
		return []transcript.Entry{{Kind: transcript.Tool, Name: "shell", Text: cmd, Output: out}}
	}
	if rest, ok := strings.CutPrefix(s, "user "); ok {
		return []transcript.Entry{{Kind: transcript.User, Text: rest}}
	}
	if rest, ok := strings.CutPrefix(s, "title "); ok {
		return []transcript.Entry{{Kind: transcript.Title, Text: rest}}
	}
	return testAdapter{}.ParseTranscript(line)
}

// fakeGitHub is GitHub for tests: pull requests by URL.
type fakeGitHub struct {
	mu     sync.Mutex
	pulls  map[string]*fleetv1.PullRequest
	merged []string // "URL method delete"
	fail   error
}

func (f *fakeGitHub) view(_ context.Context, r prRef) (*fleetv1.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	p, ok := f.pulls[r.url]
	if !ok {
		return nil, fmt.Errorf("no pull request %s", r.url)
	}
	return &fleetv1.PullRequest{Title: p.Title, State: p.State, Draft: p.Draft, MergeState: p.MergeState, Checks: p.Checks}, nil
}

func (f *fakeGitHub) detail(ctx context.Context, r prRef) (*fleetv1.PullRequest, *web.PullDetail, error) {
	p, err := f.view(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	return p, &web.PullDetail{Body: "About: " + p.Title, Files: []web.PullFile{{Path: "main.go", Additions: 3}}}, nil
}

func (f *fakeGitHub) methods(context.Context, prRef) ([]fleetv1.MergeMethod, error) {
	return []fleetv1.MergeMethod{fleetv1.MergeMethod_MERGE_METHOD_SQUASH, fleetv1.MergeMethod_MERGE_METHOD_REBASE}, nil
}

func (f *fakeGitHub) ready(_ context.Context, r prRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls[r.url].Draft = false
	return nil
}

func (f *fakeGitHub) merge(_ context.Context, r prRef, m fleetv1.MergeMethod, del bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pulls[r.url]
	if p.Draft {
		return fmt.Errorf("draft")
	}
	p.State = fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED
	f.merged = append(f.merged, fmt.Sprintf("%s %s %v", r.url, methodName(m), del))
	return nil
}

func TestPullRequests(t *testing.T) {
	interval := pullInterval
	pullInterval = 50 * time.Millisecond
	t.Cleanup(func() { pullInterval = interval })
	const url1, url2 = "https://github.com/acme/api/pull/7", "https://github.com/acme/api/pull/8"
	gh := &fakeGitHub{pulls: map[string]*fleetv1.PullRequest{
		url1: {Title: "Fix the tests", State: fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN, Draft: true},
		url2: {Title: "Docs", State: fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN},
	}}
	old := gitHub
	gitHub = gh
	t.Cleanup(func() { gitHub = old })

	e := newWebEnv(t)
	c := e.dialUnix()
	a := c.run(&fleetv1.RunAgentRequest{Adapter: "pulls", Root: "code", ExtraArgs: []string{"cat"}})
	id := a.GetId()
	file := filepath.Join(testAdapter{}.TranscriptDir(""), a.GetSessionId()+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(lines ...string) {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			fmt.Fprintln(f, l)
		}
		f.Close()
	}

	// Only URLs a pull request creation printed count.
	write("tool t1 gh pr view 3", "result t1 https://github.com/acme/api/pull/3",
		"tool t2 git push -u origin fix && gh pr create --fill --draft",
		"result t2 remote: Create a pull request for 'fix' on GitHub by visiting: https://github.com/acme/api/pull/new/fix "+url1)
	got := c.waitAgent(id, "the pull request looked up", func(a *fleetv1.Agent) bool {
		return len(a.GetPullRequests()) == 1 && a.GetPullRequests()[0].GetCheckedAtMs() > 0
	})
	p := got.GetPullRequests()[0]
	if p.GetUrl() != url1 || p.GetRepo() != "acme/api" || p.GetNumber() != 7 || p.GetTitle() != "Fix the tests" ||
		!p.GetDraft() || p.GetState() != fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN ||
		!slices.Equal(p.GetMergeMethods(), []fleetv1.MergeMethod{fleetv1.MergeMethod_MERGE_METHOD_SQUASH, fleetv1.MergeMethod_MERGE_METHOD_REBASE}) {
		t.Fatalf("pull request: %v", p)
	}

	// A draft is marked ready, then merged the repository's first way.
	m := c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_MergePullRequest{MergePullRequest: &fleetv1.MergePullRequestRequest{Agent: a.GetName()}}}).GetMergePullRequest()
	if m.GetPullRequest().GetState() != fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED {
		t.Fatalf("merged: %v", m.GetPullRequest())
	}
	if want := url1 + " squash false"; !slices.Equal(gh.merged, []string{want}) {
		t.Fatalf("merges: %q", gh.merged)
	}
	if c.agent(id).GetPullRequests()[0].GetState() != fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED {
		t.Fatal("the agent does not show it merged")
	}
	if e := c.fails(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_MergePullRequest{MergePullRequest: &fleetv1.MergePullRequestRequest{Agent: id}}}, codeNotFound); !strings.Contains(e.GetMessage(), "no open pull request") {
		t.Fatalf("nothing left to merge: %v", e)
	}

	// A shell call with its output (Codex), merged from the dashboard.
	write("shell gh pr create --title Docs => " + url2)
	c.waitAgent(id, "the second pull request", func(a *fleetv1.Agent) bool {
		return len(a.GetPullRequests()) == 2 && a.GetPullRequests()[1].GetCheckedAtMs() > 0
	})
	var fail struct{ Error string }
	if code := e.webCall("POST", "/api/agents/"+id+"/merge", `{"pullRequest":"8","method":"merge"}`, &fail); code != 400 || !strings.Contains(fail.Error, "does not allow merge") {
		t.Fatalf("disallowed method: %d %+v", code, fail)
	}
	var r struct{ PullRequest PullRequestJSON }
	if code := e.webCall("POST", "/api/agents/"+id+"/merge", `{"pullRequest":"#8","method":"rebase","deleteBranch":true}`, &r); code != 200 || r.PullRequest.State != "merged" || r.PullRequest.Number != 8 {
		t.Fatalf("merge from the web: %d %+v", code, r)
	}
	if want := url2 + " rebase true"; gh.merged[len(gh.merged)-1] != want {
		t.Fatalf("merges: %q", gh.merged)
	}
}

// PullRequestJSON is the part of web.PullRequest the test reads.
type PullRequestJSON struct {
	Number int32
	State  string
}

func TestPRScan(t *testing.T) {
	var s prScan
	found := s.read([]transcript.Entry{
		{Kind: transcript.Tool, ID: "a", Name: "Bash", Text: `gh pr create --title "x" --body "$(cat <<'EOF'`, Detail: "gh pr create ..."},
		{Kind: transcript.Tool, ID: "b", Name: "Bash", Text: "echo https://github.com/o/r/pull/1"},
		{Kind: transcript.Result, ID: "b", Output: "https://github.com/o/r/pull/1"},
		{Kind: transcript.Tool, Name: "mcp__github__create_pull_request", Output: `{"html_url":"https://github.com/o/r/pull/5","diff_url":"https://github.com/o/r/pull/5.diff","url":"https://api.github.com/repos/o/r/pulls/5"}`},
	})
	if len(found) != 1 || found[0].ref.url != "https://github.com/o/r/pull/5" || !slices.Equal(s.Pending, []string{"a"}) {
		t.Fatalf("first: %+v %v", found, s.Pending)
	}
	found = s.read([]transcript.Entry{{Kind: transcript.Result, ID: "a", Output: "a pull request for branch \"x\" into branch \"main\" already exists:\nhttps://GitHub.com/o/r/pull/4", TimeMs: 9}})
	if len(found) != 1 || found[0].ref.url != "https://github.com/o/r/pull/4" || found[0].ref.number != 4 || found[0].timeMs != 9 || len(s.Pending) != 0 {
		t.Fatalf("result: %+v %v", found, s.Pending)
	}
	if r, ok := parsePRURL("https://ghe.example.com/team/app/pull/12/"); !ok || r.ghRepo() != "ghe.example.com/team/app" || r.number != 12 {
		t.Fatalf("enterprise: %+v %v", r, ok)
	}
	if _, ok := parsePRURL("https://github.com/o/r/pull/12/files"); ok {
		t.Fatal("parsed a sub page")
	}
}

func TestChecksState(t *testing.T) {
	for _, c := range []struct {
		checks []ghCheck
		want   fleetv1.ChecksState
	}{
		{nil, fleetv1.ChecksState_CHECKS_STATE_UNSPECIFIED},
		{[]ghCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}, {State: "SUCCESS"}, {Status: "COMPLETED", Conclusion: "SKIPPED"}}, fleetv1.ChecksState_CHECKS_STATE_PASSING},
		{[]ghCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}, {Status: "IN_PROGRESS"}}, fleetv1.ChecksState_CHECKS_STATE_PENDING},
		{[]ghCheck{{State: "PENDING"}}, fleetv1.ChecksState_CHECKS_STATE_PENDING},
		{[]ghCheck{{Status: "IN_PROGRESS"}, {Status: "COMPLETED", Conclusion: "FAILURE"}}, fleetv1.ChecksState_CHECKS_STATE_FAILING},
		{[]ghCheck{{State: "ERROR"}}, fleetv1.ChecksState_CHECKS_STATE_FAILING},
	} {
		if got := checksState(c.checks); got != c.want {
			t.Errorf("%+v: %v, want %v", c.checks, got, c.want)
		}
	}
}

func TestPickPull(t *testing.T) {
	open := fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN
	list := []*fleetv1.PullRequest{
		{Url: "https://github.com/o/r/pull/1", Number: 1, State: fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED},
		{Url: "https://github.com/o/r/pull/2", Number: 2, State: open},
		{Url: "https://github.com/o/r/pull/3", Number: 3},
	}
	if _, err := pickPull(list, ""); err == nil || !strings.Contains(err.Error(), "#2, #3") {
		t.Fatalf("two open: %v", err)
	}
	if p, err := pickPull(list[:2], ""); err != nil || p.Number != 2 {
		t.Fatalf("only open: %v %v", p, err)
	}
	if p, err := pickPull(list, "https://github.com/o/r/pull/3"); err != nil || p.Number != 3 {
		t.Fatalf("by URL: %v %v", p, err)
	}
	if _, err := pickPull(list, "9"); err == nil {
		t.Fatal("found #9")
	}
}

func TestRefreshPulls(t *testing.T) {
	interval, every, fresh := pullInterval, pullRefresh, refreshFresh
	pullInterval, pullRefresh, refreshFresh = 50*time.Millisecond, time.Hour, time.Hour
	t.Cleanup(func() { pullInterval, pullRefresh, refreshFresh = interval, every, fresh })
	const url = "https://github.com/acme/api/pull/9"
	gh := &fakeGitHub{pulls: map[string]*fleetv1.PullRequest{
		url: {Title: "Old title", State: fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN, Checks: fleetv1.ChecksState_CHECKS_STATE_PENDING},
	}}
	old := gitHub
	gitHub = gh
	t.Cleanup(func() { gitHub = old })

	e := newWebEnv(t)
	c := e.dialUnix()
	a := c.run(&fleetv1.RunAgentRequest{Adapter: "pulls", Root: "code", ExtraArgs: []string{"cat"}})
	id := a.GetId()
	file := filepath.Join(testAdapter{}.TranscriptDir(""), a.GetSessionId()+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("shell gh pr create --fill => "+url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.waitAgent(id, "the pull request looked up", func(a *fleetv1.Agent) bool {
		return len(a.GetPullRequests()) == 1 && a.GetPullRequests()[0].GetCheckedAtMs() > 0
	})
	gh.mu.Lock()
	gh.pulls[url].Title, gh.pulls[url].Checks = "New title", fleetv1.ChecksState_CHECKS_STATE_PASSING
	gh.mu.Unlock()

	type agents struct {
		Agents []struct {
			ID           string
			PullRequests []struct{ Title, Checks string }
		}
	}
	refresh := func() agents {
		t.Helper()
		var r agents
		if code := e.webCall("POST", "/api/pulls/refresh", "", &r); code != 200 {
			t.Fatalf("refresh: %d", code)
		}
		if len(r.Agents) != 1 || r.Agents[0].ID != id || len(r.Agents[0].PullRequests) != 1 {
			t.Fatalf("refresh answered %+v", r)
		}
		return r
	}
	// Looked up a moment ago: a refresh leaves it be.
	if p := refresh().Agents[0].PullRequests[0]; p.Title != "Old title" {
		t.Fatalf("looked up again though fresh: %+v", p)
	}
	refreshFresh = 0
	if p := refresh().Agents[0].PullRequests[0]; p.Title != "New title" || p.Checks != "passing" {
		t.Fatalf("after a refresh: %+v", p)
	}
	if p := c.agent(id).GetPullRequests()[0]; p.GetTitle() != "New title" {
		t.Fatalf("the agent keeps %v", p)
	}
}

// ghSample is what `gh pr view --json` prints for a pull request with a
// bit of everything.
const ghSample = `{"title":"Add a thing","state":"OPEN","isDraft":false,"headRefName":"feat","baseRefName":"main",
"mergeStateStatus":"BLOCKED","reviewDecision":"CHANGES_REQUESTED","additions":10,"deletions":2,"changedFiles":2,
"mergedAt":null,"updatedAt":"2026-11-30T10:00:00Z",
"statusCheckRollup":[
 {"__typename":"CheckRun","name":"test","workflowName":"ci","status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://ci/1","startedAt":"2026-11-30T09:00:00Z","completedAt":"2026-11-30T09:05:00Z"},
 {"__typename":"CheckRun","name":"test","workflowName":"ci","status":"COMPLETED","conclusion":"CANCELLED","detailsUrl":"https://ci/2"},
 {"__typename":"CheckRun","name":"lint","workflowName":"ci","status":"IN_PROGRESS","conclusion":"","startedAt":"2026-11-30T09:00:00Z","completedAt":"0001-01-01T00:00:00Z"},
 {"__typename":"CheckRun","name":"label","status":"COMPLETED","conclusion":"SKIPPED","startedAt":""},
 {"__typename":"StatusContext","context":"deploy/preview","state":"SUCCESS","targetUrl":"https://preview"}],
"labels":[{"name":"bug","color":"d73a4a"}],
"comments":[
 {"author":{"login":"alice"},"body":"Looks close","createdAt":"2026-11-30T09:10:00Z","url":"https://c/1","isMinimized":false},
 {"author":{"login":"spam"},"body":"buy now","createdAt":"2026-11-30T09:11:00Z","isMinimized":true}],
"reviews":[
 {"author":{"login":"bob"},"body":"","state":"COMMENTED","submittedAt":"2026-11-30T09:20:00Z"},
 {"author":{"login":"bob"},"body":"Please rename","state":"CHANGES_REQUESTED","submittedAt":"2026-11-30T09:30:00Z"},
 {"author":{"login":"carol"},"body":"","state":"APPROVED","submittedAt":"2026-11-30T09:40:00Z"}],
"latestReviews":[{"author":{"login":"bob"},"state":"CHANGES_REQUESTED"},{"author":{"login":"carol"},"state":"APPROVED"},{"author":{"login":"dave"},"state":"COMMENTED"}],
"reviewRequests":[{"__typename":"User","login":"dave"},{"__typename":"Team","name":"core","slug":"acme/core"}],
"autoMergeRequest":{"mergeMethod":"SQUASH","enabledBy":{"login":"flo"}},
"commits":[
 {"oid":"aaa111","messageHeadline":"first","authors":[{"login":"","name":"Flo"}],"committedDate":"2026-11-30T08:00:00Z"},
 {"oid":"bbb222","messageHeadline":"second","authors":[{"login":"flo","name":"Flo"}],"committedDate":"2026-11-30T08:30:00Z"}],
"body":"## What\n\nIt adds a thing.\n","author":{"login":"flo","name":"Flo"},
"files":[{"path":"a.go","additions":8,"deletions":2},{"path":"b.go","additions":2,"deletions":0}]}`

func TestGhPull(t *testing.T) {
	var gp ghPull
	if err := json.Unmarshal([]byte(ghSample), &gp); err != nil {
		t.Fatal(err)
	}
	p := gp.proto()
	ms := func(s string) int64 { v, _ := time.Parse(time.RFC3339, s); return v.UnixMilli() }
	if p.GetChecks() != fleetv1.ChecksState_CHECKS_STATE_FAILING || p.GetChecksPassed() != 2 || p.GetChecksFailed() != 2 ||
		p.GetChecksPending() != 1 || !slices.Equal(p.GetFailedChecks(), []string{"test"}) {
		t.Fatalf("checks: %v", p)
	}
	var reviews []string
	for _, r := range p.GetReviews() {
		reviews = append(reviews, r.GetLogin()+" "+r.GetState())
	}
	// dave is asked again: his old comment gives way.
	if want := []string{"bob changes_requested", "carol approved", "dave requested", "core requested"}; !slices.Equal(reviews, want) {
		t.Fatalf("reviews: %q", reviews)
	}
	if p.GetComments() != 2 || p.GetCommits() != 2 || !slices.Equal(p.GetLabels(), []string{"bug"}) ||
		p.GetAutoMerge() != fleetv1.MergeMethod_MERGE_METHOD_SQUASH || p.GetUpdatedAtMs() != ms("2026-11-30T10:00:00Z") ||
		p.GetMergedAtMs() != 0 || p.GetMergeState() != "blocked" || p.GetReviewDecision() != "changes_requested" {
		t.Fatalf("status: %v", p)
	}

	d := gp.detail()
	if d.Author != "flo" || d.Body != "## What\n\nIt adds a thing." || len(d.Files) != 2 || d.Files[0] != (web.PullFile{Path: "a.go", Additions: 8, Deletions: 2}) {
		t.Fatalf("detail: %+v", d)
	}
	var checks []string
	for _, c := range d.Checks {
		checks = append(checks, c.Name+" "+c.State+" "+c.URL)
	}
	if want := []string{"test failed https://ci/1", "test failed https://ci/2", "lint pending ", "deploy/preview passed https://preview", "label skipped "}; !slices.Equal(checks, want) {
		t.Fatalf("checks: %q", checks)
	}
	if c := d.Checks[0]; c.Workflow != "ci" || c.StartedAtMs != ms("2026-11-30T09:00:00Z") || c.CompletedAtMs != ms("2026-11-30T09:05:00Z") || d.Checks[2].CompletedAtMs != 0 {
		t.Fatalf("check times: %+v %+v", c, d.Checks[2])
	}
	if c := d.Commits; len(c) != 2 || c[0] != (web.PullCommit{Oid: "aaa111", Headline: "first", Author: "Flo", AtMs: ms("2026-11-30T08:00:00Z")}) || c[1].Author != "flo" {
		t.Fatalf("commits: %+v", c)
	}
	var said []string
	for _, c := range d.Comments {
		said = append(said, fmt.Sprintf("%s %s %q %s", c.Author, c.Review, c.Body, c.URL))
	}
	if want := []string{`alice  "Looks close" https://c/1`, `bob changes_requested "Please rename" `, `carol approved "" `}; !slices.Equal(said, want) {
		t.Fatalf("comments: %q", said)
	}

	if s := cutText("aé", 2); s != "a…" {
		t.Fatalf("cut inside a rune: %q", s)
	}
	if s := cutText("abc", 3); s != "abc" {
		t.Fatalf("cut what fits: %q", s)
	}
}

// TestGhOlder runs a gh that does not know some JSON fields: lookups leave
// them out from then on.
func TestGhOlder(t *testing.T) {
	ghUnknownMu.Lock()
	saved := ghUnknown
	ghUnknown = map[string]bool{}
	ghUnknownMu.Unlock()
	t.Cleanup(func() {
		ghUnknownMu.Lock()
		ghUnknown = saved
		ghUnknownMu.Unlock()
	})
	dir := t.TempDir()
	log, sample := filepath.Join(dir, "calls"), filepath.Join(dir, "pull.json")
	if err := os.WriteFile(sample, []byte(ghSample), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$*" >> "` + log + `"
case "$*" in
  */pull/404*) echo "GraphQL: Could not resolve to a PullRequest" >&2; exit 1 ;;
  *autoMergeRequest*) printf 'Unknown JSON field: "autoMergeRequest"\nAvailable fields:\n  additions\n' >&2; exit 1 ;;
  *latestReviews*) printf 'Unknown JSON field: "latestReviews"\nAvailable fields:\n' >&2; exit 1 ;;
esac
cat "` + sample + `"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	ref, _ := parsePRURL("https://github.com/acme/api/pull/7")

	p, err := ghCLI{}.view(ctx, ref)
	if err != nil || p.GetTitle() != "Add a thing" || p.GetChecksFailed() != 2 {
		t.Fatalf("view: %v %v", p, err)
	}
	calls := func() []string {
		b, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	if c := calls(); len(c) != 3 || strings.Contains(c[2], "autoMergeRequest") || strings.Contains(c[2], "latestReviews") || !strings.Contains(c[2], "statusCheckRollup") {
		t.Fatalf("calls: %q", c)
	}
	// Known now: one call, the detail fields asked too.
	_, d, err := ghCLI{}.detail(ctx, ref)
	if c := calls(); err != nil || len(c) != 4 || !strings.Contains(c[3], ",body,author,files") || strings.Contains(c[3], "autoMergeRequest") || d.Body == "" {
		t.Fatalf("detail: %v %q", err, c)
	}
	// Other failures are just that.
	ref404, _ := parsePRURL("https://github.com/acme/api/pull/404")
	if _, err := (ghCLI{}).view(ctx, ref404); err == nil || !strings.Contains(err.Error(), "Could not resolve") || len(calls()) != 5 {
		t.Fatalf("a missing pull request: %v %q", err, calls())
	}
}

func TestPullDetail(t *testing.T) {
	interval := pullInterval
	pullInterval = 50 * time.Millisecond
	t.Cleanup(func() { pullInterval = interval })
	const url = "https://github.com/acme/api/pull/11"
	gh := &fakeGitHub{pulls: map[string]*fleetv1.PullRequest{
		url: {Title: "Old title", State: fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN},
	}}
	old := gitHub
	gitHub = gh
	t.Cleanup(func() { gitHub = old })

	e := newWebEnv(t)
	c := e.dialUnix()
	a := c.run(&fleetv1.RunAgentRequest{Adapter: "pulls", Root: "code", ExtraArgs: []string{"cat"}})
	id := a.GetId()
	file := filepath.Join(testAdapter{}.TranscriptDir(""), a.GetSessionId()+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("shell gh pr create --fill => "+url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.waitAgent(id, "the pull request looked up", func(a *fleetv1.Agent) bool {
		return len(a.GetPullRequests()) == 1 && a.GetPullRequests()[0].GetCheckedAtMs() > 0
	})
	gh.mu.Lock()
	gh.pulls[url].Title = "New title"
	gh.mu.Unlock()

	var r struct {
		PullRequest struct {
			Title  string
			Number int32
		}
		Detail struct {
			Body  string
			Files []struct{ Path string }
		}
	}
	if code := e.webCall("GET", "/api/agents/"+id+"/pull?pr="+url, "", &r); code != 200 || r.PullRequest.Title != "New title" ||
		r.PullRequest.Number != 11 || r.Detail.Body != "About: New title" || len(r.Detail.Files) != 1 || r.Detail.Files[0].Path != "main.go" {
		t.Fatalf("detail: %d %+v", code, r)
	}
	// The status that came with it is the agent's now.
	if p := c.agent(id).GetPullRequests()[0]; p.GetTitle() != "New title" {
		t.Fatalf("the agent keeps %v", p)
	}
	var fail struct{ Error string }
	if code := e.webCall("GET", "/api/agents/"+id+"/pull?pr=12", "", &fail); code != 404 || !strings.Contains(fail.Error, "no pull request") {
		t.Fatalf("another number: %d %+v", code, fail)
	}
	// A failed lookup answers the error and leaves it on the status.
	gh.mu.Lock()
	gh.fail = errf(codeInvalid, "gh: not logged in") // as ghCLI.run fails
	gh.mu.Unlock()
	if code := e.webCall("GET", "/api/agents/"+id+"/pull?pr=11", "", &fail); code == 200 || !strings.Contains(fail.Error, "not logged in") {
		t.Fatalf("failed lookup: %d %+v", code, fail)
	}
	if p := c.agent(id).GetPullRequests()[0]; p.GetDetail() != "gh: not logged in" || p.GetTitle() != "New title" {
		t.Fatalf("after a failed lookup: %v", p)
	}
}
