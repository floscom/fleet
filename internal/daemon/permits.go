package daemon

// Permission dialogs answered on the dashboard. Like a question (asks.go),
// the hook that reported the dialog (`fleet hook --wait`) waits here, for
// the user's Allow or Deny, and prints what the adapter makes of it
// (adapter.Permitter). The request travels with its agent
// (Agent.permissions), so every dashboard of the fleet lists it, until the
// hook ends: answered here or in the terminal, or the dialog gone.

import (
	"slices"
	"strings"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
)

// maxPermitMessage bounds what a denial tells the agent.
const maxPermitMessage = 8 << 10

// addPermitLocked records that the hook of ev waits for the decision on
// req, asked in a's dialog by/call. The caller tells subscribers.
func (m *manager) addPermitLocked(a *agentRec, by, call string, req *fleetv1.PermissionRequest, ev adapter.HookEvent, permitter adapter.Permitter) *pendingAsk {
	p := m.newPendingLocked(a, by, call, ev)
	req.Id, req.Subagent, req.AskedAtMs = p.id, by, time.Now().UnixMilli()
	p.perm, p.permitter = req, permitter
	a.permits = append(a.permits, p)
	return p
}

// dropPermitLocked takes p's request off its agent and tells subscribers,
// if it was still on.
func (m *manager) dropPermitLocked(p *pendingAsk) {
	a, ok := m.agents[p.agent]
	if !ok {
		return
	}
	n := len(a.permits)
	a.permits = slices.DeleteFunc(a.permits, func(q *pendingAsk) bool { return q == p })
	if len(a.permits) != n && a.live() {
		m.changedLocked(a)
	}
}

// permissionsProto lists the requests of a live agent whose dialogs are
// open, in the order its CLI shows them.
func (a *agentRec) permissionsProto() []*fleetv1.PermissionRequest {
	if !a.live() || len(a.permits) == 0 {
		return nil
	}
	type pos struct {
		i int
		r *fleetv1.PermissionRequest
	}
	var open []pos
	for _, p := range a.permits {
		if i := dialogIndex(a, p); i >= 0 {
			open = append(open, pos{i, p.perm})
		}
	}
	slices.SortStableFunc(open, func(x, y pos) int { return x.i - y.i })
	out := make([]*fleetv1.PermissionRequest, len(open))
	for i, o := range open {
		out[i] = o.r
	}
	return out
}

// permit answers the permission request id of agent ref with d.
func (m *manager) permit(ref, id string, d adapter.Decision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.find(ref)
	if err != nil {
		return err
	}
	p, ok := m.asks[id]
	if !ok || p.agent != a.ID || p.perm == nil || !m.askOpenLocked(p) {
		return errf(codeNotFound, "the request was answered or is gone")
	}
	if d.Allow {
		d.Message = ""
	} else {
		d.Always = false
		d.Message = strings.TrimSpace(d.Message)
	}
	if d.Always && len(p.perm.GetAlways()) == 0 {
		return errf(codeInvalid, "the request offers no \"always\"")
	}
	if len(d.Message) > maxPermitMessage {
		return errf(codeInvalid, "the message is too long")
	}
	out, err := p.permitter.PermitOutput(p.ev, d)
	if err != nil {
		return err
	}
	delete(m.asks, id)
	p.reply <- out
	// The dialog closes as the hook answers. Allowed, the tool runs;
	// denied, the agent reads why: either way it goes on working, and the
	// next hook of the call follows.
	a.permits = slices.DeleteFunc(a.permits, func(q *pendingAsk) bool { return q == p })
	a.applyHook(adapter.StateUpdate{State: stateWorking, Subagent: p.by, Call: p.call})
	m.changedLocked(a)
	return nil
}
