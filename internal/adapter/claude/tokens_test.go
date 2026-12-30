package claude

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"fleet/internal/adapter"
)

func TestTokenLine(t *testing.T) {
	c := &claude{}
	line := `{"isSidechain":false,"message":{"model":"claude-opus-5-6","id":"msg_1","role":"assistant","content":[],"usage":{"input_tokens":2,"cache_creation_input_tokens":300,"cache_read_input_tokens":4000,"output_tokens":50}},"type":"assistant","timestamp":"2026-12-29T08:28:56.955Z"}`
	u, ok := c.TokenLine([]byte(line), &adapter.TokenScan{})
	want := adapter.TokenUse{ID: "msg_1", Model: "claude-opus-5-6", TimeMs: 1798532936955,
		Tokens: adapter.Tokens{Input: 2, CacheWrite: 300, CacheRead: 4000, Output: 50}}
	if !ok || u != want {
		t.Fatalf("got %+v %v, want %+v", u, ok, want)
	}
	// How long the cache keeps what is written, and fast mode.
	fast := `{"message":{"model":"claude-opus-5-5","id":"msg_2","usage":{"input_tokens":1,"cache_creation_input_tokens":300,"cache_creation":{"ephemeral_1h_input_tokens":200,"ephemeral_5m_input_tokens":100},"output_tokens":5,"speed":"fast"}},"type":"assistant","timestamp":"2026-12-29T08:28:56.955Z"}`
	u, ok = c.TokenLine([]byte(fast), &adapter.TokenScan{})
	if !ok || u.Model != "claude-opus-5-5-fast" || u.Tokens != (adapter.Tokens{Input: 1, CacheWrite: 300, CacheWrite1h: 200, Output: 5}) {
		t.Fatalf("got %+v %v", u, ok)
	}
	for _, line := range []string{
		`{"type":"user","message":{"content":"\"type\":\"assistant\" \"usage\""}}`,
		// Claude Code's own messages, such as a usage limit's.
		`{"type":"assistant","message":{"id":"x","model":"<synthetic>","usage":{"input_tokens":1}}}`,
		`{"type":"assistant","message":{"id":"x","model":"m","usage":{"input_tokens":0,"output_tokens":0}}}`,
		`not json "type":"assistant" "usage"`,
	} {
		if u, ok := c.TokenLine([]byte(line), &adapter.TokenScan{}); ok {
			t.Errorf("%s counts %+v", line, u)
		}
	}
}

func TestTokenFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	sub := filepath.Join(dir, "s1", "subagents")
	run := filepath.Join(sub, "workflows", "wf_1")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	want := []string{path, filepath.Join(sub, "agent-a1.jsonl"), filepath.Join(run, "agent-b1.jsonl")}
	for _, f := range append(want, filepath.Join(sub, "agent-a1.meta.json"), filepath.Join(run, "journal.jsonl")) {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(path, filepath.Join(sub, "agent-link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if got := (&claude{}).TokenFiles(path); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
