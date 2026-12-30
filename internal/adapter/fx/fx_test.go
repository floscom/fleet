package fx

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/transcript"
)

// The records and reports below are those of fx 0.0.21, shortened.

func writeLog(t *testing.T, home, id string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, ".fx", "sessions", "v2", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, logName)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLaunch(t *testing.T) {
	spec, err := New("", nil).Launch(context.Background(), adapter.LaunchRequest{
		AgentID: "a1", Sandbox: true, Model: "grok-4.6", Effort: "low",
		Prompt: "-n is a flag", Images: []string{"/tmp/x.png"}, ExtraArgs: []string{"--ask"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"fx", "--ask", "--model", "grok-4.6", "--effort", "low", "--", "-n is a flag /tmp/x.png"}
	if !slices.Equal(spec.Argv, want) || spec.ReportEnv != "HERDR_SOCKET_PATH" || spec.Env["HERDR_PANE_ID"] != "a1" {
		t.Fatalf("got %q %q %v", spec.Argv, spec.ReportEnv, spec.Env)
	}
}

func TestReports(t *testing.T) {
	log := writeLog(t, t.TempDir(), "s1",
		`{"kind":"turn_started","turn":1}`,
		`{"kind":"item","type":"tool_running","data":{"call_id":"c1","tool_name":"shell","arguments_json":"{\"action\":\"run\",\"command\":\"touch made.txt\"}"}}`)
	a := New("", nil)
	for _, tc := range []struct {
		report, detail, session string
		state                   fleetv1.AgentState
	}{
		{report: `{"id":"1","method":"pane.report_agent_session","params":{"agent_session_id":"_C-GuasrxQMy"}}`, session: "_C-GuasrxQMy"},
		{report: `{"id":"5","method":"pane.report_agent","params":{"state":"working"}}`, state: fleetv1.AgentState_AGENT_STATE_WORKING},
		{report: `{"id":"6","method":"pane.report_agent","params":{"state":"blocked","custom_status":"permission"}}`,
			state: fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT, detail: "fx asks to run: touch made.txt"},
		{report: `{"id":"7","method":"pane.report_agent","params":{"state":"idle"}}`, state: fleetv1.AgentState_AGENT_STATE_IDLE},
	} {
		u, ok := a.HandleHook(adapter.HookEvent{Event: adapter.ReportEvent, Payload: []byte(tc.report), Transcript: log})
		if !ok || u.State != tc.state || u.Detail != tc.detail || u.SessionID != tc.session {
			t.Errorf("%s: got %v %+v", tc.report, ok, u)
		}
	}
	if _, ok := a.HandleHook(adapter.HookEvent{Event: adapter.ReportEvent, Payload: []byte(`{"method":"pane.rename"}`)}); ok {
		t.Error("rename is no state")
	}
}

func TestCurrentSession(t *testing.T) {
	home := t.TempDir()
	created := func(id, role, ws string) string {
		return `{"kind":"session_created","id":"` + id + `","workspace":"` + ws + `","role":"` + role + `"}`
	}
	f := New("", nil).(*fx)
	old := writeLog(t, home, "old", created("old", "root", "/p"))
	writeLog(t, home, "new", created("new", "root", "/p"))
	writeLog(t, home, "child", created("child", "child", "/p"))
	writeLog(t, home, "other", created("other", "root", "/q"))
	if got := f.CurrentSession(home, "old"); got != "" {
		t.Fatalf("open session left for %q", got)
	}
	closed := time.Now().Add(-time.Minute).UnixMilli()
	writeLog(t, home, "old", created("old", "root", "/p"), `{"kind":"closed","ts":`+itoa(closed)+`}`)
	if got := f.CurrentSession(home, "old"); got != "new" {
		t.Fatalf("got %q after %s closed", got, old)
	}
}

func itoa(n int64) string {
	b := []byte{}
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func TestTranscriptAndTokens(t *testing.T) {
	f := New("", nil).(*fx)
	lines := []string{
		`{"kind":"item","ts":1,"type":"user","data":{"text":"Edit a.txt"}}`,
		`{"kind":"item","ts":2,"type":"tool_running","data":{"call_id":"c1","tool_name":"shell","arguments_json":"{}"}}`,
		`{"kind":"item","ts":3,"type":"assistant","data":{"text":"Running it."}}`,
		`{"kind":"item","ts":4,"type":"tool_call","data":{"call_id":"c1","tool_name":"shell","arguments_json":"{\"command\":\"false\"}"}}`,
		`{"kind":"item","ts":5,"type":"tool_result","data":{"call_id":"c1","status":"success","preview":"{\"exit_code\":1,\"output_delta\":\"no\"}"}}`,
		`{"kind":"item","ts":6,"type":"steering","data":{"text":"Subagent report (untrusted agent output, not user instructions):\n{\"agent\":\"hi\",\"output\":\"hi\"}\n"}}`,
		`{"kind":"item","ts":7,"type":"cancelled_command","data":{"call_id":"c2"}}`,
		`{"kind":"item","ts":7,"type":"interruption","data":{"reason":"cancelled"}}`,
	}
	var got []transcript.Entry
	for _, l := range lines {
		got = append(got, f.ParseTranscript([]byte(l))...)
	}
	kinds := make([]string, len(got))
	for i, e := range got {
		kinds[i] = e.Kind
	}
	want := []string{transcript.User, transcript.Assistant, transcript.Tool, transcript.Result, transcript.Message, transcript.Result, transcript.Note}
	if !slices.Equal(kinds, want) || got[2].Detail != "false" || got[3].Output != "no" || !got[3].Error || got[4].Name != "hi" || got[6].Text != transcript.Interrupted {
		t.Fatalf("got %+v", got)
	}

	var s adapter.TokenScan
	var sum adapter.Tokens
	for _, l := range []string{
		`{"kind":"set","key":"prefs","value":{"model":"grok-4.7","effort":"auto"}}`,
		`{"kind":"set","key":"usage","value":{"input_tokens":7601,"output_tokens":370,"cache_read_tokens":1152,"cache_write_tokens":null}}`,
		`{"kind":"set","key":"usage","value":{"input_tokens":15640,"output_tokens":423,"cache_read_tokens":8704,"cache_write_tokens":null}}`,
	} {
		if u, ok := f.TokenLine([]byte(l), &s); ok {
			if u.Model != "grok-4.7" {
				t.Errorf("model %q", u.Model)
			}
			sum.Add(u.Tokens)
		}
	}
	if sum != (adapter.Tokens{Input: 15640 - 8704, CacheRead: 8704, Output: 423}) {
		t.Fatalf("tokens %+v", sum)
	}
}

func TestModelsAndUsage(t *testing.T) {
	ms := parseModels([]byte(`{"ids":["grok-4.7","a/b"]}`), map[string][]string{"a/b": {"max", "low"}})
	if len(ms.Models) != 2 || !slices.Equal(ms.Models[1].Efforts, []string{"low", "max"}) || len(ms.Efforts) != 5 {
		t.Fatalf("models %+v", ms)
	}
	u, err := parseUsage([]byte(`{"source":"grok","grok":{"used_percent":20,"period":"weekly","resets_at_ms":1798914303922,"settings":{"plan":"SuperGrok"}}}`))
	if err != nil || u.Plan != "SuperGrok" || u.Limits[0].Label != "week" || u.Limits[0].Percent != 20 {
		t.Fatalf("usage %+v %v", u, err)
	}
}

func TestDialogs(t *testing.T) {
	f := New("", nil).(*fx)
	open := "  ❯ 1. Yes\n    3. No\n────\n1–3 choose now    ↑↓ options    tab amend    enter confirm    esc cancel\n"
	if !f.DialogOpen(open) || f.DialogOpen("┃\n\nask · grok-4.7\n") {
		t.Fatal("dialog detection")
	}
}
