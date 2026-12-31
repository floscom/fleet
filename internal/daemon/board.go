package daemon

// The fleet's board (`fleet board`): projects and tasks every machine of
// the fleet shares (package board). One daemon keeps it, the one a person
// told to (`fleet board host --here`), in ~/.fleet/board.db; board.json
// says which one that is. The others pass their requests on to it
// (web/board.go). Every daemon, the keeper's too, keeps one request open
// there (SyncBoardRequest) that says what runs on its machine and brings
// what is to be done on it:
//
//   - news for its agents (a comment on the task one holds, the outcome of
//     one it made), typed into their sessions as messages from "board"
//     through their queues (bus.go);
//   - tasks assigned to its roots, for each of which it starts an agent,
//     which then holds the task.
//
// An agent started for a task is closed once the task is finished and the
// agent has been idle for a while ([board] close_after).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/board"
	"fleet/internal/config"
	"fleet/internal/web"
)

// Variables for tests.
var (
	// boardTick is how often this machine is looked at for changes the
	// board should hear of before the open sync ends.
	boardTick = 2 * time.Second
	// boardSearch is how often a daemon that knows no board looks for one.
	boardSearch = 10 * time.Minute
	// boardCloseCheck is how often agents of finished tasks are looked for.
	boardCloseCheck = time.Minute
)

const (
	// boardAgain is how long a search for the board holds.
	boardAgain = 20 * time.Second
	// boardRetryMax caps the pause after a failed sync.
	boardRetryMax = time.Minute
	// boardSweep is how often the keeper looks for machines that are lost.
	boardSweep = time.Minute
	// maxStartThread caps what an agent started for a task is shown of its
	// thread, in characters; it can read the rest.
	maxStartThread = 12000
)

const noBoard = "this fleet has no board yet. Run `fleet board host --here` on the machine that should keep it (one that is always on); the others find it by themselves"

// boardNode is this daemon's end of the board. It implements web.Board.
type boardNode struct {
	d    *daemon
	path string // board.json
	db   string // board.db
	// kick ends a pause of the sync loop: a keeper was found, or told.
	kick chan struct{}

	mu     sync.Mutex
	ctx    context.Context // the daemon's, set by run
	wg     sync.WaitGroup  // what serves the board, and starts agents
	keeper web.BoardKeeper
	// store is the board while this machine keeps it, stop ends serving it.
	store *board.Store
	stop  context.CancelFunc
	// broken says why the board kept here cannot be opened.
	broken string
	// looked is when the network was last searched for a keeper.
	looked time.Time
	// rev is the last revision seen, synced whether the last sync worked.
	rev    uint32
	synced bool
	// seen is how the board was then: what the dashboard shows while it is
	// out of reach.
	seen *fleetv1.BoardStatus
	// acks are news to report as told that have no message: their agent is
	// gone. starting are the tasks an agent is being started for.
	acks     []uint32
	starting map[uint32]bool
}

func newBoardNode(d *daemon) *boardNode {
	b := &boardNode{
		d: d, path: config.Path("board.json"), db: config.Path("board.db"),
		kick: make(chan struct{}, 1), starting: map[uint32]bool{},
	}
	data, err := os.ReadFile(b.path)
	if err == nil {
		err = json.Unmarshal(data, &b.keeper)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		d.log.Warn("board: the note of who keeps it is unreadable", "path", b.path, "err", err)
	}
	if b.keeper.ID == d.server.ID {
		if err := b.openLocked(); err != nil {
			d.log.Error("board: cannot be opened", "path", b.db, "err", err)
		}
	}
	return b
}

// openLocked opens the board kept here.
func (b *boardNode) openLocked() error {
	s, err := board.Open(b.db)
	if err != nil {
		b.broken = err.Error()
		return err
	}
	b.store, b.broken = s, ""
	b.keeper = web.BoardKeeper{ID: b.d.server.ID, Name: b.d.config().Name, SinceMs: s.Since()}
	return nil
}

func (b *boardNode) saveLocked() {
	data, err := json.MarshalIndent(b.keeper, "", "  ")
	if err == nil {
		err = writeFileAtomic(b.path, append(data, '\n'))
	}
	if err != nil {
		b.d.log.Error("board: saving who keeps it failed", "err", err)
	}
}

func (b *boardNode) poke() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// serveLocked has the other machines' requests fetched, until stop.
func (b *boardNode) serveLocked() {
	if b.ctx == nil || b.store == nil {
		return
	}
	ctx, stop := context.WithCancel(b.ctx)
	store := b.store
	b.stop = stop
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer store.Close()
		var wg sync.WaitGroup
		if w := b.d.web; w != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.ServeBoard(ctx)
			}()
		}
		t := time.NewTicker(boardSweep)
		defer t.Stop()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-t.C:
				if err := store.Sweep(ctx); err != nil && ctx.Err() == nil {
					b.d.log.Warn("board: giving back lost tasks failed", "err", err)
				}
			}
		}
		wg.Wait()
	}()
	b.d.log.Info("this machine keeps the fleet's board", "path", b.db)
}

// ---------------------------------------------------------------------------
// Who keeps the board

func (b *boardNode) Keeper() web.BoardKeeper {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.keeper
}

// KeptBy hears that k keeps the board (web.Board).
func (b *boardNode) KeptBy(k web.BoardKeeper) web.BoardKeeper {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur := b.keeper
	switch {
	case k.ID == "" || k.ID == b.d.server.ID || k == cur:
		return cur
	case cur.ID != "" && cur.ID != k.ID && cur.SinceMs >= k.SinceMs:
		return cur
	}
	if b.stop != nil {
		b.d.log.Warn("another machine was told to keep the fleet's board: this one stops", "machine", k.Name, "kept", b.db)
		b.stop()
	}
	b.keeper, b.store, b.stop, b.broken = k, nil, nil, ""
	b.saveLocked()
	b.poke()
	return k
}

// find looks for the keeper on the network, unless it just did.
func (b *boardNode) find(ctx context.Context) web.BoardKeeper {
	b.mu.Lock()
	k, w := b.keeper, b.d.web
	if k.ID != "" || w == nil || time.Since(b.looked) < boardAgain {
		b.mu.Unlock()
		return k
	}
	b.looked = time.Now()
	b.mu.Unlock()
	if k = w.FindBoard(ctx); k.ID == "" {
		return b.Keeper() // it may have found this daemon meanwhile
	}
	return b.KeptBy(k)
}

// forget drops the keeper k: it says it keeps no board (anymore).
func (b *boardNode) forget(k web.BoardKeeper) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.keeper == k && b.store == nil {
		b.keeper, b.looked = web.BoardKeeper{}, time.Time{}
		b.saveLocked()
	}
}

// keep makes this machine the keeper.
func (b *boardNode) keep(ctx context.Context, force bool) (*fleetv1.BoardResponse, error) {
	k := b.find(ctx)
	b.mu.Lock()
	switch {
	case b.store != nil:
		b.mu.Unlock()
		return b.statusOf(ctx, &fleetv1.BoardStatusRequest{})
	case k.ID != "" && k.ID != b.d.server.ID && !force:
		b.mu.Unlock()
		return nil, errf(codeInvalid, "%s keeps the fleet's board already. --force has this machine keep one instead, which starts without what is on that one", k.Name)
	}
	if err := b.openLocked(); err != nil {
		b.mu.Unlock()
		return nil, errf(codeUnavailable, "the board at %s cannot be opened: %v", b.db, err)
	}
	if err := b.store.Keep(); err != nil {
		b.store.Close()
		b.store = nil
		b.mu.Unlock()
		return nil, err
	}
	b.keeper.SinceMs, b.rev = b.store.Since(), 0
	b.saveLocked()
	b.serveLocked()
	b.mu.Unlock()
	b.poke()
	// The machine itself takes part from now on, not from its next look.
	if _, err := b.sync(ctx, 0, 0); err != nil {
		return nil, err
	}
	return b.statusOf(ctx, &fleetv1.BoardStatusRequest{})
}

// ---------------------------------------------------------------------------
// Requests

// boardErr turns the store's error into one for the client.
func boardErr(err error) error {
	var e *board.Error
	if !errors.As(err, &e) {
		return err
	}
	switch e.Kind {
	case board.NotFound:
		return errf(codeNotFound, "%s", e.Msg)
	case board.Denied:
		return errf(codeDenied, "%s", e.Msg)
	}
	return errf(codeInvalid, "%s", e.Msg)
}

// send has the board answer req, here or on the machine that keeps it.
func (b *boardNode) send(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	for try := 0; ; try++ {
		k := b.find(ctx)
		b.mu.Lock()
		store, broken := b.store, b.broken
		b.mu.Unlock()
		switch {
		case store != nil:
			resp, err := store.Do(ctx, req)
			return resp, boardErr(err)
		case broken != "":
			return nil, errf(codeUnavailable, "the board kept here cannot be opened: %s", broken)
		case k.ID == "":
			return nil, errf(codeNotFound, noBoard)
		case b.d.web == nil:
			return nil, errf(codeUnavailable, "the dashboard is off on this machine, and the board on %s is reached through it (web in config.toml)", k.Name)
		}
		resp, err := b.d.web.CallBoard(ctx, k, req)
		var e *web.Error
		if errors.As(err, &e) && e.Status == http.StatusGone && try == 0 {
			b.forget(k)
			continue
		}
		if err != nil {
			return nil, peerErr(err)
		}
		return resp, nil
	}
}

// Answer answers a request another daemon passed on (web.Board).
func (b *boardNode) Answer(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	b.mu.Lock()
	store := b.store
	b.mu.Unlock()
	if store == nil {
		return nil, &web.Error{Status: http.StatusGone, Msg: b.d.config().Name + " does not keep the fleet's board"}
	}
	resp, err := store.Do(ctx, req)
	return resp, webError(boardErr(err))
}

// Ask answers a request of the person at the dashboard (web.Board).
func (b *boardNode) Ask(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	resp, err := b.ask(ctx, "", req)
	return resp, webError(err)
}

// self is this daemon as the one who asks.
func (b *boardNode) self() *fleetv1.BoardActor {
	return &fleetv1.BoardActor{MachineId: b.d.server.ID, Machine: b.d.config().Name}
}

// actor is who asks: the agent id, or the person at this machine for "".
func (b *boardNode) actor(id string) (*fleetv1.BoardActor, error) {
	a := b.self()
	if id == "" {
		a.Name = userName()
		return a, nil
	}
	m := b.d.agents
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.agents[id]
	if rec == nil || !rec.live() {
		return nil, errf(codeNotFound, "no running agent %q asks this (FLEET_AGENT_ID)", id)
	}
	return b.agentActor(a, rec), nil
}

// agentActor is agent rec, on the machine of self.
func (b *boardNode) agentActor(self *fleetv1.BoardActor, rec *agentRec) *fleetv1.BoardActor {
	return &fleetv1.BoardActor{
		AgentId: rec.ID, Name: rec.Name, MachineId: self.GetMachineId(), Machine: self.GetMachine(),
		Root: rec.Root, Folder: rec.Path, Adapter: rec.Adapter, Depth: int32(rec.Depth),
	}
}

func userName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return filepath.Base(u.Username)
	}
	return "someone"
}

// ask answers a client's request, in the name of agent id or, for "", of
// the person. One that waits longer than the board holds a request is
// asked again until its time is up.
func (b *boardNode) ask(ctx context.Context, id string, in *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	a, err := b.actor(id)
	if err != nil {
		return nil, err
	}
	req := proto.Clone(in).(*fleetv1.BoardRequest)
	req.From, req.Actor = "", a
	switch op := req.GetOp().(type) {
	case *fleetv1.BoardRequest_Keep:
		if id != "" {
			return nil, errf(codeDenied, "which machine keeps the board is for the user to say: ask them to run `fleet board host --here` there")
		}
		return b.keep(ctx, op.Keep.GetForce())
	case *fleetv1.BoardRequest_Sync, *fleetv1.BoardRequest_Started:
		return nil, errf(codeInvalid, "only a daemon syncs with the board")
	case *fleetv1.BoardRequest_Status:
		return b.statusOf(ctx, op.Status)
	}
	left := func() uint32 { return 0 }
	set := func(uint32) {}
	switch op := req.GetOp().(type) {
	case *fleetv1.BoardRequest_Wait:
		left, set = until(op.Wait.GetTimeoutMs()), func(ms uint32) { op.Wait.TimeoutMs = ms }
	case *fleetv1.BoardRequest_Task:
		left, set = until(op.Task.GetTimeoutMs()), func(ms uint32) { op.Task.TimeoutMs = ms }
	}
	for {
		set(min(left(), uint32(board.MaxWait.Milliseconds())))
		resp, err := b.send(ctx, req)
		more := left() > 0 && ctx.Err() == nil
		switch op := req.GetOp().(type) {
		case *fleetv1.BoardRequest_Wait:
			if err == nil && len(resp.GetMessages()) == 0 && more {
				op.Wait.After = resp.GetStatus().GetLast()
				continue
			}
		case *fleetv1.BoardRequest_Task:
			if code, _ := errorCode(err); err != nil && code == codeNotFound && op.Task.GetId() == 0 && more && b.Keeper().ID != "" {
				continue // nothing is ready yet
			}
		}
		if err == nil && id != "" {
			b.hasRead(id, req, resp)
		}
		return resp, err
	}
}

// until returns how many of ms from now are left.
func until(ms uint32) func() uint32 {
	end := time.Now().Add(time.Duration(ms) * time.Millisecond)
	return func() uint32 { return uint32(max(0, time.Until(end).Milliseconds())) }
}

// statusOf says how the board is, also when there is none.
func (b *boardNode) statusOf(ctx context.Context, r *fleetv1.BoardStatusRequest) (*fleetv1.BoardResponse, error) {
	a, _ := b.actor("")
	resp, err := b.send(ctx, &fleetv1.BoardRequest{Actor: a, Op: &fleetv1.BoardRequest_Status{Status: r}})
	if err != nil {
		_, msg := errorCode(err)
		resp = &fleetv1.BoardResponse{Status: &fleetv1.BoardStatus{Error: msg}, You: a}
	}
	k := b.Keeper()
	resp.Status.KeeperId, resp.Status.Keeper, resp.Status.Here = k.ID, k.Name, k.ID == b.d.server.ID
	return resp, nil
}

// hasRead takes news off the queue of agent id that it has just read on
// the board: what it got there covers it.
func (b *boardNode) hasRead(id string, req *fleetv1.BoardRequest, resp *fleetv1.BoardResponse) {
	read := map[uint32]uint32{} // the last message read, by thread
	for _, m := range resp.GetMessages() {
		read[m.GetThread()] = m.GetId()
	}
	for _, th := range resp.GetThreads() {
		if n := len(th.GetMessages()); n > 0 && req.GetPost() == nil {
			read[th.GetId()] = th.GetMessages()[n-1].GetId()
		}
		if req.GetTask().GetAction() == fleetv1.BoardAction_BOARD_ACTION_COMPLETE {
			read[th.GetId()] = math.MaxUint32 // refused while anything is unread
		}
	}
	if len(read) == 0 {
		return
	}
	m := b.d.agents
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.agents[id]
	if a == nil {
		return
	}
	was := len(a.Queue)
	a.Queue = slices.DeleteFunc(a.Queue, func(q queued) bool {
		n := m.bus[q.Message]
		if n == nil || n.News == 0 || n.Post == 0 || n.Post > read[n.Task] {
			return false
		}
		n.State, n.AnsweredAtMs = busAnswered, time.Now().UnixMilli()
		return true
	})
	if len(a.Queue) != was {
		m.queueChangedLocked(a)
		m.saveBusLocked()
	}
}

// ---------------------------------------------------------------------------
// Sync

// run keeps this machine in touch with the board until ctx ends.
func (b *boardNode) run(ctx context.Context) {
	b.mu.Lock()
	b.ctx = ctx
	b.serveLocked()
	b.mu.Unlock()
	defer b.wg.Wait()
	b.wg.Add(2)
	go func() {
		defer b.wg.Done()
		b.watch(ctx)
	}()
	go func() {
		defer b.wg.Done()
		b.closeLoop(ctx)
	}()
	wait := time.Second
	for ctx.Err() == nil {
		k := b.find(ctx)
		pause := boardSearch
		if k.ID != "" {
			b.mu.Lock()
			rev := b.rev
			b.mu.Unlock()
			resp, err := b.sync(ctx, rev, board.MaxWait)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				b.mu.Lock()
				b.rev = resp.GetStatus().GetRev()
				b.mu.Unlock()
				wait = time.Second
				continue
			}
			b.d.log.Debug("board: sync failed", "keeper", k.Name, "err", err)
			b.mu.Lock()
			b.rev = 0 // the next one that works answers at once
			b.mu.Unlock()
			pause, wait = wait, min(2*wait, boardRetryMax)
			if b.Keeper().ID == "" {
				pause = boardAgain // look for the new one
			}
		} else {
			b.mu.Lock()
			b.seen = nil
			b.mu.Unlock()
			b.show(nil, "")
		}
		select {
		case <-ctx.Done():
		case <-b.kick:
			b.mu.Lock()
			b.rev = 0
			b.mu.Unlock()
			wait = time.Second
		case <-time.After(pause):
		}
	}
}

// watch tells the board at once when an agent starts or ends here, a root
// changes, or an agent was told its news.
func (b *boardNode) watch(ctx context.Context) {
	var last []byte
	t := time.NewTicker(boardTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		b.mu.Lock()
		synced := b.synced
		b.mu.Unlock()
		if !synced {
			continue // the loop is at it
		}
		now, err := proto.MarshalOptions{Deterministic: true}.Marshal(b.machine())
		if err != nil || (string(now) == string(last) && len(b.told(b.Keeper().ID)) == 0) {
			continue
		}
		if _, err := b.sync(ctx, 0, 0); err == nil {
			last = now
		}
	}
}

// machine is what runs here, for the board.
func (b *boardNode) machine() *fleetv1.BoardMachine {
	self := b.self()
	m := &fleetv1.BoardMachine{
		Id: self.GetMachineId(), Name: self.GetMachine(), Roots: b.d.roots(),
		MaxAgents: uint32(b.d.config().Board.MaxAgentsOrDefault()),
	}
	b.d.agents.mu.Lock()
	defer b.d.agents.mu.Unlock()
	for _, a := range b.d.agents.sortedLocked() {
		// A sandboxed agent cannot reach the daemon, so not the board.
		if a.live() && a.Sandbox != sandboxDocker {
			m.Agents = append(m.Agents, b.agentActor(self, a))
		}
	}
	return m
}

// sync tells the board what runs here and does what it brings: news into
// sessions, agents for tasks. It is held for up to wait until the board
// changed after rev.
func (b *boardNode) sync(ctx context.Context, rev uint32, wait time.Duration) (*fleetv1.BoardResponse, error) {
	k := b.Keeper()
	told := b.told(k.ID)
	resp, err := b.send(ctx, &fleetv1.BoardRequest{Actor: b.self(), Op: &fleetv1.BoardRequest_Sync{Sync: &fleetv1.SyncBoardRequest{
		Machine: b.machine(), AfterRev: rev, TimeoutMs: uint32(wait.Milliseconds()), Told: told,
	}}})
	b.mu.Lock()
	b.synced = err == nil
	if err == nil {
		b.seen = resp.GetStatus()
	}
	seen := b.seen
	b.mu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			_, msg := errorCode(err)
			b.show(seen, msg)
		}
		return nil, err
	}
	b.acked(k.ID, told)
	b.show(resp.GetStatus(), "")
	for _, n := range resp.GetWork().GetNews() {
		b.deliver(k.ID, n)
	}
	for _, th := range resp.GetWork().GetStarts() {
		b.mu.Lock()
		if !b.starting[th.GetId()] && b.ctx != nil {
			b.starting[th.GetId()] = true
			b.wg.Add(1)
			go func() {
				defer b.wg.Done()
				b.startFor(b.ctx, th)
				b.mu.Lock()
				delete(b.starting, th.GetId())
				b.mu.Unlock()
			}()
		}
		b.mu.Unlock()
	}
	return resp, nil
}

// show hands the dashboard what it shows of the board.
func (b *boardNode) show(st *fleetv1.BoardStatus, msg string) {
	w := b.d.web
	if w == nil {
		return
	}
	k := b.Keeper()
	v := web.BoardView{KeeperID: k.ID, Keeper: k.Name, Here: k.ID == b.d.server.ID, Error: msg, Rev: st.GetRev(), Tasks: st.GetTasks(), Progress: st.GetProgress()}
	for _, th := range st.GetBlocked() {
		by := th.GetTask().GetHolder()
		ask := web.BoardAsk{
			ID: th.GetId(), Project: th.GetProject(), Title: th.GetText(), Text: th.GetTask().GetDetail(),
			ForAgent: th.GetAuthor().GetAgentId() != "",
		}
		if by != nil {
			ask.By = by.GetName()
		}
		v.Asks = append(v.Asks, ask)
	}
	for _, c := range st.GetCoordinators() {
		v.Coordinators = append(v.Coordinators, web.BoardCoordinator{MachineID: c.GetMachineId(), AgentID: c.GetAgentId(), Open: c.GetOpen(), Finished: c.GetFinished()})
	}
	w.SetBoard(v)
}

// ---------------------------------------------------------------------------
// News

// deliver queues n for its agent.
func (b *boardNode) deliver(keeper string, n *fleetv1.BoardNews) {
	m := b.d.agents
	m.mu.Lock()
	for _, k := range m.bus {
		if k.News == n.GetId() && k.NewsFrom == keeper {
			k.NewsTold = false // it did not hear that it was told
			m.mu.Unlock()
			return
		}
	}
	to := m.agents[n.GetAgentId()]
	live := to != nil && to.live()
	m.mu.Unlock()
	gone := !live
	if live {
		msg := &busMsg{
			Text: clipRunes(n.GetText(), maxQueued), NoReply: true, CreatedAtMs: time.Now().UnixMilli(), FromName: boardName,
			Task: n.GetThread(), News: n.GetId(), NewsFrom: keeper, Post: n.GetMessage(),
		}
		if _, _, err := m.queueFor(msg, to); err != nil {
			b.d.log.Info("board: news did not reach an agent", "agent", n.GetAgentId(), "thread", n.GetThread(), "err", err)
			m.mu.Lock()
			// A full queue empties; anything else stays as it is.
			gone = !to.live() || len(to.Queue) < maxQueue
			m.mu.Unlock()
		}
	}
	if gone {
		b.mu.Lock()
		b.acks = append(b.acks, n.GetId())
		b.mu.Unlock()
	}
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// told is the news of keeper that reached its agents, or never will.
func (b *boardNode) told(keeper string) []uint32 {
	b.mu.Lock()
	out := slices.Clone(b.acks)
	b.mu.Unlock()
	m := b.d.agents
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.bus {
		if n.News != 0 && n.NewsFrom == keeper && !n.NewsTold && n.done() {
			out = append(out, n.News)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// acked notes that keeper heard what was told.
func (b *boardNode) acked(keeper string, told []uint32) {
	if len(told) == 0 {
		return
	}
	b.mu.Lock()
	b.acks = slices.DeleteFunc(b.acks, func(id uint32) bool { return slices.Contains(told, id) })
	b.mu.Unlock()
	m := b.d.agents
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.bus {
		if n.News != 0 && n.NewsFrom == keeper && n.done() && slices.Contains(told, n.News) {
			n.NewsTold = true
		}
	}
	m.saveBusLocked()
}

// ---------------------------------------------------------------------------
// Agents for tasks

// startFor starts an agent for the task th, assigned to a root here, and
// tells the board what became of it.
func (b *boardNode) startFor(ctx context.Context, th *fleetv1.BoardThread) {
	id := th.GetId()
	log := b.d.log.With("task", id)
	r := &fleetv1.BoardStartedRequest{Id: id}
	rec, err := b.agentFor(ctx, th)
	if err != nil {
		_, r.Error = errorCode(err)
		log.Warn("board: no agent could be started for a task", "err", err)
	} else {
		r.Agent = rec
		log.Info("board: an agent works on a task", "agent", rec.GetAgentId())
	}
	// Until it hears of it, the board has the task started again, which
	// finds the agent here.
	for wait := time.Second; ctx.Err() == nil; wait *= 2 {
		_, err := b.send(ctx, &fleetv1.BoardRequest{Actor: b.self(), Op: &fleetv1.BoardRequest_Started{Started: r}})
		if code, _ := errorCode(err); err == nil || code == codeNotFound || code == codeInvalid || wait > time.Minute {
			if err != nil {
				log.Warn("board: telling it of a start failed", "err", err)
			}
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// agentFor is the agent for the task th: the one started for it before,
// if it still runs, else a new one.
func (b *boardNode) agentFor(ctx context.Context, th *fleetv1.BoardThread) (*fleetv1.BoardActor, error) {
	id, t := th.GetId(), th.GetTask()
	m := b.d.agents
	msg := &busMsg{NoReply: true, CreatedAtMs: time.Now().UnixMilli(), FromName: boardName, Task: id}
	m.mu.Lock()
	for _, a := range m.agents {
		if a.live() && !a.busy && a.BoardTask == id {
			m.mu.Unlock()
			msg.Text = fmt.Sprintf("Task #%d is yours again. Read what is new (fleet board read %d) and go on with it.", id, id)
			if _, _, err := m.queueFor(msg, a); err != nil {
				return nil, err
			}
			return b.agentActor(b.self(), a), nil
		}
	}
	name := boardAgentName(m, id)
	m.mu.Unlock()
	msg.Text = startText(th)
	_, a, err := m.startFor(ctx, msg, sender{name: boardName, depth: int(t.GetStart().GetDepth())}, &fleetv1.RunAgentRequest{
		Root: t.GetAssignee().GetRoot(), Path: t.GetAssignee().GetPath(), Name: name,
		Adapter: t.GetStart().GetAdapter(), Model: t.GetStart().GetModel(), Effort: t.GetStart().GetEffort(),
	})
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.agents[a.GetId()]
	if rec == nil {
		return nil, errf(codeUnavailable, "%s ended right after its start", a.GetName())
	}
	return b.agentActor(b.self(), rec), nil
}

// boardAgentName names the agent for task id: task-12, or task-12-2 when
// an agent of that name, ended or not, is known (its worktree may stand).
func boardAgentName(m *manager, id uint32) string {
	base := "task-" + strconv.Itoa(int(id))
	name := base
	for n := 2; ; n++ {
		taken := false
		for _, a := range m.agents {
			taken = taken || a.Name == name
		}
		if !taken {
			return name
		}
		name = base + "-" + strconv.Itoa(n)
	}
}

// startText is the first message of an agent started for the task th.
func startText(th *fleetv1.BoardThread) string {
	id := th.GetId()
	var s strings.Builder
	fmt.Fprintf(&s, "You were started for task #%d of the project %s, made by %s, and hold it now:\n\n%s\n", id, th.GetProject(), board.ActorName(th.GetAuthor()), th.GetText())
	if needs := th.GetTask().GetNeeds(); len(needs) > 0 {
		s.WriteString("\nIt builds on what these tasks brought:")
		for _, n := range needs {
			fmt.Fprintf(&s, " fleet board read %d;", n)
		}
		s.WriteString("\n")
	}
	if files := th.GetFiles(); len(files) > 0 {
		s.WriteString("\nFiles on the board for it (fetch with fleet board files get <file>):\n")
		for _, f := range files {
			from := ""
			switch {
			case f.GetThread() == 0:
				from = ", of the project"
			case f.GetThread() != id:
				from = fmt.Sprintf(", from #%d", f.GetThread())
			}
			fmt.Fprintf(&s, "  f%d %s (%s%s)\n", f.GetId(), f.GetName(), board.FileSize(f.GetSize()), from)
		}
	}
	var posts []string
	left := maxStartThread
	msgs := th.GetMessages()
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.GetKind() != "post" {
			continue
		}
		p := fmt.Sprintf("#%d %s:\n%s", m.GetId(), board.ActorName(m.GetAuthor()), m.GetText())
		if left -= utf8.RuneCountInString(p); left < 0 {
			posts = append(posts, fmt.Sprintf("(older messages: fleet board read %d)", id))
			break
		}
		posts = append(posts, p)
	}
	if len(posts) > 0 {
		slices.Reverse(posts)
		fmt.Fprintf(&s, "\nIts thread so far:\n\n%s\n", strings.Join(posts, "\n\n"))
	}
	fmt.Fprintf(&s, `
Work on it until it is finished, then end it in one of these ways:
- done: fleet board tasks complete %[1]d "<what you did, and where it is: branch, commit, pull request, files>"
- you need an answer to go on: fleet board tasks block %[1]d "<question>", then end your turn; the answer comes to you
- it cannot be done: fleet board tasks fail %[1]d "<why>"
Write what others should know on the way into its thread: fleet board reply %[1]d "<text>"
Files others need from you (not committed to a repository they have): fleet board files add %[1]d <path>...`, id)
	return s.String()
}

// closeLoop closes the agents started for tasks once those are finished.
func (b *boardNode) closeLoop(ctx context.Context) {
	t := time.NewTicker(boardCloseCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		after := b.d.config().Board.CloseAfterOrDefault()
		if after <= 0 {
			continue
		}
		due := map[string]uint32{}
		m := b.d.agents
		m.mu.Lock()
		for id, a := range m.agents {
			if a.BoardTask != 0 && boardIdle(a, after) {
				due[id] = a.BoardTask
			}
		}
		m.mu.Unlock()
		for id, task := range due {
			resp, err := b.send(ctx, &fleetv1.BoardRequest{Actor: b.self(), Op: &fleetv1.BoardRequest_Read{Read: &fleetv1.ReadBoardThreadRequest{Id: task, After: math.MaxUint32}}})
			if err != nil {
				continue // not to be told: it stays
			}
			t := resp.GetThreads()[0].GetTask()
			if h := t.GetHolder(); slices.Contains(board.OpenStates, t.GetState()) && (h == nil || h.GetAgentId() == id) {
				continue
			}
			m.mu.Lock()
			a := m.agents[id]
			still := a != nil && boardIdle(a, after)
			m.mu.Unlock()
			if !still {
				continue
			}
			if _, err := m.kill(ctx, &fleetv1.KillAgentRequest{Agent: id}); err != nil {
				b.d.log.Warn("board: could not close the agent of a finished task", "agent", id, "task", task, "err", err)
				continue
			}
			b.d.log.Info("board: closed an agent: its task is finished and it was idle", "agent", id, "task", task, "close_after", after)
		}
	}
}

// boardIdle reports whether a has been done with its turn for after, with
// nothing queued and nobody attached.
func boardIdle(a *agentRec, after time.Duration) bool {
	return taskIdle(a) && queueReadyLocked(a) && a.attached == 0 && !a.idleSince.IsZero() && time.Since(a.idleSince) >= after
}
