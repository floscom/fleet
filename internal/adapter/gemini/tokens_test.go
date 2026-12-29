package gemini

import (
	"testing"

	"fleet/internal/adapter"
)

func TestTokenLine(t *testing.T) {
	g := &gemini{}
	u, ok := g.TokenLine([]byte(`{"id":"r1","timestamp":"2026-08-03T15:44:54.459Z","type":"gemini","content":"hi","model":"gemini-3-pro","tokens":{"input":13960,"output":158,"cached":8152,"thoughts":245,"tool":10,"total":14373}}`), nil)
	want := adapter.TokenUse{ID: "r1", Model: "gemini-3-pro", TimeMs: 1785771894459,
		Tokens: adapter.Tokens{Input: 5818, CacheRead: 8152, Output: 403}}
	if !ok || u != want {
		t.Fatalf("got %+v %v, want %+v", u, ok, want)
	}
	if u, ok := g.TokenLine([]byte(`{"id":"u1","type":"user","content":"what are \"tokens\"?"}`), nil); ok {
		t.Fatalf("a prompt counts %+v", u)
	}
}
