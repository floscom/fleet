package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
)

func TestSnooze(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLEET_HOME", dir)
	d := &daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil)), opts: Options{Adapters: adapter.NewRegistry(testAdapter{})}}
	m := &manager{d: d, path: filepath.Join(dir, "agents.json"), agents: map[string]*agentRec{}, subs: map[*subscriber]struct{}{}}
	d.agents = m
	m.agents["a1"] = &agentRec{ID: "a1", Name: "claude-x-1", Adapter: "test", State: fleetv1.AgentState_AGENT_STATE_IDLE, UpdatedAtMs: 1000}
	m.agents["a2"] = &agentRec{ID: "a2", Name: "claude-x-2", Adapter: "test", State: fleetv1.AgentState_AGENT_STATE_EXITED, UpdatedAtMs: 1000}
	sub := m.subscribe()
	defer m.unsubscribe(sub)
	for len(sub.ch) > 0 {
		<-sub.ch // the snapshot
	}

	before := time.Now()
	a, err := m.setSnooze("claude-x-1", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	until := time.UnixMilli(a.GetSnoozedUntilMs())
	if until.Before(before.Add(2*time.Hour-time.Second)) || until.After(time.Now().Add(2*time.Hour)) {
		t.Fatalf("snoozed until %s", until)
	}
	if a.GetUpdatedAtMs() != 1000 {
		t.Fatalf("a snooze moved updated_at_ms to %d", a.GetUpdatedAtMs())
	}
	if ev := <-sub.ch; ev.GetAgentUpserted().GetSnoozedUntilMs() != a.GetSnoozedUntilMs() {
		t.Fatalf("event: %v", ev)
	}
	// It survives a restart.
	b, _ := os.ReadFile(m.path)
	var saved []agentRec
	if err := json.Unmarshal(b, &saved); err != nil || len(saved) != 2 || saved[0].SnoozedUntilMs != a.GetSnoozedUntilMs() {
		t.Fatalf("saved: %v %s", err, b)
	}

	// Its time is not up yet, then it is.
	m.wakeSnoozed(until.Add(-time.Second))
	if len(sub.ch) != 0 || m.agents["a1"].SnoozedUntilMs == 0 {
		t.Fatal("woken early")
	}
	m.wakeSnoozed(until)
	if m.agents["a1"].SnoozedUntilMs != 0 || len(sub.ch) != 1 {
		t.Fatalf("not woken: until %d, %d events", m.agents["a1"].SnoozedUntilMs, len(sub.ch))
	}
	if ev := <-sub.ch; ev.GetAgentUpserted().GetSnoozedUntilMs() != 0 {
		t.Fatalf("event: %v", ev)
	}

	// Woken by hand; again is no change.
	if _, err := m.setSnooze("a1", time.Hour); err != nil {
		t.Fatal(err)
	}
	<-sub.ch
	for range 2 {
		if a, err := m.setSnooze("a1", 0); err != nil || a.GetSnoozedUntilMs() != 0 {
			t.Fatalf("wake: %v %d", err, a.GetSnoozedUntilMs())
		}
	}
	if len(sub.ch) != 1 {
		t.Fatalf("%d events for one wake", len(sub.ch))
	}

	for _, d := range []time.Duration{-time.Hour, maxSnooze + time.Minute} {
		if _, err := m.setSnooze("a1", d); err == nil {
			t.Fatalf("snoozed for %s", d)
		}
	}
	if _, err := m.setSnooze("a2", time.Hour); err == nil {
		t.Fatal("snoozed an ended agent")
	}
	if _, err := m.setSnooze("nope", time.Hour); err == nil {
		t.Fatal("snoozed an unknown agent")
	}
}
