package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

func boardReq(from string, r *fleetv1.BoardRequest) *fleetv1.ClientMessage {
	r.From = from
	return &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Board{Board: r}}
}

func boardTask(from string, id uint32, action fleetv1.BoardAction, text string) *fleetv1.ClientMessage {
	return boardReq(from, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Task{Task: &fleetv1.BoardTaskRequest{Id: id, Action: action, Text: text}}})
}

func boardPost(from string, r *fleetv1.PostBoardRequest) *fleetv1.ClientMessage {
	return boardReq(from, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: r}})
}

// The board on one machine: agents hear what they must in their sessions,
// a task for a root starts an agent, and its session is closed once the
// task is finished.
func TestBoard(t *testing.T) {
	oldInterval, oldSettle, oldTick, oldClose := queueInterval, queueSettle, boardTick, boardCloseCheck
	queueInterval, queueSettle, boardTick, boardCloseCheck = 50*time.Millisecond, 150*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		queueInterval, queueSettle, boardTick, boardCloseCheck = oldInterval, oldSettle, oldTick, oldClose
	})
	const (
		claim    = fleetv1.BoardAction_BOARD_ACTION_CLAIM
		complete = fleetv1.BoardAction_BOARD_ACTION_COMPLETE
		claimed  = fleetv1.BoardTaskState_BOARD_TASK_STATE_CLAIMED
	)
	e := newEnv(t)
	c := e.dialUnix()
	keep := boardReq("", &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Keep{Keep: &fleetv1.KeepBoardRequest{}}})
	status := func() *fleetv1.BoardStatus {
		t.Helper()
		return c.ok(boardReq("", &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Status{Status: &fleetv1.BoardStatusRequest{}}})).GetBoard().GetStatus()
	}
	read := func(id uint32) *fleetv1.BoardThread {
		t.Helper()
		return c.ok(boardReq("", &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Read{Read: &fleetv1.ReadBoardThreadRequest{Id: id}}})).GetBoard().GetThreads()[0]
	}

	// No board yet: said in words, and an agent cannot make one.
	if st := status(); st.GetKeeperId() != "" || !strings.Contains(st.GetError(), "fleet board host --here") {
		t.Fatalf("status without a board: %v", st)
	}
	if err := c.fails(boardPost("", &fleetv1.PostBoardRequest{Project: "shop", Text: "x"}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND); !strings.Contains(err.GetMessage(), "no board yet") {
		t.Fatalf("post without a board: %v", err)
	}
	// Waiting for a task does not wait for a board.
	began := time.Now()
	c.fails(boardReq("", &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Task{Task: &fleetv1.BoardTaskRequest{Action: claim, TimeoutMs: 20000}}}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND)
	if d := time.Since(began); d > 10*time.Second {
		t.Fatalf("a claim without a board took %v", d)
	}
	site, api := newBusAgent(t, c, "site"), newBusAgent(t, c, "api")
	c.fails(boardReq(site.a.GetId(), &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Keep{Keep: &fleetv1.KeepBoardRequest{}}}), fleetv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED)
	if st := c.ok(keep).GetBoard().GetStatus(); !st.GetHere() || st.GetKeeper() != "test" || len(st.GetMachines()) != 1 || len(st.GetMachines()[0].GetAgents()) != 2 {
		t.Fatalf("kept: %v", st)
	}

	// site makes a task for api, which is told, claims it and works on it;
	// a comment comes in between and is read before the task can end.
	r := c.ok(boardPost(site.a.GetId(), &fleetv1.PostBoardRequest{Project: "shop", Text: "Add /plans", Task: &fleetv1.BoardTaskSpec{Assign: "api"}})).GetBoard()
	id := r.GetThreads()[0].GetId()
	if r.GetYou().GetName() != "site" || r.GetThreads()[0].GetAuthor().GetAgentId() != site.a.GetId() {
		t.Fatalf("made by %v", r)
	}
	api.waitTyped("the task", `from="board"`, `task="1"`, "You are given task #1", "Add /plans", "fleet board tasks claim 1")
	api.hook("working", "")
	c.ok(boardTask(api.a.GetId(), id, claim, ""))
	c.ok(boardPost("", &fleetv1.PostBoardRequest{Thread: id, Text: "With prices, please"}))
	if err := c.fails(boardTask(api.a.GetId(), id, complete, "Added"), fleetv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT); !strings.Contains(err.GetMessage(), "With prices, please") {
		t.Fatalf("completed over a comment: %v", err)
	}
	waitFor(t, "the comment is queued", func() bool { return len(c.agent(api.a.GetId()).GetQueue()) == 1 })
	c.ok(boardTask(api.a.GetId(), id, complete, "Added, with prices"))
	if q := c.agent(api.a.GetId()).GetQueue(); len(q) != 0 {
		t.Fatalf("a comment it read is still queued: %v", q)
	}
	site.waitTyped("the outcome", "was completed by api@test", "Added, with prices")
	api.hook("idle", "")
	time.Sleep(4 * queueSettle)
	if strings.Contains(api.typed(), "With prices") {
		t.Fatalf("told of a comment it read: %s", api.typed())
	}

	// A task for a root: an agent starts there, and holds it.
	start := c.ok(boardPost("", &fleetv1.PostBoardRequest{Project: "shop", Text: "Fix the footer", Task: &fleetv1.BoardTaskSpec{Assign: "code", Start: &fleetv1.BoardStart{Adapter: "test"}}})).GetBoard().GetThreads()[0].GetId()
	waitFor(t, "an agent holds it", func() bool { return read(start).GetTask().GetState() == claimed })
	holder := read(start).GetTask().GetHolder()
	if holder.GetName() != "task-"+itoa(start) || holder.GetFolder() != "" {
		t.Fatalf("held by %v", holder)
	}
	a := c.agent(holder.GetAgentId())
	if len(a.GetQueue()) != 1 || !strings.Contains(a.GetQueue()[0].GetText(), "You were started for task #"+itoa(start)) {
		t.Fatalf("its first message: %v", a.GetQueue())
	}

	// One that cannot be started: the task says why.
	bad := c.ok(boardPost("", &fleetv1.PostBoardRequest{Project: "shop", Text: "No such CLI", Task: &fleetv1.BoardTaskSpec{Assign: "code", Start: &fleetv1.BoardStart{Adapter: "missing"}}})).GetBoard().GetThreads()[0].GetId()
	waitFor(t, "it says why", func() bool { return strings.Contains(read(bad).GetTask().GetStartDetail(), "not available") })

	// The board, and who holds what, outlive a restart.
	e.stop()
	cfg, err := os.ReadFile(filepath.Join(e.home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.home, "config.toml"), append([]byte("board = { close_after = \"100ms\" }\n"), cfg...), 0o600); err != nil {
		t.Fatal(err)
	}
	e.start()
	c = e.dialUnix()
	if st := status(); !st.GetHere() || st.GetError() != "" || st.GetTasks()["claimed"] != 1 {
		t.Fatalf("after a restart: %v", st)
	}
	if h := read(start).GetTask().GetHolder(); h.GetAgentId() != holder.GetAgentId() {
		t.Fatalf("held by %v", h)
	}

	// Finished, and idle: the agent started for it is closed, the others
	// stay.
	b := &busAgent{t: t, c: c, a: a}
	b.hook("idle", "")
	c.ok(killQueue(c, a.GetId()))
	time.Sleep(4 * queueSettle)
	if !isLive(c.agent(a.GetId()).GetState()) {
		t.Fatal("closed before the task was finished")
	}
	c.ok(boardTask(a.GetId(), start, complete, "Fixed"))
	c.waitAgent(a.GetId(), "closed", finished)
	if !isLive(c.agent(api.a.GetId()).GetState()) {
		t.Fatal("an agent fleet did not start for a task was closed")
	}
}

func itoa(n uint32) string { return strconv.Itoa(int(n)) }

// killQueue takes the first message off an agent's queue.
func killQueue(c *client, id string) *fleetv1.ClientMessage {
	q := c.agent(id).GetQueue()
	r := &fleetv1.EditQueueRequest{Agent: id}
	if len(q) > 0 {
		r.Op = &fleetv1.EditQueueRequest_Remove{Remove: q[0].GetId()}
	} else {
		r.Op = &fleetv1.EditQueueRequest_Paused{Paused: false}
	}
	return &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EditQueue{EditQueue: r}}
}
