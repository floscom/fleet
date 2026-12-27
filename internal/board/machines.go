package board

import (
	"context"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	// onlineFor is how long after its last sync a machine counts as online.
	onlineFor = 90 * time.Second
	// lostAfter is how long a machine may be silent before the tasks its
	// agents hold are given back.
	lostAfter = 30 * time.Minute
	// claimGrace spares a claim younger than this when its agent is missing
	// from its machine's list: the list may be older than the agent.
	claimGrace = time.Minute
	// newsKeep is how long news waits for its agent's machine. The machine
	// says once the agent was told, which may take its whole turn: news it
	// does not hear of for newsRetry is given again (it knows it by its id).
	newsKeep  = 3 * 24 * time.Hour
	newsRetry = 5 * time.Minute
	// maxNews caps the news one sync brings, and newsText one's text, in
	// characters: it is typed into a session.
	maxNews  = 20
	newsText = 8000
)

// ---------------------------------------------------------------------------
// Machines and targets

// places are the machines that take part, by name.
func (s *Store) places() []*fleetv1.BoardMachine {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*fleetv1.BoardMachine, 0, len(s.machines))
	for _, m := range s.machines {
		c := proto.Clone(m.BoardMachine).(*fleetv1.BoardMachine)
		c.Online = now.Sub(m.seen) < onlineFor
		if !c.Online {
			c.Agents = nil
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// find finds the machine ref names: its id or a prefix of it, its name,
// its name's first label, or a prefix of its name.
func find(list []*fleetv1.BoardMachine, ref string) (*fleetv1.BoardMachine, error) {
	ref = strings.ToLower(ref)
	label := func(m *fleetv1.BoardMachine) string {
		l, _, _ := strings.Cut(strings.ToLower(m.GetName()), ".")
		return l
	}
	for _, ok := range []func(*fleetv1.BoardMachine) bool{
		func(m *fleetv1.BoardMachine) bool { return m.GetId() == ref || strings.ToLower(m.GetName()) == ref },
		func(m *fleetv1.BoardMachine) bool { return label(m) == ref },
		func(m *fleetv1.BoardMachine) bool { return len(ref) >= 4 && strings.HasPrefix(m.GetId(), ref) },
		func(m *fleetv1.BoardMachine) bool { return len(ref) >= 3 && strings.HasPrefix(label(m), ref) },
	} {
		var found []*fleetv1.BoardMachine
		for _, m := range list {
			if ok(m) {
				found = append(found, m)
			}
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			return found[0], nil
		}
		return nil, errf(Invalid, "%q names several machines: %s", ref, machineNames(found))
	}
	return nil, errf(NotFound, "no machine %q takes part in the board: it knows %s (a machine joins once its fleet has the board and reaches this fleet)", ref, machineNames(list))
}

func machineNames(list []*fleetv1.BoardMachine) string {
	names := make([]string, len(list))
	for i, m := range list {
		names[i] = m.GetName()
	}
	if len(names) == 0 {
		return "none yet"
	}
	return strings.Join(names, ", ")
}

// target finds where a task goes: "machine:root[/path]",
// "machine:/absolute/path" (no machine: a's), "agent", "agent@machine",
// "me", or a root's name, a's machine first. "" is anyone (nil).
func (s *Store) target(ref string, a *fleetv1.BoardActor) (*fleetv1.BoardTarget, error) {
	ref = strings.TrimSpace(ref)
	list := s.places()
	switch {
	case ref == "":
		return nil, nil
	case ref == "me":
		if person(a) {
			return nil, errf(Invalid, "tasks are kept for agents and roots: a person claims one")
		}
		return &fleetv1.BoardTarget{MachineId: a.GetMachineId(), Machine: a.GetMachine(), AgentId: a.GetAgentId(), Agent: a.GetName()}, nil
	}
	own := a.GetMachineId()
	if name, folder, ok := strings.Cut(ref, ":"); ok {
		if name == "" {
			name = own
		}
		m, err := find(list, name)
		if err != nil {
			return nil, err
		}
		return place(m, folder)
	}
	if name, on, ok := strings.Cut(ref, "@"); ok {
		m, err := find(list, on)
		if err != nil {
			return nil, err
		}
		if ag := agentOn(m, name); ag != nil {
			return agentTarget(m, ag), nil
		}
		return nil, errf(NotFound, "no agent %q runs on %s", name, m.GetName())
	}
	// A bare name: an agent or a root here, then one elsewhere.
	sort.SliceStable(list, func(i, j int) bool { return list[i].GetId() == own && list[j].GetId() != own })
	var found []*fleetv1.BoardTarget
	for _, m := range list {
		if ag := agentOn(m, ref); ag != nil {
			found = append(found, agentTarget(m, ag))
		} else if slices.ContainsFunc(m.GetRoots(), func(r *fleetv1.Root) bool { return r.GetName() == ref }) {
			t, err := place(m, ref)
			if err != nil {
				return nil, err
			}
			found = append(found, t)
		}
		if m.GetId() == own && len(found) > 0 {
			return found[0], nil
		}
	}
	switch len(found) {
	case 0:
		return nil, errf(NotFound, "no agent and no root is called %q: `fleet board machines` lists them", ref)
	case 1:
		return found[0], nil
	}
	names := make([]string, len(found))
	for i, t := range found {
		names[i] = TargetName(t)
	}
	return nil, errf(Invalid, "%q could be %s: name one of them", ref, strings.Join(names, " or "))
}

func agentOn(m *fleetv1.BoardMachine, ref string) *fleetv1.BoardActor {
	for _, ag := range m.GetAgents() {
		if ag.GetName() == ref || ag.GetAgentId() == ref {
			return ag
		}
	}
	return nil
}

func agentTarget(m *fleetv1.BoardMachine, ag *fleetv1.BoardActor) *fleetv1.BoardTarget {
	return &fleetv1.BoardTarget{MachineId: m.GetId(), Machine: m.GetName(), AgentId: ag.GetAgentId(), Agent: ag.GetName()}
}

// place is folder on m: "root", "root/path", or an absolute path in a
// root.
func place(m *fleetv1.BoardMachine, folder string) (*fleetv1.BoardTarget, error) {
	t := &fleetv1.BoardTarget{MachineId: m.GetId(), Machine: m.GetName()}
	var names []string
	if path.IsAbs(folder) {
		folder = path.Clean(folder)
		var in *fleetv1.Root
		for _, r := range m.GetRoots() {
			names = append(names, r.GetPath())
			if (folder == r.GetPath() || strings.HasPrefix(folder, strings.TrimSuffix(r.GetPath(), "/")+"/")) && len(r.GetPath()) > len(in.GetPath()) {
				in = r
			}
		}
		if in == nil {
			return nil, errf(NotFound, "%s is in none of %s's roots: %s", folder, m.GetName(), orNone(names))
		}
		t.Root, t.Folder = in.GetName(), folder
		t.Path = strings.TrimPrefix(strings.TrimPrefix(folder, in.GetPath()), "/")
		return t, nil
	}
	name, sub, _ := strings.Cut(folder, "/")
	for _, r := range m.GetRoots() {
		names = append(names, r.GetName())
		if r.GetName() != name {
			continue
		}
		t.Root, t.Folder = name, r.GetPath()
		if sub = strings.Trim(path.Clean("/"+sub), "/"); sub != "" {
			t.Path, t.Folder = sub, path.Join(r.GetPath(), sub)
		}
		return t, nil
	}
	return nil, errf(NotFound, "%s has no root %q, only %s", m.GetName(), name, orNone(names))
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// ---------------------------------------------------------------------------
// News for agents

// tell has text typed into the session of agent to, unless a wrote it
// itself, to is a person, or it is gone.
func (x *tx) tell(a, to *fleetv1.BoardActor, th *fleetv1.BoardThread, text string) error {
	return x.tellPost(a, to, th, 0, text)
}

// tellPost is tell for news of the message id: once told, it is read.
func (x *tx) tellPost(a, to *fleetv1.BoardActor, th *fleetv1.BoardThread, id uint32, text string) error {
	if to.GetAgentId() == "" || a != nil && same(a, to) || !x.s.running(to) {
		return nil
	}
	return x.news(to, th.GetId(), id, text)
}

func (x *tx) news(to *fleetv1.BoardActor, thread, message uint32, text string) error {
	_, err := x.Exec("INSERT INTO news (machine, agent, thread, message, text, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		to.GetMachineId(), to.GetAgentId(), thread, message, cut(text, newsText), x.now)
	return err
}

// running reports whether agent a may still run: its machine lists it, or
// has said nothing since this daemon started.
func (s *Store) running(a *fleetv1.BoardActor) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machines[a.GetMachineId()]
	return m == nil || m.seen.IsZero() || agentOn(m.BoardMachine, a.GetAgentId()) != nil
}

// tellAssigned tells the agent the ready task t is kept for.
func (x *tx) tellAssigned(a *fleetv1.BoardActor, t *task) error {
	to := t.assignee
	if t.state != ready || to.GetAgentId() == "" {
		return nil
	}
	th, err := threadOf(x, t.id)
	if err != nil {
		return err
	}
	by := ""
	if a != nil {
		by = " by " + ActorName(a)
	}
	return x.tell(a, &fleetv1.BoardActor{AgentId: to.GetAgentId(), MachineId: to.GetMachineId()}, th,
		"You are given "+taskRef(th)+by+". Claim it when you start on it (fleet board tasks claim "+refs([]uint32{t.id})[1:]+" also shows its thread).\n\n"+th.GetText())
}

// tellReply tells of the reply id by a in th whoever needs to know: who holds
// (or finished) the task, who started a thread that is no task, and who
// the reply names. Not everyone who ever wrote in it: agents would keep
// each other busy.
func (x *tx) tellReply(a *fleetv1.BoardActor, th *fleetv1.BoardThread, id uint32, text string) error {
	to := th.GetAuthor()
	if t := th.GetTask(); t != nil {
		to = t.GetHolder()
	}
	if err := x.tellPost(a, to, th, id, ActorName(a)+" wrote in "+taskRef(th)+":\n\n"+text); err != nil {
		return err
	}
	return x.tellMentions(a, th, id, text, to)
}

var mention = regexp.MustCompile(`(?:^|[^\w@])@([\w.-]*\w)(?:@([\w.-]*\w))?`)

// tellMentions tells the agents the message id names, as @name or
// @name@machine, but not told. A name of several agents means the one on a's machine, if
// there is one.
func (x *tx) tellMentions(a *fleetv1.BoardActor, th *fleetv1.BoardThread, id uint32, text string, told *fleetv1.BoardActor) error {
	list := x.s.places()
	seen := map[string]bool{told.GetMachineId() + "/" + told.GetAgentId(): true}
	for _, m := range mention.FindAllStringSubmatch(text, -1) {
		var here, found []*fleetv1.BoardActor
		for _, on := range list {
			ag := agentOn(on, m[1])
			if ag == nil {
				continue
			}
			if m[2] != "" {
				if named, err := find(list, m[2]); err != nil || named.GetId() != on.GetId() {
					continue
				}
			}
			to := &fleetv1.BoardActor{AgentId: ag.GetAgentId(), MachineId: on.GetId()}
			if found = append(found, to); on.GetId() == a.GetMachineId() {
				here = append(here, to)
			}
		}
		if len(here) > 0 {
			found = here
		}
		for _, to := range found {
			k := to.GetMachineId() + "/" + to.GetAgentId()
			if seen[k] {
				continue
			}
			seen[k] = true
			if err := x.tellPost(a, to, th, id, ActorName(a)+" names you in "+taskRef(th)+":\n\n"+text); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Sync

// sync takes what a machine's daemon says of it and gives it its work.
func (s *Store) sync(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.SyncBoardRequest) (*fleetv1.BoardResponse, error) {
	m := r.GetMachine()
	id := a.GetMachineId()
	if m.GetId() != id {
		return nil, errf(Invalid, "a machine syncs for itself only")
	}
	if err := s.seen(m); err != nil {
		return nil, err
	}
	for _, n := range r.GetTold() {
		if _, err := s.db.Exec(`UPDATE tasks SET holder_read = max(holder_read, news.message) FROM news
WHERE news.id = ? AND tasks.id = news.thread AND json_extract(nullif(tasks.holder, ''), '$.agentId') = news.agent`, n); err != nil {
			return nil, err
		}
		if _, err := s.db.Exec("DELETE FROM news WHERE id = ? AND machine = ?", n, id); err != nil {
			return nil, err
		}
	}
	if err := s.releaseGone(ctx, id, m.GetAgents()); err != nil {
		return nil, err
	}
	work := &fleetv1.BoardWork{}
	err := s.waitFor(ctx, waitTime(r.GetTimeoutMs()), func() (bool, error) {
		var err error
		if work.News, err = s.takeNews(id); err != nil {
			return false, err
		}
		if work.Starts, err = s.takeStarts(ctx, m); err != nil {
			return false, err
		}
		return len(work.News) > 0 || len(work.Starts) > 0 || s.revision() > r.GetAfterRev(), nil
	})
	if err != nil {
		return nil, err
	}
	st, err := s.status()
	return &fleetv1.BoardResponse{Status: st, Work: work}, err
}

// seen notes what runs on machine m; its name and roots are kept, to
// assign tasks to it while it is away.
func (s *Store) seen(m *fleetv1.BoardMachine) error {
	now := s.now()
	m = proto.Clone(m).(*fleetv1.BoardMachine)
	m.SeenAtMs = now.UnixMilli()
	keep := proto.Clone(m).(*fleetv1.BoardMachine)
	keep.Agents, keep.SeenAtMs = nil, 0
	s.mu.Lock()
	old := s.machines[m.GetId()]
	s.machines[m.GetId()] = &machine{BoardMachine: m, seen: now}
	s.mu.Unlock()
	if old != nil {
		was := proto.Clone(old.BoardMachine).(*fleetv1.BoardMachine)
		was.Agents, was.SeenAtMs = nil, 0
		if proto.Equal(was, keep) {
			return nil
		}
	}
	_, err := s.db.Exec("INSERT OR REPLACE INTO machines (id, data) VALUES (?, ?)", m.GetId(), marshal(keep))
	return err
}

// releaseGone gives back the tasks held by agents of machine id that are
// not among agents (nil: all of them): their sessions ended.
func (s *Store) releaseGone(ctx context.Context, id string, agents []*fleetv1.BoardActor) error {
	why := "its session ended"
	if agents == nil {
		why = "its machine is out of reach"
	}
	list, err := tasksOf(s.db, "state IN ('claimed', 'blocked') AND holder <> '' ORDER BY id")
	if err != nil {
		return err
	}
	young := s.now().Add(-claimGrace).UnixMilli()
	for _, t := range list {
		if t.holder.GetAgentId() == "" || t.holder.GetMachineId() != id || t.claimedAt > young ||
			slices.ContainsFunc(agents, func(a *fleetv1.BoardActor) bool { return a.GetAgentId() == t.holder.GetAgentId() }) {
			continue
		}
		err := s.write(ctx, func(x *tx) error {
			t, err := taskOf(x, t.id)
			if err != nil || t.holder == nil {
				return err
			}
			th, err := threadOf(x, t.id)
			if err != nil {
				return err
			}
			gone := t.holder
			if err := x.release(gone, t, th, why); err != nil {
				return err
			}
			if err := x.tell(gone, th.GetAuthor(), th, ActorName(gone)+" no longer works on "+taskRef(th)+", which you made: "+why+". It is "+StateName(t.state)+" again."); err != nil {
				return err
			}
			return x.save(t)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Sweep gives back the tasks of machines not heard of for lostAfter, and
// drops news nobody came for. Time this daemon did not run does not count.
func (s *Store) Sweep(ctx context.Context) error {
	now := s.now()
	var lost []string
	holders, err := tasksOf(s.db, "state IN ('claimed', 'blocked') AND holder <> ''")
	if err != nil {
		return err
	}
	s.mu.Lock()
	for _, t := range holders {
		id, seen := t.holder.GetMachineId(), s.start
		if m := s.machines[id]; m != nil && m.seen.After(seen) {
			seen = m.seen
		}
		if now.Sub(seen) > lostAfter && !slices.Contains(lost, id) {
			lost = append(lost, id)
		}
	}
	s.mu.Unlock()
	for _, id := range lost {
		if err := s.releaseGone(ctx, id, nil); err != nil {
			return err
		}
	}
	_, err = s.db.Exec("DELETE FROM news WHERE created_at < ?", now.Add(-newsKeep).UnixMilli())
	return err
}

// takeNews hands out the news for the agents of machine id.
func (s *Store) takeNews(id string) ([]*fleetv1.BoardNews, error) {
	now := s.now()
	rows, err := s.db.Query("SELECT id, agent, thread, message, text FROM news WHERE machine = ? AND sent_at < ? ORDER BY id LIMIT ?", id, now.Add(-newsRetry).UnixMilli(), maxNews)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardNews
	for rows.Next() {
		n := &fleetv1.BoardNews{}
		if err := rows.Scan(&n.Id, &n.AgentId, &n.Thread, &n.Message, &n.Text); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, n := range out {
		if _, err := s.db.Exec("UPDATE news SET sent_at = ? WHERE id = ?", now.UnixMilli(), n.Id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// takeStarts hands machine m the ready tasks to start an agent for, as
// many as it runs at once.
func (s *Store) takeStarts(ctx context.Context, m *fleetv1.BoardMachine) ([]*fleetv1.BoardThread, error) {
	list, err := tasksOf(s.db, "state IN ('ready', 'claimed', 'blocked') AND start_state IN (?, ?, ?) ORDER BY id", startWanted, startSent, startDone)
	if err != nil {
		return nil, err
	}
	now := s.now()
	again := now.Add(-startRetry).UnixMilli()
	busy := 0
	var due []*task
	for _, t := range list {
		switch {
		case t.assignee.GetMachineId() != m.GetId():
		case t.state == ready && (t.startState == startWanted || t.startState == startSent && t.startAt < again):
			due = append(due, t)
		case t.startState == startSent, t.startState == startDone && t.holder != nil:
			busy++
		}
	}
	limit := int(m.GetMaxAgents())
	if limit == 0 {
		limit = DefaultMaxAgents
	}
	var out []*fleetv1.BoardThread
	for _, t := range due {
		full := busy >= limit
		say := ""
		if full {
			say = plural(busy, "agent") + " work on tasks on " + m.GetName() + " already, as many as it runs at once: this one is next"
		}
		if full && t.startDetail == say {
			continue
		}
		err := s.write(ctx, func(x *tx) error {
			t, err := taskOf(x, t.id)
			if err != nil || t.state != ready {
				return err
			}
			t.startDetail = say
			if full {
				return x.save(t)
			}
			th, err := s.thread(x, t.id, 0)
			if err != nil {
				return err
			}
			// What the agent is started with counts as read.
			t.startState, t.startAt, t.holderRead = startSent, now.UnixMilli(), t.id
			if n := len(th.Messages); n > 0 {
				t.holderRead = th.Messages[n-1].Id
			}
			out = append(out, th)
			busy++
			return x.save(t)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// started takes what became of an agent's start for a task.
func (s *Store) started(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardStartedRequest) (*fleetv1.BoardResponse, error) {
	err := s.write(ctx, func(x *tx) error {
		t, err := taskOf(x, r.GetId())
		if err != nil {
			return err
		}
		th, err := threadOf(x, t.id)
		if err != nil {
			return err
		}
		ag := r.GetAgent()
		if t.startState != startSent || t.state != ready {
			// Done or taken by someone else meanwhile.
			if t.holder != nil && same(t.holder, ag) {
				return nil
			}
			if ag.GetAgentId() != "" {
				return x.news(ag, t.id, 0, "Do not work on "+taskRef(th)+": it is "+StateName(t.state)+" and no longer yours.")
			}
			return nil
		}
		if r.GetError() != "" {
			t.startState, t.startDetail = startFailed, cut(r.GetError(), 1000)
			if _, err := x.add(a, th.GetProject(), t.id, "start_failed", t.startDetail); err != nil {
				return err
			}
			if err := x.tell(nil, th.GetAuthor(), th, "No agent could be started on "+a.GetMachine()+" for "+taskRef(th)+", which you made: "+t.startDetail+"\n\nAssign it again, or to another place, with fleet board tasks assign."); err != nil {
				return err
			}
			return x.save(t)
		}
		read := t.holderRead
		x.hold(t, ag)
		t.holderRead, t.startState, t.startDetail = read, startDone, ""
		if _, err := x.add(ag, th.GetProject(), t.id, "started", TargetName(t.assignee)); err != nil {
			return err
		}
		return x.save(t)
	})
	return &fleetv1.BoardResponse{}, err
}
