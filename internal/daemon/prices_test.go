package daemon

import (
	"path/filepath"
	"testing"
	"time"
)

// TestPrices: what the CLI lists goes on top of the built-in table and is
// kept across restarts.
func TestPrices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	p := &priceKeeper{path: path}
	if _, ok := p.current().Lookup("claude-opus-5-6"); !ok || p.age() < priceEvery {
		t.Fatal("want the built-in prices, due to be read")
	}
	listed := `[{"id":"anthropic/claude-opus-5.6","creator":"anthropic","type":"language","pricing":{"input":"3","output":"4"}},
		{"id":"openai/gpt-99","creator":"openai","type":"language","pricing":{"input":"1","output":"2"}}]`
	if err := p.take([]byte(listed), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.take([]byte("not a list"), time.Now()); err == nil {
		t.Fatal("took rubbish")
	}
	q := &priceKeeper{path: path}
	for _, k := range []*priceKeeper{p, q} {
		tab := k.current()
		if r, ok := tab.Lookup("claude-opus-5-6"); !ok || r.Input != 3 {
			t.Errorf("opus = %+v", r)
		}
		if _, ok := tab.Lookup("gpt-99"); !ok {
			t.Error("the new model is missing")
		}
		// Not listed anymore, but known: it keeps its price.
		if _, ok := tab.Lookup("claude-sonnet-5-6"); !ok {
			t.Error("a built-in price was lost")
		}
		if k.age() >= priceEvery {
			t.Error("still due")
		}
	}
}
