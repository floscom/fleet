package web

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

func (s *fakeSource) SetSnooze(agent string, d time.Duration) (*fleetv1.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == nil || agent != s.agent.Id {
		return nil, &Error{Status: 404, Msg: "no agent " + agent}
	}
	s.agent.SnoozedUntilMs = 0
	if d > 0 {
		s.agent.SnoozedUntilMs = time.Now().Add(d).UnixMilli()
	}
	return s.agent, nil
}

func TestSnoozeRoute(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", Name: "claude-api-1", State: fleetv1.AgentState_AGENT_STATE_IDLE}
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)

	var e struct{ Error string }
	if code := api(t, ts, "POST", "/api/agents/a1/snooze", "wrong", `{"minutes":60}`, &e); code != 401 {
		t.Fatalf("without admin: %d %+v", code, e)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/snooze", tok, `{}`, &e); code != 400 {
		t.Fatalf("no minutes: %d %+v", code, e)
	}
	var r struct{ Agent Agent }
	code := api(t, ts, "POST", "/api/agents/a1/snooze", tok, `{"minutes":120}`, &r)
	left := time.Until(time.UnixMilli(r.Agent.SnoozedUntilMs))
	if code != 200 || left < 119*time.Minute || left > 120*time.Minute {
		t.Fatalf("snooze: %d, for %s", code, left)
	}
	if code := api(t, ts, "POST", "/api/agents/a1/snooze", tok, `{"minutes":0}`, &r); code != 200 || r.Agent.SnoozedUntilMs != 0 {
		t.Fatalf("wake: %d %+v", code, r.Agent)
	}
	if code := api(t, ts, "POST", "/api/agents/nope/snooze", tok, `{"minutes":60}`, &e); code != 404 {
		t.Fatalf("unknown agent: %d %+v", code, e)
	}
	if !forwardable("POST", "agents/a1/snooze") {
		t.Fatal("snoozing another fleet's agent is not forwarded")
	}
}

// TestSnoozeNotices: a snoozed agent sends nothing and does not count on
// the badge; what it has for the user is told once its time is up.
func TestSnoozeNotices(t *testing.T) {
	const (
		idle    = fleetv1.AgentState_AGENT_STATE_IDLE
		working = fleetv1.AgentState_AGENT_STATE_WORKING
		needs   = fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT
	)
	agent := func(id string, state fleetv1.AgentState, until int64) *fleetv1.Agent {
		return &fleetv1.Agent{Id: id, Name: "claude-" + id, State: state, SnoozedUntilMs: until}
	}
	src := newFakeSource(agent("1", working, 0), agent("2", working, 0))
	src.agent = agent("1", working, 0)
	h := newHub(src, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.doneWait = 20 * time.Millisecond
	got := make(chan Notice, 8)
	h.notify = func(n Notice) { got <- n }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.run(ctx)
	<-h.ready

	set := func(a *fleetv1.Agent) {
		src.events <- &fleetv1.Event{Kind: &fleetv1.Event_AgentUpserted{AgentUpserted: a}}
	}
	expect := func(title string, badge int) {
		t.Helper()
		select {
		case n := <-got:
			if n.Title != title || n.Badge == nil || *n.Badge != badge {
				t.Fatalf("got %q (badge %v), want %q (%d)", n.Title, n.Badge, title, badge)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q", title)
		}
	}
	quiet := func() {
		t.Helper()
		select {
		case n := <-got:
			t.Fatalf("unexpected %q", n.Title)
		case <-time.After(120 * time.Millisecond):
		}
	}
	later := time.Now().Add(time.Hour).UnixMilli()
	past := time.Now().Add(-time.Second).UnixMilli()

	// Snoozed at work: neither its question nor its end is told, also when
	// the snooze came while "is done" was held.
	set(agent("1", working, later))
	set(agent("1", needs, later))
	set(agent("1", working, later))
	set(agent("1", idle, later))
	quiet()
	// Another agent's question does not count the snoozed one's.
	set(agent("1", needs, later))
	set(agent("2", needs, 0))
	expect("claude-2 needs you", 1)

	// Woken by hand: nothing. Its time up: what it waits for.
	set(agent("1", needs, 0))
	quiet()
	set(agent("1", needs, past))
	set(agent("1", needs, 0))
	expect("claude-1 needs you", 2)
	set(agent("1", idle, past))
	set(agent("1", idle, 0))
	expect("claude-1 is back from snooze", 1)
	set(agent("1", working, past))
	set(agent("1", working, 0))
	quiet()
	// And from then on as before.
	set(agent("1", idle, 0))
	expect("claude-1 is done", 1)
}
