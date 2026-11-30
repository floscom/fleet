package web

import (
	"path/filepath"
	"slices"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

func (s *fakeSource) EditSecrets(req *fleetv1.EditSecretsRequest) (*fleetv1.EditSecretsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == nil || req.GetAgent() != s.agent.Id {
		return nil, &Error{Status: 404, Msg: "no agent " + req.GetAgent()}
	}
	s.secrets = append(s.secrets, req)
	s.agent.Secrets = slices.DeleteFunc(s.agent.Secrets, func(n string) bool { return slices.Contains(req.GetRemove(), n) })
	text := ""
	for _, x := range req.GetAdd() {
		s.agent.Secrets = append(s.agent.Secrets, x.GetName())
		text += "Secret " + x.GetName() + ": /state/secrets/" + x.GetName() + "\n"
	}
	return &fleetv1.EditSecretsResponse{Agent: s.agent, Text: text}, nil
}

func TestSecretsRoute(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", Name: "claude-api-1", State: fleetv1.AgentState_AGENT_STATE_IDLE}
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)

	var e struct{ Error string }
	if code := api(t, ts, "POST", "/api/agents/a1/secrets", "wrong", `{"add":[{"name":"K","value":"v"}]}`, &e); code != 401 {
		t.Fatalf("without admin: %d %+v", code, e)
	}
	var r struct {
		Agent Agent
		Text  string
	}
	if code := api(t, ts, "POST", "/api/agents/a1/secrets", tok, `{"add":[{"name":"STRIPE_KEY","value":"sk_live_x\n"}]}`, &r); code != 200 ||
		!slices.Equal(r.Agent.Secrets, []string{"STRIPE_KEY"}) || r.Text != "Secret STRIPE_KEY: /state/secrets/STRIPE_KEY\n" {
		t.Fatalf("add: %d %+v", code, r)
	}
	if got := src.secrets[0].GetAdd()[0]; got.GetName() != "STRIPE_KEY" || string(got.GetValue()) != "sk_live_x\n" {
		t.Fatalf("the daemon got %v", got)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/secrets", tok, `{"remove":["STRIPE_KEY"]}`, &r); code != 200 || len(r.Agent.Secrets) != 0 || r.Agent.Secrets == nil {
		t.Fatalf("remove: %d %+v", code, r)
	}
	if code := api(t, ts, "POST", "/api/agents/nope/secrets", tok, `{"remove":["X"]}`, &e); code != 404 {
		t.Fatalf("unknown agent: %d %+v", code, e)
	}
	if !forwardable("POST", "agents/a1/secrets") {
		t.Fatal("secrets for another fleet's agent are not forwarded")
	}
}

func TestRunAgentSecrets(t *testing.T) {
	src := newFakeSource()
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)
	var r struct{ Agent Agent }
	if code := api(t, ts, "POST", "/api/agents", tok, `{"adapter":"claude","root":"code","prompt":"deploy","secrets":[{"name":"CF_TOKEN","value":"abc"}]}`, &r); code != 201 {
		t.Fatalf("run: %d", code)
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	got := src.runs[len(src.runs)-1].GetSecrets()
	if len(got) != 1 || got[0].GetName() != "CF_TOKEN" || string(got[0].GetValue()) != "abc" {
		t.Fatalf("secrets passed on: %v", got)
	}
}
