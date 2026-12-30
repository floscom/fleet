package web

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

const startID = "0123456789abcdef0123456789abcdef"

// Asked for again with the same id, a start answers with the agent it
// started already; another id, or none, starts another one.
func TestStartAskedForAgain(t *testing.T) {
	src := newFakeSource()
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, src, path)
	post := func(req string, want, runs int) {
		t.Helper()
		var run struct{ Agent Agent }
		code := api(t, ts, "POST", "/api/agents", tok, `{"adapter":"claude","root":"code"`+req+`}`, &run)
		if code != want || want == 201 && run.Agent.ID != "a1" {
			t.Fatalf("%s: %d %+v, want %d", req, code, run, want)
		}
		if len(src.runs) != runs {
			t.Fatalf("%s: %d starts, want %d", req, len(src.runs), runs)
		}
	}
	post(`,"request":"`+startID+`"`, 201, 1)
	post(`,"request":"`+startID+`"`, 201, 1)
	post(`,"request":"`+strings.Repeat("b", 32)+`"`, 201, 2)
	post(``, 201, 3)
	post(``, 201, 4)
	post(`,"request":"short"`, 400, 4)
	post(`,"request":"`+strings.Repeat("/", 32)+`"`, 400, 4)
	var sess map[string]bool
	if api(t, ts, "GET", "/api/session", tok, "", &sess); !sess["startOnce"] {
		t.Fatalf("session %v does not say startOnce", sess)
	}
}

// The first caller hanging up does not end the start, and callers that ask
// while it is under way wait for it.
func TestStartOutlivesItsCaller(t *testing.T) {
	var s starts
	var runs atomic.Int32
	running, release := make(chan struct{}), make(chan struct{})
	run := func(ctx context.Context) (*fleetv1.Agent, error) {
		runs.Add(1)
		close(running)
		<-release
		return &fleetv1.Agent{Id: "a1"}, ctx.Err()
	}
	ctx, hangUp := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	ask := func(ctx context.Context) {
		defer wg.Done()
		if a, err := s.once(ctx, startID, run); err != nil || a.GetId() != "a1" {
			t.Errorf("got %v, %v", a, err)
		}
	}
	wg.Add(1)
	go ask(ctx)
	<-running
	hangUp()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.once(gone, startID, run); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting with a caller gone: %v", err)
	}
	wg.Add(2)
	go ask(context.Background())
	go ask(context.Background())
	close(release)
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Fatalf("started %d times", n)
	}
}

// A failed start is forgotten, as is an old one: asking again starts.
func TestStartForgotten(t *testing.T) {
	var s starts
	runs := 0
	var fail error
	ask := func() error {
		_, err := s.once(context.Background(), startID, func(context.Context) (*fleetv1.Agent, error) {
			runs++
			return &fleetv1.Agent{}, fail
		})
		return err
	}
	fail = errors.New("no")
	if ask() == nil || ask() == nil || runs != 2 {
		t.Fatalf("failing start ran %d times, want 2", runs)
	}
	fail = nil
	if ask() != nil || ask() != nil || runs != 3 {
		t.Fatalf("%d runs, want 3", runs)
	}
	s.m[startID].at = time.Now().Add(-startKeep - time.Second)
	if _, err := s.once(context.Background(), startID+"x", func(context.Context) (*fleetv1.Agent, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if len(s.m) != 1 || s.m[startID] != nil {
		t.Fatalf("kept %v", s.m)
	}

	func() {
		defer func() { _ = recover() }()
		_, _ = s.once(context.Background(), startID, func(context.Context) (*fleetv1.Agent, error) { panic("boom") })
	}()
	if ask() != nil || runs != 4 {
		t.Fatalf("after a panic: %d runs, want 4", runs)
	}
}
