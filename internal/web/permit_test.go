package web

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
)

func (s *fakeSource) Permit(agent, id string, d adapter.Decision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == nil || agent != s.agent.Id || len(s.agent.Permissions) == 0 || s.agent.Permissions[0].Id != id {
		return &Error{Status: 404, Msg: "the request was answered or is gone"}
	}
	s.permits = append(s.permits, d)
	s.agent.Permissions = s.agent.Permissions[1:]
	return nil
}

func TestPermit(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", State: fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT, Permissions: []*fleetv1.PermissionRequest{
		{Id: "p1", Tool: "Bash", Summary: "Bash: npm test", Body: "npm test", BodyKind: "command", Always: []string{"Bash commands that start with npm test"}},
		{Id: "p2", Tool: "WebFetch", Target: "https://example.com"},
	}}
	pathTok := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(pathTok)
	ts := startServerToken(t, src, pathTok)

	// The requests come with the agent in short: anyone may watch the
	// agents, and what a call writes may be secret.
	var list struct{ Agents []Agent }
	if code := api(t, ts, "GET", "/api/agents", tok, "", &list); code != 200 || len(list.Agents) != 1 {
		t.Fatalf("agents: %d %+v", code, list)
	}
	got := list.Agents[0].Permissions
	want := []Permission{{ID: "p1", Tool: "Bash", Summary: "Bash: npm test"}, {ID: "p2", Tool: "WebFetch"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("permissions = %+v", got)
	}
	if b, _ := json.Marshal(agentOf(src.agent)); strings.Contains(string(b), `"body"`) || strings.Contains(string(b), "example.com") {
		t.Fatalf("details in the agent: %s", b)
	}
	// In full for the admin.
	var full struct{ Permissions []Permission }
	if code := api(t, ts, "GET", "/api/agents/a1/permissions", tok, "", &full); code != 200 {
		t.Fatalf("permissions: %d", code)
	}
	wantFull := []Permission{
		{ID: "p1", Tool: "Bash", Summary: "Bash: npm test", Body: "npm test", BodyKind: "command", Always: []string{"Bash commands that start with npm test"}},
		{ID: "p2", Tool: "WebFetch", Target: "https://example.com"},
	}
	if !reflect.DeepEqual(full.Permissions, wantFull) {
		t.Fatalf("full permissions = %+v", full.Permissions)
	}
	if code := api(t, ts, "GET", "/api/agents/a1/permissions", "", "", &full); code != 401 {
		t.Fatalf("permissions without a token: %d", code)
	}
	if code := api(t, ts, "GET", "/api/agents/zz/permissions", tok, "", &full); code != 404 {
		t.Fatalf("permissions of no agent: %d", code)
	}

	var e struct{ Error string }
	if code := api(t, ts, "POST", "/api/agents/a1/permit", tok, `{"allow":true}`, &e); code != 400 {
		t.Fatalf("no permission: %d %+v", code, e)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/permit", tok, `{"permission":"zz","allow":true}`, &e); code != 404 {
		t.Fatalf("unknown permission: %d %+v", code, e)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/permit", tok, `{"permission":"p1","allow":true,"always":true}`, &e); code != 200 {
		t.Fatalf("allow: %d %+v", code, e)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/permit", tok, `{"permission":"p2","message":"not that site"}`, &e); code != 200 {
		t.Fatalf("deny: %d %+v", code, e)
	}
	wantD := []adapter.Decision{{Allow: true, Always: true}, {Message: "not that site"}}
	if !reflect.DeepEqual(src.permits, wantD) {
		t.Fatalf("decisions = %+v", src.permits)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/permit", "", `{"permission":"p1","allow":true}`, &e); code != 401 {
		t.Fatalf("no token: %d", code)
	}
}

func TestPermitForwardable(t *testing.T) {
	if !forwardable("POST", "agents/a1/permit") || !forwardable("GET", "agents/a1/permissions") {
		t.Fatal("permissions are not forwarded to other machines")
	}
	if forwardable("GET", "agents/a1/permit") {
		t.Fatal("GET permit is forwarded")
	}
}
