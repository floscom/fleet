package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/discovery"
	"fleet/internal/web"
)

// peerSign is the Authorization header of a request signed with the
// fleet key key for daemon target (web/peers.go).
func peerSign(key, target, nonce, method, uri string, body []byte) string {
	sum := sha256.Sum256(body)
	m := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(m, "fleet-web-peer-v1\n%s\n%s\n%s\n%s\n%s", target, nonce, method, uri, hex.EncodeToString(sum[:]))
	return "Fleet-Key " + nonce + "." + hex.EncodeToString(m.Sum(nil))
}

// otherMachine is a fake fleet daemon on another machine: it takes the
// messages sent to it and the states of those it sent.
type otherMachine struct {
	t   *testing.T
	key string
	srv *httptest.Server

	mu       sync.Mutex
	messages []web.RemoteMessage
	states   []web.RemoteState
}

func newOtherMachine(t *testing.T, key string) *otherMachine {
	o := &otherMachine{t: t, key: key}
	o.srv = httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *otherMachine) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/api/nonce" {
		fmt.Fprint(w, `{"nonce":"n1"}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != peerSign(o.key, "other-id", "n1", r.Method, r.URL.RequestURI(), body) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"bad signature"}`)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case r.Method == "POST" && r.URL.Path == "/api/messages":
		var m web.RemoteMessage
		if err := json.Unmarshal(body, &m); err != nil {
			o.t.Errorf("message: %v", err)
		}
		if m.To == "nobody" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"no running agent and no root named \"nobody\""}`)
			return
		}
		o.messages = append(o.messages, m)
		fmt.Fprint(w, `{"message":{"id":"m-there","to_name":"claude-x","state":"BUS_MESSAGE_STATE_QUEUED"},"agent":{"id":"x1","name":"claude-x","cwd":"/srv/x"}}`)
	case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/messages/") && strings.HasSuffix(r.URL.Path, "/state"):
		var st web.RemoteState
		if err := json.Unmarshal(body, &st); err != nil {
			o.t.Errorf("state: %v", err)
		}
		st.ID = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/messages/"), "/state")
		o.states = append(o.states, st)
		fmt.Fprint(w, `{}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not found"}`)
	}
}

// lastState is the last state the daemon told about message id.
func (o *otherMachine) lastState(id string) (web.RemoteState, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := len(o.states) - 1; i >= 0; i-- {
		if o.states[i].ID == id {
			return o.states[i], true
		}
	}
	return web.RemoteState{}, false
}

// Messages between machines: one sent to an agent on another machine
// goes to that machine's daemon, and its reply comes back into the
// sender's session; one from another machine is delivered here, and what
// becomes of it is told back.
func TestMessagesBetweenMachines(t *testing.T) {
	oldInterval, oldSettle := queueInterval, queueSettle
	queueInterval, queueSettle = 50*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { queueInterval, queueSettle = oldInterval, oldSettle })

	key := strings.Repeat("ab", 32)
	other := newOtherMachine(t, key)
	host, portStr, _ := net.SplitHostPort(strings.TrimPrefix(other.srv.URL, "http://"))
	port, _ := strconv.Atoi(portStr)
	oldBrowse := webBrowse
	webBrowse = func(context.Context, time.Duration) ([]discovery.Found, error) {
		return []discovery.Found{{ServerID: "other-id", Name: "s3", Addrs: []string{host}, WebPort: port}}, nil
	}
	t.Cleanup(func() { webBrowse = oldBrowse })

	e := newWebEnv(t)
	if err := os.WriteFile(filepath.Join(e.home, "fleet-key"), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := e.dialUnix()
	self := c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_GetInfo{GetInfo: &fleetv1.GetInfoRequest{}}}).GetGetInfo().GetServerId()
	webAgent, api := newBusAgent(t, c, "web"), newBusAgent(t, c, "api")
	message := func(id string) *fleetv1.BusMessage {
		t.Helper()
		for _, m := range c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListMessages{ListMessages: &fleetv1.ListMessagesRequest{}}}).GetListMessages().GetMessages() {
			if m.GetId() == id {
				return m
			}
		}
		return nil
	}
	// signedPost sends a request to the daemon's dashboard as another
	// fleet daemon does.
	signedPost := func(path string, v any) (int, string) {
		t.Helper()
		var n struct{ Nonce string }
		resp, err := http.Get("http://" + e.web + "/api/nonce")
		if err != nil {
			t.Fatal(err)
		}
		json.NewDecoder(resp.Body).Decode(&n)
		resp.Body.Close()
		body, _ := json.Marshal(v)
		req, _ := http.NewRequest("POST", "http://"+e.web+path, strings.NewReader(string(body)))
		req.Header.Set("Authorization", peerSign(key, self, n.Nonce, "POST", path, body))
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}

	// api asks claude-x on s3: the message goes there, signed, with who
	// sends it; this daemon keeps it as sent there.
	r := c.ok(sendReq(&fleetv1.SendMessageRequest{From: api.a.GetId(), Machine: "s3", To: "claude-x", Text: "Which port?"})).GetSendMessage()
	m := r.GetMessage()
	if m.GetToMachine() != "s3" || m.GetToName() != "claude-x" || m.GetState() != busQueued || m.GetFromName() != "api" || r.GetAgent().GetCwd() != "/srv/x" {
		t.Fatalf("sent: %v", r)
	}
	other.mu.Lock()
	sent := other.messages[0]
	other.mu.Unlock()
	if sent.Origin != self || sent.OriginName != "test" || sent.ID != m.GetId() || sent.From != "api" || sent.FromFolder != e.root ||
		sent.FromAdapter != "test" || sent.To != "claude-x" || sent.Text != "Which port?" {
		t.Fatalf("s3 got %+v", sent)
	}

	// s3 tells what became of it: only s3 can, and the reply goes into
	// api's session, saying how to write back.
	st := web.RemoteState{Machine: "intruder-id", RemoteID: "m-there", ToName: "claude-x", State: busAnswered, Reply: "Port 8080."}
	if code, body := signedPost("/api/messages/"+m.GetId()+"/state", st); code != 404 {
		t.Fatalf("state from another machine: %d %s", code, body)
	}
	st.Machine = "other-id"
	st.State = busDelivered
	if code, body := signedPost("/api/messages/"+m.GetId()+"/state", st); code != 200 {
		t.Fatalf("delivered: %d %s", code, body)
	}
	if got := message(m.GetId()); got.GetState() != busDelivered {
		t.Fatalf("after delivered: %v", got)
	}
	st.State = busAnswered
	if code, body := signedPost("/api/messages/"+m.GetId()+"/state", st); code != 200 {
		t.Fatalf("answered: %d %s", code, body)
	}
	api.waitTyped("the reply", `<fleet-message reply-to="`+m.GetId()+`" from="claude-x" machine="s3">`, "Port 8080.", "fleet msg --machine s3 claude-x")
	if got := message(m.GetId()); got.GetState() != busAnswered || got.GetReply() != "Port 8080." {
		t.Fatalf("after answered: %v", got)
	}
	// Told twice, it is done once.
	if code, _ := signedPost("/api/messages/"+m.GetId()+"/state", st); code != 200 {
		t.Fatalf("told again: %d", code)
	}
	// Neither the admin token nor no auth reaches the route.
	req, _ := http.NewRequest("POST", "http://"+e.web+"/api/messages/"+m.GetId()+"/state", strings.NewReader(`{}`))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 401 {
		t.Fatalf("no auth: %v %v", resp, err)
	}

	// A folder there goes as it is, ~ for its home; refusals come back
	// in s3's words and keep nothing here; this machine is no other one.
	c.ok(sendReq(&fleetv1.SendMessageRequest{Machine: "s3", Start: &fleetv1.RunAgentRequest{AbsolutePath: "~/code/x", Model: "haiku"}, NewAgent: true, Text: "Build it"}))
	other.mu.Lock()
	sent = other.messages[1]
	other.mu.Unlock()
	if sent.From != "" || sent.Start.GetAbsolutePath() != "~/code/x" || sent.Start.GetModel() != "haiku" || !sent.NewAgent {
		t.Fatalf("to a folder: %+v %v", sent, sent.Start)
	}
	before := len(c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListMessages{ListMessages: &fleetv1.ListMessagesRequest{}}}).GetListMessages().GetMessages())
	err := c.fails(sendReq(&fleetv1.SendMessageRequest{Machine: "s3", To: "nobody", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND)
	if !strings.Contains(err.GetMessage(), `s3: no running agent and no root named "nobody"`) {
		t.Fatalf("refused: %v", err)
	}
	if after := len(c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListMessages{ListMessages: &fleetv1.ListMessagesRequest{}}}).GetListMessages().GetMessages()); after != before {
		t.Fatalf("a refused message was kept: %d -> %d", before, after)
	}
	c.fails(sendReq(&fleetv1.SendMessageRequest{Machine: "test", To: "web", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
	c.fails(sendReq(&fleetv1.SendMessageRequest{Machine: "nowhere", To: "web", Text: "hi"}), fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND)

	// claude-y on s3 asks web here: typed in as from claude-y on s3, and
	// s3 is told it was delivered, then the answer.
	in := web.RemoteMessage{Origin: "other-id", OriginName: "s3", ID: "m-o1", From: "claude-y", FromFolder: "/srv/y", To: "web", Text: "Which host?"}
	code, body := signedPost("/api/messages", in)
	var got struct{ Message, Agent json.RawMessage }
	json.Unmarshal([]byte(body), &got)
	if code != 200 || !strings.Contains(string(got.Message), `"from_machine":"s3"`) || !strings.Contains(string(got.Agent), `"name":"web"`) {
		t.Fatalf("received: %d %s", code, body)
	}
	var bm struct{ ID string }
	json.Unmarshal(got.Message, &bm)
	webAgent.waitTyped("the message", `<fleet-message id="`+bm.ID+`" from="claude-y" folder="/srv/y" machine="s3">`, "Which host?", "fleet msg --machine s3 claude-y")
	if got := message(bm.ID); got.GetFromName() != "claude-y" || got.GetFromMachine() != "s3" || got.GetFrom() != "" {
		t.Fatalf("kept as %v", got)
	}
	waitFor(t, "s3 told it was delivered", func() bool {
		st, ok := other.lastState("m-o1")
		return ok && st.State == busDelivered
	})
	webAgent.turn(bm.ID, "localhost")
	waitFor(t, "s3 told the answer", func() bool {
		st, ok := other.lastState("m-o1")
		return ok && st.State == busAnswered
	})
	if st, _ := other.lastState("m-o1"); st.Reply != "localhost" || st.Machine != self || st.RemoteID != bm.ID || st.ToName != "web" {
		t.Fatalf("told %+v", st)
	}
	// Sent again, it is the same message.
	if code, body := signedPost("/api/messages", in); code != 200 || !strings.Contains(body, `"id":"`+bm.ID+`"`) {
		t.Fatalf("sent again: %d %s", code, body)
	}

	// An agent there started for messages maxBusDepth deep starts no
	// more here; a message from this machine itself is refused.
	deep := web.RemoteMessage{Origin: "other-id", OriginName: "s3", ID: "m-o2", From: "deep", Depth: maxBusDepth, NewAgent: true,
		Start: &fleetv1.RunAgentRequest{Root: "code"}, Text: "go deeper"}
	if code, body := signedPost("/api/messages", deep); code != 403 || !strings.Contains(body, "deep was started") {
		t.Fatalf("too deep: %d %s", code, body)
	}
	in.Origin, in.ID = self, "m-o3"
	if code, body := signedPost("/api/messages", in); code != 400 {
		t.Fatalf("from itself: %d %s", code, body)
	}

	// Messages to and from other machines outlive a restart.
	e.stop()
	e.start()
	c = e.dialUnix()
	if got := message(m.GetId()); got.GetToMachine() != "s3" || got.GetReply() != "Port 8080." {
		t.Fatalf("sent, after a restart: %v", got)
	}
	if got := message(bm.ID); got.GetFromMachine() != "s3" {
		t.Fatalf("received, after a restart: %v", got)
	}
}
