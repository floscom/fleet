package daemon

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/ask"
	"fleet/internal/tasks"
)

// TestTaskLinks covers a session linked to a ticket by hand: its link
// state, its heartbeats (also with the tracker down or without sessions),
// its dialogs put to people on the ticket (first answer wins), and the
// comments passed to it.
func TestTaskLinks(t *testing.T) {
	old := []time.Duration{taskTick, taskBeat, taskPollMin, taskWait, taskAskPoll, taskCallTimeout}
	taskTick, taskBeat, taskPollMin, taskWait = 50*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond, 0
	taskAskPoll, taskCallTimeout = 100*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		taskTick, taskBeat, taskPollMin, taskWait, taskAskPoll, taskCallTimeout = old[0], old[1], old[2], old[3], old[4], old[5]
	})

	f := &fakeTracker{inFlight: map[string]map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	e := newEnv(t)
	e.stop()
	e.adapters = []adapter.Adapter{taskAdapter{}}
	proj := e.mkdir("rome")
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("rome_sat_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.OpenFile(filepath.Join(e.home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(cfg, `
[[tasks]]
kind = "rome"
url = %q
token_file = %q
adapter = "tasktest"
comments_webhook = "whk_c"

[[tasks.project]]
key = "ROME"
path = %q
comments = true
`, srv.URL, tokenFile, proj)
	cfg.Close()
	e.start()
	c := e.dialUnix()

	a := c.run(&fleetv1.RunAgentRequest{Adapter: "tasktest", AbsolutePath: proj, Name: "claude-rome-6"})
	id := a.GetId()
	link := func(key string, unlink bool) *fleetv1.Agent {
		t.Helper()
		return c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_LinkTask{LinkTask: &fleetv1.LinkTaskRequest{Agent: id, Key: key, Unlink: unlink}}}).GetLinkTask().GetAgent()
	}
	beats := func() []map[string]any {
		var out []map[string]any
		f.get(func() { out = slices.Clone(f.beats) })
		return out
	}
	ended := func() int {
		n := 0
		f.get(func() { n = len(f.ended) })
		return n
	}
	endedLast := func() string {
		var s string
		f.get(func() {
			if len(f.ended) > 0 {
				s = f.ended[len(f.ended)-1]
			}
		})
		return s
	}
	quiet := func(what string) {
		t.Helper()
		n := len(beats())
		time.Sleep(10 * taskTick)
		if bs := beats(); len(bs) != n {
			t.Errorf("heartbeats %s: %v", what, bs[n:])
		}
	}
	lastBeat := func(match func(map[string]any) bool) func() bool {
		return func() bool {
			bs := beats()
			return len(bs) > 0 && match(bs[len(bs)-1])
		}
	}

	sendHook := func(c *client, event, payload string, wait bool) *fleetv1.ServerMessage {
		return c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Hook{Hook: &fleetv1.HookEvent{AgentId: id, Adapter: "tasktest", Event: event, Payload: []byte(payload), Wait: wait}}})
	}

	// Unlinked, it works without a word to the tracker.
	sendHook(c, "working", "Bash: go test", false)
	time.Sleep(10 * taskTick)
	if bs := beats(); len(bs) != 0 {
		t.Fatalf("heartbeats for a session linked to nothing: %v", bs)
	}

	// Linked: the ticket is its task, and its heartbeats name the session.
	c.fails(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_LinkTask{LinkTask: &fleetv1.LinkTaskRequest{Agent: id, Key: "nope"}}}, codeInvalid)
	a = link("rome-17", false)
	if tk := a.GetTask(); !tk.GetLinked() || tk.GetKey() != "ROME-17" || tk.GetActive() != "ROME-17" || tk.GetTitle() != "Fix ROME-17" || tk.GetUrl() != srv.URL+"/ROME-17" {
		t.Fatalf("linked task = %v", tk)
	}
	waitFor(t, "a working heartbeat of the session", lastBeat(func(b map[string]any) bool {
		return b["state"] == "working" && b["issue_key"] == "ROME-17" && b["session"] == id && b["session_label"] == "claude-rome-6" && b["summary"] == "Bash: go test"
	}))
	// Repeated while it works.
	n := len(beats())
	waitFor(t, "the heartbeat repeated", func() bool { return len(beats()) > n })

	// A second ticket becomes the active one.
	a = link("ROME-18", false)
	if tk := a.GetTask(); tk.GetKey() != "ROME-17" || tk.GetActive() != "ROME-18" || !slices.Equal(tk.GetKeys(), []string{"ROME-17", "ROME-18"}) {
		t.Fatalf("task after a second link = %v", tk)
	}
	waitFor(t, "a heartbeat on ROME-18", lastBeat(func(b map[string]any) bool { return b["issue_key"] == "ROME-18" }))
	a = link("ROME-17", false)

	// A dialog of questions: put to the reporter as a decision; answered
	// on the ticket, the dialog gets the answer.
	type result struct{ out []byte }
	waitHook := func(payload string) <-chan result {
		ch := make(chan result, 1)
		hc := e.dialUnix()
		go func() {
			r := sendHook(hc, "ask", payload, true)
			ch <- result{r.GetHook().GetOutput()}
		}()
		return ch
	}
	askOf := func(n int) (string, map[string]any) {
		t.Helper()
		var aid string
		var body map[string]any
		waitFor(t, fmt.Sprintf("ask #%d", n), func() bool {
			f.get(func() {
				if len(f.askOrder) >= n {
					aid = f.askOrder[n-1]
					body = f.asks[aid]
				}
			})
			return body != nil
		})
		return aid, body
	}
	ch := waitHook("/qcolor")
	askID, body := askOf(1)
	if body["kind"] != "decision" || body["issue"] != "ROME-17" || body["blocking"] != true ||
		fmt.Sprint(body["options"]) != "[yes no]" || fmt.Sprint(body["addressed_to"]) != "[usr_flo]" ||
		!strings.Contains(body["text"].(string), "claude-rome-6") || !strings.Contains(body["text"].(string), "qcolor?") {
		t.Fatalf("ask = %v", body)
	}
	waitFor(t, "a waiting heartbeat", lastBeat(func(b map[string]any) bool { return b["state"] == "waiting" && b["session"] == id }))
	f.get(func() {
		f.asks[askID]["state"] = "answered"
		f.asks[askID]["answer"] = map[string]any{"by": map[string]any{"handle": "flo"}, "option": 1, "option_text": "no"}
	})
	select {
	case r := <-ch:
		if got := string(r.out); got != `{"answers":{"qcolor?":["no"]},"notes":{"qcolor?":"Answered on the ticket by @flo"}}` {
			t.Fatalf("dialog answered with %s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the dialog did not get the answer given on the ticket")
	}
	sendHook(c, "done", "/qcolor", false)
	// The same answer coming through the queue is no news for the session.
	ans := f.send(f.event("ask.answered", "ROME-17", map[string]any{
		"ask":    map[string]any{"id": askID, "kind": "decision", "text": "qcolor?"},
		"answer": map[string]any{"by": map[string]any{"handle": "flo"}, "option": 1, "option_text": "no"},
	}))
	waitFor(t, ans+" deleted", func() bool { var ok bool; f.get(func() { ok = slices.Contains(f.deleted, ans) }); return ok })

	// Answered in the terminal first: the ask is withdrawn.
	ch = waitHook("/qsize")
	askID2, _ := askOf(2)
	waitFor(t, "the second ask created", func() bool {
		var ok bool
		f.get(func() { ok = f.asks[askID2]["state"] == "open" })
		return ok
	})
	time.Sleep(3 * taskTick) // fleet has the ask's ID
	sendHook(c, "done", "/qsize", false)
	select {
	case r := <-ch:
		if r.out != nil {
			t.Fatalf("a dialog answered in the terminal printed %s", r.out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hook still waits after the terminal answered")
	}
	waitFor(t, "the ask withdrawn", func() bool { var ok bool; f.get(func() { ok = slices.Contains(f.withdrawn, askID2) }); return ok })

	// A person's comment reaches the session once queued; a service
	// account's does not.
	comment := func(kind, body string) map[string]any {
		ev := f.event("comment.created", "ROME-17", map[string]any{"comment": map[string]any{
			"id": "cmt_1", "body": body, "author": map[string]any{"id": "usr_" + kind, "handle": kind, "name": strings.ToUpper(kind), "kind": kind},
		}})
		return ev
	}
	f.get(func() {
		f.comments = append(f.comments, []map[string]any{comment("service", "beep"), comment("human", "Use the red badge.")})
	})
	a = c.waitAgent(id, "the comment queued", func(a *fleetv1.Agent) bool {
		return slices.ContainsFunc(a.GetQueue(), func(q *fleetv1.QueuedMessage) bool {
			return strings.HasPrefix(q.GetText(), "[Rome] Comment on ROME-17 from HUMAN (@human):\n\n> Use the red badge.")
		})
	})
	if len(a.GetQueue()) != 1 {
		t.Errorf("queue = %v, want only the person's comment (not the answer, not the service's comment)", a.GetQueue())
	}

	// Unlinked from its last ticket: its session on the tracker is
	// ended, and it gets no heartbeat.
	if ended() != 0 {
		t.Fatalf("sessions ended while it was linked: %v", f.ended)
	}
	a = link("", true)
	if a.GetTask() != nil {
		t.Fatalf("task after unlink = %v", a.GetTask())
	}
	waitFor(t, "the session ended", func() bool { return endedLast() == id })
	quiet("after the session ended")
	if ended() != 1 {
		t.Errorf("ended %v, want the session once", f.ended)
	}

	// The tracker hangs: the session's hooks and fleet's answers don't
	// wait for it, and heartbeats go on once it answers again.
	link("ROME-17", false)
	hang := make(chan struct{})
	f.get(func() { f.hang = hang })
	for i := range 5 {
		start := time.Now()
		sendHook(c, "working", fmt.Sprintf("step %d", i), false)
		c.ok(listReq(false))
		if d := time.Since(start); d > time.Second {
			t.Fatalf("a hook took %v while the tracker hangs", d)
		}
		time.Sleep(2 * taskTick)
	}
	close(hang)
	f.get(func() { f.hang = nil })
	waitFor(t, "heartbeats again", lastBeat(func(b map[string]any) bool { return b["summary"] == "step 4" }))

	// Its ticket done (or cancelled) while it works: the session stays
	// until its turn ends, then is ended and gets no heartbeat while it
	// idles.
	f.get(func() { f.done = map[string]bool{"ROME-17": true} })
	time.Sleep(5 * taskTick)
	if ended() != 1 {
		t.Fatalf("ended a session at work: %v", f.ended)
	}
	sendHook(c, "idle", "", false)
	waitFor(t, "the idle session of a done ticket ended", func() bool { return ended() == 2 })
	quiet("of an ended session")
	// New work (a person writes to it): heartbeats again, a new session.
	sendHook(c, "working", "more", false)
	waitFor(t, "heartbeats for new work", lastBeat(func(b map[string]any) bool { return b["state"] == "working" && b["summary"] == "more" }))

	// An idle session whose ticket is open stays: it may wait for an
	// answer or an approval.
	f.get(func() { f.done = nil })
	sendHook(c, "idle", "", false)
	waitFor(t, "an idle heartbeat", lastBeat(func(b map[string]any) bool { return b["state"] == "idle" && b["session"] == id }))
	time.Sleep(5 * taskTick)
	if ended() != 2 {
		t.Fatalf("ended an idle session of an open ticket: %v", f.ended)
	}

	// fleet rome end, while it works: ended at once; its turn going on is
	// no new work, its next turn is.
	sendHook(c, "working", "busy", false)
	waitFor(t, "a working heartbeat", lastBeat(func(b map[string]any) bool { return b["summary"] == "busy" }))
	end := func(ref string) *fleetv1.Agent {
		t.Helper()
		return c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EndTaskSession{EndTaskSession: &fleetv1.EndTaskSessionRequest{Agent: ref}}}).GetEndTaskSession().GetAgent()
	}
	if got := end("claude-rome-6"); got.GetId() != id || got.GetTask().GetKey() != "ROME-17" {
		t.Fatalf("end returned %v", got)
	}
	if ended() != 3 || endedLast() != id {
		t.Fatalf("ended = %v after fleet rome end", f.ended)
	}
	sendHook(c, "working", "still busy", false)
	quiet("of a session ended at work")
	sendHook(c, "idle", "", false)
	time.Sleep(3 * taskTick)
	sendHook(c, "working", "next turn", false)
	waitFor(t, "heartbeats for its next turn", lastBeat(func(b map[string]any) bool { return b["summary"] == "next turn" }))
	c.fails(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EndTaskSession{EndTaskSession: &fleetv1.EndTaskSessionRequest{Agent: "nobody"}}}, codeNotFound)

	// A Rome that cannot end sessions: unlinked, the session is told idle
	// once instead, and fleet rome end says why it cannot.
	f.get(func() { f.noEnd = true })
	link("", true)
	waitFor(t, "an idle heartbeat instead", lastBeat(func(b map[string]any) bool { return b["state"] == "idle" && b["session"] == id }))
	quiet("after the idle one")
	c.fails(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EndTaskSession{EndTaskSession: &fleetv1.EndTaskSessionRequest{Agent: id}}}, codeInvalid)
	if ended() != 3 {
		t.Errorf("ended = %v on a Rome without the route", f.ended)
	}
	link("ROME-17", false)

	// A tracker without sessions gets one heartbeat for the account.
	f.get(func() { f.noSessions = true })
	sendHook(c, "working", "older rome", false)
	waitFor(t, "an account heartbeat", lastBeat(func(b map[string]any) bool {
		_, has := b["session"]
		return !has && b["state"] == "working" && b["issue_key"] == "ROME-17" && b["summary"] == "older rome"
	}))
}

// TestDialogAnswer maps answers given on the tracker to dialog answers.
func TestDialogAnswer(t *testing.T) {
	one := &dialogAsk{qs: []ask.Question{{Question: "Which?", Options: []ask.Option{{Label: "A"}, {Label: "B"}}}}, options: []string{"A", "B"}}
	got := dialogAnswer(one, tasks.AskAnswer{By: "@flo", Option: 0, Comment: "go"})
	if fmt.Sprint(got.Answers) != "map[Which?:[A]]" || got.Notes["Which?"] != "Answered on the ticket by @flo: go" || got.Check(one.qs) != nil {
		t.Errorf("pick = %+v", got)
	}
	free := &dialogAsk{qs: []ask.Question{{Question: "Which?", MultiSelect: true, Options: []ask.Option{{Label: "A"}}}}}
	if got := dialogAnswer(free, tasks.AskAnswer{Option: -1, Text: "neither"}); fmt.Sprint(got.Answers) != "map[Which?:[neither]]" || got.Check(free.qs) != nil {
		t.Errorf("text = %+v", got)
	}
	two := &dialogAsk{qs: []ask.Question{{Question: "X?"}, {Question: "Y?"}}}
	if got := dialogAnswer(two, tasks.AskAnswer{By: "@flo", Option: -1, Text: "X: a, Y: b"}); got.Decline != "Answered on the ticket by @flo:\n\nX: a, Y: b" || got.Check(two.qs) != nil {
		t.Errorf("two = %+v", got)
	}
}
