package codex

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"fleet/internal/adapter"
)

func TestTokenLine(t *testing.T) {
	c := &codex{}
	var s adapter.TokenScan
	read := func(line string) (adapter.TokenUse, bool) { return c.TokenLine([]byte(line), &s) }
	if _, ok := read(`{"type":"turn_context","payload":{"model":"gpt-6-luna","effort":"high"}}`); ok {
		t.Fatal("a turn_context counts")
	}
	count := `{"timestamp":"2026-12-22T07:14:51.160Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":1100},"last_token_usage":{"input_tokens":1000,"cached_input_tokens":700,"cache_write_input_tokens":100,"output_tokens":100,"reasoning_output_tokens":60,"total_tokens":1100}}}}`
	u, ok := read(count)
	want := adapter.TokenUse{Model: "gpt-6-luna", TimeMs: 1797923691160,
		Tokens: adapter.Tokens{Input: 200, CacheWrite: 100, CacheRead: 700, Output: 100}}
	if !ok || u != want {
		t.Fatalf("got %+v %v, want %+v", u, ok, want)
	}
	// The same total again: only the plan's limits changed.
	if u, ok := read(count); ok {
		t.Fatalf("a repeat counts %+v", u)
	}
	if u, ok := read(`{"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{}}}`); ok {
		t.Fatalf("no usage counts %+v", u)
	}
}

func TestTokenFiles(t *testing.T) {
	root := t.TempDir()
	write := func(day, id, parent string) string {
		p := filepath.Join(root, "2026", "12", day, "rollout-2026-12-"+day+"T10-00-00-"+id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		line := `{"type":"session_meta","payload":{"id":"` + id + `"`
		if parent != "" {
			line += `,"parent_thread_id":"` + parent + `"`
		}
		if err := os.WriteFile(p, []byte(line+"}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	own := write("10", "s1", "")
	sub := write("10", "s2", "s1")
	subsub := write("11", "s3", "s2") // past midnight
	write("10", "s4", "")
	write("10", "s5", "s4")
	c := &codex{}
	if got, want := c.TokenFiles(own), []string{own, sub, subsub}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// A subagent started since is found.
	late := write("12", "s6", "s1")
	if got := c.TokenFiles(own); !slices.Contains(got, late) || len(got) != 4 {
		t.Fatalf("got %v, want %s too", got, late)
	}
}
