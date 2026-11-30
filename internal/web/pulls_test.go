package web

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
)

// MergePull merges the agent's pull request with that URL.
func (s *fakeSource) MergePull(_ context.Context, req *fleetv1.MergePullRequestRequest) (*fleetv1.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent != nil && req.Agent == s.agent.Id {
		for _, p := range s.agent.PullRequests {
			if p.Url == req.PullRequest {
				m := proto.Clone(p).(*fleetv1.PullRequest)
				m.State, m.MergedAtMs = fleetv1.PullRequestState_PULL_REQUEST_STATE_MERGED, 1
				return m, nil
			}
		}
	}
	return nil, &Error{Status: 404, Msg: "no pull request " + req.PullRequest}
}

// RefreshPulls returns the agent when it has pull requests.
func (s *fakeSource) RefreshPulls(context.Context) []*fleetv1.Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == nil || len(s.agent.PullRequests) == 0 {
		return nil
	}
	return []*fleetv1.Agent{proto.Clone(s.agent).(*fleetv1.Agent)}
}

// PullDetail answers for the agent's pull request with that URL or number.
func (s *fakeSource) PullDetail(_ context.Context, agent, pr string) (*fleetv1.PullRequest, *PullDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent != nil && agent == s.agent.Id {
		for _, p := range s.agent.PullRequests {
			if p.Url == pr || pr == strconv.Itoa(int(p.Number)) {
				return proto.Clone(p).(*fleetv1.PullRequest), &PullDetail{
					Author: "flo", Body: "It fixes the tests.", Checks: []PullCheck{{Name: "test", State: "failed", URL: "https://ci/1"}},
					Files: []PullFile{}, Commits: []PullCommit{}, Comments: []PullComment{{Author: "bob", Review: "approved"}},
				}, nil
			}
		}
	}
	return nil, nil, &Error{Status: 404, Msg: "no pull request " + pr}
}

func TestPullDetailRoute(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", PullRequests: []*fleetv1.PullRequest{{
		Url: "https://github.com/acme/api/pull/7", Repo: "acme/api", Number: 7, Title: "Fix",
		State: fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN, Checks: fleetv1.ChecksState_CHECKS_STATE_FAILING,
		ChecksFailed: 1, ChecksPassed: 3, FailedChecks: []string{"test"}, Comments: 2, Commits: 4, UpdatedAtMs: 5,
		Reviews:   []*fleetv1.PullReview{{Login: "bob", State: "approved"}, {Login: "core", State: "requested"}},
		Labels:    []string{"bug"},
		AutoMerge: fleetv1.MergeMethod_MERGE_METHOD_SQUASH,
	}}}
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)

	var e struct{ Error string }
	if code := api(t, ts, "GET", "/api/agents/a1/pull?pr=7", "wrong", "", &e); code != 401 {
		t.Fatalf("without admin: %d %+v", code, e)
	}
	var r struct {
		PullRequest PullRequest
		Detail      PullDetail
	}
	if code := api(t, ts, "GET", "/api/agents/a1/pull?pr=7", tok, "", &r); code != 200 || r.Detail.Body != "It fixes the tests." ||
		len(r.Detail.Checks) != 1 || r.Detail.Checks[0].State != "failed" || len(r.Detail.Comments) != 1 || r.Detail.Files == nil {
		t.Fatalf("detail: %d %+v", code, r)
	}
	p := r.PullRequest
	if p.Number != 7 || p.ChecksFailed != 1 || p.ChecksPassed != 3 || !slices.Equal(p.FailedChecks, []string{"test"}) || p.Comments != 2 ||
		p.Commits != 4 || p.UpdatedAtMs != 5 || !slices.Equal(p.Labels, []string{"bug"}) || p.AutoMerge != "squash" ||
		!slices.Equal(p.Reviews, []PullReview{{"bob", "approved"}, {"core", "requested"}}) {
		t.Fatalf("pull request: %+v", p)
	}
	if code := api(t, ts, "GET", "/api/agents/a1/pull?pr=8", tok, "", &e); code != 404 {
		t.Fatalf("another one: %d %+v", code, e)
	}
	// Empty lists stay lists, and auto-merge off is "".
	q := pullOf(&fleetv1.PullRequest{})
	if q.FailedChecks == nil || q.Reviews == nil || q.Labels == nil || q.AutoMerge != "" {
		t.Fatalf("empty: %+v", q)
	}
	if !forwardable("GET", "agents/a1/pull") || forwardable("POST", "agents/a1/pull") || forwardTimeout("GET", "agents/a1/pull") != pullTimeout {
		t.Fatal("a detail lookup is not forwarded to peers with its timeout")
	}
}

func TestRefreshPullsRoute(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", PullRequests: []*fleetv1.PullRequest{{
		Url: "https://github.com/acme/api/pull/7", Repo: "acme/api", Number: 7, Title: "Fix",
		State: fleetv1.PullRequestState_PULL_REQUEST_STATE_OPEN, Checks: fleetv1.ChecksState_CHECKS_STATE_PASSING,
	}}}
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)

	var e struct{ Error string }
	if code := api(t, ts, "POST", "/api/pulls/refresh", "wrong", "", &e); code != 401 {
		t.Fatalf("without admin: %d %+v", code, e)
	}
	var r struct{ Agents []Agent }
	if code := api(t, ts, "POST", "/api/pulls/refresh", tok, "", &r); code != 200 || len(r.Agents) != 1 ||
		len(r.Agents[0].PullRequests) != 1 || r.Agents[0].PullRequests[0].Checks != "passing" {
		t.Fatalf("refresh: %d %+v", code, r)
	}
	src.agent.PullRequests = nil
	if code := api(t, ts, "POST", "/api/pulls/refresh", tok, "", &r); code != 200 || r.Agents == nil || len(r.Agents) != 0 {
		t.Fatalf("no pull requests: %d %+v", code, r)
	}
	if !forwardable("POST", "pulls/refresh") || forwardable("GET", "pulls/refresh") || forwardTimeout("POST", "pulls/refresh") != refreshTimeout {
		t.Fatal("refresh is not forwarded to peers with its timeout")
	}
}
