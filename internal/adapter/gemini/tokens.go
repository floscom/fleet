package gemini

import (
	"bytes"
	"encoding/json"

	"fleet/internal/adapter"
)

var _ adapter.TokenCounter = (*gemini)(nil)

// TokenFiles implements adapter.TokenCounter.
func (g *gemini) TokenFiles(path string) []string { return []string{path} }

var tokensMark = []byte(`"tokens"`)

// TokenLine implements adapter.TokenCounter: an answer's record counts its
// tokens, again each time it is rewritten under its id.
func (g *gemini) TokenLine(line []byte, _ *adapter.TokenScan) (adapter.TokenUse, bool) {
	if !bytes.Contains(line, tokensMark) {
		return adapter.TokenUse{}, false
	}
	var r struct {
		record
		Tokens struct {
			Input    int64 `json:"input"` // cached ones included
			Output   int64 `json:"output"`
			Cached   int64 `json:"cached"`
			Thoughts int64 `json:"thoughts"`
			Tool     int64 `json:"tool"`
		} `json:"tokens"`
	}
	if json.Unmarshal(line, &r) != nil || r.Type != "gemini" {
		return adapter.TokenUse{}, false
	}
	n := r.Tokens
	t := adapter.Tokens{Input: max(0, n.Input-n.Cached) + n.Tool, CacheRead: n.Cached, Output: n.Output + n.Thoughts}
	if t == (adapter.Tokens{}) {
		return adapter.TokenUse{}, false
	}
	return adapter.TokenUse{ID: r.ID, Model: r.Model, TimeMs: timeMs(r.Timestamp), Tokens: t}, true
}
