package web

import (
	"context"
	"path/filepath"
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
