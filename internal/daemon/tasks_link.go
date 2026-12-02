package daemon

// Sessions linked to tickets: an agent started for tickets is linked to
// them from its start; any other live agent is linked with `fleet tasks
// link <KEY>` (also spelled `fleet rome link`), e.g. by the rome skill when
// it works a ticket in a session a person started. For a linked session,
// and only for one, fleet
//
//   - sends the tracker a heartbeat per session (heartbeats): working while
//     its turn goes on, waiting while it waits in a dialog, idle when the
//     turn ended, and idle once when it is unlinked or ends;
//   - puts the questions it asks in a dialog of choices (Claude's
//     AskUserQuestion) to people on the ticket as a blocking ask
//     (dialogOpened). The first answer wins: one given on the tracker
//     answers the dialog, one given in the terminal or on the dashboard
//     withdraws the ask;
//   - passes the news on the ticket (answers, mentions) and, in projects
//     that switched it on, the comments people write on it (comments.go
//     part below), queued until its turn ends.
//
// Every call to the tracker is bounded by a short timeout and runs off the
// sessions' paths: a slow or missing tracker never holds up a session.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/ask"
	"fleet/internal/tasks"
)

// Variables for tests.
var (
	// taskAskPoll is how often an open ask of a dialog is looked up on the
	// tracker; the queue's ask.answered usually comes first.
	taskAskPoll = 15 * time.Second
	// taskSessionsRetry is how long a tracker that refused session
	// heartbeats gets one heartbeat for the account instead.
	taskSessionsRetry = time.Hour
	// taskCallTimeout bounds a call about a link, an ask or a heartbeat.
	taskCallTimeout = 10 * time.Second
)

// issueKey is a ticket key: Rome's, Jira's and Linear's.
var issueKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}-[0-9]+$`)

// active is the ticket t works on now: the one linked last, else its first.
func (t *agentTask) active() string {
	if t.Active != "" {
		return t.Active
	}
	return t.Key
}

// link links ticket key of source to agent ref, or (unlink) unlinks it,
// and returns the agent (LinkTaskRequest).
func (t *taskManager) link(ctx context.Context, ref, source, key string, unlink bool) (*fleetv1.Agent, error) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if unlink {
		return t.d.agents.unlinkTask(ref)
	}
	if !issueKey.MatchString(key) {
		return nil, errf(codeInvalid, "%q is not a ticket key such as ROME-17", key)
	}
	ts, err := t.sourceFor(source)
	if err != nil {
		return nil, err
	}
	if _, err := t.d.agents.agentProto(ref); err != nil {
		return nil, err
	}
	// Its title and page, if the tracker answers in time; a ticket it
	// says does not exist is refused, a tracker that is down is not.
	cctx, cancel := context.WithTimeout(ctx, taskCallTimeout)
	issue, ierr := ts.src.Issue(cctx, key)
	cancel()
	switch {
	case ierr != nil && isNotFoundErr(ierr):
		return nil, errf(codeNotFound, "%s has no ticket %s it can see", ts.conf().SourceName(), key)
	case ierr != nil:
		t.d.log.Info("linking a session to a ticket the tracker did not answer for", "source", ts.conf().SourceName(), "issue", key, "err", ierr)
		issue = tasks.Issue{Key: key}
	}
	return t.d.agents.linkTask(ref, ts.conf().SourceName(), ts.conf().Kind, issue)
}

// isNotFoundErr reports whether a tracker error is a 404.
func isNotFoundErr(err error) bool { return strings.Contains(err.Error(), ": 404 ") }

// linkTask links agent ref to issue of source.
func (m *manager) linkTask(ref, source, kind string, issue tasks.Issue) (*fleetv1.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.find(ref)
	if err != nil {
		return nil, err
	}
	if !a.live() {
		return nil, errf(codeInvalid, "agent %s is not running", a.Name)
	}
	key := strings.ToUpper(issue.Key)
	switch {
	case a.Task == nil:
		a.Task = &agentTask{Source: source, Kind: kind, Key: key, Title: issue.Title, URL: issue.URL, Linked: true}
	case a.Task.Source != source:
		return nil, errf(codeInvalid, "agent %s works tickets of %s", a.Name, a.Task.Source)
	default:
		task := *a.Task
		if !slices.ContainsFunc(task.keys(), func(k string) bool { return strings.EqualFold(k, key) }) {
			task.Keys = append(slices.Clone(task.keys()), key)
		}
		task.Active = key
		if strings.EqualFold(task.Key, key) {
			task.Active = ""
		}
		a.Task = &task
	}
	m.changedLocked(a)
	return a.proto(), nil
}

// unlinkTask unlinks agent ref: one linked by hand from all its tickets,
// one started for tickets from the ticket linked last (it stays on the
// tickets it was started for).
func (m *manager) unlinkTask(ref string) (*fleetv1.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.find(ref)
	if err != nil {
		return nil, err
	}
	switch {
	case a.Task == nil:
		return a.proto(), nil
	case a.Task.Linked:
		a.Task = nil
	default:
		task := *a.Task
		if task.Active != "" {
			task.Keys = slices.DeleteFunc(slices.Clone(task.Keys), func(k string) bool { return strings.EqualFold(k, task.Active) })
			if len(task.Keys) == 1 {
				task.Keys = nil
			}
			task.Active = ""
		}
		a.Task = &task
	}
	m.changedLocked(a)
	return a.proto(), nil
}

// sessionPresences are the presences of the live sessions linked to
// tickets of source, by agent ID.
func (m *manager) sessionPresences(source string) map[string]tasks.Presence {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]tasks.Presence{}
	for _, a := range m.agents {
		if a.Task == nil || a.Task.Source != source || !a.live() {
			continue
		}
		p := tasks.Presence{State: tasks.Idle, Issue: a.Task.active(), Session: a.ID, Label: a.Name}
		switch a.State {
		case stateStarting, stateRunning, stateWorking:
			p.State, p.Summary = tasks.Working, a.StateDetail
			if strings.TrimSpace(p.Summary) == "" {
				p.Summary = "working"
			}
		case stateNeedsInput:
			p.State, p.Summary = tasks.Waiting, "waiting for an answer"
			if d := strings.TrimSpace(a.StateDetail); d != "" {
				p.Summary += ": " + d
			}
		}
		out[a.ID] = p
	}
	return out
}

// sessionBeat is the last heartbeat sent for a session.
type sessionBeat struct {
	p  tasks.Presence
	at time.Time
}

// beatLoop sends the heartbeats and watches the asks of dialogs, every
// taskTick, apart from the work loop: a slow tracker delays neither.
func (t *taskManager) beatLoop(ctx context.Context) {
	tick := time.NewTicker(taskTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			t.heartbeats(ctx)
			t.watchAsks(ctx)
		}
	}
}

// heartbeats tells each tracker what its linked sessions do: one
// heartbeat per session, or, where the tracker takes no sessions (or
// session_heartbeats is false), one for the account.
func (t *taskManager) heartbeats(ctx context.Context) {
	now := time.Now()
	for _, ts := range t.list() {
		if ts.src == nil {
			continue
		}
		t.mu.Lock()
		sessions := ts.conf().SessionHeartbeatsOn() && now.After(ts.sessionsOff)
		t.mu.Unlock()
		if sessions && t.sessionBeats(ctx, ts, now) {
			continue
		}
		t.accountBeat(ctx, ts, now)
	}
}

// sessionBeats sends the heartbeats of ts's sessions that are due: on a
// change, every taskBeat while not idle, idle once for a session that
// ended or was unlinked. It reports false when the tracker refused them.
func (t *taskManager) sessionBeats(ctx context.Context, ts *taskSource, now time.Time) bool {
	ps := t.d.agents.sessionPresences(ts.conf().SourceName())
	t.mu.Lock()
	if ts.beats == nil {
		ts.beats = map[string]sessionBeat{}
	}
	var due []tasks.Presence
	for id, p := range ps {
		old, ok := ts.beats[id]
		if !ok && p.State != tasks.Idle || ok && (p != old.p || p.State != tasks.Idle && now.Sub(old.at) >= taskBeat) {
			due = append(due, p)
		}
	}
	for id, old := range ts.beats {
		if _, ok := ps[id]; ok {
			continue
		}
		if old.p.State == tasks.Idle {
			delete(ts.beats, id)
			continue
		}
		p := old.p
		p.State, p.Summary = tasks.Idle, ""
		due = append(due, p)
	}
	t.mu.Unlock()
	for _, p := range due {
		cctx, cancel := context.WithTimeout(ctx, taskCallTimeout)
		err := ts.src.Heartbeat(cctx, p)
		cancel()
		if errors.Is(err, tasks.ErrNoSessions) {
			t.mu.Lock()
			ts.sessionsOff, ts.beats = time.Now().Add(taskSessionsRetry), nil
			t.mu.Unlock()
			t.d.log.Info("the task tracker takes no session heartbeats; sending one for the account", "source", ts.conf().SourceName(), "err", err, "retry_in", taskSessionsRetry)
			return false
		}
		if err != nil {
			t.d.log.Debug("task heartbeat failed", "source", ts.conf().SourceName(), "session", p.Session, "err", err)
			continue
		}
		t.mu.Lock()
		ts.beats[p.Session] = sessionBeat{p: p, at: now}
		t.mu.Unlock()
	}
	return true
}

// accountBeat sends the account's heartbeat (taskPresence) when due.
func (t *taskManager) accountBeat(ctx context.Context, ts *taskSource, now time.Time) {
	p := t.d.agents.taskPresence(ts.conf().SourceName())
	t.mu.Lock()
	changed := p != ts.beat
	due := changed || p.State != tasks.Idle && now.Sub(ts.beatAt) >= taskBeat
	// Nothing to say until a session of the source did something.
	if !due || ts.beatAt.IsZero() && p.State == tasks.Idle {
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, taskCallTimeout)
	err := ts.src.Heartbeat(cctx, p)
	cancel()
	if err != nil {
		t.d.log.Debug("task heartbeat failed", "source", ts.conf().SourceName(), "err", err)
		return
	}
	t.mu.Lock()
	ts.beat, ts.beatAt = p, now
	t.mu.Unlock()
}

// goIdle tells the trackers the sessions stopped, as the daemon stops.
func (t *taskManager) goIdle() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, ts := range t.list() {
		if ts.src == nil {
			continue
		}
		t.mu.Lock()
		var idle []tasks.Presence
		if !ts.beatAt.IsZero() && ts.beat.State != tasks.Idle {
			idle = append(idle, tasks.Presence{State: tasks.Idle})
		}
		for _, b := range ts.beats {
			if b.p.State != tasks.Idle {
				p := b.p
				p.State, p.Summary = tasks.Idle, ""
				idle = append(idle, p)
			}
		}
		t.mu.Unlock()
		for _, p := range idle {
			if ctx.Err() != nil {
				return
			}
			_ = ts.src.Heartbeat(ctx, p)
		}
	}
}

// dialogAsk is a dialog of questions of a linked session, put to people
// on its ticket.
type dialogAsk struct {
	// pending is the dialog's pendingAsk, agent its agent.
	pending, agent, label string
	source, issue         string
	qs                    []ask.Question
	// options are the options of the ask when it is a decision (the
	// labels of its only question's options), else nil.
	options []string
	// askID is the ask on the tracker, "" while it is being created.
	askID   string
	checked time.Time
}

// maxDialogAsks caps the asks of dialogs fleet keeps track of, and of the
// IDs of those done.
const maxDialogAsks = 200

// dialogOpened puts the questions of dialog pending, which agent waits in,
// to people on its ticket. It returns at once.
func (t *taskManager) dialogOpened(agent, label, pending string, task agentTask, qs []ask.Question) {
	t.mu.Lock()
	ctx := t.ctx
	if ctx == nil || len(t.dialogs) >= maxDialogAsks {
		t.mu.Unlock()
		return
	}
	d := &dialogAsk{pending: pending, agent: agent, label: label, source: task.Source, issue: task.active(), qs: qs}
	if len(qs) == 1 && !qs[0].MultiSelect && len(qs[0].Options) >= 2 && len(qs[0].Options) <= 10 {
		for _, o := range qs[0].Options {
			d.options = append(d.options, o.Label)
		}
	}
	if t.dialogs == nil {
		t.dialogs = map[string]*dialogAsk{}
	}
	t.dialogs[pending] = d
	t.mu.Unlock()
	go t.createAsk(ctx, d)
}

// createAsk creates d's ask on the tracker. If that fails, the dialog is
// left to the terminal and the dashboard.
func (t *taskManager) createAsk(ctx context.Context, d *dialogAsk) {
	log := t.d.log.With("source", d.source, "agent", d.agent, "issue", d.issue)
	drop := func(why string, err error) {
		t.mu.Lock()
		delete(t.dialogs, d.pending)
		t.mu.Unlock()
		log.Warn(why, "err", err)
	}
	ts, err := t.sourceFor(d.source)
	if err != nil {
		drop("could not put a session's question to people on its ticket", err)
		return
	}
	asker, ok := ts.src.(tasks.Asker)
	if !ok {
		drop("could not put a session's question to people on its ticket", errors.New("the tracker takes no asks"))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*taskCallTimeout)
	defer cancel()
	to, err := t.addressees(ctx, ts, asker, d.issue)
	if err != nil {
		drop("could not find whom to ask on the ticket", err)
		return
	}
	cfg := t.d.config()
	id, err := asker.CreateAsk(ctx, tasks.AskRequest{
		Issue: d.issue, To: to, Text: askText(d, machineName(cfg)), Options: d.options, Blocking: true,
		Key: "fleet-dialog-" + d.pending,
	})
	if err != nil {
		drop("could not put a session's question to people on its ticket", err)
		return
	}
	t.mu.Lock()
	_, open := t.dialogs[d.pending]
	if open {
		d.askID, d.checked = id, time.Now()
	}
	t.noteDialogAskLocked(id)
	t.mu.Unlock()
	if !open {
		// Answered while the ask was being made.
		t.withdraw(ctx, asker, id, log)
		return
	}
	log.Info("put a session's question to people on its ticket", "ask", id)
}

// addressees are the IDs of the people asked about ticket issue: ask_to,
// else its reporter.
func (t *taskManager) addressees(ctx context.Context, ts *taskSource, asker tasks.Asker, issue string) ([]string, error) {
	proj := projectOfKey(issue)
	var to []string
	for _, h := range ts.conf().AskTo {
		id, err := asker.Principal(ctx, proj, h)
		if err != nil {
			return nil, err
		}
		if id != "" && !slices.Contains(to, id) && len(to) < 5 {
			to = append(to, id)
		}
	}
	if len(to) > 0 {
		return to, nil
	}
	is, err := ts.src.Issue(ctx, issue)
	if err != nil {
		return nil, err
	}
	if is.ReporterID == "" {
		return nil, fmt.Errorf("%s has no reporter to ask; set ask_to in [[tasks]]", issue)
	}
	t.mu.Lock()
	me := ts.me
	t.mu.Unlock()
	if me != nil && is.ReporterID == me.ID {
		return nil, fmt.Errorf("%s was reported by the account itself; set ask_to in [[tasks]]", issue)
	}
	return []string{is.ReporterID}, nil
}

// askText is the text of d's ask.
func askText(d *dialogAsk, machine string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The fleet session **%s** on %s asks in its terminal", d.label, machine)
	if len(d.qs) > 1 {
		fmt.Fprintf(&b, " (%d questions)", len(d.qs))
	}
	b.WriteString(":\n")
	for _, q := range d.qs {
		b.WriteString("\n")
		if h := strings.TrimSpace(q.Header); h != "" {
			fmt.Fprintf(&b, "**%s**: ", h)
		}
		fmt.Fprintf(&b, "%s\n", strings.TrimSpace(q.Question))
		if d.options != nil {
			for _, o := range q.Options {
				if desc := strings.TrimSpace(o.Description); desc != "" {
					fmt.Fprintf(&b, "- %s: %s\n", o.Label, desc)
				}
			}
			continue
		}
		for _, o := range q.Options {
			if desc := strings.TrimSpace(o.Description); desc != "" {
				fmt.Fprintf(&b, "- %s: %s\n", o.Label, desc)
			} else {
				fmt.Fprintf(&b, "- %s\n", o.Label)
			}
		}
		if q.MultiSelect {
			b.WriteString("(several may be picked)\n")
		}
	}
	switch {
	case d.options != nil:
		b.WriteString("\nPick one here, or answer in the terminal: whichever comes first counts.")
	case len(d.qs) > 1:
		b.WriteString("\nAnswer each question in your words, here or in the terminal: whichever comes first counts.")
	default:
		b.WriteString("\nAnswer with an option or in your words, here or in the terminal: whichever comes first counts.")
	}
	return b.String()
}

// noteDialogAskLocked remembers that ask id was made for a dialog, so its
// answer coming through the queue is not passed on as news.
func (t *taskManager) noteDialogAskLocked(id string) {
	if slices.Contains(t.dialogAskIDs, id) {
		return
	}
	t.dialogAskIDs = append(t.dialogAskIDs, id)
	if len(t.dialogAskIDs) > maxDialogAsks {
		t.dialogAskIDs = slices.Delete(t.dialogAskIDs, 0, len(t.dialogAskIDs)-maxDialogAsks)
	}
}

// dialogReply is an answer from the queue for the ask of a dialog.
type dialogReply struct {
	d   *dialogAsk
	ans tasks.AskAnswer
}

// dialogOfAskLocked finds the dialog whose ask is id: known when fleet made
// ask id for a dialog lately, d when its dialog still waits for it.
func (t *taskManager) dialogOfAskLocked(id string) (d *dialogAsk, known bool) {
	for _, x := range t.dialogs {
		if x.askID == id {
			return x, true
		}
	}
	return nil, slices.Contains(t.dialogAskIDs, id)
}

// watchAsks follows the asks of dialogs: one whose dialog closed (answered
// in the terminal or on the dashboard, or the agent ended) is withdrawn,
// one answered on the tracker answers its dialog.
func (t *taskManager) watchAsks(ctx context.Context) {
	now := time.Now()
	t.mu.Lock()
	var ds []*dialogAsk
	for _, d := range t.dialogs {
		if d.askID != "" {
			ds = append(ds, d)
		}
	}
	t.mu.Unlock()
	for _, d := range ds {
		ts, err := t.sourceFor(d.source)
		if err != nil {
			t.forgetDialog(d)
			continue
		}
		asker, _ := ts.src.(tasks.Asker)
		log := t.d.log.With("source", d.source, "agent", d.agent, "issue", d.issue, "ask", d.askID)
		if !t.d.agents.askOpen(d.pending) {
			t.forgetDialog(d)
			t.withdraw(ctx, asker, d.askID, log)
			continue
		}
		t.mu.Lock()
		poll := now.Sub(d.checked) >= taskAskPoll
		if poll {
			d.checked = now
		}
		t.mu.Unlock()
		if !poll {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, taskCallTimeout)
		st, err := asker.GetAsk(cctx, d.askID)
		cancel()
		switch {
		case err != nil:
			log.Debug("could not look up the ask of a session's question", "err", err)
		case st.State == tasks.AskAnswered:
			t.answerDialog(d, st)
		case st.State == tasks.AskWithdrawn:
			// Someone took it back: the dialog waits in the terminal.
			t.forgetDialog(d)
		}
	}
}

func (t *taskManager) forgetDialog(d *dialogAsk) {
	t.mu.Lock()
	delete(t.dialogs, d.pending)
	t.mu.Unlock()
}

// withdraw takes back an ask whose dialog was answered elsewhere.
func (t *taskManager) withdraw(ctx context.Context, asker tasks.Asker, id string, log interface {
	Info(string, ...any)
	Warn(string, ...any)
}) {
	if asker == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, taskCallTimeout)
	defer cancel()
	if err := asker.WithdrawAsk(cctx, id, "Answered in the fleet session itself."); err != nil {
		log.Warn("could not withdraw the ask of a question answered in its session", "err", err)
		return
	}
	log.Info("withdrew the ask of a question answered in its session")
}

// answerDialog answers d's dialog with st, the answer given on the
// tracker, unless it was answered already.
func (t *taskManager) answerDialog(d *dialogAsk, st tasks.AskAnswer) {
	t.forgetDialog(d)
	ans := dialogAnswer(d, st)
	if err := t.d.agents.answer(d.agent, d.pending, ans); err != nil {
		t.d.log.Info("an answer from the task tracker came after its question was answered", "agent", d.agent, "ask", d.askID, "err", err)
		return
	}
	t.d.log.Info("answered a session's question with the answer given on its ticket", "agent", d.agent, "issue", d.issue, "ask", d.askID, "by", st.By)
}

// dialogAnswer turns st into the answer of d's dialog: the option picked,
// or the text written for its only question; for several questions, the
// text as a reply to all of them.
func dialogAnswer(d *dialogAsk, st tasks.AskAnswer) ask.Answer {
	by := "Answered on the ticket"
	if st.By != "" {
		by += " by " + st.By
	}
	text := clip(strings.TrimSpace(st.Text), 7000)
	pick := ""
	switch {
	case st.Option >= 0 && st.Option < len(d.options):
		pick = d.options[st.Option]
	case st.OptionText != "":
		pick = st.OptionText
	}
	if len(d.qs) != 1 {
		if text == "" {
			text = pick
		}
		return ask.Answer{Decline: by + ":\n\n" + text}
	}
	q := d.qs[0].Question
	a := ask.Answer{Answers: map[string][]string{}, Notes: map[string]string{q: by}}
	if pick != "" {
		a.Answers[q] = []string{pick}
		if c := strings.TrimSpace(st.Comment); c != "" {
			a.Notes[q] = clip(by+": "+c, 7000)
		}
		return a
	}
	if text == "" {
		text = "(no answer)"
	}
	a.Answers[q] = []string{text}
	return a
}

// askOpen reports whether the dialog of pending is still open.
func (m *manager) askOpen(pending string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.asks[pending]
	return ok && m.askOpenLocked(p)
}

// clip shortens s to at most n bytes, on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
