package daemon

// Messages between agents (`fleet msg`, SendMessageRequest): an agent
// asks another, by name or by the folder it works in, and gets its answer
// back. The daemon is the bus. A message joins the receiver's queue
// (queue.go) and is typed in, wrapped as a transcript.FleetMessage that
// says who sent it, once the receiver is done with its turn; an agent the
// daemon starts for a message gets it as its first prompt. When the
// receiver is done with the turn the message started, its last answer of
// that turn, read from its transcript after the message, is the reply.
// The reply goes to a client waiting for it (WaitMessageRequest), else
// into the sender's session through its queue. A reply is never answered
// in turn, so two agents cannot keep each other busy; agents started for
// messages may start others only maxBusDepth deep.
//
// A message to an agent on another fleet machine (SendMessageRequest.
// machine) goes to that machine's daemon over the dashboards' link
// (web/messages.go), which delivers it as its own and tells this daemon
// what becomes of it (tellOrigins -> messageState): both keep the message,
// each under its own id. Its reply then goes on here as a local one's.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/config"
	"fleet/internal/transcript"
	"fleet/internal/web"
)

// Variables for tests.
var (
	// busLost is how long a receiver may be done with its turn while its
	// transcript does not show the message before the message fails.
	busLost = 2 * time.Minute
	// busKeep is how long answered and failed messages are kept.
	busKeep = 7 * 24 * time.Hour
	// busEmpty is how long a receiver whose turn on a message shows no
	// answer must stay done before that counts as its answer: a new agent
	// can look idle for a moment before its first turn starts.
	busEmpty = 30 * time.Second
	// busRetell is how long after a failed try the daemon of another
	// machine is told a message's state again, doubling up to busRetellMax.
	busRetell    = 30 * time.Second
	busRetellMax = 10 * time.Minute
)

const (
	// maxBusKept caps the messages kept; pending ones are never dropped.
	maxBusKept = 500
	// maxBusDepth caps chains of agents started for messages: an agent a
	// person started is 0 deep, one it started for a message 1, and so on.
	maxBusDepth = 3
	// maxReply caps a reply, in bytes.
	maxReply = 32 << 10
	// maxAnswerScan bounds how much of a transcript is read back for an
	// answer.
	maxAnswerScan = 32 << 20
	// defaultBusAdapter starts agents for a person's messages.
	defaultBusAdapter = "claude"
	// boardName is who messages from the board are from.
	boardName = "board"
)

const (
	busQueued    = fleetv1.BusMessageState_BUS_MESSAGE_STATE_QUEUED
	busDelivered = fleetv1.BusMessageState_BUS_MESSAGE_STATE_DELIVERED
	busAnswered  = fleetv1.BusMessageState_BUS_MESSAGE_STATE_ANSWERED
	busFailed    = fleetv1.BusMessageState_BUS_MESSAGE_STATE_FAILED
)

// busMsg is a message between agents, persisted in messages.json.
type busMsg struct {
	ID string `json:"id"`
	// From is the sending agent's id ("" for a person), FromName its name
	// and FromFolder where it worked when it sent the message.
	From       string `json:"from,omitempty"`
	FromName   string `json:"from_name,omitempty"`
	FromFolder string `json:"from_folder,omitempty"`
	// To is the receiving agent's id, "" while it is being started.
	To            string                  `json:"to"`
	ToName        string                  `json:"to_name"`
	Text          string                  `json:"text"`
	State         fleetv1.BusMessageState `json:"state"`
	Detail        string                  `json:"detail,omitempty"`
	Started       bool                    `json:"started,omitempty"`
	NoReply       bool                    `json:"no_reply,omitempty"`
	CreatedAtMs   int64                   `json:"created_at_ms"`
	DeliveredAtMs int64                   `json:"delivered_at_ms,omitempty"`
	AnsweredAtMs  int64                   `json:"answered_at_ms,omitempty"`
	Reply         string                  `json:"reply,omitempty"`
	// ReplySent: the reply (or the failure) reached a waiting client or
	// was queued for the sender.
	ReplySent bool `json:"reply_sent,omitempty"`

	// A message to an agent on another fleet machine: ToMachine is that
	// machine's daemon id, ToMachineName its name, RemoteID the message's
	// id there. To is "" then, ToName the receiver there.
	ToMachine     string `json:"to_machine,omitempty"`
	ToMachineName string `json:"to_machine_name,omitempty"`
	RemoteID      string `json:"remote_id,omitempty"`
	// A message from an agent on another fleet machine: Origin is that
	// machine's daemon id, FromMachine its name, OriginID the message's id
	// there. From is "" then, FromName the sender there. Told is the state
	// that daemon was last told (tellOrigins).
	Origin      string                  `json:"origin,omitempty"`
	FromMachine string                  `json:"from_machine,omitempty"`
	OriginID    string                  `json:"origin_id,omitempty"`
	Told        fleetv1.BusMessageState `json:"told,omitempty"`
	// A message from the board (board.go), FromName then being boardName:
	// Task is the thread it is about. News that the board on machine
	// NewsFrom handed out has its id there in News and, for news of a
	// post, that one's in Post; NewsTold: that machine heard it was told.
	Task     uint32 `json:"task,omitempty"`
	News     uint32 `json:"news,omitempty"`
	NewsFrom string `json:"news_from,omitempty"`
	NewsTold bool   `json:"news_told,omitempty"`
	Post     uint32 `json:"post,omitempty"`

	// tellAfter is when to try telling it again after tellTries failed.
	tellAfter time.Time
	tellTries int
}

func (b *busMsg) done() bool { return b.State == busAnswered || b.State == busFailed }

func (b *busMsg) proto() *fleetv1.BusMessage {
	return &fleetv1.BusMessage{
		Id: b.ID, From: b.From, FromName: b.FromName, To: b.To, ToName: b.ToName, Text: b.Text,
		State: b.State, StateDetail: b.Detail, Started: b.Started, NoReply: b.NoReply,
		CreatedAtMs: b.CreatedAtMs, DeliveredAtMs: b.DeliveredAtMs, AnsweredAtMs: b.AnsweredAtMs, Reply: b.Reply,
		ToMachine: b.ToMachineName, FromMachine: b.FromMachine,
	}
}

// sender names who sent b, with the machine when it is another one.
func (b *busMsg) sender() string {
	return transcript.FleetMessage{From: b.FromName, Machine: b.FromMachine}.Sender()
}

// receiver names who b went to, with the machine when it is another one.
func (b *busMsg) receiver() string {
	return transcript.FleetMessage{From: b.ToName, Machine: b.ToMachineName}.Sender()
}

// request is the message as typed into the receiver's session.
func (b *busMsg) request() string {
	return transcript.FleetMessage{ID: b.ID, From: b.FromName, Folder: b.FromFolder, Machine: b.FromMachine, Text: b.Text, NoReply: b.NoReply, Task: b.Task}.String()
}

// reply is the answer (or the failure) as typed into the sender's session.
func (b *busMsg) reply() string {
	if b.State == busFailed {
		return transcript.FleetMessage{ReplyTo: b.ID, From: b.ToName, Machine: b.ToMachineName, Text: b.Detail, Failed: true}.String()
	}
	text := b.Reply
	if strings.TrimSpace(text) == "" {
		text = "(" + b.receiver() + " ended its turn without an answer.)"
	}
	return transcript.FleetMessage{ReplyTo: b.ID, From: b.ToName, Machine: b.ToMachineName, Text: text}.String()
}

// busWaiter is a client waiting for a message's reply.
type busWaiter struct {
	ch chan struct{} // closed when the message is done
}

// loadBus reads messages.json.
func (m *manager) loadBus() error {
	m.bus, m.busWaiters = map[string]*busMsg{}, map[string]map[*busWaiter]struct{}{}
	m.busPath = config.Path("messages.json")
	data, err := os.ReadFile(m.busPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*busMsg
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("%s: %w", m.busPath, err)
	}
	for _, b := range list {
		// A message whose receiver was being started when the daemon
		// stopped has none; one to another machine has its id there once
		// that machine took it.
		if b.ID != "" && (b.To != "" || b.ToMachine != "" && (b.RemoteID != "" || b.done())) {
			m.bus[b.ID] = b
		}
	}
	return nil
}

// saveBusLocked prunes the messages and writes messages.json.
func (m *manager) saveBusLocked() {
	list := m.busSortedLocked()
	old := time.Now().Add(-busKeep).UnixMilli()
	kept := list[:0]
	for i, b := range list {
		// Newest first: everything after maxBusKept, or done long ago, goes.
		if b.done() && (i >= maxBusKept || max(b.AnsweredAtMs, b.CreatedAtMs) < old) {
			delete(m.bus, b.ID)
			continue
		}
		kept = append(kept, b)
	}
	data, err := json.MarshalIndent(kept, "", "  ")
	if err == nil {
		err = writeFileAtomic(m.busPath, data)
	}
	if err != nil {
		m.d.log.Error("saving messages failed", "err", err)
	}
}

// busSortedLocked returns the messages, newest first.
func (m *manager) busSortedLocked() []*busMsg {
	out := make([]*busMsg, 0, len(m.bus))
	for _, b := range m.bus {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAtMs != out[j].CreatedAtMs {
			return out[i].CreatedAtMs > out[j].CreatedAtMs
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// newBusIDLocked returns an unused message id.
func (m *manager) newBusIDLocked() string {
	for {
		var b [4]byte
		_, _ = rand.Read(b[:])
		id := "m" + hex.EncodeToString(b[:])
		if _, taken := m.bus[id]; !taken {
			return id
		}
	}
}

// sendMessage handles a SendMessageRequest.
func (m *manager) sendMessage(ctx context.Context, req *fleetv1.SendMessageRequest) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	text, err := messageText(req.GetText())
	if err != nil {
		return nil, nil, err
	}
	start := &fleetv1.RunAgentRequest{}
	if req.GetStart() != nil {
		start = cloneRunRequest(req.GetStart())
	}
	m.mu.Lock()
	b := &busMsg{Text: text, NoReply: req.GetNoReply(), CreatedAtMs: time.Now().UnixMilli()}
	var s sender
	if id := req.GetFrom(); id != "" {
		from := m.agents[id]
		if from == nil || !from.live() {
			m.mu.Unlock()
			return nil, nil, errf(codeNotFound, "no running agent %q sends this message (FLEET_AGENT_ID)", id)
		}
		b.From, b.FromName, b.FromFolder = from.ID, from.Name, from.Path
		s = sender{rec: from, name: from.Name, depth: from.Depth, adapter: from.Adapter}
	}
	m.mu.Unlock()
	if req.GetMachine() != "" {
		return m.sendRemote(ctx, b, s, req.GetMachine(), req.GetTo(), start, req.GetNewAgent())
	}
	return m.route(ctx, b, s, req.GetTo(), start, req.GetNewAgent())
}

// messageText checks a message's text and returns it trimmed.
func messageText(text string) (string, error) {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return "", errf(codeInvalid, "the message is empty")
	case !utf8.ValidString(text):
		return "", errf(codeInvalid, "the message is not valid UTF-8")
	case utf8.RuneCountInString(text) > maxQueued:
		return "", errf(codeInvalid, "the message is %d characters long, at most %d can be sent", utf8.RuneCountInString(text), maxQueued)
	}
	return text, nil
}

// sender is who sends a message.
type sender struct {
	// rec is the sending agent when it runs on this machine.
	rec *agentRec
	// name is the sending agent's name, "" for a person; depth how deep
	// it was started for messages, adapter its agent CLI.
	name    string
	depth   int
	adapter string
}

// route delivers b to the agent ref names (an id or name; a root's name
// is that root's folder), else to the agent working in the folder in
// start, or to one started there for it.
func (m *manager) route(ctx context.Context, b *busMsg, s sender, ref string, start *fleetv1.RunAgentRequest, newAgent bool) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	cfg := m.d.config()
	var to *agentRec
	if ref != "" {
		m.mu.Lock()
		a := m.findLocked(ref)
		switch {
		case a != nil && a.live():
			to = a
		case rootNamed(cfg, ref):
			start.Root, start.Path, start.AbsolutePath = ref, ".", ""
		case a != nil:
			m.mu.Unlock()
			return nil, nil, errf(codeNotFound, "agent %s has ended; message its folder to start a new one", ref)
		default:
			m.mu.Unlock()
			return nil, nil, errf(codeNotFound, "no running agent and no root named %q", ref)
		}
		m.mu.Unlock()
	}
	if to == nil {
		if start.GetRoot() == "" && start.GetAbsolutePath() == "" {
			return nil, nil, errf(codeInvalid, "an agent or a folder to send the message to is required")
		}
		_, dir, err := cfg.Resolve(start.GetRoot(), start.GetPath(), start.GetAbsolutePath())
		if err != nil {
			return nil, nil, resolveErr(err)
		}
		if !newAgent {
			if to, err = m.agentIn(dir, s.rec); err != nil {
				return nil, nil, err
			}
		}
		if to == nil {
			return m.startFor(ctx, b, s, start)
		}
	}
	if s.rec != nil && to.ID == s.rec.ID {
		return nil, nil, errf(codeInvalid, "%s cannot send a message to itself", s.rec.Name)
	}
	return m.queueFor(b, to)
}

// sendRemote hands b to the daemon of the fleet machine named machine,
// for the agent ref or the folder in start there, and keeps it here too:
// that daemon tells this one what becomes of it (messageState), and the
// reply goes on from here as a local one's does.
func (m *manager) sendRemote(ctx context.Context, b *busMsg, s sender, machine, ref string, start *fleetv1.RunAgentRequest, newAgent bool) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	w := m.d.web
	if w == nil {
		return nil, nil, errf(codeUnavailable, "the dashboard is off on this machine, and messages to other machines go through it (web in config.toml)")
	}
	if ref == "" && start.GetRoot() == "" && start.GetAbsolutePath() == "" {
		return nil, nil, errf(codeInvalid, "an agent or a folder to send the message to is required")
	}
	peer, err := w.FindMachine(ctx, machine)
	if err != nil {
		return nil, nil, peerErr(err)
	}
	info := m.d.info()
	m.mu.Lock()
	// Kept before it goes, so a state that comes back early finds it.
	b.ID, b.State = m.newBusIDLocked(), busQueued
	b.ToMachine, b.ToMachineName, b.ToName = peer.ID, peer.Label(), ref
	m.bus[b.ID] = b
	m.mu.Unlock()
	rm := web.RemoteMessage{
		Origin: info.GetServerId(), OriginName: info.GetServerName(), ID: b.ID,
		From: s.name, FromFolder: b.FromFolder, FromAdapter: s.adapter, Depth: s.depth,
		Text: b.Text, NoReply: b.NoReply, NewAgent: newAgent, To: ref, Start: start,
	}
	got, a, err := w.SendMessage(ctx, peer, rm)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		delete(m.bus, b.ID)
		return nil, nil, peerErr(err)
	}
	b.RemoteID, b.ToName, b.Started = got.GetId(), got.GetToName(), got.GetStarted()
	if !b.done() {
		m.applyStateLocked(b, got.GetState(), got.GetReply(), got.GetStateDetail())
	}
	m.saveBusLocked()
	m.d.log.Info("sent a message to another machine", "message", b.ID, "from", b.From, "machine", peer.Label(), "there", b.RemoteID)
	return b.proto(), a, nil
}

// peerErr turns an error from another machine's daemon (a *web.Error)
// into one for the client.
func peerErr(err error) error {
	var e *web.Error
	if !errors.As(err, &e) {
		return err
	}
	switch e.Status {
	case http.StatusBadRequest:
		return errf(codeInvalid, "%s", e.Msg)
	case http.StatusNotFound:
		return errf(codeNotFound, "%s", e.Msg)
	case http.StatusForbidden:
		return errf(codeDenied, "%s", e.Msg)
	}
	return errf(codeUnavailable, "%s", e.Msg)
}

// receiveMessage delivers a message from another fleet machine here, as
// sendMessage does one sent here.
func (m *manager) receiveMessage(ctx context.Context, rm web.RemoteMessage) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	text, err := messageText(rm.Text)
	if err != nil {
		return nil, nil, err
	}
	if rm.Origin == m.d.server.ID {
		return nil, nil, errf(codeInvalid, "a message from this machine itself")
	}
	m.mu.Lock()
	for _, b := range m.bus {
		// Sent again: what became of it the first time.
		if b.Origin == rm.Origin && b.OriginID == rm.ID {
			p, a := b.proto(), m.agents[b.To]
			m.mu.Unlock()
			if a == nil {
				return p, &fleetv1.Agent{Id: p.GetTo(), Name: p.GetToName()}, nil
			}
			return p, a.proto(), nil
		}
	}
	m.mu.Unlock()
	start := &fleetv1.RunAgentRequest{}
	if rm.Start != nil {
		start = cloneRunRequest(rm.Start)
	}
	if p := start.GetAbsolutePath(); p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
		start.AbsolutePath = filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	origin := rm.OriginName
	if origin == "" {
		origin = rm.Origin[:min(len(rm.Origin), 12)]
	}
	b := &busMsg{
		Text: text, NoReply: rm.NoReply, CreatedAtMs: time.Now().UnixMilli(),
		FromName: rm.From, FromFolder: rm.FromFolder, FromMachine: origin, Origin: rm.Origin, OriginID: rm.ID,
	}
	p, a, err := m.route(ctx, b, sender{name: rm.From, depth: rm.Depth, adapter: rm.FromAdapter}, rm.To, start, rm.NewAgent)
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	b.Told = p.GetState() // the sender learns it from the reply
	m.saveBusLocked()
	m.mu.Unlock()
	return p, a, nil
}

// messageState takes what the daemon of another machine says became of a
// message sent there.
func (m *manager) messageState(st web.RemoteState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.bus[st.ID]
	if b == nil || b.ToMachine == "" || b.ToMachine != st.Machine {
		return errf(codeNotFound, "no message %q went to that machine", st.ID)
	}
	if b.done() {
		return nil
	}
	if st.ToName != "" {
		b.ToName = st.ToName
	}
	if b.RemoteID == "" {
		b.RemoteID = st.RemoteID
	}
	m.applyStateLocked(b, st.State, st.Reply, st.Detail)
	m.saveBusLocked()
	return nil
}

// applyStateLocked moves b, a message to another machine, to the state
// that machine's daemon reports, and hands it on once it is done.
func (m *manager) applyStateLocked(b *busMsg, state fleetv1.BusMessageState, reply, detail string) {
	switch state {
	case busDelivered:
		if b.State == busQueued {
			b.State, b.DeliveredAtMs = busDelivered, time.Now().UnixMilli()
		}
	case busAnswered:
		if b.DeliveredAtMs == 0 {
			b.DeliveredAtMs = time.Now().UnixMilli()
		}
		m.answerLocked(b, reply)
	case busFailed:
		if detail == "" {
			detail = b.receiver() + " did not answer"
		}
		m.failLocked(b, detail)
	}
}

// tellOrigins tells the daemons of other machines what became of the
// messages they sent here, in the background: each change once, a failed
// try again later.
func (m *manager) tellOrigins(ctx context.Context) {
	w := m.d.web
	if w == nil || !m.telling.CompareAndSwap(false, true) {
		return
	}
	type tell struct {
		b      *busMsg
		origin string
		st     web.RemoteState
	}
	now := time.Now()
	self := m.d.server.ID
	var due []tell
	m.mu.Lock()
	for _, b := range m.bus {
		if b.Origin == "" || b.State == busQueued || b.Told == b.State || now.Before(b.tellAfter) {
			continue
		}
		due = append(due, tell{b, b.Origin, web.RemoteState{
			Machine: self, ID: b.OriginID, RemoteID: b.ID, ToName: b.ToName,
			State: b.State, Reply: b.Reply, Detail: b.Detail,
		}})
	}
	m.mu.Unlock()
	if len(due) == 0 {
		m.telling.Store(false)
		return
	}
	go func() {
		defer m.telling.Store(false)
		for _, t := range due {
			err := w.SendMessageState(ctx, t.origin, t.st)
			if ctx.Err() != nil {
				return
			}
			m.mu.Lock()
			switch {
			case err == nil, errors.Is(err, web.ErrNoMessage):
				if err != nil {
					m.d.log.Info("the machine that sent a message does not know it", "message", t.b.ID, "machine", t.b.FromMachine)
				}
				t.b.Told, t.b.tellTries = t.st.State, 0
				m.saveBusLocked()
			default:
				t.b.tellTries++
				t.b.tellAfter = time.Now().Add(min(busRetell<<min(t.b.tellTries-1, 10), busRetellMax))
				m.d.log.Debug("telling a message's state failed", "message", t.b.ID, "machine", t.b.FromMachine, "err", err)
			}
			m.mu.Unlock()
		}
	}()
}

// agentIn picks the live agent working in folder dir, other than the
// sender: the only one, or the one the sender last wrote to. It returns
// nil if none works there.
func (m *manager) agentIn(dir string, from *agentRec) (*agentRec, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var in []*agentRec
	for _, a := range m.sortedLocked() {
		if a.live() && !a.busy && a.Path == dir && (from == nil || a.ID != from.ID) {
			in = append(in, a)
		}
	}
	switch len(in) {
	case 0:
		return nil, nil
	case 1:
		return in[0], nil
	}
	if from != nil {
		for _, b := range m.busSortedLocked() {
			if b.From != from.ID {
				continue
			}
			if i := slices.IndexFunc(in, func(a *agentRec) bool { return a.ID == b.To }); i >= 0 {
				return in[i], nil
			}
		}
	}
	names := make([]string, len(in))
	for i, a := range in {
		names[i] = a.Name + " (" + stateWord(a.State) + ")"
	}
	return nil, errf(codeInvalid, "%d agents work in %s: %s; send to one by name, or start a new one (--new)",
		len(in), dir, strings.Join(names, ", "))
}

// rootNamed reports whether cfg has a root named name.
func rootNamed(cfg config.Config, name string) bool {
	_, ok := cfg.RootByName(name)
	return ok
}

// stateWord names an agent state in a message.
func stateWord(s fleetv1.AgentState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "AGENT_STATE_"))
}

// readsAnswers reports whether the daemon can read an agent's answers:
// its adapter reports the end of its turns and keeps a transcript.
func (m *manager) readsAnswers(adapterID string) (adapter.Adapter, bool) {
	ad, ok := m.d.opts.Adapters.Get(adapterID)
	if !ok {
		return nil, false
	}
	_, t := ad.(adapter.Transcripter)
	return ad, t && ad.Capabilities().ActivityState
}

// queueFor queues message b for the live agent to.
func (m *manager) queueFor(b *busMsg, to *agentRec) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	ad, reads := m.readsAnswers(to.Adapter)
	switch {
	case ad == nil || !ad.Capabilities().ActivityState:
		return nil, nil, errf(codeInvalid, "agent %s reports no end of its turns: a message would never go in", to.Name)
	case !reads && !b.NoReply:
		return nil, nil, errf(codeInvalid, "fleet cannot read the answers of agent %s; send with no reply (--no-reply)", to.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !to.live() {
		return nil, nil, errf(codeInvalid, "agent %s has ended", to.Name)
	}
	if len(to.Queue) >= maxQueue {
		return nil, nil, errf(codeInvalid, "%d messages wait for %s already, the most an agent can have", len(to.Queue), to.Name)
	}
	b.ID, b.To, b.ToName, b.State = m.newBusIDLocked(), to.ID, to.Name, busQueued
	m.bus[b.ID] = b
	to.Queue = append(to.Queue, queued{ID: queueID(to.Queue), Text: b.Text, AddedAtMs: b.CreatedAtMs, Message: b.ID, From: b.sender()})
	m.queueChangedLocked(to)
	m.saveBusLocked()
	m.d.log.Info("queued a message", "message", b.ID, "from", b.From, "to", to.ID)
	return b.proto(), to.proto(), nil
}

// startFor starts an agent for message b with start's settings: the
// message is its first prompt, or the first in its queue for adapters that
// take none.
func (m *manager) startFor(ctx context.Context, b *busMsg, s sender, start *fleetv1.RunAgentRequest) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	depth := 0
	if s.name != "" {
		if depth = s.depth + 1; depth > maxBusDepth {
			return nil, nil, errf(codeDenied, "%s was started for a message %d deep already: it may message running agents but start no more", s.name, s.depth)
		}
	}
	if start.GetAdapter() == "" {
		start.Adapter = defaultBusAdapter
		if s.adapter != "" {
			if _, ok := m.readsAnswers(s.adapter); ok {
				start.Adapter = s.adapter
			}
		}
	}
	ad, reads := m.readsAnswers(start.GetAdapter())
	switch {
	case ad == nil:
		return nil, nil, errf(codeNotFound, "unknown adapter %q", start.GetAdapter())
	case !ad.Capabilities().ActivityState:
		return nil, nil, errf(codeInvalid, "%s reports no end of its turns: it cannot be sent messages", ad.DisplayName())
	case !reads && !b.NoReply:
		return nil, nil, errf(codeInvalid, "fleet cannot read the answers of %s; send with no reply (--no-reply)", ad.DisplayName())
	}
	// The id goes into the prompt, so the message is reserved first.
	m.mu.Lock()
	b.ID, b.Started, b.State = m.newBusIDLocked(), true, busQueued
	m.bus[b.ID] = b
	m.mu.Unlock()

	prompt := ad.Capabilities().InitialPrompt
	if prompt {
		start.Prompt = b.request()
	} else {
		start.Prompt = ""
	}
	start.Images = nil
	x := launchExtra{depth: depth, board: b.Task}
	if s.rec != nil {
		x.startedBy = s.rec.ID
	}
	a, err := m.runWith(ctx, start, x)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		delete(m.bus, b.ID)
		return nil, nil, err
	}
	b.To, b.ToName = a.GetId(), a.GetName()
	rec := m.agents[a.GetId()]
	switch {
	case rec == nil || !rec.live():
		b.State, b.Detail, b.AnsweredAtMs = busFailed, a.GetName()+" ended right after its start", time.Now().UnixMilli()
	case prompt:
		b.State, b.DeliveredAtMs = busDelivered, rec.StartedAtMs
		if b.NoReply {
			b.State, b.AnsweredAtMs = busAnswered, b.DeliveredAtMs
		}
	default:
		rec.Queue = append(rec.Queue, queued{ID: queueID(rec.Queue), Text: b.Text, AddedAtMs: b.CreatedAtMs, Message: b.ID, From: b.sender()})
		m.queueChangedLocked(rec)
	}
	m.saveBusLocked()
	m.d.log.Info("started an agent for a message", "message", b.ID, "from", b.From, "to", b.To)
	if rec != nil {
		return b.proto(), rec.proto(), nil
	}
	return b.proto(), a, nil
}

// cloneRunRequest copies the fields of r a message's agent is started with.
func cloneRunRequest(r *fleetv1.RunAgentRequest) *fleetv1.RunAgentRequest {
	return &fleetv1.RunAgentRequest{
		Adapter: r.GetAdapter(), Root: r.GetRoot(), Path: r.GetPath(), AbsolutePath: r.GetAbsolutePath(),
		Name: r.GetName(), Isolation: r.GetIsolation(), Branch: r.GetBranch(), ExtraArgs: r.GetExtraArgs(),
		Cols: r.GetCols(), Rows: r.GetRows(), Sandbox: r.GetSandbox(), CloneUrl: r.GetCloneUrl(),
		Model: r.GetModel(), Effort: r.GetEffort(),
	}
}

// busDeliveredLocked records that the queued message id was typed in.
func (m *manager) busDeliveredLocked(id string) {
	b := m.bus[id]
	if b == nil || b.State != busQueued {
		return
	}
	b.State, b.DeliveredAtMs = busDelivered, time.Now().UnixMilli()
	if b.NoReply {
		b.State, b.AnsweredAtMs = busAnswered, b.DeliveredAtMs
		m.notifyLocked(b)
	}
	m.saveBusLocked()
}

// busUnqueuedLocked fails the message id, taken off its receiver's queue.
func (m *manager) busUnqueuedLocked(id string) {
	if b := m.bus[id]; b != nil && b.State == busQueued {
		m.failLocked(b, "the message was taken off "+b.ToName+"'s queue")
	}
}

// failLocked ends b with a failure and tells the sender.
func (m *manager) failLocked(b *busMsg, detail string) {
	b.State, b.Detail, b.AnsweredAtMs = busFailed, detail, time.Now().UnixMilli()
	m.d.log.Info("a message failed", "message", b.ID, "detail", detail)
	m.notifyLocked(b)
	m.saveBusLocked()
}

// answerLocked ends b with the receiver's answer and sends it on.
func (m *manager) answerLocked(b *busMsg, answer string) {
	b.State, b.Reply, b.AnsweredAtMs = busAnswered, transcript.Clip(strings.TrimSpace(answer), maxReply), time.Now().UnixMilli()
	m.d.log.Info("a message was answered", "message", b.ID, "by", b.receiver())
	m.notifyLocked(b)
	m.saveBusLocked()
}

// notifyLocked hands the done message b to the clients waiting for it, or
// else to its sender's session.
func (m *manager) notifyLocked(b *busMsg) {
	if ws := m.busWaiters[b.ID]; len(ws) > 0 {
		for w := range ws {
			close(w.ch)
		}
		delete(m.busWaiters, b.ID)
		return
	}
	m.replyToSessionLocked(b)
}

// replyToSessionLocked queues b's reply for its sender, once, unless no
// reply is wanted (a failure is still told).
func (m *manager) replyToSessionLocked(b *busMsg) {
	if b.ReplySent || b.From == "" || (b.NoReply && b.State != busFailed) {
		return
	}
	a := m.agents[b.From]
	if a == nil || !a.live() {
		return
	}
	if ad, ok := m.d.opts.Adapters.Get(a.Adapter); !ok || !ad.Capabilities().ActivityState {
		return
	}
	b.ReplySent = true
	text := b.Reply
	if b.State == busFailed {
		text = b.Detail
	}
	a.Queue = append(a.Queue, queued{ID: queueID(a.Queue), Text: text, AddedAtMs: time.Now().UnixMilli(), Message: b.ID, From: b.receiver(), Reply: true})
	m.queueChangedLocked(a)
}

// queuedText is what typing q into a session sends: a message from
// another agent comes wrapped.
func (m *manager) queuedTextLocked(q queued) string {
	b := m.bus[q.Message]
	switch {
	case b == nil:
		return q.Text
	case q.Reply:
		return b.reply()
	}
	return b.request()
}

// waitMessage waits until message id is done, ctx ends or timeout
// passes, and returns it as it is then. taken reports, once the reply
// was handed on, whether the client got it: if not, it goes to the
// sender's session.
func (m *manager) waitMessage(ctx context.Context, id string, timeout time.Duration) (*fleetv1.BusMessage, func(taken bool), error) {
	m.mu.Lock()
	b := m.bus[id]
	if b == nil {
		m.mu.Unlock()
		return nil, nil, errf(codeNotFound, "no message %q", id)
	}
	if b.done() {
		p := b.proto()
		m.mu.Unlock()
		return p, func(bool) {}, nil
	}
	w := &busWaiter{ch: make(chan struct{})}
	if m.busWaiters[id] == nil {
		m.busWaiters[id] = map[*busWaiter]struct{}{}
	}
	m.busWaiters[id][w] = struct{}{}
	m.mu.Unlock()

	var expired <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		expired = t.C
	}
	notified := false
	select {
	case <-w.ch:
		notified = true
	case <-ctx.Done():
	case <-expired:
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ws := m.busWaiters[id]; ws != nil {
		delete(ws, w)
		if len(ws) == 0 {
			delete(m.busWaiters, id)
		}
	}
	p := b.proto()
	if !notified {
		return p, func(bool) {}, nil
	}
	return p, func(taken bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if taken {
			if !b.ReplySent {
				b.ReplySent = true
				m.saveBusLocked()
			}
			return
		}
		m.replyToSessionLocked(b)
	}, nil
}

// listMessages returns the messages from or to agent ref (all if ""),
// newest first, at most limit (0: all).
func (m *manager) listMessages(ref string, limit int) ([]*fleetv1.BusMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := ""
	if ref != "" {
		a, err := m.find(ref)
		if err != nil {
			return nil, err
		}
		id = a.ID
	}
	var out []*fleetv1.BusMessage
	for _, b := range m.busSortedLocked() {
		if id != "" && b.From != id && b.To != id {
			continue
		}
		if out = append(out, b.proto()); limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// checkMessages fails the messages whose receiver ended, and answers
// those whose receiver is done with the turn they started.
func (m *manager) checkMessages(ctx context.Context) {
	now := time.Now()
	var due []*busMsg
	idle := map[string]time.Time{} // since when each receiver in due is done
	m.mu.Lock()
	for _, b := range m.bus {
		if b.done() || b.To == "" {
			continue
		}
		a := m.agents[b.To]
		switch {
		case a == nil || !a.live():
			m.failLocked(b, b.ToName+" ended before it answered")
		case b.State == busQueued:
			if !slices.ContainsFunc(a.Queue, func(q queued) bool { return q.Message == b.ID && !q.Reply }) {
				m.failLocked(b, "the message was taken off "+b.ToName+"'s queue")
			}
		case queueReadyLocked(a) && !a.idleSince.IsZero() && now.Sub(a.idleSince) >= queueSettle && a.UpdatedAtMs > b.DeliveredAtMs:
			due = append(due, b)
			idle[a.ID] = a.idleSince
		}
	}
	m.mu.Unlock()
	for _, b := range due {
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		to := b.To
		m.mu.Unlock()
		if m.backgroundWork(to) {
			continue
		}
		answer, found := m.answerOf(to, b.ID)
		m.mu.Lock()
		switch {
		case b.State != busDelivered:
		case found && (strings.TrimSpace(answer) != "" || now.Sub(idle[to]) >= busEmpty):
			m.answerLocked(b, answer)
		case !found && now.Sub(idle[to]) >= busLost:
			m.failLocked(b, "the message never showed in "+b.ToName+"'s transcript")
		}
		m.mu.Unlock()
	}
}

// answerOf reads agent id's answer to message msg from its transcript:
// the last answer after the message, up to the next message the agent
// got. found is false while the transcript does not show the message.
func (m *manager) answerOf(id, msg string) (answer string, found bool) {
	_, path, parse, err := m.chat(id)
	if err != nil || path == "" {
		return "", false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	var after []transcript.Entry // the entries after the message, in order
	for before, read := fi.Size(), int64(0); before > 0 && read < maxAnswerScan; {
		p, err := transcript.Backward(path, before, parse)
		if err != nil || p.Start >= before {
			return "", false
		}
		read += before - p.Start
		before = p.Start
		i := slices.IndexFunc(p.Entries, func(e transcript.Entry) bool {
			return e.ID == msg && (e.Kind == transcript.Message || e.Kind == transcript.User)
		})
		if i < 0 {
			after = append(slices.Clone(p.Entries), after...)
			continue
		}
		after = append(slices.Clone(p.Entries[i+1:]), after...)
		return lastAnswer(after), true
	}
	return "", false
}

// lastAnswer is the last run of answer text in es before the next turn
// someone else started: a message that came in mid-turn, and one from
// another agent that is no fleet message (a subagent handing back its
// report), belong to the turn.
func lastAnswer(es []transcript.Entry) string {
	var run []string
	inRun := false
	for _, e := range es {
		switch {
		case !e.MidTurn && (e.Kind == transcript.User || e.Kind == transcript.Message && e.ID != ""):
			// A turn of its own: what someone typed, or a fleet message.
			return strings.Join(run, "\n\n")
		case e.Kind == transcript.Assistant:
			if !inRun {
				run, inRun = nil, true
			}
			if t := strings.TrimSpace(e.Text); t != "" {
				run = append(run, t)
			}
		case e.Kind == transcript.Title:
		default:
			inRun = false
		}
	}
	return strings.Join(run, "\n\n")
}

// agentBinDir returns <home>/bin, which holds only a link named fleet to
// the daemon's binary bin, made or fixed first.
func agentBinDir(bin string) (string, error) {
	if bin == "" {
		return "", errors.New("the daemon's binary is unknown")
	}
	dir := config.Path("bin")
	link := filepath.Join(dir, "fleet")
	if cur, err := os.Readlink(link); err == nil && cur == bin {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp := link + ".new"
	os.Remove(tmp)
	if err := os.Symlink(bin, tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return dir, nil
}

// busNote is what fleet tells every agent it starts about messaging
// others, and about the board if the fleet has one.
func busNote(name string, board bool) string {
	note := "You run in fleet as agent " + name + ". You can ask other agents for work with the fleet CLI: " +
		"`fleet msg <folder or agent> \"<message>\"` sends the message to the agent working in that folder " +
		"(fleet starts one there if none runs), and its answer comes back to you as a new message once it is done; " +
		"add --wait to wait for the answer instead. `fleet ls` lists the agents, `fleet msg --help` tells more. " +
		"`fleet msg --machine <machine> ...` reaches agents on another machine of the fleet (`fleet machines` lists them)."
	if board {
		note += " The fleet shares a board of projects and tasks: `fleet board tasks` lists the open ones, `fleet board tasks claim <id>` takes one, " +
			"`fleet board --help` tells more. On work of several steps or agents, `fleet progress set \"<work>\" Total=3/10` shows the user how far it is " +
			"on their dashboard (`fleet progress --help`); `fleet progress rm \"<work>\"` takes it off when it is over."
	}
	return note
}
