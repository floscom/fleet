package daemon

import (
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// maxSnooze is how long an agent can be put aside.
const maxSnooze = 7 * 24 * time.Hour

// setSnooze puts a live agent aside for d, or wakes it (d is 0; finished
// agents too), and returns it. Like a note, it leaves UpdatedAtMs alone:
// it is no news from the agent.
func (m *manager) setSnooze(ref string, d time.Duration) (*fleetv1.Agent, error) {
	if d < 0 || d > maxSnooze {
		return nil, errf(codeInvalid, "an agent can be snoozed for at most %d days", int(maxSnooze.Hours()/24))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.find(ref)
	if err != nil {
		return nil, err
	}
	var until int64
	if d > 0 {
		if !a.live() {
			return nil, errf(codeInvalid, "agent %s has ended: nothing to snooze", a.Name)
		}
		until = time.Now().Add(d).UnixMilli()
	}
	if a.SnoozedUntilMs != until {
		m.snoozeLocked(a, until)
		m.saveLocked()
	}
	return a.proto(), nil
}

// wakeSnoozed ends the snoozes whose time is up at now. The dashboard
// tells the user what became of the agent meanwhile (web.snoozeNotice).
func (m *manager) wakeSnoozed(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	woke := false
	for _, a := range m.agents {
		if a.SnoozedUntilMs != 0 && a.SnoozedUntilMs <= now.UnixMilli() {
			m.snoozeLocked(a, 0)
			woke = true
		}
	}
	if woke {
		m.saveLocked()
	}
}

func (m *manager) snoozeLocked(a *agentRec, until int64) {
	a.SnoozedUntilMs = until
	m.broadcastLocked(&fleetv1.Event{Kind: &fleetv1.Event_AgentUpserted{AgentUpserted: a.proto()}})
}
