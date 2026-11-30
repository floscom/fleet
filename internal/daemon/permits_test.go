package daemon

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/ask"
)

func TestHookWaitsForPermission(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLEET_HOME", dir)
	d := &daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil)), opts: Options{Adapters: adapter.NewRegistry(testAdapter{})}}
	m := &manager{d: d, path: filepath.Join(dir, "agents.json"), agents: map[string]*agentRec{}, subs: map[*subscriber]struct{}{}}
	d.agents = m
	m.agents["a1"] = &agentRec{ID: "a1", Adapter: "test", State: stateWorking, OwnState: stateWorking}

	type result struct {
		out []byte
		err error
	}
	hook := func(ctx context.Context, event, payload string, wait bool) <-chan result {
		ch := make(chan result, 1)
		go func() {
			out, err := m.hook(ctx, &fleetv1.HookEvent{AgentId: "a1", Adapter: "test", Event: event, Payload: []byte(payload), Wait: wait})
			ch <- result{out, err}
		}()
		return ch
	}
	agent := func() *fleetv1.Agent {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.agents["a1"].proto()
	}
	perms := func(n int) []*fleetv1.PermissionRequest {
		t.Helper()
		var ps []*fleetv1.PermissionRequest
		waitFor(t, "permission requests", func() bool { ps = agent().GetPermissions(); return len(ps) == n })
		return ps
	}
	done := func(ch <-chan result) result {
		t.Helper()
		select {
		case r := <-ch:
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("hook still waits")
			return result{}
		}
	}

	// A request travels with its agent, in the order the dialogs opened,
	// and each tells who asks.
	ch1 := hook(context.Background(), "ask", "/pnpm", true)
	perms(1)
	ch2 := hook(context.Background(), "ask", "sub1/pls", true)
	ps := perms(2)
	if ps[0].Summary != "pnpm" || ps[0].Subagent != "" || ps[1].Summary != "pls" || ps[1].Subagent != "sub1" || ps[0].Id == "" || ps[0].AskedAtMs == 0 {
		t.Fatalf("requests: %+v", ps)
	}
	if a := agent(); a.State != stateNeedsInput || a.StateDetail != "asks pnpm" {
		t.Fatalf("state %v %q", a.State, a.StateDetail)
	}
	// Questions and permissions are answered each their own way.
	if len(m.asksOf("a1")) != 0 {
		t.Fatalf("permissions listed as questions: %+v", m.asksOf("a1"))
	}
	if err := m.answer("a1", ps[0].Id, ask.Answer{Answers: map[string][]string{"pnpm?": {"yes"}}}); errorCodeOf(err) != codeNotFound {
		t.Fatalf("answered as a question: %v", err)
	}
	if err := m.permit("a1", "nope", adapter.Decision{Allow: true}); errorCodeOf(err) != codeNotFound {
		t.Fatalf("unknown request: %v", err)
	}

	// Allowed on the dashboard: the hook prints the decision, the request
	// goes, and the agent works again while its subagent still asks.
	if err := m.permit("a1", ps[0].Id, adapter.Decision{Allow: true, Always: true, Message: "ignored"}); err != nil {
		t.Fatal(err)
	}
	if r := done(ch1); r.err != nil || string(r.out) != `{"Allow":true,"Always":true,"Message":""}` {
		t.Fatalf("allowed: %+v %s", r, r.out)
	}
	if err := m.permit("a1", ps[0].Id, adapter.Decision{Allow: true}); errorCodeOf(err) != codeNotFound {
		t.Fatalf("allowed twice: %v", err)
	}
	if ps := perms(1); ps[0].Summary != "pls" {
		t.Fatalf("left: %+v", ps)
	}
	if a := agent(); a.State != stateNeedsInput || a.StateDetail != "asks pls" {
		t.Fatalf("state with the subagent's dialog: %v %q", a.State, a.StateDetail)
	}

	// Denied, with a word for the agent ("always" goes with allowing only).
	if err := m.permit("a1", ps[1].Id, adapter.Decision{Always: true, Message: "  use the cache  "}); err != nil {
		t.Fatal(err)
	}
	if r := done(ch2); r.err != nil || string(r.out) != `{"Allow":false,"Always":false,"Message":"use the cache"}` {
		t.Fatalf("denied: %+v %s", r, r.out)
	}
	perms(0)
	if a := agent(); a.State != stateWorking {
		t.Fatalf("state after the last answer: %v", a.State)
	}

	// Answered in the terminal: the call's next hook closes the dialog, the
	// waiting hook ends with nothing to print and the request goes.
	ch3 := hook(context.Background(), "ask", "/prm", true)
	perms(1)
	done(hook(context.Background(), "done", "/prm", false))
	if r := done(ch3); r.err != nil || r.out != nil {
		t.Fatalf("answered in the terminal: %+v", r)
	}
	perms(0)

	// The hook went away (its connection closed).
	ctx, cancel := context.WithCancel(context.Background())
	ch4 := hook(ctx, "ask", "/pwd", true)
	perms(1)
	cancel()
	if r := done(ch4); r.out != nil {
		t.Fatalf("cancelled: %+v", r)
	}
	perms(0)

	// A finished agent lists none.
	ch5 := hook(context.Background(), "ask", "/pkill", true)
	perms(1)
	m.mu.Lock()
	m.agents["a1"].State = fleetv1.AgentState_AGENT_STATE_EXITED
	m.mu.Unlock()
	if len(agent().GetPermissions()) != 0 {
		t.Fatal("a finished agent lists requests")
	}
	if r := done(ch5); r.out != nil {
		t.Fatalf("agent ended: %+v", r)
	}
}
