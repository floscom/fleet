package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/discovery"
)

// fakeBoard is a daemon's end of the board: it keeps one when keeps is
// set, and answers every request with who asked.
type fakeBoard struct {
	self string

	mu     sync.Mutex
	keeper BoardKeeper
	keeps  bool
	asked  []*fleetv1.BoardRequest
}

func (b *fakeBoard) Keeper() BoardKeeper {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.keeper
}

func (b *fakeBoard) KeptBy(k BoardKeeper) BoardKeeper {
	b.mu.Lock()
	defer b.mu.Unlock()
	if k.SinceMs > b.keeper.SinceMs {
		b.keeper, b.keeps = k, k.ID == b.self
	}
	return b.keeper
}

func (b *fakeBoard) Answer(_ context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.keeps {
		return nil, &Error{Status: http.StatusGone, Msg: "no board here"}
	}
	b.asked = append(b.asked, req)
	if req.GetRead().GetId() == 404 {
		return nil, &Error{Status: http.StatusNotFound, Msg: "no thread #404"}
	}
	return &fleetv1.BoardResponse{You: req.GetActor()}, nil
}

func (b *fakeBoard) Ask(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	req.Actor = &fleetv1.BoardActor{Name: "flo", MachineId: b.self}
	return b.Answer(ctx, req)
}

func readReq(id uint32) *fleetv1.BoardRequest {
	return &fleetv1.BoardRequest{Actor: &fleetv1.BoardActor{Name: "claude-api-1", MachineId: "b-id"}, Op: &fleetv1.BoardRequest_Read{Read: &fleetv1.ReadBoardThreadRequest{Id: id}}}
}

// The board is kept by a; b reaches it directly, or, when it cannot dial
// a, through a's polls.
func TestBoardBetweenMachines(t *testing.T) {
	oldPoll, oldGrace, oldLook, oldRetry := boardPoll, boardGrace, boardLook, boardRetry
	boardPoll, boardGrace, boardLook, boardRetry = time.Second, 300*time.Millisecond, 50*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { boardPoll, boardGrace, boardLook, boardRetry = oldPoll, oldGrace, oldLook, oldRetry })

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	var mu sync.Mutex
	aSees, bSees := []discovery.Found{}, []discovery.Found{}
	browse := func(l *[]discovery.Found) BrowseFunc {
		return func(context.Context, time.Duration) ([]discovery.Found, error) {
			mu.Lock()
			defer mu.Unlock()
			return *l, nil
		}
	}
	aSrc, bSrc := newFakeSource(), newFakeSource()
	aSrc.id, bSrc.id = "a-id", "b-id"
	self := BoardKeeper{ID: "a-id", Name: "zerox", SinceMs: 5}
	aBoard, bBoard := &fakeBoard{self: "a-id", keeper: self, keeps: true}, &fakeBoard{self: "b-id"}
	a, aTS := startServerWith(t, Options{Source: aSrc, TokenPath: tokPath, KeyPath: keyPath, Browse: browse(&aSees), Board: aBoard})
	b, bTS := startServerWith(t, Options{Source: bSrc, TokenPath: tokPath, KeyPath: keyPath, Browse: browse(&bSees), Board: bBoard})
	hA, pA := hostPort(t, aTS)
	hB, pB := hostPort(t, bTS)
	aFound := discovery.Found{ServerID: "a-id", Name: "zerox", Addrs: []string{hA}, WebPort: pA}
	bFound := discovery.Found{ServerID: "b-id", Name: "s3", Addrs: []string{hB}, WebPort: pB}
	ctx := t.Context()

	// Nobody around: no keeper, and none to be reached.
	if k := b.FindBoard(ctx); k.ID != "" {
		t.Fatalf("found %+v", k)
	}
	var e *Error
	if _, err := b.CallBoard(ctx, self, readReq(1)); !errors.As(err, &e) || e.Status != 502 || !strings.Contains(e.Msg, "cannot reach zerox") {
		t.Fatalf("call to nowhere: %v", err)
	}

	// b sees a: found and called directly.
	mu.Lock()
	bSees = []discovery.Found{aFound}
	mu.Unlock()
	if k := b.FindBoard(ctx); k != self {
		t.Fatalf("found %+v", k)
	}
	call := func(how string) {
		t.Helper()
		r, err := b.CallBoard(ctx, self, readReq(1))
		if err != nil || r.GetYou().GetName() != "claude-api-1" {
			t.Fatalf("%s: %v %v", how, r, err)
		}
		if _, err := b.CallBoard(ctx, self, readReq(404)); !errors.As(err, &e) || e.Status != 404 || e.Msg != "no thread #404" {
			t.Fatalf("%s, refused: %v", how, err)
		}
	}
	call("directly")
	if _, err := a.CallBoard(ctx, BoardKeeper{ID: "x"}, readReq(1)); !errors.As(err, &e) {
		t.Fatalf("an unknown keeper: %v", err)
	}

	// b cannot dial a, but a dials b: through a's polls, once b heard from
	// a that it keeps the board.
	mu.Lock()
	bSees = []discovery.Found{{ServerID: "a-id", Name: "zerox", Addrs: []string{"127.0.0.1"}, WebPort: 1}}
	aSees = []discovery.Found{bFound}
	mu.Unlock()
	b.hub.freshPeers(ctx)
	sctx, stop := context.WithCancel(ctx)
	served := make(chan struct{})
	go func() { a.ServeBoard(sctx); close(served) }()
	deadline := time.Now().Add(5 * time.Second)
	for !b.relay.live("a-id") {
		if time.Now().After(deadline) {
			t.Fatal("a does not poll b")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if bBoard.Keeper() != self {
		t.Fatalf("b follows %+v", bBoard.Keeper())
	}
	call("through the relay")
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := b.CallBoard(ctx, self, readReq(1)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	// b is told to keep it, later than a: a hears of it and steps down.
	bBoard.KeptBy(BoardKeeper{ID: "b-id", Name: "s3", SinceMs: 9})
	deadline = time.Now().Add(5 * time.Second)
	for aBoard.Keeper().ID != "b-id" {
		if time.Now().After(deadline) {
			t.Fatal("a still keeps the board")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	<-served

	// The routes between daemons are not the browser's, nor the other way
	// round; nothing of them is forwarded.
	var res struct{ Error string }
	for _, c := range [][2]string{{"POST", "/api/board/call"}, {"POST", "/api/board/relay"}, {"POST", "/api/board/relay/x"}, {"GET", "/api/board/keeper"}, {"POST", "/api/hosts/b-id/board"}, {"POST", "/api/hosts/b-id/board/call"}} {
		if code := api(t, aTS, c[0], c[1], tok, "{}", &res); code != 404 {
			t.Errorf("%s %s with the admin token: %d", c[0], c[1], code)
		}
	}
	key, _ := readToken(keyPath)
	if code, _ := signed(t, bTS, key, "b-id", "", "POST", "/api/board", "{}"); code != 404 {
		t.Errorf("the browser's route for a peer: %d", code)
	}
	var got struct {
		You struct{ Name, MachineID string }
	}
	if code := api(t, bTS, "POST", "/api/board", tok, `{"read":{"id":3},"actor":{"name":"someone else"}}`, &got); code != 200 || got.You.Name != "flo" {
		t.Fatalf("the browser: %d %+v", code, got)
	}
	if code := api(t, bTS, "POST", "/api/board", "", `{"read":{"id":3}}`, &res); code != 401 {
		t.Fatalf("without the token: %d", code)
	}
}

func TestBoardNotices(t *testing.T) {
	src := newFakeSource()
	s, _ := startServerWith(t, Options{Source: src})
	var got []Notice
	s.hub.notify = func(n Notice) { got = append(got, n) }
	view := func(asks ...BoardAsk) BoardView {
		return BoardView{KeeperID: "a", Keeper: "zerox", Asks: asks}
	}
	old := BoardAsk{ID: 1, Text: "Which one?", By: "claude-api-1"}
	s.SetBoard(BoardView{})
	s.SetBoard(view(old))
	if len(got) != 0 {
		t.Fatalf("told of a question from before the start: %v", got)
	}
	fresh := BoardAsk{ID: 2, Text: "Red or blue?", By: "codex-1"}
	agents := BoardAsk{ID: 3, Text: "For an agent", By: "codex-2", ForAgent: true}
	s.SetBoard(view(old, fresh, agents))
	s.SetBoard(view(old, fresh, agents))
	if len(got) != 1 || got[0].Board != 2 || !got[0].Flag || got[0].Title != "codex-1 asks on the board" {
		t.Fatalf("notices: %+v", got)
	}
	s.hub.mu.Lock()
	for k, at := range s.hub.asked {
		if !at.IsZero() {
			s.hub.asked[k] = at.Add(-boardAskAgent)
		}
	}
	msg := s.hub.board
	s.hub.mu.Unlock()
	s.SetBoard(view(old, fresh, agents)) // its agent did not answer
	fresh.Text = "And which green?"
	s.SetBoard(view(old, fresh, agents))
	if len(got) != 3 || got[1].Board != 3 || got[2].Body != "And which green?" {
		t.Fatalf("notices: %+v", got)
	}
	var v struct {
		Type  string
		Board BoardView
	}
	if err := json.Unmarshal(msg, &v); err != nil || v.Type != "board" || len(v.Board.Asks) != 3 || v.Board.Tasks == nil {
		t.Fatalf("message %s: %v", msg, err)
	}
}
