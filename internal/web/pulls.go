package web

// The pull requests agents created, all at once, for the page's Pull
// requests view (each agent carries its own: Agent.pullRequests).
//
//	POST /api/pulls/refresh   look up every open one on GitHub now

import (
	"context"
	"net/http"
	"time"
)

// refreshTimeout bounds a refresh: the daemon looks up a few pull requests
// at a time, each a gh call or two.
const refreshTimeout = 90 * time.Second

// apiRefreshPulls looks up the agents' open pull requests now and answers
// {"agents": the agents that have pull requests}.
func (s *Server) apiRefreshPulls(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), refreshTimeout)
	defer cancel()
	list := s.opts.Source.RefreshPulls(ctx)
	out := make([]Agent, 0, len(list))
	for _, a := range list {
		out = append(out, agentOf(a))
	}
	writeJSON(w, http.StatusOK, map[string][]Agent{"agents": out})
}
