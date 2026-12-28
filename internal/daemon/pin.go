package daemon

import (
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// setPinned pins a live agent to the top of the lists, or unpins it
// (finished agents too), and returns it. Pinning a pinned agent keeps its
// place. Like a note, it leaves UpdatedAtMs alone: it is no news from the
// agent.
func (m *manager) setPinned(ref string, pinned bool) (*fleetv1.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.find(ref)
	if err != nil {
		return nil, err
	}
	if pinned && !a.live() {
		return nil, errf(codeInvalid, "agent %s has ended: nothing to pin", a.Name)
	}
	if pinned != (a.PinnedAtMs != 0) {
		a.PinnedAtMs = 0
		if pinned {
			a.PinnedAtMs = time.Now().UnixMilli()
		}
		m.saveLocked()
		m.broadcastLocked(&fleetv1.Event{Kind: &fleetv1.Event_AgentUpserted{AgentUpserted: a.proto()}})
	}
	return a.proto(), nil
}
