package board

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// bench is a board with two machines, zerox (it keeps it) and s3.
type bench struct {
	*testing.T
	s   *Store
	now time.Time
}

var (
	flo   = &fleetv1.BoardActor{Name: "flo", MachineId: "aaaa1111", Machine: "zerox.lan"}
	api   = &fleetv1.BoardActor{AgentId: "a1", Name: "claude-api-1", MachineId: "aaaa1111", Machine: "zerox.lan", Root: "api", Folder: "/src/api", Adapter: "claude"}
	web   = &fleetv1.BoardActor{AgentId: "w1", Name: "claude-web-1", MachineId: "aaaa1111", Machine: "zerox.lan", Root: "web", Folder: "/src/web", Adapter: "claude", Depth: 1}
	other = &fleetv1.BoardActor{AgentId: "o1", Name: "codex-1", MachineId: "bbbb2222", Machine: "s3", Root: "api", Folder: "/data/api", Adapter: "codex"}
)

func newBench(t *testing.T) *bench {
	t.Helper()
	b := &bench{T: t, now: time.Now()}
	s, err := Open(filepath.Join(t.TempDir(), "board.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.now = func() time.Time { return b.now }
	b.s = s
	b.sync(zerox(api, web))
	b.sync(s3(other))
	return b
}

func zerox(agents ...*fleetv1.BoardActor) *fleetv1.BoardMachine {
	return &fleetv1.BoardMachine{Id: "aaaa1111", Name: "zerox.lan", Agents: agents,
		Roots: []*fleetv1.Root{{Name: "api", Path: "/src/api"}, {Name: "web", Path: "/src/web"}}}
}

func s3(agents ...*fleetv1.BoardActor) *fleetv1.BoardMachine {
	return &fleetv1.BoardMachine{Id: "bbbb2222", Name: "s3", Agents: agents,
		Roots: []*fleetv1.Root{{Name: "api", Path: "/data/api"}, {Name: "data", Path: "/data"}}}
}

func (b *bench) do(a *fleetv1.BoardActor, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	req.Actor = a
	return b.s.Do(context.Background(), req)
}

func (b *bench) must(a *fleetv1.BoardActor, req *fleetv1.BoardRequest) *fleetv1.BoardResponse {
	b.Helper()
	resp, err := b.do(a, req)
	if err != nil {
		b.Fatal(err)
	}
	return resp
}

// sync syncs m and returns its work, told as received.
func (b *bench) sync(m *fleetv1.BoardMachine) *fleetv1.BoardWork {
	b.Helper()
	a := &fleetv1.BoardActor{Name: "daemon", MachineId: m.Id, Machine: m.Name}
	w := b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Sync{Sync: &fleetv1.SyncBoardRequest{Machine: m}}}).GetWork()
	var told []uint32
	for _, n := range w.GetNews() {
		told = append(told, n.Id)
	}
	if told != nil {
		b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Sync{Sync: &fleetv1.SyncBoardRequest{Machine: m, Told: told}}})
	}
	return w
}

func postReq(project, text string, task *fleetv1.BoardTaskSpec) *fleetv1.BoardRequest {
	return &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: &fleetv1.PostBoardRequest{Project: project, Text: text, Task: task}}}
}

// task makes a task and returns its id.
func (b *bench) task(a *fleetv1.BoardActor, text string, needs ...string) uint32 {
	b.Helper()
	return b.must(a, postReq("api", text, &fleetv1.BoardTaskSpec{Needs: needs})).Threads[0].Id
}

func (b *bench) reply(a *fleetv1.BoardActor, id uint32, text string) {
	b.Helper()
	b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: &fleetv1.PostBoardRequest{Thread: id, Text: text}}})
}

func actReq(id uint32, action fleetv1.BoardAction, text string) *fleetv1.BoardRequest {
	return &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Task{Task: &fleetv1.BoardTaskRequest{Id: id, Action: action, Text: text}}}
}

func assignReq(id uint32, to string, start *fleetv1.BoardStart) *fleetv1.BoardRequest {
	r := actReq(id, assign, "")
	r.GetTask().Assign, r.GetTask().Start = to, start
	return r
}

const (
	claim    = fleetv1.BoardAction_BOARD_ACTION_CLAIM
	release  = fleetv1.BoardAction_BOARD_ACTION_RELEASE
	complete = fleetv1.BoardAction_BOARD_ACTION_COMPLETE
	fail     = fleetv1.BoardAction_BOARD_ACTION_FAIL
	block    = fleetv1.BoardAction_BOARD_ACTION_BLOCK
	unblock  = fleetv1.BoardAction_BOARD_ACTION_UNBLOCK
	reopen   = fleetv1.BoardAction_BOARD_ACTION_REOPEN
	cancel   = fleetv1.BoardAction_BOARD_ACTION_CANCEL
	assign   = fleetv1.BoardAction_BOARD_ACTION_ASSIGN
	needs    = fleetv1.BoardAction_BOARD_ACTION_NEEDS
)

func (b *bench) act(a *fleetv1.BoardActor, id uint32, action fleetv1.BoardAction, text string) *fleetv1.BoardTask {
	b.Helper()
	return b.must(a, actReq(id, action, text)).Threads[0].Task
}

// refused checks that req fails with kind and a text that contains say.
func (b *bench) refused(a *fleetv1.BoardActor, req *fleetv1.BoardRequest, kind Kind, say string) {
	b.Helper()
	_, err := b.do(a, req)
	var e *Error
	if !errors.As(err, &e) || e.Kind != kind || !strings.Contains(e.Msg, say) {
		b.Fatalf("got %v (%T), want kind %d with %q", err, err, kind, say)
	}
}

func (b *bench) get(id uint32) *fleetv1.BoardThread {
	b.Helper()
	return b.must(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Read{Read: &fleetv1.ReadBoardThreadRequest{Id: id}}}).Threads[0]
}

func (b *bench) state(id uint32, want fleetv1.BoardTaskState) *fleetv1.BoardTask {
	b.Helper()
	t := b.get(id).Task
	if t.State != want {
		b.Fatalf("#%d is %s, want %s", id, StateName(t.State), StateName(want))
	}
	return t
}

func (b *bench) kinds(id uint32) string {
	var out []string
	for _, m := range b.get(id).Messages {
		out = append(out, m.Kind)
	}
	return strings.Join(out, " ")
}

func TestTaskLife(t *testing.T) {
	b := newBench(t)
	id := b.task(flo, "Fix the login\n\nIt fails with a 500.")
	b.state(id, ready)
	b.refused(api, actReq(id, block, "?"), Invalid, "claim it first")
	if got := b.act(api, id, claim, ""); got.State != claimed || got.Holder.GetName() != api.Name {
		t.Fatalf("claimed: %v", got)
	}
	b.act(api, id, claim, "") // again: nothing happens
	b.refused(api, actReq(id+1, complete, ""), Invalid, "did you mean 1?")
	b.refused(web, actReq(id, claim, ""), Denied, "held by claude-api-1@zerox.lan")
	b.refused(web, actReq(id, complete, "done"), Denied, "held by")
	b.refused(api, actReq(id, fail, ""), Invalid, "why it failed")

	b.act(api, id, block, "Which database?")
	b.refused(api, actReq(id, claim, ""), Invalid, "Which database?")
	if got := b.act(web, id, unblock, "The new one"); got.State != claimed || got.Holder.GetAgentId() != "a1" || got.Detail != "" {
		t.Fatalf("unblocked: %v", got)
	}
	got := b.act(api, id, complete, "Fixed in 1234")
	if got.State != completed || got.Detail != "Fixed in 1234" || got.DoneAtMs == 0 || got.Holder.GetAgentId() != "a1" {
		t.Fatalf("completed: %v", got)
	}
	b.refused(api, actReq(id, complete, ""), Invalid, "completed already")
	b.refused(api, actReq(id, claim, ""), Invalid, "reopen")
	if got := b.act(web, id, reopen, "Still broken"); got.State != ready || got.Holder != nil || got.Detail != "" {
		t.Fatalf("reopened: %v", got)
	}
	// Completing what is free claims it on the way.
	b.act(web, id, complete, "")
	if k := b.kinds(id); k != "claimed blocked unblocked completed reopened claimed completed" {
		t.Fatalf("history: %s", k)
	}
	b.act(flo, id, reopen, "")
	b.act(flo, id, cancel, "not worth it")
	b.state(id, canceled)
}

func TestReleaseAndTakeBack(t *testing.T) {
	b := newBench(t)
	id := b.task(web, "one")
	b.refused(api, actReq(id, release, ""), Invalid, "nobody holds")
	b.act(api, id, claim, "")
	b.refused(other, actReq(id, release, ""), Denied, "held by")
	b.act(web, id, release, "I do it myself") // its creator may
	b.state(id, ready)
	w := b.sync(zerox(api, web))
	if len(w.News) != 1 || w.News[0].AgentId != "a1" || !strings.Contains(w.News[0].Text, "took task #") || !strings.Contains(w.News[0].Text, "I do it myself") {
		t.Fatalf("news: %v", w.News)
	}
}

func TestNeeds(t *testing.T) {
	b := newBench(t)
	one := b.task(flo, "one")
	two := b.task(flo, "two", "#1")
	three := b.task(flo, "three", "1", "2")
	if got := b.state(three, waiting); !slices.Equal(got.OpenNeeds, []uint32{one, two}) {
		t.Fatalf("waits for %v", got.OpenNeeds)
	}
	b.refused(api, actReq(two, claim, ""), Invalid, "waits for #1")
	r := actReq(one, needs, "")
	r.GetTask().Needs = []uint32{three}
	b.refused(flo, r, Invalid, "wait for itself")
	b.act(api, one, fail, "no") // only completing counts
	b.state(two, waiting)
	b.act(api, one, reopen, "")
	b.act(api, one, complete, "")
	b.state(two, ready)
	b.state(three, waiting)
	b.act(flo, one, reopen, "") // taken back
	b.state(two, waiting)
	r = actReq(two, needs, "")
	b.must(flo, r)
	b.state(two, ready)
	b.act(web, two, complete, "")
	b.state(three, waiting)
	b.act(web, one, complete, "")
	b.state(three, ready)
	b.refused(flo, postReq("api", "x", &fleetv1.BoardTaskSpec{Needs: []string{"99"}}), NotFound, "no task")
}

func TestPlan(t *testing.T) {
	b := newBench(t)
	req := &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: &fleetv1.PostBoardRequest{Project: "shop/checkout", Plan: []*fleetv1.BoardTaskSpec{
		{Key: "test", Text: "Test it", Needs: []string{"fix"}},
		{Key: "fix", Text: "Fix it", Assign: "s3:api"},
	}}}}
	got := b.must(api, req).Threads
	if len(got) != 2 || got[0].Task.State != waiting || got[1].Task.State != ready || got[0].Task.Needs[0] != got[1].Id {
		t.Fatalf("plan: %v", got)
	}
	req.GetPost().Plan[1].Needs = []string{"test"}
	b.refused(api, req, Invalid, "wait for itself")
	// All or nothing.
	if list := b.must(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_List{List: &fleetv1.ListBoardThreadsRequest{Project: "shop/"}}}).Threads; len(list) != 2 {
		t.Fatalf("%d threads after a plan that failed", len(list))
	}
}

func TestClaimNext(t *testing.T) {
	b := newBench(t)
	next := func(project string) *fleetv1.BoardRequest {
		return &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Task{Task: &fleetv1.BoardTaskRequest{Action: claim, Project: project}}}
	}
	b.refused(api, next(""), NotFound, "no task is ready")
	first := b.must(flo, postReq("api", "kept for web", &fleetv1.BoardTaskSpec{Assign: "claude-web-1"})).Threads[0].Id
	second := b.task(flo, "for anyone")
	if got := b.must(api, next("api")).Threads[0].Id; got != second {
		t.Fatalf("api got #%d", got)
	}
	b.refused(api, next("web"), NotFound, "in web")
	b.refused(api, actReq(first, claim, ""), Denied, "kept for claude-web-1@zerox.lan")
	if got := b.must(web, next("")).Threads[0].Id; got != first {
		t.Fatalf("web got #%d", got)
	}

	// One who waits gets the next one.
	done := make(chan uint32, 1)
	go func() {
		r := next("")
		r.GetTask().TimeoutMs = 10_000
		resp, err := b.do(other, r)
		if err != nil {
			t.Error(err)
			done <- 0
			return
		}
		done <- resp.Threads[0].Id
	}()
	time.Sleep(50 * time.Millisecond)
	third := b.task(flo, "later")
	if got := <-done; got != third {
		t.Fatalf("the one who waited got #%d", got)
	}
}

func TestCompleteAsksForUnreadNews(t *testing.T) {
	b := newBench(t)
	id := b.task(flo, "one")
	b.reply(flo, id, "before the claim")
	b.act(api, id, claim, "") // shows the thread
	b.reply(api, id, "my own note")
	b.reply(flo, id, "also do the docs")
	b.refused(api, actReq(id, complete, "done"), Invalid, "also do the docs")
	b.state(id, claimed)
	b.act(api, id, complete, "done, with docs")
}

func TestNews(t *testing.T) {
	b := newBench(t)
	id := b.task(web, "one")
	b.act(other, id, claim, "")
	b.reply(flo, id, "How far are you?")
	w := b.sync(s3(other))
	if len(w.News) != 1 || w.News[0].AgentId != "o1" || w.News[0].Thread != id || !strings.Contains(w.News[0].Text, "How far are you?") {
		t.Fatalf("holder's news: %v", w.News)
	}
	b.reply(other, id, "half way, @claude-api-1 knows more. mail me@example.com")
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || w.News[0].AgentId != "a1" || !strings.Contains(w.News[0].Text, "names you") {
		t.Fatalf("mention: %v", w.News)
	}
	b.act(other, id, block, "Which key?")
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || w.News[0].AgentId != "w1" || !strings.Contains(w.News[0].Text, "Which key?") {
		t.Fatalf("creator's news of a block: %v", w.News)
	}
	b.act(web, id, unblock, "The blue one")
	if w := b.sync(s3(other)); len(w.News) != 1 || !strings.Contains(w.News[0].Text, "The blue one") {
		t.Fatalf("holder's news of the answer: %v", w.News)
	}
	b.act(other, id, complete, "Done")
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || w.News[0].AgentId != "w1" || !strings.Contains(w.News[0].Text, "was completed by codex-1@s3") {
		t.Fatalf("creator's news: %v", w.News)
	}
	// Not acknowledged: given again, a while later.
	b.reply(flo, id, "thanks")
	a := &fleetv1.BoardActor{Name: "daemon", MachineId: "bbbb2222"}
	req := &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Sync{Sync: &fleetv1.SyncBoardRequest{Machine: s3(other)}}}
	if w := b.must(a, req).Work; len(w.News) != 1 {
		t.Fatalf("news: %v", w.News)
	}
	if w := b.must(a, req).Work; len(w.News) != 0 {
		t.Fatalf("given twice at once: %v", w.News)
	}
	b.now = b.now.Add(6 * time.Minute)
	if w := b.sync(s3(other)); len(w.News) != 1 {
		t.Fatalf("lost: %v", w.News)
	}
	if w := b.sync(s3(other)); len(w.News) != 0 {
		t.Fatalf("not dropped once told: %v", w.News)
	}
}

func TestSessionEnds(t *testing.T) {
	b := newBench(t)
	id := b.task(web, "one")
	b.act(other, id, claim, "")
	b.sync(s3()) // too early to say: the claim is new
	b.state(id, claimed)
	b.now = b.now.Add(5 * time.Minute)
	b.sync(s3(other))
	b.state(id, claimed)
	b.sync(s3())
	b.state(id, ready)
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || !strings.Contains(w.News[0].Text, "no longer works on") {
		t.Fatalf("news: %v", w.News)
	}
	// A person's claim stays.
	b.act(flo, id, claim, "")
	b.now = b.now.Add(24 * time.Hour)
	b.sync(zerox())
	if err := b.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.state(id, claimed)
}

func TestMachineLost(t *testing.T) {
	b := newBench(t)
	id := b.task(web, "one")
	b.act(other, id, claim, "")
	b.now = b.now.Add(20 * time.Minute)
	if err := b.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.state(id, claimed)
	b.now = b.now.Add(20 * time.Minute)
	if err := b.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.state(id, ready)
}

func TestTargets(t *testing.T) {
	b := newBench(t)
	for _, c := range []struct{ ref, want string }{
		{"s3:api", "s3:api"},
		{"S3:data/x/y", "s3:data/x/y"},
		{"bbbb:/data/api/cmd", "s3:api/cmd"}, // the innermost root
		{"zerox:web", "zerox.lan:web"},
		{":/src/web", "zerox.lan:web"},
		{":api", "zerox.lan:api"},
		{"claude-web-1", "claude-web-1@zerox.lan"},
		{"codex-1", "codex-1@s3"},
		{"codex-1@s3", "codex-1@s3"},
		{"api", "zerox.lan:api"}, // here before elsewhere
		{"data", "s3:data"},
		{"me", "claude-api-1@zerox.lan"},
		{"", "anyone"},
	} {
		got, err := b.s.target(c.ref, api)
		if err != nil || TargetName(got) != c.want {
			t.Errorf("%q: %s, %v; want %s", c.ref, TargetName(got), err, c.want)
		}
	}
	if got, _ := b.s.target("s3:data/x/y", api); got.Folder != "/data/x/y" {
		t.Errorf("folder %q", got.Folder)
	}
	if got, _ := b.s.target("s3:data/../../etc", api); got.Folder != "/data/etc" {
		t.Errorf("left the root: %q", got.Folder)
	}
	for _, ref := range []string{"nowhere:api", "s3:web", "s3:/etc", "nobody", "claude-web-1@s3"} {
		if got, err := b.s.target(ref, api); err == nil {
			t.Errorf("%q: %v", ref, got)
		}
	}
}

func TestStartForRoot(t *testing.T) {
	b := newBench(t)
	first := b.task(flo, "first")
	id := b.must(web, postReq("api", "Move the data", &fleetv1.BoardTaskSpec{Assign: "s3:data", Needs: []string{"1"}, Start: &fleetv1.BoardStart{Model: "opus"}})).Threads[0].Id
	if w := b.sync(s3(other)); len(w.Starts) != 0 {
		t.Fatal("started before it was ready")
	}
	b.act(api, first, complete, "")
	b.refused(other, actReq(id, claim, ""), Denied, "kept for s3:data")
	b.reply(flo, id, "mind the backup")
	w := b.sync(s3(other))
	if len(w.Starts) != 1 || w.Starts[0].Id != id || w.Starts[0].Task.Start.Adapter != "claude" || w.Starts[0].Task.Start.Model != "opus" || len(w.Starts[0].Messages) == 0 {
		t.Fatalf("starts: %v", w.Starts)
	}
	if w := b.sync(s3(other)); len(w.Starts) != 0 {
		t.Fatal("handed out twice")
	}
	b.refused(flo, actReq(id, claim, ""), Denied, "starts an agent")
	b.now = b.now.Add(6 * time.Minute)
	if w := b.sync(s3(other)); len(w.Starts) != 1 {
		t.Fatal("not handed out again after a while")
	}
	a := &fleetv1.BoardActor{Name: "daemon", MachineId: "bbbb2222", Machine: "s3"}
	fresh := &fleetv1.BoardActor{AgentId: "n1", Name: "task-2", MachineId: "bbbb2222", Machine: "s3"}
	report := func(r *fleetv1.BoardStartedRequest) {
		b.Helper()
		b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Started{Started: r}})
	}
	report(&fleetv1.BoardStartedRequest{Id: id, Agent: fresh})
	if got := b.state(id, claimed); got.Holder.GetAgentId() != "n1" {
		t.Fatalf("holder %v", got.Holder)
	}
	b.act(fresh, id, complete, "moved") // what it was started with is read

	// A start that fails is told, and shown.
	b.act(web, id, reopen, "")
	if w := b.sync(s3(other, fresh)); len(w.Starts) != 1 {
		t.Fatal("not started again once reopened")
	}
	b.sync(zerox(api, web))
	report(&fleetv1.BoardStartedRequest{Id: id, Error: "no claude there"})
	if got := b.state(id, ready); got.StartDetail != "no claude there" {
		t.Fatalf("detail %q", got.StartDetail)
	}
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || !strings.Contains(w.News[0].Text, "no claude there") {
		t.Fatalf("news: %v", w.News)
	}
	if w := b.sync(s3(other)); len(w.Starts) != 0 {
		t.Fatal("tried again by itself")
	}
}

func TestStartLimitAndHold(t *testing.T) {
	b := newBench(t)
	var ids []uint32
	for range 3 {
		ids = append(ids, b.must(flo, postReq("api", "x", &fleetv1.BoardTaskSpec{Assign: "s3:data"})).Threads[0].Id)
	}
	held := b.must(flo, postReq("api", "x", &fleetv1.BoardTaskSpec{Assign: "s3:api", Start: &fleetv1.BoardStart{Hold: true}})).Threads[0].Id
	m := s3(other)
	m.MaxAgents = 2
	if w := b.sync(m); len(w.Starts) != 2 {
		t.Fatalf("%d starts", len(w.Starts))
	}
	if got := b.state(ids[2], ready); !strings.Contains(got.StartDetail, "2 agents") {
		t.Fatalf("detail %q", got.StartDetail)
	}
	rev := b.s.revision()
	b.sync(m)
	if b.s.revision() != rev {
		t.Fatal("a sync that finds nothing new changes the board")
	}
	b.refused(api, actReq(held, claim, ""), Denied, "kept for s3:api")
	b.act(other, held, claim, "") // it runs in that root
	a := &fleetv1.BoardActor{Name: "daemon", MachineId: "bbbb2222", Machine: "s3"}
	fresh := &fleetv1.BoardActor{AgentId: "n1", Name: "task-1", MachineId: "bbbb2222", Machine: "s3"}
	b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Started{Started: &fleetv1.BoardStartedRequest{Id: ids[0], Agent: fresh}}})
	b.act(fresh, ids[0], complete, "")
	if w := b.sync(m); len(w.Starts) != 1 || w.Starts[0].Id != ids[2] {
		t.Fatalf("starts: %v", w.Starts)
	}
	// Canceled while it started: the agent hears of it.
	b.act(flo, ids[1], cancel, "")
	late := &fleetv1.BoardActor{AgentId: "n2", Name: "task-2", MachineId: "bbbb2222", Machine: "s3"}
	b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Started{Started: &fleetv1.BoardStartedRequest{Id: ids[1], Agent: late}}})
	if w := b.sync(m); len(w.News) != 1 || w.News[0].AgentId != "n2" || !strings.Contains(w.News[0].Text, "Do not work on") {
		t.Fatalf("news: %v", w.News)
	}
}

func TestReassign(t *testing.T) {
	b := newBench(t)
	id := b.task(flo, "one")
	b.act(api, id, claim, "")
	b.refused(web, assignReq(id, "me", nil), Denied, "held by")
	if got := b.must(flo, assignReq(id, "codex-1@s3", nil)).Threads[0].Task; got.State != ready || got.Holder != nil {
		t.Fatalf("reassigned: %v", got)
	}
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || !strings.Contains(w.News[0].Text, "gave task #1") {
		t.Fatalf("old holder's news: %v", w.News)
	}
	if w := b.sync(s3(other)); len(w.News) != 1 || !strings.Contains(w.News[0].Text, "You are given") {
		t.Fatalf("new holder's news: %v", w.News)
	}
	b.act(other, id, claim, "")
	b.must(flo, assignReq(id, "", nil)) // back to the pool
	if got := b.state(id, ready); got.Assignee != nil {
		t.Fatalf("still kept for %v", got.Assignee)
	}
}

func TestPostsAndLists(t *testing.T) {
	b := newBench(t)
	b.refused(flo, postReq("Api", "x", nil), Invalid, "no project name")
	b.refused(flo, postReq("12", "x", nil), Invalid, "number")
	b.refused(flo, postReq("api", " ", nil), Invalid, "empty")
	b.refused(flo, postReq("api", strings.Repeat("x", maxText+1), nil), Invalid, "at most")
	note := b.must(api, postReq("api", "The schema is in docs/", nil)).Threads[0].Id
	task := b.task(flo, "Write it down: "+strings.Repeat("ä", 3000))
	b.reply(web, note, "Thanks")
	list := func(r *fleetv1.ListBoardThreadsRequest) (out []uint32) {
		b.Helper()
		resp := b.must(web, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_List{List: r}})
		for _, th := range resp.Threads {
			out = append(out, th.Id)
			if th.Id == task && (!th.Clipped || len([]rune(th.Text)) != clipText) {
				t.Errorf("#%d is not clipped", th.Id)
			}
		}
		return out
	}
	for _, c := range []struct {
		r    *fleetv1.ListBoardThreadsRequest
		want []uint32
	}{
		{&fleetv1.ListBoardThreadsRequest{}, []uint32{note, task}},
		{&fleetv1.ListBoardThreadsRequest{Limit: 1}, []uint32{note}},
		{&fleetv1.ListBoardThreadsRequest{Kind: fleetv1.ListBoardThreadsRequest_KIND_TASKS}, []uint32{task}},
		{&fleetv1.ListBoardThreadsRequest{Kind: fleetv1.ListBoardThreadsRequest_KIND_THREADS}, []uint32{note}},
		{&fleetv1.ListBoardThreadsRequest{States: []fleetv1.BoardTaskState{completed}}, nil},
		{&fleetv1.ListBoardThreadsRequest{Text: "THANKS"}, []uint32{note}},
		{&fleetv1.ListBoardThreadsRequest{Project: "nothing"}, nil},
		{&fleetv1.ListBoardThreadsRequest{For: "me"}, nil},
	} {
		if got := list(c.r); !slices.Equal(got, c.want) {
			t.Errorf("%v: %v, want %v", c.r, got, c.want)
		}
	}
	b.act(web, task, claim, "")
	if got := list(&fleetv1.ListBoardThreadsRequest{For: "me"}); !slices.Equal(got, []uint32{task}) {
		t.Errorf("mine: %v", got)
	}

	// The thread becomes a task, and back into the archive it all goes.
	b.must(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: &fleetv1.PostBoardRequest{Thread: note, Task: &fleetv1.BoardTaskSpec{}}}})
	b.state(note, ready)
	yes := true
	b.must(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_EditProject{EditProject: &fleetv1.EditBoardProjectRequest{Name: "api", Archived: &yes}}})
	if got := list(&fleetv1.ListBoardThreadsRequest{}); got != nil {
		t.Errorf("archived, but listed: %v", got)
	}
	b.reply(flo, note, "once more")
	if got := list(&fleetv1.ListBoardThreadsRequest{}); len(got) != 2 {
		t.Errorf("not brought back by a post: %v", got)
	}
}

func TestEdit(t *testing.T) {
	b := newBench(t)
	id := b.task(web, "one")
	b.act(api, id, claim, "")
	edit := func(id uint32, text string) *fleetv1.BoardRequest {
		return &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Edit{Edit: &fleetv1.EditBoardMessageRequest{Id: id, Text: text}}}
	}
	b.refused(api, edit(id, "two"), Denied, "claude-web-1")
	b.refused(flo, edit(id+1, "two"), Invalid, "cannot be edited")
	b.must(web, edit(id, "two"))
	if th := b.get(id); th.Text != "two" || th.EditedAtMs == 0 {
		t.Fatalf("edited: %v", th)
	}
	if w := b.sync(zerox(api, web)); len(w.News) != 1 || !strings.Contains(w.News[0].Text, "was changed by") {
		t.Fatalf("news: %v", w.News)
	}
}

func TestWait(t *testing.T) {
	b := newBench(t)
	id := b.task(flo, "one")
	wait := func(a *fleetv1.BoardActor, after uint32) *fleetv1.BoardResponse {
		return b.must(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Wait{Wait: &fleetv1.WaitBoardRequest{After: after, Thread: id, TimeoutMs: 100}}})
	}
	if got := wait(api, 0); len(got.Messages) != 0 || got.Status.GetLast() != id {
		t.Fatalf("nothing new: %v", got)
	}
	b.reply(api, id, "mine")
	b.reply(web, id, "theirs")
	if got := wait(api, id).Messages; len(got) != 1 || got[0].Text != "theirs" {
		t.Fatalf("got %v", got)
	}
}

func TestReopenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{T: t, s: s}
	b.sync(s3(other))
	b.must(flo, postReq("api", "# Pick a name\nPlease.", &fleetv1.BoardTaskSpec{}))
	b.act(flo, 1, block, "Red or blue?")
	since, rev := s.Since(), s.revision()
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b.s = s
	st := b.must(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Status{Status: &fleetv1.BoardStatusRequest{}}}).Status
	if s.Since() != since || st.Rev != rev || st.Tasks["blocked"] != 1 || len(st.Blocked) != 1 || st.Blocked[0].Text != "Pick a name" || st.Blocked[0].Task.Detail != "Red or blue?" {
		t.Fatalf("status %v (since %d, was %d; rev was %d)", st, s.Since(), since, rev)
	}
	// Known, though not seen since: a task can be assigned to it.
	if len(st.Machines) != 1 || st.Machines[0].Online || len(st.Machines[0].Roots) != 2 {
		t.Fatalf("machines: %v", st.Machines)
	}
}

func TestCoordinators(t *testing.T) {
	b := newBench(t)
	// is checks who coordinates: "agent open/finished", most open first.
	is := func(want string) {
		t.Helper()
		var got []string
		for _, c := range b.must(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Status{Status: &fleetv1.BoardStatusRequest{}}}).Status.Coordinators {
			got = append(got, fmt.Sprintf("%s@%s %d/%d", c.AgentId, c.MachineId, c.Open, c.Finished))
		}
		if s := strings.Join(got, ", "); s != want {
			t.Fatalf("coordinators are %q, want %q", s, want)
		}
	}
	b.task(flo, "A person's task")
	own := b.task(api, "Its own")
	b.act(api, own, claim, "")
	kept := b.task(api, "Kept for itself")
	b.must(api, assignReq(kept, "claude-api-1", nil))
	is("")

	one, two := b.task(api, "For anyone"), b.task(api, "For another")
	b.act(other, two, claim, "")
	b.task(other, "Look at this")
	is("a1@aaaa1111 2/0, o1@bbbb2222 1/0")

	b.act(other, two, complete, "Done")
	b.act(web, one, claim, "")
	b.act(web, one, complete, "Done")
	is("o1@bbbb2222 1/0, a1@aaaa1111 0/2")

	b.now = b.now.Add(coordinating + time.Minute)
	is("o1@bbbb2222 1/0")
}
