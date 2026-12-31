package board

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	// maxText caps a message, in bytes.
	maxText = 32 << 10
	// clipText is what lists show of a message, in characters.
	clipText = 2000
	// maxThread caps the text of the messages one read brings: the newest
	// ones are kept.
	maxThread = 1 << 20
	// maxListText caps the texts of one list, in bytes.
	maxListText = 2 << 20
	// maxPlan caps the tasks of one plan.
	maxPlan = 200
	// MaxWait is the longest one request waits; a daemon whose client waits
	// longer asks again.
	MaxWait = 25 * time.Second

	defaultList, maxList = 50, 500
)

const (
	waiting   = fleetv1.BoardTaskState_BOARD_TASK_STATE_WAITING
	ready     = fleetv1.BoardTaskState_BOARD_TASK_STATE_READY
	claimed   = fleetv1.BoardTaskState_BOARD_TASK_STATE_CLAIMED
	blocked   = fleetv1.BoardTaskState_BOARD_TASK_STATE_BLOCKED
	completed = fleetv1.BoardTaskState_BOARD_TASK_STATE_COMPLETED
	failed    = fleetv1.BoardTaskState_BOARD_TASK_STATE_FAILED
	canceled  = fleetv1.BoardTaskState_BOARD_TASK_STATE_CANCELED
)

// StateName is a task state in a word: "ready".
func StateName(s fleetv1.BoardTaskState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "BOARD_TASK_STATE_"))
}

// StateByName is the state called name.
func StateByName(name string) (fleetv1.BoardTaskState, bool) {
	v, ok := fleetv1.BoardTaskState_value["BOARD_TASK_STATE_"+strings.ToUpper(name)]
	return fleetv1.BoardTaskState(v), ok && v != 0
}

// OpenStates are those of a task that is not finished.
var OpenStates = []fleetv1.BoardTaskState{waiting, ready, claimed, blocked}

// open reports whether a task in state s is not finished.
func open(s fleetv1.BoardTaskState) bool { return s >= waiting && s <= blocked }

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)

func checkProject(name string) error {
	switch {
	case name == "":
		return errf(Invalid, "name a project")
	case len(name) > 64 || !projectName.MatchString(name):
		return errf(Invalid, "%q is no project name: use lowercase letters, digits, \".\", \"_\" and \"-\", in parts split by \"/\" (at most 64)", name)
	case strings.Trim(name, "0123456789") == "":
		return errf(Invalid, "a project's name cannot be a number: %q would name a message", name)
	}
	return nil
}

func checkText(text, what string) (string, error) {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return "", errf(Invalid, "%s is empty", what)
	case !utf8.ValidString(text):
		return "", errf(Invalid, "%s is not valid UTF-8", what)
	case len(text) > maxText:
		return "", errf(Invalid, "%s is %d bytes long, at most %d fit: put the rest in a file and name it", what, len(text), maxText)
	}
	return text, nil
}

// Do answers a request of req.Actor.
func (s *Store) Do(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	a := req.GetActor()
	if a.GetMachineId() == "" {
		return nil, errf(Invalid, "the request does not say who asks")
	}
	var (
		resp *fleetv1.BoardResponse
		err  error
	)
	switch op := req.GetOp().(type) {
	case *fleetv1.BoardRequest_Status:
		resp, err = s.statusOp(ctx, op.Status)
	case *fleetv1.BoardRequest_Projects:
		resp, err = s.projects(op.Projects.GetArchived())
	case *fleetv1.BoardRequest_EditProject:
		resp, err = s.editProject(ctx, op.EditProject)
	case *fleetv1.BoardRequest_List:
		resp, err = s.list(a, op.List)
	case *fleetv1.BoardRequest_Read:
		resp, err = s.read(a, op.Read)
	case *fleetv1.BoardRequest_Post:
		resp, err = s.post(ctx, a, op.Post)
	case *fleetv1.BoardRequest_Edit:
		resp, err = s.edit(ctx, a, op.Edit)
	case *fleetv1.BoardRequest_Task:
		resp, err = s.taskOp(ctx, a, op.Task)
	case *fleetv1.BoardRequest_Wait:
		resp, err = s.wait(ctx, a, op.Wait)
	case *fleetv1.BoardRequest_Sync:
		resp, err = s.sync(ctx, a, op.Sync)
	case *fleetv1.BoardRequest_Started:
		resp, err = s.started(ctx, a, op.Started)
	case *fleetv1.BoardRequest_File:
		resp, err = s.fileOp(ctx, a, op.File)
	case *fleetv1.BoardRequest_Progress:
		resp, err = s.progressOp(ctx, a, op.Progress)
	default:
		return nil, errf(Invalid, "this board does not know the request (is its machine's fleet older?)")
	}
	if err != nil {
		return nil, err
	}
	resp.You = a
	return resp, nil
}

// wait bounds a request's timeout_ms.
func waitTime(ms uint32) time.Duration {
	return min(time.Duration(ms)*time.Millisecond, MaxWait)
}

// ---------------------------------------------------------------------------
// Projects

func (s *Store) projects(archived bool) (*fleetv1.BoardResponse, error) {
	list, err := projectsOf(s.db, "", archived)
	return &fleetv1.BoardResponse{Projects: list}, err
}

// projectsOf reads the project name, or all of them for "".
func projectsOf(q querier, name string, archived bool) ([]*fleetv1.BoardProject, error) {
	rows, err := q.Query(`
SELECT p.name, p.about, p.archived, p.created_at,
	(SELECT count(*) FROM messages m JOIN tasks t ON t.id = m.id WHERE m.project = p.name AND t.state IN ('waiting', 'ready', 'claimed', 'blocked')),
	(SELECT count(*) FROM messages m LEFT JOIN tasks t ON t.id = m.id WHERE m.project = p.name AND m.thread = m.id AND t.id IS NULL),
	(SELECT coalesce(max(m.created_at), p.created_at) FROM messages m WHERE m.project = p.name)
FROM projects p WHERE (?1 = '' OR p.name = ?1) AND (?2 OR p.archived = 0) ORDER BY p.name`, name, archived || name != "")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardProject
	for rows.Next() {
		p := &fleetv1.BoardProject{}
		if err := rows.Scan(&p.Name, &p.About, &p.Archived, &p.CreatedAtMs, &p.OpenTasks, &p.Threads, &p.UpdatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) editProject(ctx context.Context, r *fleetv1.EditBoardProjectRequest) (*fleetv1.BoardResponse, error) {
	if err := checkProject(r.GetName()); err != nil {
		return nil, err
	}
	about := strings.TrimSpace(r.GetAbout())
	if utf8.RuneCountInString(about) > 500 || !utf8.ValidString(about) {
		return nil, errf(Invalid, "a project's description is at most 500 characters")
	}
	var out []*fleetv1.BoardProject
	err := s.write(ctx, func(x *tx) error {
		if _, err := x.Exec("INSERT OR IGNORE INTO projects (name, created_at) VALUES (?, ?)", r.GetName(), x.now); err != nil {
			return err
		}
		if r.About != nil {
			if _, err := x.Exec("UPDATE projects SET about = ? WHERE name = ?", about, r.GetName()); err != nil {
				return err
			}
		}
		if r.Archived != nil {
			if _, err := x.Exec("UPDATE projects SET archived = ? WHERE name = ?", r.GetArchived(), r.GetName()); err != nil {
				return err
			}
		}
		var err error
		out, err = projectsOf(x, r.GetName(), true)
		return err
	})
	return &fleetv1.BoardResponse{Projects: out}, err
}

// openProject makes the project name if it is new and brings it back if
// it was archived: something is written in it.
func (x *tx) openProject(name string) error {
	if err := checkProject(name); err != nil {
		return err
	}
	_, err := x.Exec("INSERT INTO projects (name, created_at) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET archived = 0", name, x.now)
	return err
}

// inProject is the SQL condition for messages m in what a request names
// as its project, with its arguments.
func inProject(name string) (string, []any, error) {
	switch {
	case name == "":
		return "m.project IN (SELECT name FROM projects WHERE archived = 0)", nil, nil
	case strings.HasSuffix(name, "/"):
		if err := checkProject(strings.TrimSuffix(name, "/")); err != nil {
			return "", nil, err
		}
		return "m.project IN (SELECT name FROM projects WHERE archived = 0 AND substr(name, 1, ?) = ?)", []any{len(name), name}, nil
	}
	if err := checkProject(name); err != nil {
		return "", nil, err
	}
	return "m.project = ?", []any{name}, nil
}

// ---------------------------------------------------------------------------
// Threads

const threadCols = `m.id, m.project, m.author, m.text, m.created_at, m.edited_at,
	(SELECT count(*) FROM messages r WHERE r.thread = m.id AND r.id <> m.id AND r.kind = 'post'),
	(SELECT max(r.created_at) FROM messages r WHERE r.thread = m.id),
	t.id IS NOT NULL`

// threadsOf reads the threads a query of threadCols finds, their tasks
// with them.
func threadsOf(q querier, query string, args ...any) ([]*fleetv1.BoardThread, error) {
	rows, err := q.Query("SELECT "+threadCols+" FROM messages m LEFT JOIN tasks t ON t.id = m.id WHERE m.thread = m.id AND "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardThread
	var tasks []bool
	for rows.Next() {
		var author string
		var isTask bool
		th := &fleetv1.BoardThread{}
		if err := rows.Scan(&th.Id, &th.Project, &author, &th.Text, &th.CreatedAtMs, &th.EditedAtMs, &th.Replies, &th.UpdatedAtMs, &isTask); err != nil {
			return nil, err
		}
		th.Author = actorOf(author)
		out, tasks = append(out, th), append(tasks, isTask)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // before the next query: there is one connection
	for i, th := range out {
		if !tasks[i] {
			continue
		}
		t, err := taskOf(q, th.Id)
		if err != nil {
			return nil, err
		}
		if th.Task, err = t.proto(q); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// threadOf reads the thread id, without its messages.
func threadOf(q querier, id uint32) (*fleetv1.BoardThread, error) {
	list, err := threadsOf(q, "m.id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errf(NotFound, "no thread #%d on the board", id)
	}
	return list[0], nil
}

// threadID is the thread message id is in.
func threadID(q querier, id uint32) (uint32, error) {
	var th uint32
	err := q.QueryRow("SELECT thread FROM messages WHERE id = ?", id).Scan(&th)
	return th, notFound(err, errf(NotFound, "no message #%d on the board", id))
}

// messagesOf reads messages m, oldest first.
func messagesOf(q querier, where string, args ...any) ([]*fleetv1.BoardMessage, error) {
	rows, err := q.Query("SELECT m.id, m.thread, m.project, m.kind, m.author, m.text, m.created_at, m.edited_at FROM messages m WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardMessage
	for rows.Next() {
		var author string
		m := &fleetv1.BoardMessage{}
		if err := rows.Scan(&m.Id, &m.Thread, &m.Project, &m.Kind, &author, &m.Text, &m.CreatedAtMs, &m.EditedAtMs); err != nil {
			return nil, err
		}
		m.Author = actorOf(author)
		out = append(out, m)
	}
	return out, rows.Err()
}

// clip cuts th's text for a list.
func clip(th *fleetv1.BoardThread) {
	if utf8.RuneCountInString(th.Text) > clipText {
		th.Text, th.Clipped = string([]rune(th.Text)[:clipText]), true
	}
}

func (s *Store) list(a *fleetv1.BoardActor, r *fleetv1.ListBoardThreadsRequest) (*fleetv1.BoardResponse, error) {
	where, args, err := inProject(r.GetProject())
	if err != nil {
		return nil, err
	}
	order := "ORDER BY (SELECT max(r.id) FROM messages r WHERE r.thread = m.id) DESC"
	if r.GetKind() == fleetv1.ListBoardThreadsRequest_KIND_THREADS {
		where += " AND t.id IS NULL"
	}
	if r.GetKind() == fleetv1.ListBoardThreadsRequest_KIND_TASKS || len(r.GetStates()) > 0 {
		where += " AND t.id IS NOT NULL"
		order = "ORDER BY m.id"
	}
	if states := r.GetStates(); len(states) > 0 {
		done := true
		marks := make([]string, len(states))
		for i, st := range states {
			marks[i], args = "?", append(args, StateName(st))
			done = done && !open(st)
		}
		where += " AND t.state IN (" + strings.Join(marks, ", ") + ")"
		if done {
			order = "ORDER BY t.done_at DESC, m.id DESC"
		}
	}
	if text := strings.TrimSpace(r.GetText()); text != "" {
		where += " AND EXISTS (SELECT 1 FROM messages r WHERE r.thread = m.id AND instr(lower(r.text), lower(?)) > 0)"
		args = append(args, text)
	}
	limit := int(r.GetLimit())
	if limit == 0 {
		limit = defaultList
	}
	limit = min(limit, maxList)
	var who func(*fleetv1.BoardTask) bool
	if r.GetFor() != "" {
		if who, err = s.taskFilter(r.GetFor(), a); err != nil {
			return nil, err
		}
		// Filtered below, so the database cannot count.
		where += " AND t.id IS NOT NULL " + order
	} else {
		where += " " + order + " LIMIT ?"
		args = append(args, limit+1)
	}
	list, err := threadsOf(s.db, where, args...)
	if err != nil {
		return nil, err
	}
	if who != nil {
		kept := list[:0]
		for _, th := range list {
			if who(th.GetTask()) {
				kept = append(kept, th)
			}
		}
		list = kept
	}
	resp := &fleetv1.BoardResponse{Threads: list}
	if len(list) > limit {
		resp.Threads, resp.More = list[:limit], true
	}
	size := 0
	for i, th := range resp.Threads {
		clip(th)
		if size += len(th.Text) + len(th.GetTask().GetDetail()); size > maxListText {
			resp.Threads, resp.More = resp.Threads[:i], true
			break
		}
	}
	return resp, nil
}

// thread is the thread of message id with the messages after after, cut
// to its newest ones if they are too much.
func (s *Store) thread(q querier, id, after uint32) (*fleetv1.BoardThread, error) {
	tid, err := threadID(q, id)
	if err != nil {
		return nil, err
	}
	th, err := threadOf(q, tid)
	if err != nil {
		return nil, err
	}
	if th.Messages, err = messagesOf(q, "m.thread = ? AND m.id > ? ORDER BY m.id", tid, max(tid, after)); err != nil {
		return nil, err
	}
	size := 0
	for i := len(th.Messages) - 1; i >= 0; i-- {
		if size += len(th.Messages[i].Text) + 200; size > maxThread {
			th.Messages, th.Earlier = th.Messages[i+1:], true
			break
		}
	}
	if th.Files, err = filesFor(q, th); err != nil {
		return nil, err
	}
	return th, nil
}

func (s *Store) read(a *fleetv1.BoardActor, r *fleetv1.ReadBoardThreadRequest) (*fleetv1.BoardResponse, error) {
	th, err := s.thread(s.db, r.GetId(), r.GetAfter())
	if err != nil {
		return nil, err
	}
	s.hasRead(a, th)
	return &fleetv1.BoardResponse{Threads: []*fleetv1.BoardThread{th}}, nil
}

// hasRead notes that a, if it holds the task th, has seen its messages:
// completing it asks for the ones it has not.
func (s *Store) hasRead(a *fleetv1.BoardActor, th *fleetv1.BoardThread) {
	if n := len(th.GetMessages()); n > 0 && a.GetAgentId() != "" && same(th.GetTask().GetHolder(), a) {
		_, _ = s.db.Exec("UPDATE tasks SET holder_read = max(holder_read, ?) WHERE id = ?", th.Messages[n-1].Id, th.Id)
	}
}

// same reports whether a and b are the same agent, or the same person.
func same(a, b *fleetv1.BoardActor) bool {
	if a == nil || b == nil || a.GetMachineId() != b.GetMachineId() {
		return false
	}
	if a.GetAgentId() != "" || b.GetAgentId() != "" {
		return a.GetAgentId() == b.GetAgentId()
	}
	return a.GetName() == b.GetName()
}

func person(a *fleetv1.BoardActor) bool { return a.GetAgentId() == "" }

// brief is a as the board keeps an author: without where it runs.
func brief(a *fleetv1.BoardActor) *fleetv1.BoardActor {
	return &fleetv1.BoardActor{AgentId: a.GetAgentId(), Name: a.GetName(), MachineId: a.GetMachineId(), Machine: a.GetMachine(), Adapter: a.GetAdapter()}
}

// add writes a message by a, a new thread for thread 0, and returns its
// id.
func (x *tx) add(a *fleetv1.BoardActor, project string, thread uint32, kind, text string) (uint32, error) {
	var id uint32
	err := x.QueryRow(`INSERT INTO messages (thread, project, kind, author, author_agent, text, created_at) VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		thread, project, kind, marshal(brief(a)), a.GetAgentId(), text, x.now).Scan(&id)
	if err == nil && thread == 0 {
		_, err = x.Exec("UPDATE messages SET thread = id WHERE id = ?", id)
	}
	return id, err
}

func (s *Store) post(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.PostBoardRequest) (*fleetv1.BoardResponse, error) {
	resp := &fleetv1.BoardResponse{}
	err := s.write(ctx, func(x *tx) error {
		var ids []uint32
		var last uint32
		switch {
		case len(r.GetPlan()) > 0:
			if len(r.GetFiles()) > 0 {
				return errf(Invalid, "files go with one thread, not a plan: add them to the project or a task")
			}
			var err error
			if ids, err = x.plan(a, r.GetProject(), r.GetPlan()); err != nil {
				return err
			}
		case r.GetThread() != 0:
			tid, err := threadID(x, r.GetThread())
			if err != nil {
				return err
			}
			th, err := threadOf(x, tid)
			if err != nil {
				return err
			}
			ids = []uint32{tid}
			if err := x.openProject(th.GetProject()); err != nil {
				return err
			}
			if r.GetTask() != nil {
				if th.GetTask() != nil {
					return errf(Invalid, "#%d is a task already", tid)
				}
				if _, err := x.add(a, th.GetProject(), tid, "task", ""); err != nil {
					return err
				}
				if err := x.newTask(a, tid, r.GetTask(), nil); err != nil {
					return err
				}
				if strings.TrimSpace(r.GetText()) == "" {
					if err := x.attachNote(a, th.GetProject(), tid, r.GetFiles()); err != nil {
						return err
					}
					break
				}
			}
			text, err := checkText(r.GetText(), "the message")
			if err != nil {
				return err
			}
			if last, err = x.add(a, th.GetProject(), tid, "post", text); err != nil {
				return err
			}
			if err := x.attachNote(a, th.GetProject(), tid, r.GetFiles()); err != nil {
				return err
			}
			if err := x.tellReply(a, th, last, text); err != nil {
				return err
			}
		default:
			text, err := checkText(r.GetText(), "the message")
			if err != nil {
				return err
			}
			if err := x.openProject(r.GetProject()); err != nil {
				return err
			}
			id, err := x.add(a, r.GetProject(), 0, "post", text)
			if err != nil {
				return err
			}
			ids = []uint32{id}
			if err := x.attachNote(a, r.GetProject(), id, r.GetFiles()); err != nil {
				return err
			}
			if r.GetTask() != nil {
				if err := x.newTask(a, id, r.GetTask(), nil); err != nil {
					return err
				}
			}
			th, err := threadOf(x, id)
			if err != nil {
				return err
			}
			if err := x.tellMentions(a, th, id, text, nil); err != nil {
				return err
			}
		}
		for _, id := range ids {
			th, err := threadOf(x, id)
			if err != nil {
				return err
			}
			if last != 0 {
				if th.Messages, err = messagesOf(x, "m.id = ?", last); err != nil {
					return err
				}
			}
			resp.Threads = append(resp.Threads, th)
		}
		return nil
	})
	return resp, err
}

func (s *Store) edit(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.EditBoardMessageRequest) (*fleetv1.BoardResponse, error) {
	text, err := checkText(r.GetText(), "the message")
	if err != nil {
		return nil, err
	}
	resp := &fleetv1.BoardResponse{}
	err = s.write(ctx, func(x *tx) error {
		list, err := messagesOf(x, "m.id = ?", r.GetId())
		if err != nil {
			return err
		}
		switch {
		case len(list) == 0:
			return errf(NotFound, "no message #%d on the board", r.GetId())
		case list[0].Kind != "post":
			return errf(Invalid, "#%d says what happened to a task: it cannot be edited", r.GetId())
		case !person(a) && !same(list[0].Author, a):
			return errf(Denied, "#%d is %s's: write a reply instead", r.GetId(), ActorName(list[0].Author))
		}
		if _, err := x.Exec("UPDATE messages SET text = ?, edited_at = ? WHERE id = ?", text, x.now, r.GetId()); err != nil {
			return err
		}
		th, err := threadOf(x, list[0].Thread)
		if err != nil {
			return err
		}
		resp.Threads = []*fleetv1.BoardThread{th}
		if t := th.GetTask(); t != nil && th.Id == r.GetId() && open(t.GetState()) {
			return x.tell(a, t.GetHolder(), th, "The text of "+taskRef(th)+", which you work on, was changed by "+ActorName(a)+". It is now:\n\n"+text)
		}
		return nil
	})
	return resp, err
}

func (s *Store) wait(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.WaitBoardRequest) (*fleetv1.BoardResponse, error) {
	where, args := "1", []any(nil)
	if r.GetThread() != 0 {
		tid, err := threadID(s.db, r.GetThread())
		if err != nil {
			return nil, err
		}
		where, args = "m.thread = ?", []any{tid}
	} else {
		var err error
		if where, args, err = inProject(r.GetProject()); err != nil {
			return nil, err
		}
	}
	if !person(a) && !r.GetOwn() {
		where += " AND m.author_agent <> ?"
		args = append(args, a.GetAgentId())
	}
	after := r.GetAfter()
	resp := &fleetv1.BoardResponse{}
	if after == 0 {
		var err error
		if after, err = last(s.db); err != nil {
			return nil, err
		}
	}
	args = append(args, after)
	err := s.waitFor(ctx, waitTime(r.GetTimeoutMs()), func() (bool, error) {
		var err error
		resp.Messages, err = messagesOf(s.db, where+" AND m.id > ? ORDER BY m.id LIMIT 200", args...)
		return len(resp.Messages) > 0, err
	})
	if err != nil {
		return nil, err
	}
	// The cursor to go on from when nothing came: what came in between was
	// the asker's own, or elsewhere.
	if len(resp.Messages) == 0 {
		resp.Status = &fleetv1.BoardStatus{Last: after}
	}
	for _, m := range resp.Messages {
		if !person(a) {
			_, _ = s.db.Exec("UPDATE tasks SET holder_read = max(holder_read, ?1) WHERE id = ?2 AND json_extract(nullif(holder, ''), '$.agentId') = ?3", m.Id, m.Thread, a.GetAgentId())
		}
	}
	return resp, nil
}

// last is the newest message's id.
func last(q querier) (uint32, error) {
	var id uint32
	err := q.QueryRow("SELECT coalesce(max(id), 0) FROM messages").Scan(&id)
	return id, err
}

// ---------------------------------------------------------------------------
// Status

func (s *Store) statusOp(ctx context.Context, r *fleetv1.BoardStatusRequest) (*fleetv1.BoardResponse, error) {
	if r.GetAfterRev() != 0 {
		if err := s.waitFor(ctx, waitTime(r.GetTimeoutMs()), func() (bool, error) { return s.revision() > r.GetAfterRev(), nil }); err != nil {
			return nil, err
		}
	}
	st, err := s.status()
	if err != nil {
		return nil, err
	}
	st.Machines = s.places()
	return &fleetv1.BoardResponse{Status: st}, nil
}

func (s *Store) revision() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rev
}

func (s *Store) status() (*fleetv1.BoardStatus, error) {
	// Read before the counts: a change in between shows with the next one.
	st := &fleetv1.BoardStatus{Rev: s.revision(), Tasks: map[string]uint32{}}
	var err error
	if st.Last, err = last(s.db); err != nil {
		return nil, err
	}
	if err := s.count(st.Tasks); err != nil {
		return nil, err
	}
	if st.Tasks[StateName(blocked)] > 0 {
		if st.Blocked, err = threadsOf(s.db, "t.state = 'blocked' AND m.project IN (SELECT name FROM projects WHERE archived = 0) ORDER BY m.id DESC LIMIT 20"); err != nil {
			return nil, err
		}
		for _, th := range st.Blocked {
			th.Text = Title(th.Text)
		}
	}
	if err := s.db.QueryRow("SELECT count(*) FROM progress").Scan(&st.Progress); err != nil {
		return nil, err
	}
	st.Coordinators, err = s.coordinators()
	return st, err
}

// coordinating is how long an agent counts as a coordinator after the last
// task it made for others was finished.
const coordinating = 24 * time.Hour

// coordinators are the agents that made tasks others do: not those they
// hold, or kept for, themselves.
func (s *Store) coordinators() ([]*fleetv1.BoardCoordinator, error) {
	rows, err := s.db.Query(`
SELECT m.author_agent, coalesce(json_extract(m.author, '$.machineId'), '') AS machine,
	sum(t.state IN ('waiting', 'ready', 'claimed', 'blocked')) AS open,
	sum(t.state NOT IN ('waiting', 'ready', 'claimed', 'blocked')) AS finished
FROM tasks t JOIN messages m ON m.id = t.id JOIN projects p ON p.name = m.project
WHERE p.archived = 0 AND m.author_agent <> ''
	AND (t.state IN ('waiting', 'ready', 'claimed', 'blocked') OR t.done_at > ?)
	AND coalesce(json_extract(nullif(t.holder, ''), '$.agentId'), json_extract(nullif(t.assignee, ''), '$.agentId'), '') <> m.author_agent
GROUP BY m.author_agent, machine ORDER BY open DESC, finished DESC, m.author_agent`, s.now().Add(-coordinating).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardCoordinator
	for rows.Next() {
		c := &fleetv1.BoardCoordinator{}
		if err := rows.Scan(&c.AgentId, &c.MachineId, &c.Open, &c.Finished); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) count(into map[string]uint32) error {
	rows, err := s.db.Query("SELECT t.state, count(*) FROM tasks t JOIN messages m ON m.id = t.id JOIN projects p ON p.name = m.project WHERE p.archived = 0 GROUP BY t.state")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n uint32
		if err := rows.Scan(&state, &n); err != nil {
			return err
		}
		into[state] = n
	}
	return rows.Err()
}

// ---------------------------------------------------------------------------
// Names

// Title is the first line of a message, what it is called in lists.
func Title(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.TrimSpace(strings.TrimLeft(line, "# "))
	if r := []rune(line); len(r) > 120 {
		line = string(r[:119]) + "…"
	}
	return line
}

// ActorName names a with its machine: "claude-api-1@zerox".
func ActorName(a *fleetv1.BoardActor) string {
	switch {
	case a == nil:
		return "nobody"
	case a.GetMachine() == "":
		return a.GetName()
	}
	return a.GetName() + "@" + a.GetMachine()
}

// TargetName names where a task goes: "zerox:api/web" or "claude-1@s3".
func TargetName(t *fleetv1.BoardTarget) string {
	switch {
	case t == nil:
		return "anyone"
	case t.GetAgent() != "":
		return t.GetAgent() + "@" + t.GetMachine()
	case t.GetPath() == "" || t.GetPath() == ".":
		return t.GetMachine() + ":" + t.GetRoot()
	}
	return t.GetMachine() + ":" + t.GetRoot() + "/" + t.GetPath()
}

// taskRef names a thread in a message about it.
func taskRef(th *fleetv1.BoardThread) string {
	what := "thread"
	if th.GetTask() != nil {
		what = "task"
	}
	return fmt.Sprintf("%s #%d (%s, %q)", what, th.GetId(), th.GetProject(), Title(th.GetText()))
}
