package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/transcript"
)

// busAgent is a test agent that logs what is typed into it; the test
// plays its hooks and writes its transcript.
type busAgent struct {
	t               *testing.T
	c               *client
	a               *fleetv1.Agent
	got, transcript string
}

// logTyped is the script of an agent that appends every line typed into
// it to file got.
func logTyped(got string) []string {
	return []string{`while IFS= read -r l; do printf '%s\n' "$l" >>` + got + `; done`}
}

// newBusAgent starts a logging test agent named name in root code, idle.
func newBusAgent(t *testing.T, c *client, name string) *busAgent {
	t.Helper()
	got := filepath.Join(t.TempDir(), "got")
	a := c.run(&fleetv1.RunAgentRequest{Root: "code", Name: name, ExtraArgs: logTyped(got)})
	return adoptBusAgent(t, c, a, got)
}

// adoptBusAgent takes over a logging agent the daemon started, idle.
func adoptBusAgent(t *testing.T, c *client, a *fleetv1.Agent, got string) *busAgent {
	t.Helper()
	dir := testAdapter{}.TranscriptDir("")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b := &busAgent{t: t, c: c, a: a, got: got, transcript: filepath.Join(dir, a.GetId()+".jsonl")}
	if err := os.WriteFile(b.transcript, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	b.hook("transcript", b.transcript)
	b.hook("idle", "")
	return b
}

func (b *busAgent) hook(event, payload string) {
	b.t.Helper()
	b.c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Hook{Hook: &fleetv1.HookEvent{
		AgentId: b.a.GetId(), Adapter: "test", Event: event, Payload: []byte(payload),
	}}})
}

func (b *busAgent) typed() string {
	data, _ := os.ReadFile(b.got)
	return string(data)
}

// waitTyped waits until all of parts were typed into the agent.
func (b *busAgent) waitTyped(what string, parts ...string) {
	b.t.Helper()
	waitFor(b.t, what, func() bool {
		s := b.typed()
		for _, p := range parts {
			if !strings.Contains(s, p) {
				return false
			}
		}
		return true
	})
}

// turn plays a turn on message id: what was typed in, then the answers.
func (b *busAgent) turn(id string, answers ...string) {
	b.t.Helper()
	b.hook("working", "")
	f, err := os.OpenFile(b.transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		b.t.Fatal(err)
	}
	line := func(k, v string) {
		data, _ := json.Marshal(map[string]string{k: v})
		f.Write(append(data, '\n'))
	}
	line("user", transcript.FleetMessage{ID: id, From: "someone", Text: "the message"}.String())
	for i, a := range answers {
		if i > 0 {
			f.WriteString("a tool call\n") // a note: the answers before it are not the last
		}
		line("assistant", a)
	}
	f.Close()
	b.hook("idle", "")
}

func sendReq(r *fleetv1.SendMessageRequest) *fleetv1.ClientMessage {
	return &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_SendMessage{SendMessage: r}}
}

func waitReq(id string, timeout time.Duration) *fleetv1.ClientMessage {
	return &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_WaitMessage{WaitMessage: &fleetv1.WaitMessageRequest{Id: id, TimeoutMs: uint64(timeout.Milliseconds())}}}
}

// startWait sends a wait on c without reading the reply (c.next does).
func startWait(t *testing.T, c *client, id string) {
	t.Helper()
	m := waitReq(id, 0)
	c.id++
	m.Id = c.id
	if err := c.wc.SendClient(m); err != nil {
		t.Fatal(err)
	}
}

// Messages between agents: queued for the receiver, typed in once it is
// done, answered with its last answer of that turn, and the reply handed
// to a waiting client or else into the sender's session.
func TestMessages(t *testing.T) {
	oldInterval, oldSettle := queueInterval, queueSettle
	queueInterval, queueSettle = 50*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { queueInterval, queueSettle = oldInterval, oldSettle })

	e := newEnv(t)
	c := e.dialUnix()
	web, api := newBusAgent(t, c, "web"), newBusAgent(t, c, "api")
	send := func(r *fleetv1.SendMessageRequest) *fleetv1.SendMessageResponse {
		t.Helper()
		return c.ok(sendReq(r)).GetSendMessage()
	}
	message := func(id string) *fleetv1.BusMessage {
		t.Helper()
		for _, m := range c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListMessages{ListMessages: &fleetv1.ListMessagesRequest{}}}).GetListMessages().GetMessages() {
			if m.GetId() == id {
				return m
			}
		}
		t.Fatalf("no message %s", id)
		return nil
	}
	quiet := func(b *busAgent, what, part string) {
		t.Helper()
		time.Sleep(4 * queueSettle)
		if strings.Contains(b.typed(), part) {
			t.Fatalf("%s: %q", what, b.typed())
		}
	}

	// api asks web by name: typed in, wrapped, as web is idle.
	r := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "web", Text: "Which port?"})
	m := r.GetMessage()
	if m.GetState() != busQueued || m.GetFromName() != "api" || m.GetToName() != "web" || m.GetStarted() || r.GetAgent().GetId() != web.a.GetId() {
		t.Fatalf("sent: %v", r)
	}
	web.waitTyped("the message", `<fleet-message id="`+m.GetId()+`" from="api" folder="`+e.root+`">`, "Which port?", "fleet msg api")
	waitFor(t, "delivered", func() bool { return message(m.GetId()).GetState() == busDelivered })
	if a := c.agent(web.a.GetId()); len(a.GetQueue()) != 0 {
		t.Fatalf("still queued: %v", a.GetQueue())
	}
	web.turn(m.GetId(), "Let me look.", "Port 8080.")
	waitFor(t, "answered", func() bool { return message(m.GetId()).GetState() == busAnswered })
	got := c.ok(waitReq(m.GetId(), 10*time.Second)).GetWaitMessage().GetMessage()
	if got.GetState() != busAnswered || got.GetReply() != "Port 8080." {
		t.Fatalf("answered: %v", got)
	}
	// Nobody waited when it was answered: the reply went into api's session.
	api.waitTyped("the reply", `<fleet-message reply-to="`+m.GetId()+`" from="web">`, "Port 8080.")
	api.hook("working", "")
	api.hook("idle", "")

	// A waiting client gets the reply instead.
	m2 := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: web.a.GetId(), Text: "And the host?"}).GetMessage()
	w := e.dialUnix()
	startWait(t, w, m2.GetId())
	web.waitTyped("the second message", m2.GetId())
	waitFor(t, "delivered", func() bool { return message(m2.GetId()).GetState() == busDelivered })
	web.turn(m2.GetId(), "localhost")
	if got := w.next(10 * time.Second).GetWaitMessage().GetMessage(); got.GetReply() != "localhost" {
		t.Fatalf("waited for: %v", got)
	}
	quiet(api, "the reply a client took went into the session too", m2.GetId())

	// A wait that runs out, and one whose client leaves, leave the reply
	// to the session again.
	m3 := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "web", Text: "Restart it"}).GetMessage()
	if got := c.ok(waitReq(m3.GetId(), 100*time.Millisecond)).GetWaitMessage().GetMessage(); got.GetState() == busAnswered {
		t.Fatalf("answered before the turn: %v", got)
	}
	gone := e.dialUnix()
	startWait(t, gone, m3.GetId())
	time.Sleep(100 * time.Millisecond)
	gone.wc.Close()
	web.waitTyped("the third message", m3.GetId())
	waitFor(t, "delivered", func() bool { return message(m3.GetId()).GetState() == busDelivered })
	web.turn(m3.GetId(), "restarted")
	api.waitTyped("the third reply", `reply-to="`+m3.GetId()+`"`, "restarted")
	api.hook("working", "")
	api.hook("idle", "")

	// No reply wanted: done once typed in, nothing goes back.
	m4 := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "web", Text: "FYI: deployed", NoReply: true}).GetMessage()
	web.waitTyped("the note", m4.GetId(), `no-reply="true"`, "It wants no reply")
	waitFor(t, "done", func() bool { return message(m4.GetId()).GetState() == busAnswered })
	web.turn(m4.GetId(), "ok")
	quiet(api, "a reply nobody wanted", m4.GetId())

	// A message to oneself, to nobody, and to an agent that ended.
	c.fails(sendReq(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "api", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
	c.fails(sendReq(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "nobody", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND)
	c.fails(sendReq(&fleetv1.SendMessageRequest{From: "gone", To: "web", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND)

	// web ends before it answers: the message fails, and api is told.
	web.hook("working", "")
	m5 := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "web", Text: "One more"}).GetMessage()
	c.ok(killReq(&fleetv1.KillAgentRequest{Agent: "web"}))
	waitFor(t, "failed", func() bool { return message(m5.GetId()).GetState() == busFailed })
	if d := message(m5.GetId()).GetStateDetail(); !strings.Contains(d, "web ended") {
		t.Fatalf("failed with %q", d)
	}
	api.waitTyped("the failure", `reply-to="`+m5.GetId()+`" from="web" failed="true"`)
	c.fails(sendReq(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "web", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND)

	// To a folder no other agent works in: an agent is started for the
	// message, with api's adapter, one deep; the test adapter takes no
	// prompt, so the message is the first in its queue.
	got6 := filepath.Join(t.TempDir(), "got")
	r6 := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), Start: &fleetv1.RunAgentRequest{Root: "code", Name: "helper", ExtraArgs: logTyped(got6)}, Text: "Build it"})
	if !r6.GetMessage().GetStarted() || r6.GetAgent().GetName() != "helper" || r6.GetAgent().GetAdapter() != "test" || r6.GetAgent().GetPath() != e.root {
		t.Fatalf("started: %v", r6)
	}
	helper := adoptBusAgent(t, c, r6.GetAgent(), got6)
	helper.waitTyped("the message", r6.GetMessage().GetId(), "Build it")

	// Now api and helper work there: a person must name one; api, the
	// sender, is left out; and a third agent there makes api pick the one
	// it wrote to last.
	c.fails(sendReq(&fleetv1.SendMessageRequest{Start: &fleetv1.RunAgentRequest{Root: "code"}, Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
	newBusAgent(t, c, "other")
	if r := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), Start: &fleetv1.RunAgentRequest{Root: "code"}, Text: "and test it", NoReply: true}); r.GetAgent().GetName() != "helper" || r.GetMessage().GetStarted() {
		t.Fatalf("picked: %v", r)
	}
	// A root's name works as its folder.
	if r := send(&fleetv1.SendMessageRequest{From: api.a.GetId(), To: "code", Text: "and ship it", NoReply: true}); r.GetAgent().GetName() != "helper" {
		t.Fatalf("by root name: %v", r)
	}

	// Agents started for messages start others only maxBusDepth deep.
	from := helper.a
	for depth := 2; depth <= maxBusDepth+1; depth++ {
		req := sendReq(&fleetv1.SendMessageRequest{From: from.GetId(), Start: &fleetv1.RunAgentRequest{Root: "code"}, NewAgent: true, Text: "go deeper"})
		if depth > maxBusDepth {
			c.fails(req, fleetv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED)
			break
		}
		from = c.ok(req).GetSendMessage().GetAgent()
	}

	// The list is newest first and follows an agent.
	list := c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListMessages{ListMessages: &fleetv1.ListMessagesRequest{Agent: "web"}}}).GetListMessages().GetMessages()
	if len(list) != 5 || list[0].GetId() != m5.GetId() || list[4].GetId() != m.GetId() {
		t.Fatalf("web's messages: %v", list)
	}

	// Messages outlive a restart.
	e.stop()
	e.start()
	c = e.dialUnix()
	if got := message(m.GetId()); got.GetReply() != "Port 8080." {
		t.Fatalf("after a restart: %v", got)
	}
}

// The reply is the last answer of the turn: a subagent's report in it
// does not end it, a message someone typed does.
func TestLastAnswer(t *testing.T) {
	a := func(s string) transcript.Entry { return transcript.Entry{Kind: transcript.Assistant, Text: s} }
	tool := transcript.Entry{Kind: transcript.Tool, Text: "ls"}
	for _, tc := range []struct {
		name string
		es   []transcript.Entry
		want string
	}{
		{"none", nil, ""},
		{"only tools", []transcript.Entry{tool}, ""},
		{"last run", []transcript.Entry{a("looking"), tool, a("one"), a("two")}, "one\n\ntwo"},
		{"text before the last tool", []transcript.Entry{a("done"), tool}, "done"},
		{"subagent report", []transcript.Entry{a("started a helper"), {Kind: transcript.Message, Name: "a55", Output: "report"}, a("all good")}, "all good"},
		{"typed mid-turn", []transcript.Entry{a("looking"), {Kind: transcript.User, Text: "also this", MidTurn: true}, a("both done")}, "both done"},
		{"fleet message mid-turn", []transcript.Entry{tool, {Kind: transcript.Message, ID: "m2", Name: "x", MidTurn: true}, a("both done")}, "both done"},
		{"next turn", []transcript.Entry{a("mine"), {Kind: transcript.User, Text: "next"}, a("theirs")}, "mine"},
		{"next fleet message", []transcript.Entry{a("mine"), {Kind: transcript.Message, ID: "m2", Name: "x"}, a("theirs")}, "mine"},
	} {
		if got := lastAnswer(tc.es); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A turn that ends without text answers with nothing, once the receiver
// stayed done a while; a message its transcript never shows fails.
func TestMessageNoAnswer(t *testing.T) {
	oldInterval, oldSettle, oldEmpty, oldLost := queueInterval, queueSettle, busEmpty, busLost
	queueInterval, queueSettle, busEmpty, busLost = 50*time.Millisecond, 150*time.Millisecond, 1500*time.Millisecond, 1500*time.Millisecond
	t.Cleanup(func() { queueInterval, queueSettle, busEmpty, busLost = oldInterval, oldSettle, oldEmpty, oldLost })

	e := newEnv(t)
	c := e.dialUnix()
	web := newBusAgent(t, c, "web")
	state := func(id string) *fleetv1.BusMessage {
		t.Helper()
		return c.ok(waitReq(id, time.Millisecond)).GetWaitMessage().GetMessage()
	}

	m := c.ok(sendReq(&fleetv1.SendMessageRequest{To: "web", Text: "Just look"})).GetSendMessage().GetMessage()
	web.waitTyped("the message", m.GetId())
	waitFor(t, "delivered", func() bool { return state(m.GetId()).GetState() == busDelivered })
	web.turn(m.GetId())
	time.Sleep(busEmpty / 2)
	if got := state(m.GetId()); got.GetState() != busDelivered {
		t.Fatalf("answered with nothing at once: %v", got)
	}
	got := c.ok(waitReq(m.GetId(), 10*time.Second)).GetWaitMessage().GetMessage()
	if got.GetState() != busAnswered || got.GetReply() != "" {
		t.Fatalf("no answer: %v", got)
	}

	m2 := c.ok(sendReq(&fleetv1.SendMessageRequest{To: "web", Text: "Look again"})).GetSendMessage().GetMessage()
	web.waitTyped("the second message", m2.GetId())
	waitFor(t, "delivered", func() bool { return state(m2.GetId()).GetState() == busDelivered })
	web.hook("working", "")
	web.hook("idle", "") // the transcript never shows it
	got = c.ok(waitReq(m2.GetId(), 10*time.Second)).GetWaitMessage().GetMessage()
	if got.GetState() != busFailed || !strings.Contains(got.GetStateDetail(), "never showed") {
		t.Fatalf("lost: %v", got)
	}
}
