package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
)

func TestPin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLEET_HOME", dir)
	d := &daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil)), opts: Options{Adapters: adapter.NewRegistry(testAdapter{})}}
	m := &manager{d: d, path: filepath.Join(dir, "agents.json"), agents: map[string]*agentRec{}, subs: map[*subscriber]struct{}{}}
	d.agents = m
	m.agents["a1"] = &agentRec{ID: "a1", Name: "claude-x-1", Adapter: "test", State: fleetv1.AgentState_AGENT_STATE_IDLE, UpdatedAtMs: 1000}
	m.agents["a2"] = &agentRec{ID: "a2", Name: "claude-x-2", Adapter: "test", State: fleetv1.AgentState_AGENT_STATE_EXITED, UpdatedAtMs: 1000, PinnedAtMs: 500}
	sub := m.subscribe()
	defer m.unsubscribe(sub)
	for len(sub.ch) > 0 {
		<-sub.ch // the snapshot
	}

	a, err := m.setPinned("claude-x-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if a.GetPinnedAtMs() == 0 || a.GetUpdatedAtMs() != 1000 {
		t.Fatalf("pinned at %d, updated at %d", a.GetPinnedAtMs(), a.GetUpdatedAtMs())
	}
	if ev := <-sub.ch; ev.GetAgentUpserted().GetPinnedAtMs() != a.GetPinnedAtMs() {
		t.Fatalf("event: %v", ev)
	}
	// It survives a restart.
	b, _ := os.ReadFile(m.path)
	var saved []agentRec
	if err := json.Unmarshal(b, &saved); err != nil || len(saved) != 2 || saved[0].PinnedAtMs != a.GetPinnedAtMs() {
		t.Fatalf("saved: %v %s", err, b)
	}

	// Pinned again, it keeps its place.
	m.agents["a1"].PinnedAtMs = 700
	if a, err := m.setPinned("a1", true); err != nil || a.GetPinnedAtMs() != 700 || len(sub.ch) != 0 {
		t.Fatalf("pinned again: %v %d, %d events", err, a.GetPinnedAtMs(), len(sub.ch))
	}
	if a, err := m.setPinned("a1", false); err != nil || a.GetPinnedAtMs() != 0 || len(sub.ch) != 1 {
		t.Fatalf("unpin: %v %d, %d events", err, a.GetPinnedAtMs(), len(sub.ch))
	}
	// An ended agent can be unpinned, not pinned.
	if a, err := m.setPinned("a2", false); err != nil || a.GetPinnedAtMs() != 0 {
		t.Fatalf("unpin ended: %v %d", err, a.GetPinnedAtMs())
	}
	if _, err := m.setPinned("a2", true); err == nil {
		t.Fatal("pinned an ended agent")
	}
	if _, err := m.setPinned("nope", true); err == nil {
		t.Fatal("pinned an unknown agent")
	}
}
