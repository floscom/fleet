package pricing

import (
	"math"
	"testing"
	"time"

	"fleet/internal/adapter"
)

const listed = `[
 {"id":"anthropic/claude-opus-5.6","creator":"anthropic","type":"language","pricing":{"input":"0.000004","output":"0.00002","input_cache_read":"0.0000002","input_cache_write":"0.000005"}},
 {"id":"google/gemini-3-flash","creator":"google","type":"language","pricing":{"input":"0.0000005","output":"0.000003"}},
 {"id":"openai/gpt-6-luna","creator":"openai","type":"language","pricing":{"input":"0.0000001","output":"0.0000005","input_cache_read":"0.00000001","input_cache_write":"0.000000125"}},
 {"id":"openai/sora","creator":"openai","type":"video","pricing":{}},
 {"id":"alibaba/qwen","creator":"alibaba","type":"language","pricing":{"input":"1","output":"1"}}
]`

func table(t *testing.T) Table {
	t.Helper()
	tab, err := Parse([]byte(listed), time.UnixMilli(7))
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func TestParse(t *testing.T) {
	tab := table(t)
	if tab.AtMs != 7 || len(tab.Models) != 3 {
		t.Fatalf("got %d models at %d", len(tab.Models), tab.AtMs)
	}
	if got := tab.Models["anthropic/claude-opus-5.6"].CacheWrite1h; got != 0.000008 {
		t.Errorf("an hour in Anthropic's cache costs %v, want twice the input", got)
	}
	// No cache prices listed: the input's.
	g := tab.Models["google/gemini-3-flash"]
	if g.CacheRead != g.Input || g.CacheWrite != g.Input || g.CacheWrite1h != g.Input {
		t.Errorf("gemini = %+v", g)
	}
	if _, err := Parse([]byte(`[]`), time.Now()); err == nil {
		t.Error("an empty list should not price anything")
	}
}

func TestLookup(t *testing.T) {
	tab := table(t)
	for name, want := range map[string]string{
		"claude-opus-5-6":              "anthropic/claude-opus-5.6",
		"claude-opus-5-6[1m]":          "anthropic/claude-opus-5.6",
		"claude-opus-5-6-20261101":     "anthropic/claude-opus-5.6",
		"us.anthropic.claude-opus-5-6": "anthropic/claude-opus-5.6",
		"anthropic/claude-opus-5.6":    "anthropic/claude-opus-5.6",
		"gpt-6-luna":                   "openai/gpt-6-luna",
		"gemini-3-flash-preview":       "google/gemini-3-flash",
		"gemini-3-flash-low":           "google/gemini-3-flash",
		"claude-opus-5-6-thinking":     "anthropic/claude-opus-5.6",
		"claude-opus-5-6-fast":         "",
		"claude-nova-9":                "",
		"":                             "",
		"some-local-model":             "",
	} {
		r, ok := tab.Lookup(name)
		if ok != (want != "") || r != tab.Models[want] {
			t.Errorf("Lookup(%q) = %+v, %v; want %q", name, r, ok, want)
		}
	}
}

func TestCost(t *testing.T) {
	r, _ := table(t).Lookup("claude-opus-5-6")
	const m = 1_000_000
	c := r.Cost(adapter.Tokens{Input: m, CacheWrite: 3 * m, CacheWrite1h: 2 * m, CacheRead: 10 * m, Output: m})
	want := Cost{Input: 4, CacheWrite: 5 + 2*8, CacheRead: 2, Output: 20}
	for i, d := range []float64{c.Input - want.Input, c.CacheWrite - want.CacheWrite, c.CacheRead - want.CacheRead, c.Output - want.Output} {
		if math.Abs(d) > 1e-9 {
			t.Errorf("kind %d: cost %+v, want %+v", i, c, want)
		}
	}
}

func TestSnapshotAndMerge(t *testing.T) {
	s := Snapshot()
	if s.AtMs == 0 {
		t.Fatal("no built-in prices")
	}
	for _, model := range []string{"claude-opus-5-6", "claude-haiku-5-5", "gpt-6-luna", "gemini-2.5-pro"} {
		if _, ok := s.Lookup(model); !ok {
			t.Errorf("no built-in price for %s", model)
		}
	}
	got := s.Merge(Table{AtMs: s.AtMs + 1, Models: map[string]Rates{"openai/gpt-new": {Input: 1}}})
	if _, ok := got.Lookup("claude-opus-5-6"); !ok || got.AtMs != s.AtMs+1 || got.Models["openai/gpt-new"].Input != 1 {
		t.Error("Merge should keep the old models and add the new")
	}
	if _, ok := s.Models["openai/gpt-new"]; ok {
		t.Error("Merge changed the table it was called on")
	}
}
