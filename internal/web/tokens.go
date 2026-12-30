package web

// The tokens sessions used, for the page's Tokens view.
//
//	GET /api/tokens?days=N    the last N days, today included; 0 for ever

import (
	"net/http"
	"strconv"

	"fleet/internal/adapter"
	"fleet/internal/pricing"
)

// maxTokenDays is the longest period of GET /api/tokens that is not ever.
const maxTokenDays = 3660

// TokenReport is what the sessions of a machine used in a period.
type TokenReport struct {
	// Today is the date on the machine, YYYY-MM-DD: its clock splits the
	// days.
	Today string `json:"today"`
	// Days is the period asked for.
	Days int `json:"days"`
	// Counting is set while transcripts wait to be read for the first
	// time: the numbers still grow.
	Counting bool `json:"counting,omitempty"`
	// ByDay are the days something was used on, oldest first.
	ByDay []TokenDay `json:"byDay"`
	// ByModel are the models used, the most new tokens first.
	ByModel []TokenModel `json:"byModel"`
	// Sessions are those that used the most new tokens, the most first, of
	// SessionCount in all.
	Sessions     []TokenSession `json:"sessions"`
	SessionCount int            `json:"sessionCount"`
	// Cost is what the period's tokens are worth in USD at API list
	// prices, by kind; the prices were read at PricesAtMs (Unix ms).
	// Unpriced are models without a price, left out of every cost.
	Cost       pricing.Cost `json:"cost"`
	PricesAtMs int64        `json:"pricesAtMs"`
	Unpriced   []string     `json:"unpriced,omitempty"`
}

// TokenDay is what was used on a day.
type TokenDay struct {
	Day    string         `json:"day"`
	Tokens adapter.Tokens `json:"tokens"`
	Cost   float64        `json:"cost"`
}

// TokenModel is what a model of an agent CLI used.
type TokenModel struct {
	Adapter string         `json:"adapter"`
	Model   string         `json:"model"`
	Tokens  adapter.Tokens `json:"tokens"`
	Cost    float64        `json:"cost"`
}

// TokenSession is what an agent used, its subagents included.
type TokenSession struct {
	// Agent is the agent's id; Gone is set when fleet no longer lists it.
	Agent   string `json:"agent"`
	Gone    bool   `json:"gone,omitempty"`
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Adapter string `json:"adapter"`
	Path    string `json:"path,omitempty"`
	// Model is the one that used the most new tokens.
	Model string `json:"model,omitempty"`
	// LastMs is when it last used any (Unix ms).
	LastMs int64          `json:"lastMs,omitempty"`
	Tokens adapter.Tokens `json:"tokens"`
	Cost   float64        `json:"cost"`
}

// apiTokens answers with the TokenReport of ?days= (7 without it).
func (s *Server) apiTokens(w http.ResponseWriter, r *http.Request) {
	days := 7
	if q := r.URL.Query().Get("days"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 0 || n > maxTokenDays {
			writeError(w, http.StatusBadRequest, "days must be a number from 0 to "+strconv.Itoa(maxTokenDays))
			return
		}
		days = n
	}
	writeJSON(w, http.StatusOK, s.opts.Source.Tokens(days))
}
