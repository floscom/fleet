package web

import (
	"context"
	"sync"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// startKeep is how long a start is remembered for the page to ask again:
// longer than it goes on asking, and than a phone is put away for a moment.
const startKeep = 15 * time.Minute

// starts makes asking for the same start twice safe. The reply to POST
// /api/agents can get lost on its way (a phone changing networks or going
// to sleep) after the agent has started; the page then sends the request
// again with the same "request" id and gets the agent the first one
// started, not a second one.
type starts struct {
	mu sync.Mutex
	m  map[string]*start
}

type start struct {
	done chan struct{} // closed once agent, err and at are set
	// agent is the agent started, err why there is none.
	agent *fleetv1.Agent
	err   error
	at    time.Time
}

// validStartID reports whether id can name a start.
func validStartID(id string) bool {
	if len(id) < 16 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' {
			return false
		}
	}
	return true
}

// once returns what run returned for id: it runs it for the first caller,
// even if that one hangs up meanwhile, and has later ones wait for it. A
// start that failed is forgotten, so asking again tries again.
func (s *starts) once(ctx context.Context, id string, run func(context.Context) (*fleetv1.Agent, error)) (*fleetv1.Agent, error) {
	s.mu.Lock()
	if st := s.m[id]; st != nil {
		s.mu.Unlock()
		select {
		case <-st.done:
			return st.agent, st.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for k, st := range s.m {
		select {
		case <-st.done:
			if time.Since(st.at) > startKeep {
				delete(s.m, k)
			}
		default: // under way
		}
	}
	if s.m == nil {
		s.m = map[string]*start{}
	}
	st := &start{done: make(chan struct{})}
	s.m[id] = st
	s.mu.Unlock()

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runTimeout)
	defer cancel()
	finished := false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !finished { // run panicked: net/http recovers, the waiting must end
			st.err = &Error{Status: 500, Msg: "internal error"}
		}
		if st.err != nil {
			delete(s.m, id)
		}
		st.at = time.Now()
		close(st.done)
	}()
	st.agent, st.err = run(rctx)
	finished = true
	return st.agent, st.err
}
