package web

// Messages between agents on different fleet machines (`fleet msg
// --machine`). Each daemon is the message bus of its own machine; for a
// message to an agent on another machine, the sending daemon hands it to
// that machine's daemon over the link the dashboards use (peers.go: found
// on the LAN or the tailnet, each request signed with the fleet key):
//
//	POST /api/messages              RemoteMessage
//	  -> {"message": BusMessage, "agent": Agent} (protojson): the message
//	     as the receiving daemon keeps it, and its receiver there
//	POST /api/messages/{id}/state   RemoteState
//	  -> {}: the receiving daemon tells the sending one what became of
//	     message {id} (its id there): delivered, answered (with the
//	     reply) or failed. 404 when the sending daemon has no such
//	     message from that machine.
//
// Both take signed requests only, not the browser's admin token, and no
// route forwards a message on: the daemon itself calls SendMessage and
// SendMessageState, so one machine cannot make another message a third.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	// maxMessageBody caps the body of a message or a state between daemons:
	// a message is at most 10000 characters, a reply 32 KiB.
	maxMessageBody = 1 << 20
	// stateTimeout bounds telling another daemon a message's state.
	stateTimeout = 20 * time.Second
)

// ErrNoMessage means the daemon a message's state was meant for does not
// know the message (anymore), or is too old for messages between
// machines: telling it again is no use.
var ErrNoMessage = errors.New("the machine that sent the message does not know it")

// RemoteMessage is a message from an agent (or a person) on one fleet
// machine to an agent on another, as the sending daemon hands it over.
type RemoteMessage struct {
	// Origin is the sending daemon's id, OriginName its name, and ID the
	// message's id there.
	Origin     string `json:"origin"`
	OriginName string `json:"origin_name"`
	ID         string `json:"id"`
	// From is the sending agent's name ("" for a person), FromFolder
	// where it works, FromAdapter its agent CLI, and Depth how deep it was
	// started for messages (fleetv1.Agent's depth).
	From        string `json:"from,omitempty"`
	FromFolder  string `json:"from_folder,omitempty"`
	FromAdapter string `json:"from_adapter,omitempty"`
	Depth       int    `json:"depth,omitempty"`
	Text        string `json:"text"`
	NoReply     bool   `json:"no_reply,omitempty"`
	NewAgent    bool   `json:"new_agent,omitempty"`
	// To and Start name the receiver on the receiving machine, as
	// fleetv1.SendMessageRequest's to and start do.
	To    string                   `json:"to,omitempty"`
	Start *fleetv1.RunAgentRequest `json:"-"`
}

// remoteMessageJSON is RemoteMessage on the wire, Start as protojson.
type remoteMessageJSON struct {
	remoteMessage
	Start json.RawMessage `json:"start,omitempty"`
}

type remoteMessage RemoteMessage

func (m RemoteMessage) MarshalJSON() ([]byte, error) {
	w := remoteMessageJSON{remoteMessage: remoteMessage(m)}
	if m.Start != nil {
		b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m.Start)
		if err != nil {
			return nil, err
		}
		w.Start = b
	}
	return json.Marshal(w)
}

func (m *RemoteMessage) UnmarshalJSON(b []byte) error {
	var w remoteMessageJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*m = RemoteMessage(w.remoteMessage)
	m.Start = &fleetv1.RunAgentRequest{}
	if len(w.Start) > 0 && string(w.Start) != "null" {
		return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(w.Start, m.Start)
	}
	return nil
}

// RemoteState is what the daemon that got a message from another machine
// tells that machine's daemon about it.
type RemoteState struct {
	// Machine is the telling daemon's id, ID the message's id at the
	// daemon told, and RemoteID its id at the telling daemon.
	Machine  string `json:"machine"`
	ID       string `json:"-"`
	RemoteID string `json:"remote_id"`
	// ToName is the receiving agent's name.
	ToName string                  `json:"to_name"`
	State  fleetv1.BusMessageState `json:"state"`
	// Reply is the answer, once answered; Detail why it failed.
	Reply  string `json:"reply,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Label names a peer as people know it: its name, else its host name.
func (p Peer) Label() string {
	if p.Name != "" {
		return p.Name
	}
	return p.Host
}

// FindMachine finds the fleet daemon ref names, as `fleet machines` lists
// them: its name, host name or id (hub.findPeer). Errors are *Error.
func (s *Server) FindMachine(ctx context.Context, ref string) (Peer, error) {
	if s.opts.KeyPath == "" {
		return Peer{}, &Error{Status: http.StatusNotFound, Msg: "this fleet does not use a fleet key: run `fleet web` to create one"}
	}
	if ref == "" {
		return Peer{}, &Error{Status: http.StatusBadRequest, Msg: "name the machine to send the message to"}
	}
	s.hub.freshPeers(ctx)
	p, err := s.hub.findPeer(ref)
	switch {
	case errors.Is(err, errSelf):
		return Peer{}, &Error{Status: http.StatusBadRequest, Msg: "that is this machine: send without --machine"}
	case err != nil:
		return Peer{}, &Error{Status: http.StatusNotFound, Msg: err.Error()}
	case p.WebPort == 0 || len(p.Addrs) == 0:
		return Peer{}, &Error{Status: http.StatusConflict, Msg: p.Label() + " has no dashboard on the network (web is off or loopback-only there)"}
	}
	return p, nil
}

// SendMessage hands m to the fleet daemon p and returns the message as
// that daemon keeps it and its receiver there. Errors are *Error, with
// the receiving daemon's own words when it refused the message.
func (s *Server) SendMessage(ctx context.Context, p Peer, m RemoteMessage) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	// Starting an agent for the message may take as long as any start.
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	reply, err := s.callPeer(ctx, p, http.MethodPost, "/api/messages", body, http.StatusOK)
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Message json.RawMessage `json:"message"`
		Agent   json.RawMessage `json:"agent"`
	}
	bm, a := &fleetv1.BusMessage{}, &fleetv1.Agent{}
	un := protojson.UnmarshalOptions{DiscardUnknown: true}
	if json.Unmarshal(reply, &out) != nil || un.Unmarshal(out.Message, bm) != nil || un.Unmarshal(out.Agent, a) != nil {
		return nil, nil, &Error{Status: http.StatusBadGateway, Msg: "bad reply from " + p.Label()}
	}
	return bm, a, nil
}

// SendMessageState tells the fleet daemon machine (an id) what became of
// a message it sent here. ErrNoMessage means it does not know the message.
func (s *Server) SendMessageState(ctx context.Context, machine string, st RemoteState) error {
	if s.opts.KeyPath == "" {
		return errors.New("this fleet does not use a fleet key")
	}
	p, ok := s.hub.peer(machine)
	if !ok {
		s.hub.freshPeers(ctx)
		if p, ok = s.hub.peer(machine); !ok {
			return errors.New("that machine is not on the network")
		}
	}
	body, err := json.Marshal(st)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, stateTimeout)
	defer cancel()
	_, err = s.callPeer(ctx, p, http.MethodPost, "/api/messages/"+url.PathEscape(st.ID)+"/state", body, http.StatusOK)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusNotFound {
		return ErrNoMessage
	}
	return err
}

// callPeer sends a signed JSON request to peer p and returns the reply's
// body if its status is want; anything else is an *Error.
func (s *Server) callPeer(ctx context.Context, p Peer, method, uri string, body []byte, want int) ([]byte, error) {
	name := p.Label()
	if p.WebPort == 0 || len(p.Addrs) == 0 {
		return nil, &Error{Status: http.StatusConflict, Msg: name + " has no dashboard on the network (web is off or loopback-only there)"}
	}
	key, err := LoadOrCreateToken(s.opts.KeyPath)
	if err != nil {
		return nil, err
	}
	status, reply, err := s.forward(ctx, p, key, method, uri, body)
	switch {
	case errors.Is(err, errNotJoined) || status == http.StatusUnauthorized:
		return nil, &Error{Status: http.StatusForbidden, Msg: name + " is not in this fleet yet: run `fleet start --join <key>` there"}
	case err != nil:
		s.opts.Log.Debug("web ui: peer request failed", "peer", name, "uri", uri, "err", err)
		return nil, &Error{Status: http.StatusBadGateway, Msg: "cannot reach " + name}
	case status == want:
		return reply, nil
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(reply, &e) != nil || e.Error == "" {
		e.Error = http.StatusText(status)
	}
	return nil, &Error{Status: status, Msg: name + ": " + e.Error}
}

// apiReceiveMessage takes a message another fleet daemon hands over.
func (s *Server) apiReceiveMessage(w http.ResponseWriter, r *http.Request) {
	if !isPeerRequest(r) {
		writeError(w, http.StatusNotFound, "only another fleet daemon sends messages here")
		return
	}
	var m RemoteMessage
	if !decodeMax(w, r, &m, maxMessageBody) {
		return
	}
	if m.Origin == "" || m.ID == "" {
		writeError(w, http.StatusBadRequest, "origin and id are required")
		return
	}
	bm, a, err := s.opts.Source.ReceiveMessage(r.Context(), m)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	mo := protojson.MarshalOptions{UseProtoNames: true}
	mb, err := mo.Marshal(bm)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	ab, err := mo.Marshal(a)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]json.RawMessage{"message": mb, "agent": ab})
}

// apiMessageState takes what another fleet daemon says became of a
// message this one sent there.
func (s *Server) apiMessageState(w http.ResponseWriter, r *http.Request) {
	if !isPeerRequest(r) {
		writeError(w, http.StatusNotFound, "only another fleet daemon tells message states here")
		return
	}
	var st RemoteState
	if !decodeMax(w, r, &st, maxMessageBody) {
		return
	}
	if st.ID = r.PathValue("id"); st.ID == "" || st.Machine == "" {
		writeError(w, http.StatusBadRequest, "machine and id are required")
		return
	}
	if err := s.opts.Source.MessageState(st); err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}
