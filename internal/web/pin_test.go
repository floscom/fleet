package web

import (
	"path/filepath"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

func (s *fakeSource) SetPinned(agent string, pinned bool) (*fleetv1.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == nil || agent != s.agent.Id {
		return nil, &Error{Status: 404, Msg: "no agent " + agent}
	}
	s.agent.PinnedAtMs = 0
	if pinned {
		s.agent.PinnedAtMs = 1234
	}
	return s.agent, nil
}

func TestPinRoute(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", Name: "claude-api-1", State: fleetv1.AgentState_AGENT_STATE_IDLE}
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)

	var e struct{ Error string }
	if code := api(t, ts, "POST", "/api/agents/a1/pin", "wrong", `{"pinned":true}`, &e); code != 401 {
		t.Fatalf("without admin: %d %+v", code, e)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/pin", tok, `{}`, &e); code != 400 {
		t.Fatalf("no pinned: %d %+v", code, e)
	}
	var r struct{ Agent Agent }
	if code := api(t, ts, "POST", "/api/agents/a1/pin", tok, `{"pinned":true}`, &r); code != 200 || r.Agent.PinnedAtMs != 1234 {
		t.Fatalf("pin: %d %+v", code, r.Agent)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/pin", tok, `{"pinned":false}`, &r); code != 200 || r.Agent.PinnedAtMs != 0 {
		t.Fatalf("unpin: %d %+v", code, r.Agent)
	}
	if code := api(t, ts, "POST", "/api/agents/nope/pin", tok, `{"pinned":true}`, &e); code != 404 {
		t.Fatalf("unknown agent: %d %+v", code, e)
	}
	if !forwardable("POST", "agents/a1/pin") {
		t.Fatal("pinning another fleet's agent is not forwarded")
	}
}
