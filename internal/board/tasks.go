package board

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// startState is where starting an agent for a task assigned to a root
// stands.
type startState int

const (
	startNone   startState = iota
	startWanted            // its machine's daemon takes it once the task is ready
	startSent              // that daemon starts the agent
	startDone              // the agent holds, or held, the task
	startFailed            // start_detail says why
)

const (
	// startRetry is how long a machine may take to start an agent before
	// the task is handed to it again.
	startRetry = 5 * time.Minute
	// DefaultMaxAgents is how many agents a machine runs at once for tasks
	// assigned to its roots, unless its config says otherwise.
	DefaultMaxAgents = 4
)

// task is a row of tasks.
type task struct {
	id          uint32
	state       fleetv1.BoardTaskState
	detail      string
	holder      *fleetv1.BoardActor
	holderRead  uint32
	claimedAt   int64
	doneAt      int64
	assignee    *fleetv1.BoardTarget
	start       *fleetv1.BoardStart
	startState  startState
	startAt     int64
	startDetail string
}

const taskCols = "id, state, detail, holder, holder_read, claimed_at, done_at, assignee, start, start_state, start_at, start_detail"

// tasksOf reads the tasks where names.
func tasksOf(q querier, where string, args ...any) ([]*task, error) {
	rows, err := q.Query("SELECT "+taskCols+" FROM tasks WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*task
	for rows.Next() {
		var state, holder, assignee, start string
		t := &task{}
		if err := rows.Scan(&t.id, &state, &t.detail, &holder, &t.holderRead, &t.claimedAt, &t.doneAt, &assignee, &start, &t.startState, &t.startAt, &t.startDetail); err != nil {
			return nil, err
		}
		t.state, _ = StateByName(state)
		t.holder = actorOf(holder)
		if assignee != "" {
			t.assignee = &fleetv1.BoardTarget{}
			if err := unmarshal(assignee, t.assignee); err != nil {
				return nil, err
			}
		}
		if start != "" {
			t.start = &fleetv1.BoardStart{}
			if err := unmarshal(start, t.start); err != nil {
				return nil, err
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func taskOf(q querier, id uint32) (*task, error) {
	list, err := tasksOf(q, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errf(NotFound, "#%d is no task: make it one with `fleet board tasks create %d`", id, id)
	}
	return list[0], nil
}

// save writes t back.
func (x *tx) save(t *task) error {
	var holder, assignee, start string
	if t.holder != nil {
		holder = marshal(brief(t.holder))
	}
	if t.assignee != nil {
		assignee = marshal(t.assignee)
	}
	if t.start != nil {
		start = marshal(t.start)
	}
	_, err := x.Exec("INSERT OR REPLACE INTO tasks ("+taskCols+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		t.id, StateName(t.state), t.detail, holder, t.holderRead, t.claimedAt, t.doneAt, assignee, start, t.startState, t.startAt, t.startDetail)
	return err
}

// proto is t with what it waits for.
func (t *task) proto(q querier) (*fleetv1.BoardTask, error) {
	out := &fleetv1.BoardTask{
		State: t.state, Detail: t.detail, Holder: t.holder, ClaimedAtMs: t.claimedAt, DoneAtMs: t.doneAt,
		Assignee: t.assignee, Start: t.start, StartDetail: t.startDetail,
	}
	var err error
	out.Needs, out.OpenNeeds, err = needsOf(q, t.id)
	return out, err
}

// needsOf reads what task id waits for, and what of it is not completed.
func needsOf(q querier, id uint32) (all, still []uint32, err error) {
	rows, err := q.Query("SELECT n.needs, t.state FROM needs n JOIN tasks t ON t.id = n.needs WHERE n.task = ? ORDER BY n.needs", id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n uint32
		var state string
		if err := rows.Scan(&n, &state); err != nil {
			return nil, nil, err
		}
		all = append(all, n)
		if state != StateName(completed) {
			still = append(still, n)
		}
	}
	return all, still, rows.Err()
}

// setNeeds makes task id wait for needs, in place of what it waited for.
func (x *tx) setNeeds(id uint32, needs []uint32) error {
	if _, err := x.Exec("DELETE FROM needs WHERE task = ?", id); err != nil {
		return err
	}
	for _, n := range needs {
		if n == id {
			return errf(Invalid, "#%d cannot wait for itself", id)
		}
		if _, err := taskOf(x, n); err != nil {
			return err
		}
		if _, err := x.Exec("INSERT OR IGNORE INTO needs (task, needs) VALUES (?, ?)", id, n); err != nil {
			return err
		}
	}
	var loop bool
	if err := x.QueryRow(`
WITH RECURSIVE up(id) AS (SELECT needs FROM needs WHERE task = ?1 UNION SELECT n.needs FROM needs n JOIN up ON n.task = up.id)
SELECT EXISTS (SELECT 1 FROM up WHERE id = ?1)`, id).Scan(&loop); err != nil {
		return err
	}
	if loop {
		return errf(Invalid, "#%d would wait for itself: one of the tasks it needs waits for it", id)
	}
	return nil
}

// settle makes an unclaimed task ready or waiting, as what it needs says.
func (x *tx) settle(t *task) error {
	_, still, err := needsOf(x, t.id)
	if err != nil {
		return err
	}
	t.state = ready
	if len(still) > 0 {
		t.state = waiting
	}
	return nil
}

// newTask makes thread id a task as spec says; keys are the plan's.
func (x *tx) newTask(a *fleetv1.BoardActor, id uint32, spec *fleetv1.BoardTaskSpec, keys map[string]uint32) error {
	t := &task{id: id, state: ready}
	// Saved before its needs: a plan's tasks may name each other.
	if err := x.save(t); err != nil {
		return err
	}
	var needs []uint32
	for _, n := range spec.GetNeeds() {
		nid, ok := keys[n]
		if !ok {
			v, err := strconv.ParseUint(strings.TrimPrefix(n, "#"), 10, 32)
			if err != nil {
				return errf(Invalid, "a task needs %q, which is neither a task's id nor a key of the plan", n)
			}
			nid = uint32(v)
		}
		needs = append(needs, nid)
	}
	if err := x.setNeeds(id, needs); err != nil {
		return err
	}
	if err := x.settle(t); err != nil {
		return err
	}
	if spec.GetAssign() != "" {
		if err := x.assign(a, t, spec.GetAssign(), spec.GetStart()); err != nil {
			return err
		}
	}
	if spec.GetClaim() {
		if spec.GetAssign() != "" {
			return errf(Invalid, "a task is either claimed or assigned when it is made, not both")
		}
		if err := x.claim(a, t); err != nil {
			return err
		}
	}
	if err := x.save(t); err != nil {
		return err
	}
	return x.tellAssigned(a, t)
}

// plan makes the tasks of a plan and returns their ids.
func (x *tx) plan(a *fleetv1.BoardActor, project string, specs []*fleetv1.BoardTaskSpec) ([]uint32, error) {
	if len(specs) > maxPlan {
		return nil, errf(Invalid, "a plan has at most %d tasks, not %d", maxPlan, len(specs))
	}
	if err := x.openProject(project); err != nil {
		return nil, err
	}
	keys := map[string]uint32{}
	ids := make([]uint32, len(specs))
	for i, sp := range specs {
		text, err := checkText(sp.GetText(), fmt.Sprintf("the text of task %d", i+1))
		if err != nil {
			return nil, err
		}
		if ids[i], err = x.add(a, project, 0, "post", text); err != nil {
			return nil, err
		}
		if k := sp.GetKey(); k != "" {
			if _, dup := keys[k]; dup {
				return nil, errf(Invalid, "two tasks of the plan have the key %q", k)
			}
			keys[k] = ids[i]
		}
		if err := x.save(&task{id: ids[i], state: waiting}); err != nil {
			return nil, err
		}
	}
	for i, sp := range specs {
		if err := x.newTask(a, ids[i], sp, keys); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// taskOp applies a BoardTaskRequest.
func (s *Store) taskOp(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardTaskRequest) (*fleetv1.BoardResponse, error) {
	if r.GetId() == 0 {
		if r.GetAction() != fleetv1.BoardAction_BOARD_ACTION_CLAIM {
			return nil, errf(Invalid, "name a task")
		}
		return s.claimNext(ctx, a, r)
	}
	id := r.GetId()
	th, err := threadID(s.db, id)
	if err != nil {
		return nil, err
	}
	if th != id { // read and reply take any message for its thread; not this
		return nil, errf(Invalid, "#%d is a message in the thread of #%d, no task: did you mean %d?", id, th, th)
	}
	if r.GetAction() == fleetv1.BoardAction_BOARD_ACTION_COMPLETE {
		if err := s.unread(a, id); err != nil {
			return nil, err
		}
	}
	if err := s.write(ctx, func(x *tx) error { return x.act(a, id, r) }); err != nil {
		return nil, err
	}
	return s.acted(a, id, r.GetAction())
}

// acted is the answer to a change of task id: the task, for a claim with
// its whole thread, which its holder has read then.
func (s *Store) acted(a *fleetv1.BoardActor, id uint32, action fleetv1.BoardAction) (*fleetv1.BoardResponse, error) {
	if action != fleetv1.BoardAction_BOARD_ACTION_CLAIM {
		th, err := threadOf(s.db, id)
		return &fleetv1.BoardResponse{Threads: []*fleetv1.BoardThread{th}}, err
	}
	th, err := s.thread(s.db, id, 0)
	if err != nil {
		return nil, err
	}
	s.hasRead(a, th)
	return &fleetv1.BoardResponse{Threads: []*fleetv1.BoardThread{th}}, nil
}

// claimNext claims the oldest ready task a may, waiting for one.
func (s *Store) claimNext(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardTaskRequest) (*fleetv1.BoardResponse, error) {
	where, args, err := inProject(r.GetProject())
	if err != nil {
		return nil, err
	}
	var got uint32
	err = s.waitFor(ctx, waitTime(r.GetTimeoutMs()), func() (bool, error) {
		// Looked for outside a write: a look that finds nothing must not
		// wake the others who wait.
		list, err := tasksOf(s.db, "state = 'ready' AND id IN (SELECT m.id FROM messages m WHERE "+where+") ORDER BY id", args...)
		if err != nil {
			return false, err
		}
		for _, t := range list {
			if !fits(t, a) {
				continue
			}
			err := s.write(ctx, func(x *tx) error { return x.act(a, t.id, r) })
			if _, turned := err.(*Error); turned {
				continue // someone was faster
			}
			got = t.id
			return true, err
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if got == 0 {
		in := ""
		if r.GetProject() != "" {
			in = " in " + r.GetProject()
		}
		return nil, errf(NotFound, "no task%s is ready for you", in)
	}
	return s.acted(a, got, r.GetAction())
}

// unread turns down completing task id while its holder a has not seen
// all posts by others in its thread: the error brings them, and they
// count as read then.
func (s *Store) unread(a *fleetv1.BoardActor, id uint32) error {
	t, err := taskOf(s.db, id)
	if err != nil {
		return err
	}
	if person(a) || !same(t.holder, a) || !open(t.state) {
		return nil
	}
	list, err := messagesOf(s.db, "m.thread = ? AND m.id > ? AND m.kind = 'post' AND m.author_agent <> ? ORDER BY m.id", id, max(id, t.holderRead), a.GetAgentId())
	if err != nil || len(list) == 0 {
		return err
	}
	if _, err := s.db.Exec("UPDATE tasks SET holder_read = ? WHERE id = ?", list[len(list)-1].Id, id); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#%d is not completed yet: its thread has news you have not read.\n", id)
	for _, m := range list {
		fmt.Fprintf(&b, "\n#%d %s:\n%s\n", m.Id, ActorName(m.Author), cut(m.Text, 4000))
	}
	b.WriteString("\nSee to it, then complete the task again.")
	return errf(Invalid, "%s", b.String())
}

// cut is text, cut to n characters.
func cut(text string, n int) string {
	if r := []rune(text); len(r) > n {
		return string(r[:n]) + "… (cut)"
	}
	return text
}

// fits reports whether task t is for a: kept for nobody else.
func fits(t *task, a *fleetv1.BoardActor) bool {
	switch to := t.assignee; {
	case t.startState == startWanted || t.startState == startSent:
		return false // fleet starts an agent for it
	case to == nil:
		return true
	case to.GetAgentId() != "":
		return to.GetAgentId() == a.GetAgentId() && to.GetMachineId() == a.GetMachineId()
	default:
		return !person(a) && to.GetMachineId() == a.GetMachineId() &&
			(to.GetFolder() == a.GetFolder() || (to.GetPath() == "" || to.GetPath() == ".") && to.GetRoot() == a.GetRoot())
	}
}

// claim makes a the holder of the ready task t.
func (x *tx) claim(a *fleetv1.BoardActor, t *task) error {
	switch {
	case t.state == claimed && same(t.holder, a):
		return nil
	case t.state == claimed:
		return errf(Denied, "#%d is held by %s", t.id, ActorName(t.holder))
	case t.state == waiting:
		_, still, err := needsOf(x, t.id)
		if err != nil {
			return err
		}
		return errf(Invalid, "#%d waits for %s", t.id, refs(still))
	case t.state == blocked:
		return errf(Invalid, "#%d is blocked: %s\nAnswer it with `fleet board tasks unblock %d \"<answer>\"`", t.id, t.detail, t.id)
	case t.state != ready:
		return errf(Invalid, "#%d is %s: `fleet board tasks reopen %d` makes it ready again", t.id, StateName(t.state), t.id)
	}
	th, err := threadOf(x, t.id)
	if err != nil {
		return err
	}
	// Its creator and people may take what is kept for another, but not
	// while its agent is being started.
	switch {
	case t.startState == startSent:
		return errf(Denied, "fleet starts an agent for #%d on %s right now", t.id, t.assignee.GetMachine())
	case !fits(t, a) && !person(a) && !same(th.GetAuthor(), a):
		return errf(Denied, "#%d is kept for %s", t.id, TargetName(t.assignee))
	}
	x.hold(t, a)
	t.startState, t.startDetail = startNone, ""
	_, err = x.add(a, th.GetProject(), t.id, "claimed", "")
	return err
}

// hold makes a the holder of t.
func (x *tx) hold(t *task, a *fleetv1.BoardActor) {
	t.state, t.holder, t.claimedAt, t.detail, t.doneAt = claimed, a, x.now, "", 0
	t.holderRead = 0
}

// refs lists tasks: "#3, #4".
func refs(ids []uint32) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = "#" + strconv.Itoa(int(id))
	}
	return strings.Join(out, ", ")
}

// act applies r to task id.
func (x *tx) act(a *fleetv1.BoardActor, id uint32, r *fleetv1.BoardTaskRequest) error {
	t, err := taskOf(x, id)
	if err != nil {
		return err
	}
	th, err := threadOf(x, id)
	if err != nil {
		return err
	}
	text := strings.TrimSpace(r.GetText())
	if text != "" {
		if text, err = checkText(text, "the text"); err != nil {
			return err
		}
	}
	held := t.holder != nil && (t.state == claimed || t.state == blocked)
	mine := held && same(t.holder, a)
	boss := person(a) || same(th.GetAuthor(), a)
	creator := th.GetAuthor()
	if held && !mine && !boss && r.GetAction() != fleetv1.BoardAction_BOARD_ACTION_UNBLOCK {
		return errf(Denied, "#%d is held by %s: write in its thread instead (fleet board reply %d)", id, ActorName(t.holder), id)
	}
	was, holder := t.state, t.holder
	event := func(kind, text string) error {
		_, err := x.add(a, th.GetProject(), id, kind, text)
		return err
	}
	need := func(what string) error {
		if text == "" {
			return errf(Invalid, "say %s", what)
		}
		return nil
	}

	switch r.GetAction() {
	case fleetv1.BoardAction_BOARD_ACTION_CLAIM:
		if err := x.claim(a, t); err != nil {
			return err
		}

	case fleetv1.BoardAction_BOARD_ACTION_RELEASE:
		if !held {
			return errf(Invalid, "nobody holds #%d: it is %s", id, StateName(t.state))
		}
		if err := x.release(a, t, th, text); err != nil {
			return err
		}
		if !mine {
			if err := x.tell(a, holder, th, ActorName(a)+" took "+taskRef(th)+" back from you: stop working on it."+quote(text)); err != nil {
				return err
			}
		}

	case fleetv1.BoardAction_BOARD_ACTION_COMPLETE, fleetv1.BoardAction_BOARD_ACTION_FAIL:
		done := r.GetAction() == fleetv1.BoardAction_BOARD_ACTION_COMPLETE
		if !done {
			if err := need("why it failed"); err != nil {
				return err
			}
		}
		switch {
		case !open(t.state):
			return errf(Invalid, "#%d is %s already", id, StateName(t.state))
		case t.state == ready && !held && !person(a):
			// Its claim ended (a restart, a lost machine) while it worked on.
			if err := x.claim(a, t); err != nil {
				return err
			}
		case !held && !boss:
			return errf(Invalid, "#%d is %s: claim it first", id, StateName(t.state))
		case t.startState == startSent:
			return errf(Invalid, "fleet starts an agent for #%d right now: try again in a moment", id)
		}
		if t.holder == nil {
			t.holder = a
		}
		t.detail, t.doneAt = text, x.now
		if t.startState == startWanted {
			t.startState = startNone
		}
		kind := "completed"
		if t.state = completed; !done {
			t.state, kind = failed, "failed"
		}
		if err := event(kind, text); err != nil {
			return err
		}
		if err := x.tell(a, creator, th, fmt.Sprintf("%s, which you made, was %s by %s.%s", strings.ToUpper(taskRef(th)[:1])+taskRef(th)[1:], kind, ActorName(a), quote(text))); err != nil {
			return err
		}
		if held && !mine && !same(holder, creator) {
			if err := x.tell(a, holder, th, fmt.Sprintf("%s ended %s, which you worked on, as %s: stop working on it.%s", ActorName(a), taskRef(th), kind, quote(text))); err != nil {
				return err
			}
		}

	case fleetv1.BoardAction_BOARD_ACTION_BLOCK:
		if err := need("what you need to go on"); err != nil {
			return err
		}
		switch {
		case !open(t.state):
			return errf(Invalid, "#%d is %s", id, StateName(t.state))
		case !held && !boss:
			return errf(Invalid, "#%d is %s: claim it first", id, StateName(t.state))
		}
		t.state, t.detail = blocked, text
		if err := event("blocked", text); err != nil {
			return err
		}
		if err := x.tell(a, creator, th, fmt.Sprintf("%s cannot go on with %s, which you made, and asks:\n\n%s\n\nAnswer with: fleet board tasks unblock %d \"<answer>\" (or leave it to the user if it is theirs to decide).", ActorName(a), taskRef(th), cut(text, 6000), id)); err != nil {
			return err
		}

	case fleetv1.BoardAction_BOARD_ACTION_UNBLOCK:
		if t.state != blocked {
			return errf(Invalid, "#%d is not blocked: it is %s", id, StateName(t.state))
		}
		t.detail = ""
		if t.holder != nil {
			t.state = claimed
		} else if err := x.settle(t); err != nil {
			return err
		}
		if err := event("unblocked", text); err != nil {
			return err
		}
		if err := x.tell(a, holder, th, "Go on with "+taskRef(th)+": "+ActorName(a)+" lifted the block."+quote(text)); err != nil {
			return err
		}

	case fleetv1.BoardAction_BOARD_ACTION_REOPEN:
		if open(t.state) {
			return errf(Invalid, "#%d is not finished: it is %s", id, StateName(t.state))
		}
		t.holder, t.detail, t.doneAt = nil, "", 0
		if t.assignee.GetRoot() != "" && !t.start.GetHold() {
			t.startState, t.startDetail = startWanted, ""
		}
		if err := x.settle(t); err != nil {
			return err
		}
		if err := event("reopened", text); err != nil {
			return err
		}

	case fleetv1.BoardAction_BOARD_ACTION_CANCEL:
		if !open(t.state) {
			return errf(Invalid, "#%d is %s already", id, StateName(t.state))
		}
		t.state, t.detail, t.doneAt = canceled, text, x.now
		if err := event("canceled", text); err != nil {
			return err
		}
		if held {
			if err := x.tell(a, holder, th, ActorName(a)+" canceled "+taskRef(th)+", which you worked on: stop working on it."+quote(text)); err != nil {
				return err
			}
		}

	case fleetv1.BoardAction_BOARD_ACTION_ASSIGN:
		if !open(t.state) {
			return errf(Invalid, "#%d is %s: reopen it first", id, StateName(t.state))
		}
		if t.startState == startSent {
			return errf(Invalid, "fleet starts an agent for #%d right now: try again in a moment", id)
		}
		if err := x.assign(a, t, r.GetAssign(), r.GetStart()); err != nil {
			return err
		}
		if held {
			if to := t.assignee; to.GetAgentId() == holder.GetAgentId() && to.GetAgentId() != "" && to.GetMachineId() == holder.GetMachineId() {
				break // it has it already
			}
			t.holder, t.claimedAt = nil, 0
			if t.state == claimed {
				if err := x.settle(t); err != nil {
					return err
				}
			}
			if err := x.tell(a, holder, th, ActorName(a)+" gave "+taskRef(th)+" to "+TargetName(t.assignee)+": stop working on it."); err != nil {
				return err
			}
		}
		if err := x.tellAssigned(a, t); err != nil {
			return err
		}

	case fleetv1.BoardAction_BOARD_ACTION_NEEDS:
		if t.state == claimed || !open(t.state) {
			return errf(Invalid, "#%d is %s: what it waits for can only change before that", id, StateName(t.state))
		}
		if err := x.setNeeds(id, r.GetNeeds()); err != nil {
			return err
		}
		if t.state != blocked {
			if err := x.settle(t); err != nil {
				return err
			}
		}
		say := "nothing"
		if len(r.GetNeeds()) > 0 {
			say = refs(r.GetNeeds())
		}
		if err := event("needs", say); err != nil {
			return err
		}
		if was == waiting && t.state == ready {
			if err := x.tellAssigned(a, t); err != nil {
				return err
			}
		}

	default:
		return errf(Invalid, "this board does not know that change of a task")
	}
	if err := x.save(t); err != nil {
		return err
	}
	// Completing it, or taking that back, changes what waits for it.
	if (was == completed) != (t.state == completed) {
		return x.settleNext(a, id)
	}
	return nil
}

// quote is text on lines of its own after a sentence, or nothing.
func quote(text string) string {
	if text == "" {
		return ""
	}
	return "\n\n" + cut(text, 6000)
}

// release takes t from its holder: it is ready again, or stays blocked.
func (x *tx) release(a *fleetv1.BoardActor, t *task, th *fleetv1.BoardThread, why string) error {
	t.holder, t.claimedAt = nil, 0
	if t.state == claimed {
		if err := x.settle(t); err != nil {
			return err
		}
	}
	// Not started again on its own: an agent that gives its task back
	// would be followed by the next one doing the same.
	t.startState, t.startDetail = startNone, ""
	_, err := x.add(a, th.GetProject(), t.id, "released", why)
	return err
}

// settleNext makes the tasks that wait for id ready, or waiting again.
func (x *tx) settleNext(a *fleetv1.BoardActor, id uint32) error {
	list, err := tasksOf(x, "state IN ('waiting', 'ready') AND id IN (SELECT task FROM needs WHERE needs = ?) ORDER BY id", id)
	if err != nil {
		return err
	}
	for _, t := range list {
		was := t.state
		if t.startState == startSent {
			continue
		}
		if err := x.settle(t); err != nil {
			return err
		}
		if t.state == was {
			continue
		}
		if err := x.save(t); err != nil {
			return err
		}
		if t.state != ready {
			continue
		}
		th, err := threadOf(x, t.id)
		if err != nil {
			return err
		}
		if _, err := x.add(a, th.GetProject(), t.id, "ready", refs([]uint32{id})); err != nil {
			return err
		}
		if err := x.tellAssigned(nil, t); err != nil {
			return err
		}
	}
	return nil
}

// assign keeps t for what ref names, "" for anyone.
func (x *tx) assign(a *fleetv1.BoardActor, t *task, ref string, start *fleetv1.BoardStart) error {
	to, err := x.s.target(ref, a)
	if err != nil {
		return err
	}
	th, err := threadOf(x, t.id)
	if err != nil {
		return err
	}
	t.assignee, t.start, t.startState, t.startDetail = to, nil, startNone, ""
	if to.GetRoot() != "" {
		t.start = &fleetv1.BoardStart{Hold: start.GetHold(), Adapter: start.GetAdapter(), Model: start.GetModel(), Effort: start.GetEffort()}
		if t.start.Adapter == "" {
			t.start.Adapter = a.GetAdapter()
		}
		if t.start.Depth = -1; !person(a) {
			t.start.Depth = a.GetDepth()
		}
		if !t.start.Hold {
			t.startState = startWanted
		}
	}
	_, err = x.add(a, th.GetProject(), t.id, "assigned", TargetName(to))
	return err
}

// taskFilter is whether a task is held by or kept for what ref names.
func (s *Store) taskFilter(ref string, a *fleetv1.BoardActor) (func(*fleetv1.BoardTask) bool, error) {
	if ref == "me" {
		return func(t *fleetv1.BoardTask) bool {
			if same(t.GetHolder(), a) {
				return true
			}
			return t.GetAssignee() != nil && fits(&task{assignee: t.GetAssignee()}, a)
		}, nil
	}
	to, err := s.target(ref, a)
	if err != nil {
		return nil, err
	}
	return func(t *fleetv1.BoardTask) bool {
		if to.GetAgentId() != "" && t.GetHolder().GetAgentId() == to.GetAgentId() && t.GetHolder().GetMachineId() == to.GetMachineId() {
			return true
		}
		as := t.GetAssignee()
		return as != nil && as.GetMachineId() == to.GetMachineId() && as.GetAgentId() == to.GetAgentId() && as.GetFolder() == to.GetFolder()
	}, nil
}
