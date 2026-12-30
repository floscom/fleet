package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/pricing"
)

// tokenAdapter counts lines "use <id> <model> <time ms> <input> <cache read>
// <output>"; a session's subagents are the files <transcript>.sub*.
type tokenAdapter struct {
	testAdapter
	dir string
}

func (tokenAdapter) ID() string                    { return "tokens" }
func (a tokenAdapter) TranscriptDir(string) string { return a.dir }
func (tokenAdapter) TokenFiles(path string) []string {
	subs, _ := filepath.Glob(path + ".sub*")
	return append([]string{path}, subs...)
}

func (tokenAdapter) TokenLine(line []byte, _ *adapter.TokenScan) (adapter.TokenUse, bool) {
	f := strings.Fields(string(line))
	if len(f) != 7 || f[0] != "use" {
		return adapter.TokenUse{}, false
	}
	n := func(i int) int64 { v, _ := strconv.ParseInt(f[i], 10, 64); return v }
	return adapter.TokenUse{ID: strings.Trim(f[1], "-"), Model: f[2], TimeMs: n(3),
		Tokens: adapter.Tokens{Input: n(4), CacheRead: n(5), Output: n(6)}}, true
}

// tokenEnv is a manager with no daemon around it.
type tokenEnv struct {
	*testing.T
	m    *manager
	dir  string
	file string // the ledger's
}

func newTokenEnv(t *testing.T) *tokenEnv {
	e := &tokenEnv{T: t, dir: t.TempDir(), file: filepath.Join(t.TempDir(), "tokens.json")}
	e.restart()
	return e
}

// restart is a daemon that starts over with the same agents and ledger.
func (e *tokenEnv) restart() {
	d := &daemon{tokens: tokenLedger{path: e.file}}
	d.opts.Adapters = adapter.NewRegistry(tokenAdapter{dir: e.dir})
	agents := map[string]*agentRec{}
	if e.m != nil {
		agents = e.m.agents
	}
	e.m = &manager{d: d, agents: agents}
}

func (e *tokenEnv) agent(id, transcript string, live bool) *agentRec {
	a := &agentRec{ID: id, Name: "claude-" + id, Adapter: "tokens", Path: "/src/" + id, Transcript: filepath.Join(e.dir, transcript),
		State: fleetv1.AgentState_AGENT_STATE_EXITED, CreatedAtMs: int64(len(e.m.agents) + 1)}
	if live {
		a.State = fleetv1.AgentState_AGENT_STATE_IDLE
	}
	e.m.agents[id] = a
	return a
}

func (e *tokenEnv) write(name string, lines ...string) {
	e.Helper()
	f, err := os.OpenFile(filepath.Join(e.dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		e.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		e.Fatal(err)
	}
}

func (e *tokenEnv) count() { e.m.countTokens(context.Background(), tokenScanMax) }

func (e *tokenEnv) want(id string, input, cached, output int64) {
	e.Helper()
	got, _, _ := e.m.agentTokens(id)
	if want := (adapter.Tokens{Input: input, CacheRead: cached, Output: output}); got != want {
		e.Fatalf("agent %s used %+v, want %+v", id, got, want)
	}
}

func use(id, model string, at time.Time, input, cached, output int) string {
	return strings.Join([]string{"use", id, model, strconv.FormatInt(at.UnixMilli(), 10),
		strconv.Itoa(input), strconv.Itoa(cached), strconv.Itoa(output)}, " ")
}

func TestCountTokens(t *testing.T) {
	e := newTokenEnv(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	e.agent("a", "a.jsonl", true)
	// A reply repeated on a second line, and again in a subagent's file,
	// counts once.
	e.write("a.jsonl", "a prompt", use("m1", "big", now, 10, 100, 5), use("m1", "big", now, 10, 100, 5))
	e.write("a.jsonl.sub1", use("m1", "big", now, 10, 100, 5), use("s1", "small", now, 1, 2, 3))
	e.count()
	e.want("a", 11, 102, 8)

	// Only what was added is read, and a line without its end waits.
	e.write("a.jsonl", use("m2", "big", now, 20, 200, 7))
	f, _ := os.OpenFile(filepath.Join(e.dir, "a.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("use m3 big 1 1000 1000")
	e.count()
	e.want("a", 31, 302, 15)
	f.WriteString(" 1000\n")
	f.Close()
	e.count()
	e.want("a", 1031, 1302, 1015)
}

// TestTokensRestart: the ledger is kept, and a session that went on
// meanwhile is not counted twice.
func TestTokensRestart(t *testing.T) {
	e := newTokenEnv(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	e.agent("a", "a.jsonl", true)
	e.agent("b", "b.jsonl", false)
	e.write("a.jsonl", use("m1", "big", now, 10, 0, 5))
	e.write("b.jsonl", use("m1", "big", now, 1, 0, 1), use("m2", "big", now, 1, 0, 1))
	e.count()
	if err := e.m.d.tokens.save(true); err != nil {
		t.Fatal(err)
	}

	e.restart()
	e.want("a", 10, 0, 5)
	e.write("a.jsonl", use("m2", "big", now, 10, 0, 5))
	// The CLI cleaned b's transcript up: its counts stay.
	if err := os.WriteFile(filepath.Join(e.dir, "b.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.count()
	e.want("a", 20, 0, 10)
	e.want("b", 2, 0, 2)
	if len(e.m.d.tokens.scans) != 1 || !e.m.d.tokens.settled["b"] {
		t.Fatalf("scans %v, settled %v: want only the live session followed", e.m.d.tokens.scans, e.m.d.tokens.settled)
	}
}

// TestTokensBudget: a session read over several rounds shows once it is
// read to its end.
func TestTokensBudget(t *testing.T) {
	e := newTokenEnv(t)
	now := time.Now()
	e.agent("a", "a.jsonl", false)
	pad := strings.Repeat("x", 1<<20)
	for i := range 9 {
		e.write("a.jsonl", use("m"+strconv.Itoa(i), "big", now, 1, 0, 1), pad)
	}
	rounds := 0
	for ; rounds < 10; rounds++ {
		e.m.countTokens(context.Background(), 1)
		if !e.m.tokenReport(7, now).Counting {
			break
		}
		e.want("a", 0, 0, 0)
	}
	if rounds == 0 || rounds == 10 {
		t.Fatalf("done after %d rounds", rounds)
	}
	e.want("a", 9, 0, 9)
}

func TestTokenReport(t *testing.T) {
	e := newTokenEnv(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	yesterday, old := now.AddDate(0, 0, -1), now.AddDate(0, 0, -20)
	// b resumed a's session; c was deleted.
	e.agent("a", "s1.jsonl", false)
	e.agent("b", "s1.jsonl", true)
	e.agent("c", "s2.jsonl", false).Title = "Old work"
	e.write("s1.jsonl", use("m1", "big", old, 1000, 0, 0), use("m2", "big", yesterday, 10, 50, 1), use("m3", "small", now, 100, 0, 2))
	e.write("s2.jsonl", use("m1", "big", now, 5, 0, 5))
	e.count()
	delete(e.m.agents, "c")
	e.count()

	e.want("a", 1110, 50, 3) // each agent of a session has all of it
	e.want("b", 1110, 50, 3)
	r := e.m.tokenReport(7, now)
	if r.Today != "2026-12-29" || len(r.ByDay) != 2 || r.ByDay[0].Day != "2026-12-28" ||
		r.ByDay[0].Tokens != (adapter.Tokens{Input: 10, CacheRead: 50, Output: 1}) || r.ByDay[1].Tokens != (adapter.Tokens{Input: 105, Output: 7}) {
		t.Fatalf("days %+v", r.ByDay)
	}
	if len(r.ByModel) != 2 || r.ByModel[0].Model != "small" || r.ByModel[0].Adapter != "tokens" || r.ByModel[1].Tokens.New() != 21 {
		t.Fatalf("models %+v", r.ByModel)
	}
	// The sum counts the resumed session once, as its newest agent's.
	if r.SessionCount != 2 || r.Sessions[0].Agent != "b" || r.Sessions[0].Model != "small" || r.Sessions[0].Tokens.New() != 113 || r.Sessions[0].Gone {
		t.Fatalf("sessions %+v", r.Sessions)
	}
	if s := r.Sessions[1]; s.Agent != "c" || !s.Gone || s.Title != "Old work" || s.Path != "/src/c" {
		t.Fatalf("the deleted one %+v", s)
	}
	if r := e.m.tokenReport(1, now); len(r.ByDay) != 1 || r.Sessions[0].Tokens.New() != 102 {
		t.Fatalf("today %+v", r)
	}
	if r := e.m.tokenReport(0, now); len(r.ByDay) != 3 || r.Sessions[0].Tokens.New() != 1113 {
		t.Fatalf("ever %+v", r)
	}
}

// TestTokenCosts: the report says what the tokens are worth, and names the
// models it has no price for.
func TestTokenCosts(t *testing.T) {
	e := newTokenEnv(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	e.m.d.prices.read = pricing.Table{AtMs: 1 << 60, Models: map[string]pricing.Rates{
		"anthropic/claude-x-1": {Input: 1, CacheRead: 2, Output: 10},
	}}
	e.agent("a", "a.jsonl", true)
	e.write("a.jsonl", use("m1", "claude-x-1", now, 1, 2, 3), use("m2", "mystery", now, 100, 0, 0),
		use("m3", "claude-x-1", now.AddDate(0, 0, -1), 4, 0, 0))
	e.count()

	r := e.m.tokenReport(7, now)
	if want := (pricing.Cost{Input: 5, CacheRead: 4, Output: 30}); r.Cost != want {
		t.Fatalf("cost %+v, want %+v", r.Cost, want)
	}
	if len(r.ByDay) != 2 || r.ByDay[0].Cost != 4 || r.ByDay[1].Cost != 35 || r.Sessions[0].Cost != 39 {
		t.Fatalf("days %+v, sessions %+v", r.ByDay, r.Sessions)
	}
	for _, m := range r.ByModel {
		if want := map[string]float64{"claude-x-1": 39, "mystery": 0}[m.Model]; m.Cost != want {
			t.Errorf("%s costs %v, want %v", m.Model, m.Cost, want)
		}
	}
	if !slices.Equal(r.Unpriced, []string{"mystery"}) || r.PricesAtMs != 1<<60 {
		t.Fatalf("unpriced %v at %d", r.Unpriced, r.PricesAtMs)
	}
	if _, cost, _ := e.m.agentTokens("a"); cost != 39 {
		t.Fatalf("the agent's tokens are worth %v", cost)
	}
}

// TestTokensRecount: a session counted before more was read from its
// transcript is counted anew, though it did not change.
func TestTokensRecount(t *testing.T) {
	e := newTokenEnv(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	e.agent("a", "a.jsonl", false)
	e.write("a.jsonl", use("m1", "big", now, 10, 0, 5))
	e.count()
	s := e.m.d.tokens.sessions[filepath.Join(e.dir, "a.jsonl")]
	// As a ledger of before: no version, and other counts.
	s.V, s.Days = 0, dayTokens{"2026-12-29": {"big": {Input: 1}}}
	e.m.d.tokens.dirty = true
	if err := e.m.d.tokens.save(true); err != nil {
		t.Fatal(err)
	}
	e.restart()
	e.count()
	e.want("a", 10, 0, 5)
}
