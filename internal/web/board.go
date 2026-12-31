package web

// The fleet's board between machines (`fleet board`). One daemon keeps it
// (daemon/board.go, package board); the others pass their requests on to
// it over the link the dashboards use (peers.go), signed with the fleet
// key. Not every machine can reach the keeper: behind a firewall, or in a
// tailnet that only lets the keeper in, only the way back is open. So the
// keeper polls every machine of the fleet for requests, and the direct way
// is for those it cannot reach:
//
//	POST /api/board/relay        BoardKeeper -> {"keeper": BoardKeeper,
//	     "calls": [{"id": ..., "request": BoardRequest}]}: held open until
//	     there is a request here for the keeper. keeper is who this daemon
//	     follows from now on: another one, told to keep the board later,
//	     keeps the caller from polling.
//	POST /api/board/relay/{id}   boardAnswer -> {}: what became of a call
//	POST /api/board/call         BoardRequest -> BoardResponse
//	GET  /api/board/keeper       -> BoardKeeper: who keeps the board, as far
//	     as this daemon knows
//
// They take signed requests only, and are never forwarded. The browser has
//
//	POST /api/board              BoardRequest -> BoardResponse
//
// which this daemon answers, or passes on, as a request of a person.
// Requests and responses are protojson.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
)

// Variables for tests.
var (
	// boardPoll is how long a poll for requests is held open, boardGrace
	// how long after one the next is still expected.
	boardPoll  = 25 * time.Second
	boardGrace = 5 * time.Second
	// boardLook is how often the keeper looks for machines to poll.
	boardLook = time.Minute
	// boardRetry is how long after a failed poll a machine is polled again,
	// doubling up to boardRetryMax; one that is not in the fleet, or too
	// old, right away after boardRetryMax.
	boardRetry    = 2 * time.Second
	boardRetryMax = time.Minute
)

const (
	// maxBoardBody caps a request or an answer.
	maxBoardBody = 8 << 20
	// boardSlack is what a request may take beyond its own wait.
	boardSlack = 15 * time.Second
	// boardAskAgent is how long the agent that made a task has to answer
	// its question before the user is told of it.
	boardAskAgent = 5 * time.Minute
)

// BoardKeeper is the machine that keeps the board.
type BoardKeeper struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// SinceMs is when it was told to: of two, the later one is followed.
	SinceMs int64 `json:"sinceMs"`
}

// Board is this daemon's end of the board. Errors to show are *Error.
type Board interface {
	// Keeper is who keeps the board as far as this daemon knows, its ID ""
	// for nobody.
	Keeper() BoardKeeper
	// KeptBy hears that k keeps the board, and returns who this daemon
	// follows then.
	KeptBy(k BoardKeeper) BoardKeeper
	// Answer answers a request another daemon passed on: this one must
	// keep the board (else status 410).
	Answer(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error)
	// Ask answers a request of the person at the dashboard.
	Ask(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error)
}

// boardAnswer is what became of a relayed request.
type boardAnswer struct {
	Response json.RawMessage `json:"response,omitempty"`
	// Status and Error are set for one that failed.
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

type boardCall struct {
	ID      string          `json:"id"`
	Request json.RawMessage `json:"request"`

	seq    int
	taken  bool
	answer chan boardAnswer
}

type boardCalls struct {
	Keeper BoardKeeper  `json:"keeper"`
	Calls  []*boardCall `json:"calls"`
}

// boardRelay holds the requests of this machine until the keeper polls.
type boardRelay struct {
	mu sync.Mutex
	// boot and next make the calls' ids: an answer to a call of the daemon
	// before this one is nobody's.
	boot   string
	next   int
	calls  map[string]*boardCall // until answered or given up
	queued chan struct{}         // closed when a call is added
	// polls is how many polls are open, polled when the last one ended,
	// from is who polls.
	polls  int
	polled time.Time
	from   string
}

// live reports whether the keeper polls this machine.
func (r *boardRelay) live(keeper string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.from == keeper && (r.polls > 0 || time.Since(r.polled) < boardGrace)
}

// take waits for calls and hands them out.
func (r *boardRelay) take(ctx context.Context, keeper string, wait time.Duration) []*boardCall {
	expired := time.NewTimer(wait)
	defer expired.Stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.from = keeper
	r.polls++
	defer func() { r.polls--; r.polled = time.Now() }()
	for {
		out := []*boardCall{}
		for _, c := range r.calls {
			if !c.taken {
				c.taken = true
				out = append(out, c)
			}
		}
		if len(out) > 0 {
			slices.SortFunc(out, func(a, b *boardCall) int { return a.seq - b.seq })
			return out
		}
		if r.queued == nil {
			r.queued = make(chan struct{})
		}
		queued := r.queued
		r.mu.Unlock()
		done := false
		select {
		case <-queued:
		case <-expired.C:
			done = true
		case <-ctx.Done():
			done = true
		}
		r.mu.Lock()
		if done {
			return out
		}
	}
}

// send passes body to the keeper with its next poll and waits for the
// answer; taken says whether the keeper took it at all.
func (r *boardRelay) send(ctx context.Context, body []byte) (a boardAnswer, taken bool, err error) {
	c := &boardCall{Request: body, answer: make(chan boardAnswer, 1)}
	r.mu.Lock()
	if r.calls == nil {
		r.calls, r.boot = map[string]*boardCall{}, rand.Text()[:8]
	}
	r.next++
	c.seq, c.ID = r.next, r.boot+"-"+strconv.Itoa(r.next)
	r.calls[c.ID] = c
	if r.queued != nil {
		close(r.queued)
		r.queued = nil
	}
	r.mu.Unlock()
	select {
	case a = <-c.answer:
		return a, true, nil
	case <-ctx.Done():
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.calls, c.ID)
	return a, c.taken, ctx.Err()
}

func (r *boardRelay) answered(id string, a boardAnswer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.calls[id]
	if c == nil {
		return false // given up
	}
	delete(r.calls, id)
	c.answer <- a
	return true
}

func boardJSON(m proto.Message) ([]byte, error) { return protojson.Marshal(m) }

func readBoardJSON(b []byte, m proto.Message) error {
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, m)
}

// boardWait is how long req asks to be held.
func boardWait(req *fleetv1.BoardRequest) time.Duration {
	ms := max(req.GetStatus().GetTimeoutMs(), req.GetTask().GetTimeoutMs(), req.GetWait().GetTimeoutMs(), req.GetSync().GetTimeoutMs())
	return time.Duration(ms) * time.Millisecond
}

// CallBoard passes req to the keeper k and returns its answer. Errors are
// *Error: the keeper's own words, or that it is out of reach.
func (s *Server) CallBoard(ctx context.Context, k BoardKeeper, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	body, err := boardJSON(req)
	if err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Msg: "the request is not valid UTF-8"}
	}
	if len(body) > maxBoardBody {
		return nil, &Error{Status: http.StatusRequestEntityTooLarge, Msg: "the request is too large"}
	}
	name := k.Name
	if name == "" {
		name = k.ID
	}
	ctx, cancel := context.WithTimeout(ctx, boardWait(req)+boardSlack)
	defer cancel()
	if !s.relay.live(k.ID) {
		p, ok := s.hub.peer(k.ID)
		if !ok {
			s.hub.freshPeers(ctx)
			p, ok = s.hub.peer(k.ID)
		}
		if ok && p.WebPort != 0 && len(p.Addrs) > 0 {
			status, reply, err := s.signedBoard(ctx, p, http.MethodPost, "/api/board/call", body)
			if !errors.Is(err, errUnreachable) {
				return boardReply(name, req, status, reply, err)
			}
		}
		// Not to be reached from here: its poll may be on the way (this
		// daemon, or that one, just started).
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, boardWait(req)+boardGrace)
		defer stop()
	}
	a, taken, err := s.relay.send(ctx, body)
	switch {
	case err != nil && taken && boardChanges(req):
		return nil, &Error{Status: http.StatusGatewayTimeout, Msg: name + ", which keeps the board, took the request but did not answer: look at the board before you try again"}
	case err != nil:
		return nil, &Error{Status: http.StatusBadGateway, Msg: "cannot reach " + name + ", which keeps the board"}
	case a.Status != 0:
		return nil, &Error{Status: a.Status, Msg: a.Error}
	}
	return boardReply(name, req, http.StatusOK, a.Response, nil)
}

// signedBoard sends a signed request to p.
func (s *Server) signedBoard(ctx context.Context, p Peer, method, uri string, body []byte) (int, []byte, error) {
	key, err := LoadOrCreateToken(s.opts.KeyPath)
	if err != nil {
		return 0, nil, err
	}
	return s.forward(ctx, p, key, method, uri, body)
}

// boardChanges is whether req changes the board for others: when its answer
// is lost, it may have done so.
func boardChanges(req *fleetv1.BoardRequest) bool {
	switch req.GetOp().(type) {
	case *fleetv1.BoardRequest_EditProject, *fleetv1.BoardRequest_Post, *fleetv1.BoardRequest_Edit, *fleetv1.BoardRequest_Task:
		return true
	case *fleetv1.BoardRequest_File:
		a := req.GetFile().GetAction()
		return a == fleetv1.BoardFileAction_BOARD_FILE_ACTION_PUT || a == fleetv1.BoardFileAction_BOARD_FILE_ACTION_REMOVE
	case *fleetv1.BoardRequest_Progress:
		return req.GetProgress().GetAction() != fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_LIST
	}
	return false
}

// boardReply reads the keeper's answer to a direct call.
func boardReply(name string, req *fleetv1.BoardRequest, status int, reply []byte, err error) (*fleetv1.BoardResponse, error) {
	switch {
	case errors.Is(err, errNotJoined) || status == http.StatusUnauthorized:
		return nil, &Error{Status: http.StatusForbidden, Msg: name + ", which keeps the board, is not in this fleet (anymore)"}
	case err != nil && boardChanges(req):
		return nil, &Error{Status: http.StatusBadGateway, Msg: name + ", which keeps the board, did not answer: look at the board before you try again"}
	case err != nil:
		return nil, &Error{Status: http.StatusBadGateway, Msg: "cannot reach " + name + ", which keeps the board"}
	case status != http.StatusOK:
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(reply, &e) != nil || e.Error == "" {
			e.Error = name + ": " + http.StatusText(status)
		}
		return nil, &Error{Status: status, Msg: e.Error}
	}
	resp := &fleetv1.BoardResponse{}
	if err := readBoardJSON(reply, resp); err != nil {
		return nil, &Error{Status: http.StatusBadGateway, Msg: "bad reply from " + name}
	}
	return resp, nil
}

// FindBoard asks the machines this one reaches who keeps the board, and
// returns the one told to last; its ID is "" if none knows.
func (s *Server) FindBoard(ctx context.Context) BoardKeeper {
	if s.opts.KeyPath == "" {
		return BoardKeeper{}
	}
	s.hub.freshPeers(ctx)
	peers, _ := s.skillPeers()
	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	found := make(chan BoardKeeper, len(peers))
	for _, p := range peers {
		go func() {
			var k BoardKeeper
			status, reply, err := s.signedBoard(ctx, p, http.MethodGet, "/api/board/keeper", nil)
			if err != nil || status != http.StatusOK || json.Unmarshal(reply, &k) != nil {
				k = BoardKeeper{}
			}
			found <- k
		}()
	}
	var best BoardKeeper
	for range peers {
		if k := <-found; k.ID != "" && k.SinceMs > best.SinceMs {
			best = k
		}
	}
	return best
}

// ServeBoard polls the machines of the fleet for requests to the board,
// which this one keeps, until ctx ends.
func (s *Server) ServeBoard(ctx context.Context) {
	if s.opts.KeyPath == "" || s.opts.Board == nil {
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	var mu sync.Mutex
	polled := map[string]bool{}
	t := time.NewTicker(boardLook)
	defer t.Stop()
	for {
		s.hub.freshPeers(ctx)
		peers, _ := s.skillPeers()
		mu.Lock()
		for _, p := range peers {
			if polled[p.ID] {
				continue
			}
			polled[p.ID] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.pollBoard(ctx, p.ID)
				mu.Lock()
				delete(polled, p.ID)
				mu.Unlock()
			}()
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pollBoard polls the machine id until it is gone from the network or ctx
// ends.
func (s *Server) pollBoard(ctx context.Context, id string) {
	var calls sync.WaitGroup
	defer calls.Wait()
	wait := boardRetry
	for ctx.Err() == nil {
		p, ok := s.hub.peer(id)
		if !ok {
			return
		}
		err := s.pollBoardOnce(ctx, p, &calls)
		switch {
		case err == nil:
			wait = boardRetry
			continue
		case errors.Is(err, errNotJoined):
			wait = boardRetryMax
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, boardRetryMax)
	}
}

func (s *Server) pollBoardOnce(ctx context.Context, p Peer, calls *sync.WaitGroup) error {
	self := s.opts.Board.Keeper()
	body, _ := json.Marshal(self)
	pctx, cancel := context.WithTimeout(ctx, boardPoll+boardSlack)
	defer cancel()
	status, reply, err := s.signedBoard(pctx, p, http.MethodPost, "/api/board/relay", body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return errNotJoined // another fleet's, or older than the board
	}
	var got boardCalls
	if err := json.Unmarshal(reply, &got); err != nil {
		return err
	}
	if got.Keeper.ID != self.ID {
		s.opts.Board.KeptBy(got.Keeper)
		return errNotJoined
	}
	for _, c := range got.Calls {
		calls.Add(1)
		go func() {
			defer calls.Done()
			s.answerCall(ctx, p, c)
		}()
	}
	return nil
}

// answerCall answers a call taken from p.
func (s *Server) answerCall(ctx context.Context, p Peer, c *boardCall) {
	var a boardAnswer
	req := &fleetv1.BoardRequest{}
	if err := readBoardJSON(c.Request, req); err != nil {
		a = boardAnswer{Status: http.StatusBadRequest, Error: "bad request"}
	} else if resp, err := s.opts.Board.Answer(ctx, req); err != nil {
		var e *Error
		if !errors.As(err, &e) {
			s.opts.Log.Warn("board: request failed", "machine", p.Label(), "err", err)
			e = &Error{Status: http.StatusInternalServerError, Msg: "internal error"}
		}
		a = boardAnswer{Status: e.Status, Error: e.Msg}
	} else if a.Response, err = boardJSON(resp); err != nil {
		a = boardAnswer{Status: http.StatusInternalServerError, Error: "internal error"}
	}
	body, err := json.Marshal(a)
	if err != nil {
		return
	}
	actx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	if status, _, err := s.signedBoard(actx, p, http.MethodPost, "/api/board/relay/"+url.PathEscape(c.ID), body); err != nil || status != http.StatusOK {
		s.opts.Log.Debug("board: answering a machine failed", "machine", p.Label(), "status", status, "err", err)
	}
}

// ---------------------------------------------------------------------------
// Routes

// boardPeer turns away what is not another fleet daemon's.
func (s *Server) boardPeer(w http.ResponseWriter, r *http.Request) bool {
	if !isPeerRequest(r) || s.opts.Board == nil {
		writeError(w, http.StatusNotFound, "only another fleet daemon asks for the board here")
		return false
	}
	return true
}

func (s *Server) apiBoardKeeper(w http.ResponseWriter, r *http.Request) {
	if s.boardPeer(w, r) {
		writeJSON(w, http.StatusOK, s.opts.Board.Keeper())
	}
}

func (s *Server) apiBoardRelay(w http.ResponseWriter, r *http.Request) {
	var k BoardKeeper
	if !s.boardPeer(w, r) || !decodeMax(w, r, &k, maxBody) {
		return
	}
	if k.ID == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	out := boardCalls{Keeper: s.opts.Board.KeptBy(k), Calls: []*boardCall{}}
	if out.Keeper.ID == k.ID {
		out.Calls = s.relay.take(r.Context(), k.ID, boardPoll)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiBoardAnswer(w http.ResponseWriter, r *http.Request) {
	var a boardAnswer
	if !s.boardPeer(w, r) || !decodeMax(w, r, &a, maxBoardBody) {
		return
	}
	if !s.relay.answered(r.PathValue("id"), a) {
		writeError(w, http.StatusNotFound, "nobody waits for that answer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) apiBoardCall(w http.ResponseWriter, r *http.Request) {
	if s.boardPeer(w, r) {
		s.serveBoard(w, r, s.opts.Board.Answer)
	}
}

func (s *Server) apiBoard(w http.ResponseWriter, r *http.Request) {
	if s.opts.Board == nil {
		writeError(w, http.StatusNotFound, "this fleet has no board")
		return
	}
	s.serveBoard(w, r, s.opts.Board.Ask)
}

func (s *Server) serveBoard(w http.ResponseWriter, r *http.Request, do func(context.Context, *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error)) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBoardBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	req := &fleetv1.BoardRequest{}
	if err := readBoardJSON(body, req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	resp, err := do(r.Context(), req)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	out, err := boardJSON(resp)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(out))
}

// ---------------------------------------------------------------------------
// The dashboard's view

// BoardView is what the dashboard shows of the board beside its own page
// ("board"): the page reads the rest, again whenever Rev changes.
type BoardView struct {
	// Keeper is the machine that keeps it, "" for none; Here: this one.
	KeeperID string `json:"keeperId"`
	Keeper   string `json:"keeper"`
	Here     bool   `json:"here"`
	// Error says why the board cannot be reached.
	Error string `json:"error"`
	Rev   uint32 `json:"rev"`
	// Tasks counts the tasks by state.
	Tasks map[string]uint32 `json:"tasks"`
	// Asks are the blocked tasks.
	Asks []BoardAsk `json:"asks"`
	// Coordinators are the agents that made tasks others do.
	Coordinators []BoardCoordinator `json:"coordinators"`
	// Progress is how many progress cards there are.
	Progress uint32 `json:"progress"`
}

// BoardCoordinator is an agent that made tasks others do: how many of them
// are open, and how many were finished in the last day.
type BoardCoordinator struct {
	MachineID string `json:"machineId"`
	AgentID   string `json:"agentId"`
	Open      uint32 `json:"open"`
	Finished  uint32 `json:"finished"`
}

// BoardAsk is a task that is blocked on an answer.
type BoardAsk struct {
	ID      uint32 `json:"id"`
	Project string `json:"project"`
	Title   string `json:"title"`
	Text    string `json:"text"`
	// By is who holds it, or blocked it.
	By string `json:"by"`
	// ForAgent: an agent made the task, and is asked first.
	ForAgent bool `json:"-"`
}

// clipBody cuts a notice's text.
func clipBody(s string) string {
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

// SetBoard shows v on the dashboard, and tells the user of questions that
// are new.
func (s *Server) SetBoard(v BoardView) {
	if v.Tasks == nil {
		v.Tasks = map[string]uint32{}
	}
	v.Asks = nonNil(v.Asks)
	v.Coordinators = nonNil(v.Coordinators)
	h := s.hub
	msg := encode("board", "board", v)
	h.mu.Lock()
	defer h.mu.Unlock()
	if string(h.board) != string(msg) {
		h.board = msg
		h.broadcastLocked(msg)
	}
	if v.KeeperID == "" || v.Error != "" {
		return
	}
	now := time.Now()
	was := h.asked
	h.asked = map[string]time.Time{}
	for _, a := range v.Asks {
		key := strconv.Itoa(int(a.ID)) + " " + a.Text
		due, known := was[key]
		switch {
		case was == nil: // as it was when the daemon started: told before
			due = time.Time{}
		case !known && a.ForAgent:
			due = now.Add(boardAskAgent)
		case !known:
			due = now
		}
		if !due.IsZero() && !now.Before(due) {
			due = time.Time{}
			if h.notify != nil {
				h.sendLocked(Notice{
					Title: firstNonEmpty(a.By, "A task") + " asks on the board", Body: clipBody(a.Text),
					Tag: "board:" + strconv.Itoa(int(a.ID)), Board: a.ID, Flag: true,
				})
			}
		}
		h.asked[key] = due
	}
}
