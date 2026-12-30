package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/tmux"
)

const (
	reconcileInterval = time.Second
	// quickFailure: a non-zero exit this soon after start means the agent
	// could not start; its last output becomes the state detail. Deaths are
	// observed once per reconcileInterval, which is added as tolerance.
	quickFailure = 2 * time.Second
	// failureLines is how much pane output is kept for a quick failure.
	failureLines    = 20
	maxFailureBytes = 2000
	// promptWatch is how long after starting a RUNNING agent's screen is
	// checked for dialogs no hook reports (adapter.PromptDetector).
	promptWatch = 2 * time.Minute
	// dialogGoneAfter is how many screens in a row must show no dialog
	// before the dialogs hooks reported count as closed. One is not enough:
	// a hook arrives just before its dialog is drawn.
	dialogGoneAfter = 2
	// workGoneAfter is how many screens in a row must not show the work a
	// hook reported (adapter.WorkDetector) before the agent counts as
	// idle: the spinner is drawn a moment after the hook, and hooks that
	// run show their own.
	workGoneAfter = 3
)

// loop reconciles the registry with tmux until ctx is cancelled.
func (m *manager) loop(ctx context.Context) {
	t := time.NewTicker(reconcileInterval)
	defer t.Stop()
	var lastAuth time.Time
	for {
		m.reconcile(ctx)
		m.wakeSnoozed(time.Now())
		if time.Since(lastAuth) >= authSyncInterval && m.sandboxesLive() {
			m.syncAuth(ctx, m.d.config())
			lastAuth = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sandboxesLive reports whether any sandboxed agent is live.
func (m *manager) sandboxesLive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.agents {
		if a.live() && a.Container != "" {
			return true
		}
	}
	return false
}

// adopt runs once at startup: live agents whose session still exists are
// re-adopted, the rest are marked EXITED, and fleet-* sessions without a
// live agent (orphans) are killed. Sandboxed agents get their hook socket
// back, and containers without a live agent are removed.
func (m *manager) adopt(ctx context.Context) error {
	panes, err := m.d.tmux.List(ctx)
	if err != nil {
		return fmt.Errorf("list tmux sessions: %w", err)
	}
	sessions := map[string]bool{}
	for _, p := range panes {
		sessions[p.Session] = true
	}
	m.mu.Lock()
	owned := map[string]bool{}
	adopted := 0
	hooks := map[string]string{} // agent id -> state dir
	sandboxed := false
	reports := map[string]string{} // agent id -> state dir
	for _, a := range m.sortedLocked() {
		sandboxed = sandboxed || a.Container != ""
		if !a.live() {
			continue
		}
		if !sessions[a.TmuxSession] {
			a.finish(stateExited, "session disappeared while the daemon was stopped", nil)
			m.changedLocked(a)
			continue
		}
		owned[a.TmuxSession] = true
		adopted++
		if a.Container != "" {
			hooks[a.ID] = a.stateDir()
		}
		if ad, ok := m.d.opts.Adapters.Get(a.Adapter); ok {
			if _, ok := ad.(adapter.Reporter); ok {
				reports[a.ID] = a.stateDir()
			}
		}
		if a.State == stateStarting {
			a.State = stateRunning
			m.changedLocked(a)
		}
	}
	m.trimHistoryLocked()
	m.saveLocked()
	m.mu.Unlock()

	for _, p := range panes {
		if owned[p.Session] {
			continue
		}
		m.d.log.Warn("killing orphan tmux session", "session", p.Session)
		if err := m.d.tmux.KillSession(ctx, p.Session); err != nil {
			m.d.log.Warn("killing orphan failed", "session", p.Session, "err", err)
		}
	}
	for id, dir := range hooks {
		if err := m.openHookSocket(id, dir); err != nil {
			m.d.log.Warn("reopening hook socket failed", "agent", id, "err", err)
		}
	}
	for id, dir := range reports {
		if _, err := m.openReportSocket(id, dir); err != nil {
			m.d.log.Warn("reopening report socket failed", "agent", id, "err", err)
		}
	}
	if sandboxed {
		m.reapContainers(ctx)
	}
	if adopted > 0 {
		m.d.log.Info("re-adopted running agents", "count", adopted)
	}
	return nil
}

// reconcile syncs agent states with tmux: dead panes are recorded and their
// sessions killed, vanished sessions mark the agent EXITED, and attached
// client counts are refreshed.
func (m *manager) reconcile(ctx context.Context) {
	// Agents that become ready after this point may be missing from the
	// snapshot below; they are left for the next round.
	m.mu.Lock()
	snap := m.readyGen
	m.mu.Unlock()
	panes, err := m.d.tmux.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.d.log.Warn("tmux list failed", "err", err)
		}
		return
	}
	bySession := make(map[string]tmux.PaneStatus, len(panes))
	for _, p := range panes {
		bySession[p.Session] = p
	}
	type deadPane struct {
		a     *agentRec
		p     tmux.PaneStatus
		quick bool
	}
	var dead []deadPane
	var released []*agentRec // sandboxed agents whose session vanished

	m.mu.Lock()
	now := time.Now()
	finished := false
	for _, a := range m.agents {
		if !a.live() || a.busy || a.readyGen > snap {
			continue
		}
		p, ok := bySession[a.TmuxSession]
		switch {
		case !ok:
			a.finish(stateExited, "session disappeared", nil)
			m.changedLocked(a)
			finished = true
			if a.Container != "" {
				released = append(released, a)
			}
		case p.Dead:
			quick := p.Failed() && now.Sub(time.UnixMilli(a.StartedAtMs)) < quickFailure+reconcileInterval
			dead = append(dead, deadPane{a, p, quick})
			a.busy = true
		case int32(p.Attached) != a.attached:
			a.attached = int32(p.Attached)
			m.changedLocked(a)
		}
	}
	m.mu.Unlock()

	m.closeDeadReportSockets()
	for _, a := range released {
		m.releaseSandbox(ctx, a.ID, a.Container)
	}
	for _, x := range dead {
		state, detail := stateExited, x.p.Detail()
		if x.quick {
			state = stateFailed
			if out := m.capture(ctx, x.p.Session); out != "" {
				detail = out
			}
		}
		if err := m.d.tmux.KillSession(ctx, x.p.Session); err != nil {
			m.d.log.Warn("killing dead session failed", "session", x.p.Session, "err", err)
		}
		if x.a.Container != "" {
			m.releaseSandbox(ctx, x.a.ID, x.a.Container)
		}
		m.mu.Lock()
		m.readyLocked(x.a)
		if x.a.live() {
			exit := x.p.ExitStatus
			x.a.finish(state, detail, &exit)
			m.changedLocked(x.a)
			finished = true
		}
		m.mu.Unlock()
		m.d.log.Info("agent exited", "agent", x.a.ID, "status", x.p.ExitStatus, "signal", x.p.Signal, "state", stateName(state))
	}
	if finished {
		m.mu.Lock()
		m.trimHistoryLocked()
		m.mu.Unlock()
	}
	m.watchPrompts(ctx, bySession, snap)
}

// watchPrompts looks at the screens of agents that may sit in a startup
// dialog no hook reports, such as a folder trust prompt: agents for
// promptWatch after they start (hooks may already report a turn: Gemini
// runs the initial prompt while it asks for trust), and agents already
// showing such a dialog, until it goes away. It also looks for the steps of
// signing in (adapter.Loginer), at startup and for promptWatch after input
// (/login). While the adapter recognizes a dialog the agent is NEEDS_INPUT;
// afterwards it is back in the state its hooks reported, or RUNNING.
//
// It also checks that the dialogs hooks reported are still on screen: some
// close without a hook (a refused permission fires none). Once the screen
// shows no dialog dialogGoneAfter times in a row, they are dropped. So is
// the work a hook reported (adapter.WorkDetector), after workGoneAfter.
func (m *manager) watchPrompts(ctx context.Context, bySession map[string]tmux.PaneStatus, snap uint64) {
	type watch struct {
		a      *agentRec
		prompt adapter.PromptDetector // nil: no startup dialog to look for
		login  adapter.Loginer        // nil: no sign-in to look for
		dialog adapter.DialogDetector // nil: no hook dialogs to check
		work   adapter.WorkDetector   // nil: no work to check
	}
	var ws []watch
	now := time.Now()
	m.mu.Lock()
	for _, a := range m.agents {
		if !a.live() || a.busy || a.readyGen > snap {
			continue
		}
		if p, ok := bySession[a.TmuxSession]; !ok || p.Dead {
			continue
		}
		ad, _ := m.d.opts.Adapters.Get(a.Adapter)
		w := watch{a: a}
		starting := now.Sub(time.UnixMilli(a.StartedAtMs)) < promptWatch
		if det, ok := ad.(adapter.PromptDetector); ok && (starting || a.ScreenPrompt) {
			w.prompt = det
		}
		if det, ok := ad.(adapter.Loginer); ok && (starting || a.ScreenPrompt || now.Before(a.loginWatch)) {
			w.login = det
		}
		if det, ok := ad.(adapter.DialogDetector); ok && len(a.Dialogs) > 0 {
			w.dialog = det
		}
		if det, ok := ad.(adapter.WorkDetector); ok && a.State == stateWorking && a.StateDetail != "" {
			w.work = det
		}
		if w.prompt != nil || w.login != nil || w.dialog != nil || w.work != nil {
			ws = append(ws, w)
		}
	}
	m.mu.Unlock()

	for _, w := range ws {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		screen, err := m.d.tmux.Screen(cctx, w.a.TmuxSession)
		cancel()
		if err != nil {
			continue
		}
		var detail string
		found := false
		if w.prompt != nil {
			detail, found = w.prompt.DetectPrompt(screen)
		}
		if l, ok := detectLogin(w.login, screen); ok && !found {
			detail, found = l.Detail, true
		}
		m.mu.Lock()
		a := w.a
		if a.live() && !a.busy {
			if w.prompt != nil || w.login != nil {
				m.screenPromptLocked(a, detail, found)
			}
			if w.dialog != nil {
				m.dialogsOnScreenLocked(a, w.dialog.DialogOpen(screen))
			}
			if w.work != nil {
				m.workOnScreenLocked(a, w.work.WorkGone(a.StateDetail, screen))
			}
		}
		m.mu.Unlock()
	}
}

// detectLogin asks det, if any, for the sign-in step screen shows.
func detectLogin(det adapter.Loginer, screen string) (adapter.Login, bool) {
	if det == nil {
		return adapter.Login{}, false
	}
	return det.DetectLogin(screen)
}

// screenPromptLocked applies a dialog seen (found, with its detail), or no
// longer seen, on the agent's screen. At startup and after /login it also
// takes over from the state hooks reported; dialogs hooks reported are left
// alone.
func (m *manager) screenPromptLocked(a *agentRec, detail string, found bool) {
	now := time.Now()
	watched := now.Sub(time.UnixMilli(a.StartedAtMs)) < promptWatch || now.Before(a.loginWatch)
	switch {
	case found && (a.State == stateRunning || a.ScreenPrompt || (len(a.Dialogs) == 0 && watched)):
		if a.State != stateNeedsInput || a.StateDetail != detail || !a.ScreenPrompt {
			a.State, a.StateDetail, a.ScreenPrompt = stateNeedsInput, detail, true
			m.changedLocked(a)
		}
	case !found && a.ScreenPrompt:
		a.ScreenPrompt = false
		if !a.showDialogs() {
			a.State, a.StateDetail = stateRunning, ""
		}
		m.changedLocked(a)
	}
}

// dialogsOnScreenLocked drops the agent's hook dialogs once its screen has
// shown no dialog dialogGoneAfter times in a row.
func (m *manager) dialogsOnScreenLocked(a *agentRec, open bool) {
	if open || len(a.Dialogs) == 0 {
		a.dialogGone = 0
		return
	}
	if a.dialogGone++; a.dialogGone < dialogGoneAfter {
		return
	}
	a.Dialogs, a.dialogGone = nil, 0
	if a.showDialogs() {
		m.changedLocked(a)
	} else {
		m.saveLocked()
	}
}

// workOnScreenLocked makes a working agent idle once its screen has not
// shown the work its hooks reported workGoneAfter times in a row.
func (m *manager) workOnScreenLocked(a *agentRec, gone bool) {
	if !gone || a.State != stateWorking {
		a.workGone = 0
		return
	}
	if a.workGone++; a.workGone < workGoneAfter {
		return
	}
	a.workGone = 0
	ad, _ := m.d.opts.Adapters.Get(a.Adapter)
	m.applyHookLocked(a, ad, adapter.StateUpdate{State: stateIdle})
}

func stateName(s fleetv1.AgentState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "AGENT_STATE_"))
}

// capture returns the last lines of a (dead) pane's output. tmux prints a
// "Pane is dead" status line at the bottom, which is dropped.
func (m *manager) capture(ctx context.Context, session string) string {
	bin := m.d.tmux.Binary
	if bin == "" {
		bin = "tmux"
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-L", m.d.tmux.Socket,
		"capture-pane", "-p", "-J", "-t", "="+session+":", "-S", fmt.Sprint(-failureLines*3))
	cmd.Env = envWithout(os.Environ(), "TMUX", "TMUX_PANE")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(string(bytes.TrimRight(out, "\n ")), "\n") {
		l = strings.TrimRight(l, " \t\r")
		if strings.HasPrefix(l, "Pane is dead") {
			continue
		}
		lines = append(lines, l)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	if len(lines) > failureLines {
		lines = lines[len(lines)-failureLines:]
	}
	s := strings.Join(lines, "\n")
	if len(s) > maxFailureBytes {
		s = strings.ToValidUTF8(s[len(s)-maxFailureBytes:], "")
	}
	return s
}

// envWithout returns env minus the named variables.
func envWithout(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
outer:
	for _, kv := range env {
		for _, n := range names {
			if strings.HasPrefix(kv, n+"=") {
				continue outer
			}
		}
		out = append(out, kv)
	}
	return out
}
