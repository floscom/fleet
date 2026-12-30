package daemon

// GitHub pull requests agents create: the daemon follows each agent's
// transcript for a `gh pr create` (or a GitHub MCP tool that creates one),
// keeps the pull requests it made with the agent (Agent.pull_requests),
// looks up their status with the host's GitHub CLI, and merges them on
// request (MergePullRequestRequest), so a client can show what an agent
// proposes and accept it.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/transcript"
	"fleet/internal/web"
)

// Variables for tests.
var (
	// pullInterval is how often transcripts are read for new pull requests
	// and due ones looked up.
	pullInterval = 10 * time.Second
	// pullRefresh is how often an open pull request of a live agent is
	// looked up; pullRefreshIdle the same for a finished agent.
	pullRefresh     = time.Minute
	pullRefreshIdle = 10 * time.Minute
	// refreshFresh: a refresh (refreshPulls) skips the pull requests looked
	// up this recently (two pages asking at once).
	refreshFresh = 15 * time.Second
)

const (
	// pullScan bounds the transcript bytes read per round, over all agents:
	// the first round after an upgrade reads every agent's history.
	pullScan = 32 << 20
	// pullLookups bounds the lookups per round.
	pullLookups = 4
	// maxPulls is how many pull requests an agent keeps, the newest.
	maxPulls = 20
	// ghTimeout bounds one gh command; mergeTimeout a whole merge.
	ghTimeout    = 30 * time.Second
	mergeTimeout = 90 * time.Second
	// A refresh (refreshPulls) looks up at most refreshMax pull requests,
	// refreshParallel at once, within refreshTimeout.
	refreshMax      = 60
	refreshParallel = 4
	refreshTimeout  = 75 * time.Second
)

// prScan is how far an agent's transcript was read for pull requests.
type prScan struct {
	Path string `json:"path"`
	Off  int64  `json:"off"`
	// Pending are the tool calls that create a pull request whose results
	// have not been read yet, by tool call ID.
	Pending []string `json:"pending,omitempty"`
}

// prCreateRe finds `gh pr create` in a shell command.
var prCreateRe = regexp.MustCompile(`(?:^|[\s;&|(])gh\s+pr\s+create\b`)

// prURLRe finds pull request URLs: https://HOST/OWNER/NAME/pull/N.
var prURLRe = regexp.MustCompile(`https://([A-Za-z0-9.-]+)/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/([0-9]{1,9})\b`)

// createsPR reports whether tool call e creates a pull request.
func createsPR(e transcript.Entry) bool {
	name := strings.ToLower(e.Name)
	if strings.Contains(name, "create_pull_request") || strings.Contains(name, "create-pull-request") {
		return true
	}
	return prCreateRe.MatchString(e.Text) || prCreateRe.MatchString(e.Detail)
}

// prRef is a pull request named by its URL.
type prRef struct {
	url, host, repo string
	number          int
}

// ghRepo names the repository for gh -R: OWNER/NAME on github.com,
// HOST/OWNER/NAME elsewhere.
func (r prRef) ghRepo() string {
	if r.host == "github.com" {
		return r.repo
	}
	return r.host + "/" + r.repo
}

// prRefs returns the distinct pull request URLs in s, in order.
func prRefs(s string) []prRef {
	var out []prRef
	for _, m := range prURLRe.FindAllStringSubmatch(s, -1) {
		n, _ := strconv.Atoi(m[4])
		r := prRef{host: strings.ToLower(m[1]), repo: m[2] + "/" + m[3], number: n}
		r.url = "https://" + r.host + "/" + r.repo + "/pull/" + m[4]
		if n > 0 && !slices.ContainsFunc(out, func(o prRef) bool { return o.url == r.url }) {
			out = append(out, r)
		}
	}
	return out
}

// parsePRURL parses a pull request URL.
func parsePRURL(s string) (prRef, bool) {
	refs := prRefs(s)
	if len(refs) != 1 || refs[0].url != strings.TrimSuffix(strings.TrimSpace(s), "/") {
		return prRef{}, false
	}
	return refs[0], true
}

// foundPR is a pull request a transcript says was created.
type foundPR struct {
	ref    prRef
	timeMs int64
}

// read takes the entries of the next lines of the transcript and returns
// the pull requests they show created.
func (s *prScan) read(entries []transcript.Entry) []foundPR {
	var out []foundPR
	add := func(output string, ts int64) {
		for _, r := range prRefs(output) {
			out = append(out, foundPR{ref: r, timeMs: ts})
		}
	}
	for _, e := range entries {
		switch e.Kind {
		case transcript.Tool:
			if !createsPR(e) {
				continue
			}
			if e.ID == "" || e.Output != "" {
				add(e.Output, e.TimeMs)
			} else if !slices.Contains(s.Pending, e.ID) {
				s.Pending = append(s.Pending, e.ID)
				if len(s.Pending) > 32 {
					s.Pending = s.Pending[1:]
				}
			}
		case transcript.Result:
			if i := slices.Index(s.Pending, e.ID); i >= 0 {
				s.Pending = slices.Delete(s.Pending, i, i+1)
				add(e.Output, e.TimeMs)
			}
		}
	}
	return out
}

// pullLoop follows agents for pull requests until ctx is cancelled.
func (m *manager) pullLoop(ctx context.Context) {
	t := time.NewTicker(pullInterval)
	defer t.Stop()
	for {
		m.watchPulls(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// watchPulls reads what agents' transcripts gained for new pull requests,
// then looks up the pull requests that are due.
func (m *manager) watchPulls(ctx context.Context) {
	budget := int64(pullScan)
	// Live agents first: the budget reaches them before the history (after
	// an upgrade, every transcript is read once for its title).
	var ids, done []string
	m.mu.Lock()
	for _, a := range m.sortedLocked() {
		if a.busy || (a.Transcript == "" && !a.live()) {
			continue
		}
		if a.live() {
			ids = append(ids, a.ID)
		} else {
			done = append(done, a.ID)
		}
	}
	m.mu.Unlock()
	ids = append(ids, done...)
	read := false
	for _, id := range ids {
		if ctx.Err() != nil || budget <= 0 {
			break
		}
		n := m.scanPulls(id, budget)
		budget -= n
		read = read || n > 0
	}
	if read {
		// The scan offsets; agents with new pull requests were saved already.
		m.mu.Lock()
		m.saveLocked()
		m.mu.Unlock()
	}
	m.lookUpPulls(ctx, time.Now())
}

// scanPulls reads agent id's transcript from where the last scan stopped,
// at most about limit bytes, adds the pull requests it finds, takes the
// session's title (titles.go) and model (model.go) on the way, and returns
// how many bytes it read. The new offset is saved with the next save.
func (m *manager) scanPulls(id string, limit int64) int64 {
	s, err := m.session(id)
	if err != nil || s.t == nil || s.path == "" {
		return 0
	}
	m.mu.Lock()
	a, ok := m.agents[id]
	if !ok {
		m.mu.Unlock()
		return 0
	}
	var scan prScan
	if a.PRScan != nil && a.PRScan.Path == s.path {
		scan = *a.PRScan
		scan.Pending = slices.Clone(scan.Pending)
	} else {
		scan = prScan{Path: s.path}
	}
	titled, modelled := a.TitleScan == s.path, a.ModelScan == s.path
	m.mu.Unlock()

	fi, err := os.Stat(s.path)
	if err != nil || (fi.Size() == scan.Off && titled && modelled) {
		return 0
	}
	ad, _ := m.d.opts.Adapters.Get(s.agent.GetAdapter())
	md, _ := ad.(adapter.Modeler)
	var seen adapter.SessionModel
	parse := modelParser(md, &seen, s.t.ParseTranscript)
	if fi.Size() < scan.Off {
		scan = prScan{Path: s.path} // replaced
	}
	start := scan.Off
	var found []foundPR
	var titles titleFind
	for scan.Off-start < limit {
		p, err := transcript.Forward(s.path, scan.Off, parse)
		if errors.Is(err, transcript.ErrShrunk) {
			scan, start, found, titles, seen = prScan{Path: s.path}, 0, nil, titleFind{}, adapter.SessionModel{}
			continue
		}
		if err != nil {
			m.d.log.Warn("reading transcript for pull requests failed", "agent", id, "err", err)
			break
		}
		found = append(found, scan.read(p.Entries)...)
		titles.read(p.Entries)
		scan.Off = p.End
		if !p.More {
			break
		}
	}
	read := scan.Off - start
	// The first message is known only from a read from the start. A
	// transcript read before titles were is looked at once more for it.
	if start > 0 {
		titles.first = ""
		if !titled {
			back, n := titleBackfill(s.path, s.t.ParseTranscript)
			if titles.cli == "" {
				titles.cli = back.cli
			}
			titles.first = back.first
			read += n
		}
		// And for its model: the end names the one in use.
		if md != nil && !modelled {
			if back, err := transcript.Backward(s.path, scan.Off, parse); err == nil {
				read += back.End - back.Start
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok = m.agents[id]
	if !ok {
		return read
	}
	a.PRScan = &scan
	a.TitleScan, a.ModelScan = s.path, s.path
	retitled, remodelled := a.applyTitle(titles), a.sawModel(seen)
	if retitled || remodelled {
		// Like a note, these leave UpdatedAtMs alone: lists sort by it.
		m.saveLocked()
		m.broadcastLocked(&fleetv1.Event{Kind: &fleetv1.Event_AgentUpserted{AgentUpserted: a.proto()}})
	}
	added := false
	for _, f := range found {
		if slices.ContainsFunc(a.PullRequests, func(p *fleetv1.PullRequest) bool { return p.Url == f.ref.url }) {
			continue
		}
		a.PullRequests = append(a.PullRequests, &fleetv1.PullRequest{
			Url: f.ref.url, Repo: f.ref.repo, Number: int32(f.ref.number), CreatedAtMs: f.timeMs,
		})
		added = true
	}
	if n := len(a.PullRequests); n > maxPulls {
		a.PullRequests = slices.Clone(a.PullRequests[n-maxPulls:])
	}
	if added {
		m.changedLocked(a)
	}
	return read
}

// pullDue reports whether pull request p of an agent (live or not) is due
// for a lookup at now.
func pullDue(p *fleetv1.PullRequest, live bool, now time.Time) bool {
	switch p.State {
	case fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED, fleetv1.PullRequestState_PULL_REQUEST_STATE_CLOSED:
		return false
	}
	every := pullRefresh
	if !live {
		every = pullRefreshIdle
	}
	return now.Sub(time.UnixMilli(p.CheckedAtMs)) >= every
}

// lookUpPulls looks up the pull requests that are due, at most pullLookups,
// those never looked up and those of live agents first.
func (m *manager) lookUpPulls(ctx context.Context, now time.Time) {
	type due struct {
		id, url string
		rank    int
	}
	var list []due
	m.mu.Lock()
	for _, a := range m.sortedLocked() {
		for _, p := range a.PullRequests {
			if !pullDue(p, a.live(), now) {
				continue
			}
			rank := 2
			if p.CheckedAtMs == 0 {
				rank = 0
			} else if a.live() {
				rank = 1
			}
			list = append(list, due{a.ID, p.Url, rank})
		}
	}
	m.mu.Unlock()
	slices.SortStableFunc(list, func(a, b due) int { return a.rank - b.rank })
	for i, d := range list {
		if i == pullLookups || ctx.Err() != nil {
			return
		}
		m.lookUpPull(ctx, d.id, d.url)
	}
}

// refreshPulls looks up every open pull request of every agent now, a few
// at a time, and returns the agents that have pull requests: a client's
// Refresh. The lookups go on if ctx ends (the page left), up to
// refreshTimeout, so no lookup is left failed with "context canceled".
func (m *manager) refreshPulls(ctx context.Context) []*fleetv1.Agent {
	type due struct{ id, url string }
	var list []due
	now := time.Now()
	m.mu.Lock()
	for _, a := range m.sortedLocked() {
		for _, p := range a.PullRequests {
			switch p.State {
			case fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED, fleetv1.PullRequestState_PULL_REQUEST_STATE_CLOSED:
				continue
			}
			if now.Sub(time.UnixMilli(p.CheckedAtMs)) >= refreshFresh {
				list = append(list, due{a.ID, p.Url})
			}
		}
	}
	m.mu.Unlock()
	if len(list) > refreshMax {
		list = list[:refreshMax]
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	sem := make(chan struct{}, refreshParallel)
	var wg sync.WaitGroup
	for _, d := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() == nil {
				m.lookUpPull(ctx, d.id, d.url)
			}
		}()
	}
	wg.Wait()
	var out []*fleetv1.Agent
	for _, a := range m.list(true) {
		if len(a.PullRequests) > 0 {
			out = append(out, a)
		}
	}
	return out
}

// lookUpPull looks up pull request url of agent id on GitHub and stores
// what it found; a failed lookup keeps the last status, with the error
// as its detail.
func (m *manager) lookUpPull(ctx context.Context, id, url string) *fleetv1.PullRequest {
	start := time.Now()
	ref, _ := parsePRURL(url)
	st, err := m.github().view(ctx, ref)
	if err == nil {
		st.MergeMethods = m.mergeMethods(ctx, ref)
	}
	return m.storePull(id, url, start, st, err)
}

// pullDetail looks up what pull request which (see pickPull) of agent
// agent has beyond its status, for a client to show, and stores the
// status that came with it.
func (m *manager) pullDetail(ctx context.Context, agent, which string) (*fleetv1.PullRequest, *web.PullDetail, error) {
	m.mu.Lock()
	a, err := m.find(agent)
	if err != nil {
		m.mu.Unlock()
		return nil, nil, err
	}
	id, name := a.ID, a.Name
	p, err := pickPull(a.PullRequests, which)
	var url string
	if err == nil {
		url = p.Url
	}
	m.mu.Unlock()
	if err != nil {
		code, msg := errorCode(err)
		return nil, nil, errf(code, "%s: %s", name, msg)
	}
	ref, ok := parsePRURL(url)
	if !ok {
		return nil, nil, errf(codeInternal, "bad pull request URL %q", url)
	}
	start := time.Now()
	st, det, err := m.github().detail(ctx, ref)
	if err != nil {
		if ctx.Err() == nil {
			m.storePull(id, url, start, nil, err)
		}
		return nil, nil, err
	}
	st.MergeMethods = m.mergeMethods(ctx, ref)
	cur := m.storePull(id, url, start, st, nil)
	if cur == nil {
		return nil, nil, errf(codeNotFound, "%s: no pull request %q", name, url)
	}
	return cur, det, nil
}

// storePull stores what a lookup of pull request url of agent id, started
// at start, found: st, or err.
func (m *manager) storePull(id, url string, start time.Time, st *fleetv1.PullRequest, err error) *fleetv1.PullRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	if !ok {
		return nil
	}
	i := slices.IndexFunc(a.PullRequests, func(p *fleetv1.PullRequest) bool { return p.Url == url })
	if i < 0 {
		return nil
	}
	old := a.PullRequests[i]
	if old.CheckedAtMs > start.UnixMilli() {
		// A later lookup (after a merge) got there first.
		return proto.Clone(old).(*fleetv1.PullRequest)
	}
	next := proto.Clone(old).(*fleetv1.PullRequest)
	if err != nil {
		next.Detail = err.Error()
	} else {
		next = st
		next.Url, next.Repo, next.Number, next.CreatedAtMs = old.Url, old.Repo, old.Number, old.CreatedAtMs
	}
	next.CheckedAtMs = time.Now().UnixMilli()
	a.PullRequests[i] = next
	if proto.Equal(withoutCheck(old), withoutCheck(next)) {
		m.saveLocked()
	} else {
		m.changedLocked(a)
	}
	return proto.Clone(next).(*fleetv1.PullRequest)
}

// withoutCheck is p without the time it was looked up, to tell whether a
// lookup changed anything clients show.
func withoutCheck(p *fleetv1.PullRequest) *fleetv1.PullRequest {
	c := proto.Clone(p).(*fleetv1.PullRequest)
	c.CheckedAtMs = 0
	return c
}

// mergeMethods returns the merge methods repository ref allows, preferred
// first; nil if unknown. They are asked once per repository and daemon run.
func (m *manager) mergeMethods(ctx context.Context, ref prRef) []fleetv1.MergeMethod {
	key := ref.ghRepo()
	m.pullMu.Lock()
	ms, ok := m.repoMethods[key]
	m.pullMu.Unlock()
	if ok {
		return ms
	}
	ms, err := m.github().methods(ctx, ref)
	if err != nil {
		return nil
	}
	m.pullMu.Lock()
	if m.repoMethods == nil {
		m.repoMethods = map[string][]fleetv1.MergeMethod{}
	}
	m.repoMethods[key] = ms
	m.pullMu.Unlock()
	return ms
}

// mergePull merges a pull request agent ref created.
func (m *manager) mergePull(ctx context.Context, req *fleetv1.MergePullRequestRequest) (*fleetv1.PullRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, mergeTimeout)
	defer cancel()
	m.mu.Lock()
	a, err := m.find(req.GetAgent())
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	id, name := a.ID, a.Name
	p, err := pickPull(a.PullRequests, req.GetPullRequest())
	if err != nil {
		m.mu.Unlock()
		code, msg := errorCode(err)
		return nil, errf(code, "%s: %s", name, msg)
	}
	p = proto.Clone(p).(*fleetv1.PullRequest)
	m.mu.Unlock()

	ref, ok := parsePRURL(p.Url)
	if !ok {
		return nil, errf(codeInternal, "bad pull request URL %q", p.Url)
	}
	// Look again: it may have been merged or changed since.
	if cur := m.lookUpPull(ctx, id, p.Url); cur != nil && cur.Detail == "" {
		p = cur
	}
	switch p.State {
	case fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED:
		return nil, errf(codeInvalid, "#%d is merged already", p.Number)
	case fleetv1.PullRequestState_PULL_REQUEST_STATE_CLOSED:
		return nil, errf(codeInvalid, "#%d is closed", p.Number)
	}
	method := req.GetMethod()
	if method == fleetv1.MergeMethod_MERGE_METHOD_UNSPECIFIED {
		method = fleetv1.MergeMethod_MERGE_METHOD_SQUASH
		if len(p.MergeMethods) > 0 {
			method = p.MergeMethods[0]
		}
	} else if len(p.MergeMethods) > 0 && !slices.Contains(p.MergeMethods, method) {
		return nil, errf(codeInvalid, "%s does not allow %s merges", ref.repo, methodName(method))
	}
	gh := m.github()
	if p.Draft {
		if err := gh.ready(ctx, ref); err != nil {
			return nil, err
		}
	}
	if err := gh.merge(ctx, ref, method, req.GetDeleteBranch()); err != nil {
		m.lookUpPull(ctx, id, p.Url)
		return nil, err
	}
	m.d.log.Info("merged pull request", "agent", id, "url", p.Url, "method", methodName(method))
	if cur := m.lookUpPull(context.WithoutCancel(ctx), id, p.Url); cur != nil {
		return cur, nil
	}
	return p, nil
}

// pickPull finds the pull request of list named by which (a URL or a
// number), or the only open one if which is empty.
func pickPull(list []*fleetv1.PullRequest, which string) (*fleetv1.PullRequest, error) {
	which = strings.TrimPrefix(strings.TrimSpace(which), "#")
	if which != "" {
		n, numErr := strconv.Atoi(which)
		for _, p := range list {
			if p.Url == strings.TrimSuffix(which, "/") || numErr == nil && int(p.Number) == n {
				return p, nil
			}
		}
		return nil, errf(codeNotFound, "no pull request %q", which)
	}
	var open []*fleetv1.PullRequest
	for _, p := range list {
		switch p.State {
		case fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED, fleetv1.PullRequestState_PULL_REQUEST_STATE_CLOSED:
		default:
			open = append(open, p)
		}
	}
	switch len(open) {
	case 0:
		return nil, errf(codeNotFound, "no open pull request")
	case 1:
		return open[0], nil
	}
	nums := make([]string, len(open))
	for i, p := range open {
		nums[i] = "#" + strconv.Itoa(int(p.Number))
	}
	return nil, errf(codeInvalid, "%d open pull requests (%s): say which", len(open), strings.Join(nums, ", "))
}

func methodName(m fleetv1.MergeMethod) string {
	switch m {
	case fleetv1.MergeMethod_MERGE_METHOD_SQUASH:
		return "squash"
	case fleetv1.MergeMethod_MERGE_METHOD_MERGE:
		return "merge"
	case fleetv1.MergeMethod_MERGE_METHOD_REBASE:
		return "rebase"
	}
	return "default"
}

// ---------------------------------------------------------------------------
// GitHub

// github is what the daemon asks GitHub (ghCLI; a fake in tests).
type github interface {
	// view looks up a pull request: everything but its URL, repo, number
	// and creation time, which the caller keeps.
	view(ctx context.Context, r prRef) (*fleetv1.PullRequest, error)
	// detail looks up a pull request as view does, and what it has beyond
	// its status: description, checks, files, commits and conversation.
	detail(ctx context.Context, r prRef) (*fleetv1.PullRequest, *web.PullDetail, error)
	// methods returns the merge methods a repository allows, preferred first.
	methods(ctx context.Context, r prRef) ([]fleetv1.MergeMethod, error)
	ready(ctx context.Context, r prRef) error
	merge(ctx context.Context, r prRef, method fleetv1.MergeMethod, deleteBranch bool) error
}

// gitHub is what asks GitHub; a variable for tests.
var gitHub github = ghCLI{}

func (m *manager) github() github { return gitHub }

// ghCLI asks GitHub through the host's GitHub CLI, logged in as whoever
// runs the daemon. It runs in the fleet home, outside any repository, so
// it never touches an agent's checkout.
type ghCLI struct{}

func (ghCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return nil, errf(codeUnavailable, "gh (the GitHub CLI) is not installed on this host")
	}
	ctx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if ctx.Err() != nil {
			msg = "gh timed out"
		}
		return nil, errf(codeInvalid, "%s", ghMessage(msg))
	}
	return out, nil
}

// ghMessage shortens what gh says on failure to its first lines.
func ghMessage(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) > 3 {
		lines = lines[:3]
	}
	s = strings.Join(lines, " ")
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}

// ghPull is what `gh pr view --json` says about a pull request.
type ghPull struct {
	Title             string    `json:"title"`
	State             string    `json:"state"`
	IsDraft           bool      `json:"isDraft"`
	HeadRefName       string    `json:"headRefName"`
	BaseRefName       string    `json:"baseRefName"`
	MergeStateStatus  string    `json:"mergeStateStatus"`
	ReviewDecision    string    `json:"reviewDecision"`
	Additions         int32     `json:"additions"`
	Deletions         int32     `json:"deletions"`
	ChangedFiles      int32     `json:"changedFiles"`
	MergedAt          ghTime    `json:"mergedAt"`
	UpdatedAt         ghTime    `json:"updatedAt"`
	StatusCheckRollup []ghCheck `json:"statusCheckRollup"`
	Labels            []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Comments         []ghComment `json:"comments"`
	Reviews          []ghReview  `json:"reviews"`
	LatestReviews    []ghReview  `json:"latestReviews"`
	ReviewRequests   []ghUser    `json:"reviewRequests"`
	AutoMergeRequest *struct {
		MergeMethod string `json:"mergeMethod"`
	} `json:"autoMergeRequest"`
	Commits []ghCommit `json:"commits"`

	// Asked by detail only.
	Body   string `json:"body"`
	Author ghUser `json:"author"`
	Files  []struct {
		Path      string `json:"path"`
		Additions int32  `json:"additions"`
		Deletions int32  `json:"deletions"`
	} `json:"files"`
}

// ghCheck is a check run (Name, Status, Conclusion, DetailsURL) or a
// commit status (Context, State, TargetURL).
type ghCheck struct {
	Name         string `json:"name"`
	Context      string `json:"context"`
	WorkflowName string `json:"workflowName"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	State        string `json:"state"`
	DetailsURL   string `json:"detailsUrl"`
	TargetURL    string `json:"targetUrl"`
	StartedAt    ghTime `json:"startedAt"`
	CompletedAt  ghTime `json:"completedAt"`
}

// ghUser is a user, a bot or (asked to review) a team.
type ghUser struct {
	Login string `json:"login"`
	Name  string `json:"name"`
	Slug  string `json:"slug"`
}

func (u ghUser) String() string { return cmp.Or(u.Login, u.Name, u.Slug) }

type ghComment struct {
	Author      ghUser `json:"author"`
	Body        string `json:"body"`
	CreatedAt   ghTime `json:"createdAt"`
	URL         string `json:"url"`
	IsMinimized bool   `json:"isMinimized"`
}

type ghReview struct {
	Author      ghUser `json:"author"`
	Body        string `json:"body"`
	State       string `json:"state"`
	SubmittedAt ghTime `json:"submittedAt"`
}

type ghCommit struct {
	Oid             string   `json:"oid"`
	MessageHeadline string   `json:"messageHeadline"`
	Authors         []ghUser `json:"authors"`
	CommittedDate   ghTime   `json:"committedDate"`
}

// ghTime is a time gh prints, in Unix milliseconds: 0 for none (null, ""
// or the zero time).
type ghTime int64

func (t *ghTime) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) != nil || s == "" {
		return nil
	}
	if v, err := time.Parse(time.RFC3339, s); err == nil && v.Year() > 1 {
		*t = ghTime(v.UnixMilli())
	}
	return nil
}

// ghPullFields are what view asks gh for; detail asks for ghDetailFields
// too.
const (
	ghPullFields   = "title,state,isDraft,headRefName,baseRefName,mergeStateStatus,reviewDecision,additions,deletions,changedFiles,mergedAt,statusCheckRollup,updatedAt,labels,comments,reviews,latestReviews,reviewRequests,autoMergeRequest,commits"
	ghDetailFields = "body,author,files"
)

// What detail returns at most.
const (
	maxPullBody     = 16 << 10 // bytes of the description
	maxPullChecks   = 100
	maxPullFiles    = 300
	maxPullCommits  = 100 // the newest
	maxPullComments = 40  // the newest
	maxCommentBody  = 6 << 10
	maxReviewers    = 10
	maxFailedChecks = 5
)

// ghUnknown holds the JSON fields the host's gh does not know (an older
// gh): lookups leave them out.
var (
	ghUnknownMu sync.Mutex
	ghUnknown   = map[string]bool{}
)

// ghUnknownRe finds the field gh refuses in its message.
var ghUnknownRe = regexp.MustCompile(`Unknown JSON field: "([A-Za-z]+)"`)

// ghKnown leaves the fields gh does not know out of fields.
func ghKnown(fields string) string {
	ghUnknownMu.Lock()
	defer ghUnknownMu.Unlock()
	if len(ghUnknown) == 0 {
		return fields
	}
	list := slices.DeleteFunc(strings.Split(fields, ","), func(f string) bool { return ghUnknown[f] })
	return strings.Join(list, ",")
}

// ghForget notes that gh does not know field; false if noted before.
func ghForget(field string) bool {
	ghUnknownMu.Lock()
	defer ghUnknownMu.Unlock()
	if ghUnknown[field] {
		return false
	}
	ghUnknown[field] = true
	return true
}

// viewJSON runs `gh pr view --json fields`, leaving out the fields gh does
// not know.
func (g ghCLI) viewJSON(ctx context.Context, r prRef, fields string) (*ghPull, error) {
	for {
		out, err := g.run(ctx, "pr", "view", r.url, "--json", ghKnown(fields))
		if err != nil {
			if m := ghUnknownRe.FindStringSubmatch(err.Error()); m != nil && ghForget(m[1]) {
				continue
			}
			return nil, err
		}
		var gp ghPull
		if err := json.Unmarshal(out, &gp); err != nil {
			return nil, fmt.Errorf("gh pr view: %w", err)
		}
		return &gp, nil
	}
}

func (g ghCLI) view(ctx context.Context, r prRef) (*fleetv1.PullRequest, error) {
	gp, err := g.viewJSON(ctx, r, ghPullFields)
	if err != nil {
		return nil, err
	}
	return gp.proto(), nil
}

func (g ghCLI) detail(ctx context.Context, r prRef) (*fleetv1.PullRequest, *web.PullDetail, error) {
	gp, err := g.viewJSON(ctx, r, ghPullFields+","+ghDetailFields)
	if err != nil {
		return nil, nil, err
	}
	return gp.proto(), gp.detail(), nil
}

func (gp *ghPull) proto() *fleetv1.PullRequest {
	p := &fleetv1.PullRequest{
		Title: gp.Title, Draft: gp.IsDraft, HeadBranch: gp.HeadRefName, BaseBranch: gp.BaseRefName,
		MergeState: strings.ToLower(gp.MergeStateStatus), ReviewDecision: strings.ToLower(gp.ReviewDecision),
		Additions: gp.Additions, Deletions: gp.Deletions, ChangedFiles: gp.ChangedFiles,
		MergedAtMs: int64(gp.MergedAt), UpdatedAtMs: int64(gp.UpdatedAt),
		Reviews: pullReviews(gp.LatestReviews, gp.ReviewRequests), Commits: int32(len(gp.Commits)),
	}
	switch gp.State {
	case "OPEN":
		p.State = fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN
	case "MERGED":
		p.State = fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED
	case "CLOSED":
		p.State = fleetv1.PullRequestState_PULL_REQUEST_STATE_CLOSED
	}
	setChecks(p, gp.StatusCheckRollup)
	for _, c := range gp.Comments {
		if !c.IsMinimized {
			p.Comments++
		}
	}
	for _, r := range gp.Reviews {
		if strings.TrimSpace(r.Body) != "" {
			p.Comments++
		}
	}
	for _, l := range gp.Labels {
		if l.Name != "" {
			p.Labels = append(p.Labels, l.Name)
		}
	}
	if a := gp.AutoMergeRequest; a != nil {
		p.AutoMerge = fleetv1.MergeMethod_MERGE_METHOD_MERGE
		if m, ok := fleetv1.MergeMethod_value["MERGE_METHOD_"+strings.ToUpper(a.MergeMethod)]; ok && m != 0 {
			p.AutoMerge = fleetv1.MergeMethod(m)
		}
	}
	return p
}

// pullReviews lists a pull request's reviewers: the latest review of each
// (approved, changes requested or commented), then those asked to review,
// who show as asked even if they reviewed before.
func pullReviews(latest []ghReview, asked []ghUser) []*fleetv1.PullReview {
	var out []*fleetv1.PullReview
	isAsked := map[string]bool{}
	for _, u := range asked {
		isAsked[u.String()] = true
	}
	for _, r := range latest {
		who, state := r.Author.String(), strings.ToLower(r.State)
		if who == "" || isAsked[who] {
			continue
		}
		switch state {
		case "approved", "changes_requested", "commented":
			out = append(out, &fleetv1.PullReview{Login: who, State: state})
		}
	}
	for _, u := range asked {
		if who := u.String(); who != "" {
			out = append(out, &fleetv1.PullReview{Login: who, State: "requested"})
		}
	}
	if len(out) > maxReviewers {
		out = out[:maxReviewers]
	}
	return out
}

// checkResult says how check c went: "failed", "pending" (not done yet),
// "passed" or "skipped" (skipped, neutral or stale).
func checkResult(c ghCheck) string {
	res := c.State // commit status
	if res == "" {
		if c.Status != "COMPLETED" {
			return "pending"
		}
		res = c.Conclusion
	}
	switch res {
	case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
		return "failed"
	case "PENDING", "EXPECTED", "":
		return "pending"
	case "SKIPPED", "NEUTRAL", "STALE":
		return "skipped"
	}
	return "passed"
}

// setChecks sums up a pull request's checks on p: failing if any failed,
// else pending if any is not done, else passing; how many did what; the
// names of the failed ones.
func setChecks(p *fleetv1.PullRequest, checks []ghCheck) {
	for _, c := range checks {
		switch checkResult(c) {
		case "failed":
			p.ChecksFailed++
			name := cmp.Or(c.Name, c.Context)
			if name != "" && len(p.FailedChecks) < maxFailedChecks && !slices.Contains(p.FailedChecks, name) {
				p.FailedChecks = append(p.FailedChecks, name)
			}
		case "pending":
			p.ChecksPending++
		default:
			p.ChecksPassed++
		}
	}
	switch {
	case len(checks) == 0:
		p.Checks = fleetv1.ChecksState_CHECKS_STATE_UNSPECIFIED
	case p.ChecksFailed > 0:
		p.Checks = fleetv1.ChecksState_CHECKS_STATE_FAILING
	case p.ChecksPending > 0:
		p.Checks = fleetv1.ChecksState_CHECKS_STATE_PENDING
	default:
		p.Checks = fleetv1.ChecksState_CHECKS_STATE_PASSING
	}
}

// checksState sums up checks as setChecks does.
func checksState(checks []ghCheck) fleetv1.ChecksState {
	var p fleetv1.PullRequest
	setChecks(&p, checks)
	return p.Checks
}

// detail is what the pull request has beyond its status, within the
// bounds above.
func (gp *ghPull) detail() *web.PullDetail {
	d := &web.PullDetail{
		Author: gp.Author.String(), Body: cutText(strings.TrimSpace(gp.Body), maxPullBody),
		Checks: []web.PullCheck{}, Files: []web.PullFile{}, Commits: []web.PullCommit{}, Comments: []web.PullComment{},
	}
	for _, c := range gp.StatusCheckRollup {
		d.Checks = append(d.Checks, web.PullCheck{
			Name: cmp.Or(c.Name, c.Context), Workflow: c.WorkflowName, State: checkResult(c),
			URL: cmp.Or(c.DetailsURL, c.TargetURL), StartedAtMs: int64(c.StartedAt), CompletedAtMs: int64(c.CompletedAt),
		})
	}
	rank := map[string]int{"failed": 0, "pending": 1, "passed": 2, "skipped": 3}
	slices.SortStableFunc(d.Checks, func(a, b web.PullCheck) int { return rank[a.State] - rank[b.State] })
	d.Checks = d.Checks[:min(len(d.Checks), maxPullChecks)]
	for _, f := range gp.Files[:min(len(gp.Files), maxPullFiles)] {
		d.Files = append(d.Files, web.PullFile{Path: f.Path, Additions: f.Additions, Deletions: f.Deletions})
	}
	for _, c := range gp.Commits[max(0, len(gp.Commits)-maxPullCommits):] {
		pc := web.PullCommit{Oid: c.Oid, Headline: c.MessageHeadline, AtMs: int64(c.CommittedDate)}
		if len(c.Authors) > 0 {
			pc.Author = c.Authors[0].String()
		}
		d.Commits = append(d.Commits, pc)
	}
	for _, c := range gp.Comments {
		if !c.IsMinimized && strings.TrimSpace(c.Body) != "" {
			d.Comments = append(d.Comments, web.PullComment{
				Author: c.Author.String(), Body: cutText(strings.TrimSpace(c.Body), maxCommentBody), AtMs: int64(c.CreatedAt), URL: c.URL,
			})
		}
	}
	for _, r := range gp.Reviews {
		state, body := strings.ToLower(r.State), strings.TrimSpace(r.Body)
		if state == "pending" || state == "commented" && body == "" {
			continue // a draft, or comments on lines only
		}
		d.Comments = append(d.Comments, web.PullComment{
			Author: r.Author.String(), Body: cutText(body, maxCommentBody), AtMs: int64(r.SubmittedAt), Review: state,
		})
	}
	slices.SortStableFunc(d.Comments, func(a, b web.PullComment) int { return cmp.Compare(a.AtMs, b.AtMs) })
	d.Comments = d.Comments[max(0, len(d.Comments)-maxPullComments):]
	return d
}

// cutText cuts s to at most n bytes, on a rune boundary, marking the cut.
func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func (g ghCLI) methods(ctx context.Context, r prRef) ([]fleetv1.MergeMethod, error) {
	out, err := g.run(ctx, "repo", "view", r.ghRepo(), "--json", "squashMergeAllowed,mergeCommitAllowed,rebaseMergeAllowed")
	if err != nil {
		return nil, err
	}
	var allowed struct {
		Squash bool `json:"squashMergeAllowed"`
		Merge  bool `json:"mergeCommitAllowed"`
		Rebase bool `json:"rebaseMergeAllowed"`
	}
	if err := json.Unmarshal(out, &allowed); err != nil {
		return nil, fmt.Errorf("gh repo view: %w", err)
	}
	ms := []fleetv1.MergeMethod{}
	if allowed.Squash {
		ms = append(ms, fleetv1.MergeMethod_MERGE_METHOD_SQUASH)
	}
	if allowed.Merge {
		ms = append(ms, fleetv1.MergeMethod_MERGE_METHOD_MERGE)
	}
	if allowed.Rebase {
		ms = append(ms, fleetv1.MergeMethod_MERGE_METHOD_REBASE)
	}
	return ms, nil
}

func (g ghCLI) ready(ctx context.Context, r prRef) error {
	_, err := g.run(ctx, "pr", "ready", strconv.Itoa(r.number), "-R", r.ghRepo())
	return err
}

// merge merges with -R, which keeps gh from deleting or switching local
// branches (the agent's worktree may have the branch checked out).
func (g ghCLI) merge(ctx context.Context, r prRef, method fleetv1.MergeMethod, deleteBranch bool) error {
	args := []string{"pr", "merge", strconv.Itoa(r.number), "-R", r.ghRepo(), "--" + methodName(method)}
	if deleteBranch {
		args = append(args, "--delete-branch")
	}
	_, err := g.run(ctx, args...)
	return err
}

// clonePulls copies pull requests for a client.
func clonePulls(list []*fleetv1.PullRequest) []*fleetv1.PullRequest {
	if len(list) == 0 {
		return nil
	}
	out := make([]*fleetv1.PullRequest, len(list))
	for i, p := range list {
		out[i] = proto.Clone(p).(*fleetv1.PullRequest)
	}
	return out
}
