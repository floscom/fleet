package web

// The pull requests agents created, all at once, for the page's Pull
// requests view (each agent carries its own: Agent.pullRequests), and what
// one has beyond its status, looked up when the view opens it.
//
//	POST /api/pulls/refresh        look up every open one on GitHub now
//	GET  /api/agents/{id}/pull     one of its pull requests in detail (see apiPullDetail)

import (
	"context"
	"net/http"
	"time"
)

const (
	// refreshTimeout bounds a refresh: the daemon looks up a few pull
	// requests at a time, each a gh call or two.
	refreshTimeout = 90 * time.Second
	// pullTimeout bounds looking up one pull request in detail: a gh call,
	// two the first time a repository's merge methods are asked.
	pullTimeout = 70 * time.Second
)

// PullDetail is what a pull request has beyond its status, looked up on
// GitHub when asked (Source.PullDetail). The lists are cut short: the
// first 100 checks (failed ones first) and 300 files, the newest 100
// commits and 40 comments.
type PullDetail struct {
	// Author is the GitHub login that opened it.
	Author string `json:"author"`
	// Body is its description, Markdown, cut at 16 KiB.
	Body     string        `json:"body"`
	Checks   []PullCheck   `json:"checks"`
	Files    []PullFile    `json:"files"`
	Commits  []PullCommit  `json:"commits"`
	Comments []PullComment `json:"comments"`
}

// PullCheck is a check run or commit status of a pull request's head.
type PullCheck struct {
	Name string `json:"name"`
	// Workflow is the GitHub Actions workflow it runs in; "" otherwise.
	Workflow string `json:"workflow"`
	// State is "failed", "pending" (not done yet), "passed" or "skipped".
	State         string `json:"state"`
	URL           string `json:"url"`
	StartedAtMs   int64  `json:"startedAtMs"`
	CompletedAtMs int64  `json:"completedAtMs"`
}

// PullFile is a file a pull request changes.
type PullFile struct {
	Path      string `json:"path"`
	Additions int32  `json:"additions"`
	Deletions int32  `json:"deletions"`
}

// PullCommit is a commit of a pull request, oldest first.
type PullCommit struct {
	Oid      string `json:"oid"`
	Headline string `json:"headline"`
	Author   string `json:"author"`
	AtMs     int64  `json:"atMs"`
}

// PullComment is a comment on a pull request's conversation, or a review,
// oldest first.
type PullComment struct {
	Author string `json:"author"`
	// Body is Markdown, cut at 6 KiB; "" for a review without text.
	Body string `json:"body"`
	AtMs int64  `json:"atMs"`
	// Review is the review's state: "approved", "changes_requested",
	// "commented" or "dismissed"; "" for a comment.
	Review string `json:"review"`
	// URL links to a comment; "" for a review.
	URL string `json:"url"`
}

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

// apiPullDetail looks up pull request ?pr= (its URL or number; empty for
// the agent's only open one) on GitHub and answers {"pullRequest":
// PullRequest, "detail": PullDetail}. The agent's copy of the status is
// updated too.
func (s *Server) apiPullDetail(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), pullTimeout)
	defer cancel()
	p, d, err := s.opts.Source.PullDetail(ctx, r.PathValue("id"), r.URL.Query().Get("pr"))
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pullRequest": pullOf(p), "detail": d})
}
