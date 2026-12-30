package claude

import (
	"bytes"
	"path/filepath"
	"strings"

	"fleet/internal/adapter"
)

var _ adapter.TokenCounter = (*claude)(nil)

// TokenFiles implements adapter.TokenCounter: the session's transcript and
// those of its subagents and workflow agents (see workflow.go, agents.go).
func (c *claude) TokenFiles(path string) []string {
	files := []string{path}
	add := func(dir string) {
		for _, e := range readDir(dir) {
			if name := e.Name(); e.Type().IsRegular() && strings.HasPrefix(name, "agent-") && strings.HasSuffix(name, ".jsonl") {
				files = append(files, filepath.Join(dir, name))
			}
		}
	}
	subs := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	add(subs)
	runs := filepath.Join(subs, "workflows")
	for _, run := range subdirs(runs) {
		add(filepath.Join(runs, run))
	}
	return files
}

var usageMark = []byte(`"usage"`)

// TokenLine implements adapter.TokenCounter. A message is written a line
// per content block, each with the usage of the whole message, and a
// subagent's transcript may start with messages of its caller's: the
// message's id tells the repeats.
func (c *claude) TokenLine(line []byte, _ *adapter.TokenScan) (adapter.TokenUse, bool) {
	if !bytes.Contains(line, assistantMark) || !bytes.Contains(line, usageMark) {
		return adapter.TokenUse{}, false
	}
	var r struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Message   struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage struct {
				Input         int64 `json:"input_tokens"`
				Output        int64 `json:"output_tokens"`
				CacheRead     int64 `json:"cache_read_input_tokens"`
				CacheCreation int64 `json:"cache_creation_input_tokens"`
				// Of those written, the ones kept for an hour.
				Lifetimes struct {
					Hour int64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
				// Speed is "fast" in fast mode, which has its own price.
				Speed string `json:"speed"`
			} `json:"usage"`
		} `json:"message"`
	}
	if !decode(line, &r) || r.Type != "assistant" || r.Message.Model == "<synthetic>" {
		return adapter.TokenUse{}, false
	}
	u := r.Message.Usage
	t := adapter.Tokens{
		Input: u.Input, CacheWrite: u.CacheCreation, CacheWrite1h: min(u.Lifetimes.Hour, u.CacheCreation),
		CacheRead: u.CacheRead, Output: u.Output,
	}
	if t == (adapter.Tokens{}) {
		return adapter.TokenUse{}, false
	}
	model := r.Message.Model
	if u.Speed == "fast" {
		model += "-fast"
	}
	return adapter.TokenUse{ID: r.Message.ID, Model: model, TimeMs: timeMs(r.Timestamp), Tokens: t}, true
}
