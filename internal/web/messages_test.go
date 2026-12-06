package web

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/discovery"
)

func (s *fakeSource) ReceiveMessage(_ context.Context, m RemoteMessage) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.receiveErr != nil {
		return nil, nil, s.receiveErr
	}
	s.received = append(s.received, m)
	return &fleetv1.BusMessage{Id: "m-there", ToName: "claude-api-1", State: fleetv1.BusMessageState_BUS_MESSAGE_STATE_QUEUED},
		&fleetv1.Agent{Id: "a9", Name: "claude-api-1", Cwd: "/srv/api"}, nil
}

func (s *fakeSource) MessageState(st RemoteState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.ID != "m-here" {
		return &Error{Status: http.StatusNotFound, Msg: "no message " + st.ID}
	}
	s.states = append(s.states, st)
	return nil
}

// A message goes from one daemon to another signed with the fleet key,
// and its state comes back the same way; nothing else reaches the routes.
func TestMessagesBetweenMachines(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	var found []discovery.Found
	browse := func(context.Context, time.Duration) ([]discovery.Found, error) { return found, nil }

	aSrc, bSrc := newFakeSource(), newFakeSource()
	aSrc.id, bSrc.id = "a-id", "b-id"
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	a, aTS := startServerWith(t, Options{Source: aSrc, TokenPath: tokPath, KeyPath: keyPath, Browse: browse})
	b, bTS := startServerWith(t, Options{Source: bSrc, TokenPath: tokPath, KeyPath: keyPath, Browse: browse})
	hA, pA := hostPort(t, aTS)
	hB, pB := hostPort(t, bTS)
	found = []discovery.Found{
		{ServerID: "a-id", Name: "zerox", Addrs: []string{hA}, WebPort: pA},
		{ServerID: "b-id", Name: "s3", Host: "s3.tail.ts.net", Addrs: []string{hB}, WebPort: pB},
	}
	ctx := context.Background()

	p, err := a.FindMachine(ctx, "s3")
	if err != nil || p.ID != "b-id" || p.Label() != "s3" {
		t.Fatalf("FindMachine: %+v %v", p, err)
	}
	var e *Error
	if _, err := a.FindMachine(ctx, "nowhere"); !errors.As(err, &e) || e.Status != 404 {
		t.Fatalf("unknown machine: %v", err)
	}

	m := RemoteMessage{
		Origin: "a-id", OriginName: "zerox", ID: "m-here", From: "claude-web-1", FromFolder: "/home/me/web",
		FromAdapter: "codex", Depth: 1, Text: "Which port? \"quoted\"", NoReply: true, NewAgent: true, To: "",
		Start: &fleetv1.RunAgentRequest{AbsolutePath: "~/code/api", Model: "haiku", Isolation: fleetv1.Isolation_ISOLATION_PINNED},
	}
	bm, agent, err := a.SendMessage(ctx, p, m)
	if err != nil || bm.GetId() != "m-there" || bm.GetToName() != "claude-api-1" || agent.GetCwd() != "/srv/api" {
		t.Fatalf("SendMessage: %v %v %v", bm, agent, err)
	}
	bSrc.mu.Lock()
	got := bSrc.received
	bSrc.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("received %d messages", len(got))
	}
	g := got[0]
	if g.Origin != "a-id" || g.OriginName != "zerox" || g.ID != "m-here" || g.From != "claude-web-1" || g.FromFolder != "/home/me/web" ||
		g.FromAdapter != "codex" || g.Depth != 1 || g.Text != m.Text || !g.NoReply || !g.NewAgent ||
		g.Start.GetAbsolutePath() != "~/code/api" || g.Start.GetModel() != "haiku" || g.Start.GetIsolation() != fleetv1.Isolation_ISOLATION_PINNED {
		t.Fatalf("received %+v (start %v)", g, g.Start)
	}

	// The receiver's refusal comes back in its words, with its status.
	bSrc.mu.Lock()
	bSrc.receiveErr = &Error{Status: http.StatusNotFound, Msg: `no running agent and no root named "x"`}
	bSrc.mu.Unlock()
	if _, _, err := a.SendMessage(ctx, p, m); !errors.As(err, &e) || e.Status != 404 || e.Msg != `s3: no running agent and no root named "x"` {
		t.Fatalf("refused: %v", err)
	}

	// The state comes back to a.
	st := RemoteState{Machine: "b-id", ID: "m-here", RemoteID: "m-there", ToName: "claude-api-1",
		State: fleetv1.BusMessageState_BUS_MESSAGE_STATE_ANSWERED, Reply: "8080"}
	if err := b.SendMessageState(ctx, "a-id", st); err != nil {
		t.Fatalf("SendMessageState: %v", err)
	}
	aSrc.mu.Lock()
	states := aSrc.states
	aSrc.mu.Unlock()
	if len(states) != 1 || states[0] != st {
		t.Fatalf("states %+v", states)
	}
	st.ID = "m-unknown"
	if err := b.SendMessageState(ctx, "a-id", st); !errors.Is(err, ErrNoMessage) {
		t.Fatalf("unknown message: %v", err)
	}
	if err := b.SendMessageState(ctx, "gone-id", st); err == nil {
		t.Fatal("state to a machine not on the network")
	}

	// Only a signed request reaches the routes: not the admin token, not
	// a request forwarded for a browser, not another fleet's key.
	var res struct{ Error string }
	if code := api(t, bTS, "POST", "/api/messages", tok, `{"origin":"x","id":"y","text":"hi"}`, &res); code != 404 {
		t.Fatalf("admin token: %d %+v", code, res)
	}
	if code := api(t, aTS, "POST", "/api/hosts/b-id/messages", tok, `{"origin":"x","id":"y","text":"hi"}`, &res); code != 404 {
		t.Fatalf("forwarded: %d %+v", code, res)
	}
	if code := api(t, aTS, "POST", "/api/messages/m-here/state", tok, `{"machine":"b-id","state":3}`, &res); code != 404 {
		t.Fatalf("state with the admin token: %d %+v", code, res)
	}
	key, _ := readToken(keyPath)
	if code, body := signed(t, bTS, key, "b-id", "", "POST", "/api/messages", `{"origin":"a-id"}`); code != 400 || !strings.Contains(body, "required") {
		t.Fatalf("no id: %d %s", code, body)
	}
	other := filepath.Join(dir, "other-key")
	LoadOrCreateToken(other)
	cSrv, _ := startServerWith(t, Options{Source: newFakeSource(), KeyPath: other, Browse: browse})
	if _, _, err := cSrv.SendMessage(ctx, p, m); !errors.As(err, &e) || e.Status != 403 || !strings.Contains(e.Msg, "not in this fleet") {
		t.Fatalf("another fleet's key: %v", err)
	}
}

func TestRemoteMessageJSON(t *testing.T) {
	m := RemoteMessage{Origin: "o", ID: "i", Text: "t"}
	b, err := m.MarshalJSON()
	if err != nil || strings.Contains(string(b), "start") {
		t.Fatalf("no start: %s %v", b, err)
	}
	var back RemoteMessage
	if err := back.UnmarshalJSON(b); err != nil || back.Start == nil || back.Origin != "o" || back.Text != "t" {
		t.Fatalf("back: %+v %v", back, err)
	}
	m.Start = &fleetv1.RunAgentRequest{Root: "code", Path: "api"}
	b, _ = m.MarshalJSON()
	if err := back.UnmarshalJSON(b); err != nil || back.Start.GetRoot() != "code" || back.Start.GetPath() != "api" {
		t.Fatalf("with start: %s -> %+v %v", b, back.Start, err)
	}
}
