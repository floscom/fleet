package agy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/transcript"
)

// Lines of a transcript_full.jsonl agy 1.6.6 wrote, shortened.
const (
	inputLine    = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-30T20:41:03Z","content":"<USER_REQUEST>\nRead readme.txt and write a.txt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-30T21:41:03+01:00.\n</ADDITIONAL_METADATA>"}`
	callsLine    = `{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-30T20:48:01Z","model":"gemini-4-hydrogen-low","input_tokens":2345,"cache_read_tokens":19974,"output_tokens":102,"response_id":"r1","tool_calls":[{"name":"read_file","args":{"Path":"/w/readme.txt"}},{"name":"write_file","args":{"Content":"A","Overwrite":true,"Path":"/w/a.txt"}}]}`
	readLine     = `{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-30T20:48:01Z","content":"Created At: 2026-12-30T21:48:01+01:00\nCompleted At: 2026-12-30T21:48:02+01:00\nShowing lines 1-1 of 1\nhello"}`
	canceledLine = `{"step_index":10,"source":"MODEL","type":"GENERIC","status":"CANCELED","created_at":"2026-12-30T20:42:22Z","content":"Created At: 2026-12-30T21:42:22+01:00\nCompleted At: 2026-12-30T21:42:28+01:00\nStep was canceled"}`
	stoppedLine  = `{"step_index":12,"source":"MODEL","type":"PLANNER_RESPONSE","status":"CANCELED","created_at":"2026-12-30T20:42:36Z","content":"1\n2"}`
	messageLine  = `{"step_index":17,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-30T20:47:51Z","content":"The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-30T20:47:51Z sender=abc priority=MESSAGE_PRIORITY_HIGH content=OK, done.\n</SYSTEM_MESSAGE>"}`
	askLine      = `{"step_index":8,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"name":"ask_question","args":{"questions":[{"is_multi_select":false,"options":["cat","dog"],"question":"cat or dog?"}]}}]}`
	runLine      = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"name":"run_command","args":{"CommandLine":"touch x.txt","WaitMsBeforeAsync":5000}}]}`
)

func newAgy() *agy { return New("", nil).(*agy) }

func write(t *testing.T, path string, lines ...string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHandleHook(t *testing.T) {
	working := fleetv1.AgentState_AGENT_STATE_WORKING
	idle := fleetv1.AgentState_AGENT_STATE_IDLE
	input := fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT

	dir := t.TempDir()
	run := write(t, filepath.Join(dir, "run", fullName), inputLine, runLine)
	ask := write(t, filepath.Join(dir, "ask", fullName), inputLine, askLine)
	// agy reports the shortened transcript beside the full one.
	reported := func(full string) string { return filepath.Join(filepath.Dir(full), "transcript.jsonl") }

	for _, tc := range []struct {
		name   string
		status map[string]any
		state  fleetv1.AgentState
		detail string
	}{
		{"start", map[string]any{"agent_state": "idle"}, idle, ""},
		{"working", map[string]any{"agent_state": "working"}, working, ""},
		{"tool", map[string]any{"agent_state": "tool_use", "transcript_path": reported(run)}, working, ""},
		{"permission", map[string]any{"agent_state": "tool_use", "tool_confirmation_pending": true, "transcript_path": reported(run)},
			input, "Antigravity asks to run: touch x.txt"},
		{"question", map[string]any{"agent_state": "tool_use", "transcript_path": reported(ask)}, input, "Antigravity asks: cat or dog?"},
		{"question answered or skipped", map[string]any{"agent_state": "idle", "transcript_path": reported(ask)}, idle, ""},
		{"subagent runs", map[string]any{"agent_state": "idle", "subagents": []map[string]any{{"status": "running"}}}, working, ""},
		{"subagent done", map[string]any{"agent_state": "idle", "subagents": []map[string]any{{"status": "completed"}}}, idle, ""},
		{"subagent asks", map[string]any{"agent_state": "idle", "tool_confirmation_pending": true, "subagents": []map[string]any{{"status": "waiting"}}},
			input, "A subagent asks for permission; answer in its terminal"},
	} {
		if tc.status["transcript_path"] != nil {
			tc.status["conversation_id"] = "c1"
		}
		payload, _ := json.Marshal(tc.status)
		u, ok := newAgy().HandleHook(adapter.HookEvent{Event: statusEvent, Payload: payload})
		if !ok || u.State != tc.state || u.Detail != tc.detail {
			t.Errorf("%s: %v %q, ok=%v", tc.name, u.State, u.Detail, ok)
		}
		if p, _ := tc.status["transcript_path"].(string); p != "" {
			if u.SessionID != "c1" || filepath.Base(u.Transcript) != fullName {
				t.Errorf("%s: session %q transcript %q", tc.name, u.SessionID, u.Transcript)
			}
		} else if u.SessionID != "" || u.Transcript != "" {
			t.Errorf("%s: session %q transcript %q before a conversation", tc.name, u.SessionID, u.Transcript)
		}
	}
	for _, s := range []string{`{"agent_state":"authenticating"}`, `{"agent_state":"initializing"}`, `nonsense`} {
		if u, ok := newAgy().HandleHook(adapter.HookEvent{Event: statusEvent, Payload: []byte(s)}); ok {
			t.Errorf("%s: applied %v", s, u)
		}
	}
}

func TestPendingCall(t *testing.T) {
	dir := t.TempDir()
	p := write(t, filepath.Join(dir, fullName), inputLine, callsLine, readLine)
	if c, ok := pendingCall(p); !ok || c.Name != "write_file" {
		t.Errorf("after the first result: %v %v", c.Name, ok)
	}
	p = write(t, filepath.Join(dir, fullName), inputLine, callsLine, readLine, strings.Replace(readLine, `"step_index":4`, `"step_index":5`, 1))
	if c, ok := pendingCall(p); ok {
		t.Errorf("all done, pending %v", c.Name)
	}
}

func TestParseTranscript(t *testing.T) {
	a := newAgy()
	var got []transcript.Entry
	for _, l := range []string{inputLine, callsLine, readLine, canceledLine, stoppedLine, messageLine} {
		for _, e := range a.ParseTranscript([]byte(l)) {
			e.TimeMs = 0
			got = append(got, e)
		}
	}
	interrupted := transcript.Entry{Kind: transcript.Note, Text: transcript.Interrupted}
	want := []transcript.Entry{
		{Kind: transcript.User, Text: "Read readme.txt and write a.txt"},
		{Kind: transcript.Tool, ID: "4", Name: "read_file", Text: "/w/readme.txt", Detail: "{\n  \"Path\": \"/w/readme.txt\"\n}"},
		{Kind: transcript.Tool, ID: "5", Name: "write_file", Text: "/w/a.txt", Detail: "A", Files: []string{"/w/a.txt"}},
		{Kind: transcript.Result, ID: "4", Output: "Showing lines 1-1 of 1\nhello"},
		{Kind: transcript.Result, ID: "10", Output: "Step was canceled", Error: true},
		interrupted,
		{Kind: transcript.Assistant, Text: "1\n2"},
		interrupted,
		{Kind: transcript.Message, Name: "subagent", Output: "OK, done."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v", got)
	}
	// A path is not a slash command.
	for text, kind := range map[string]string{"/compact": transcript.Note, "/etc/hosts: what is in it?": transcript.User} {
		line, _ := json.Marshal(step{Type: typeInput, Content: "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>"})
		if e := a.ParseTranscript(line); len(e) != 1 || e[0].Kind != kind {
			t.Errorf("%q: %v", text, e)
		}
	}
}

func TestTokens(t *testing.T) {
	a := newAgy()
	u, ok := a.TokenLine([]byte(callsLine), &adapter.TokenScan{})
	want := adapter.Tokens{Input: 2345, CacheRead: 19974, Output: 102}
	if !ok || u.ID != "r1" || u.Model != "gemini-4-hydrogen-low" || u.Tokens != want {
		t.Errorf("%+v %v", u, ok)
	}

	brain := t.TempDir()
	log := func(id string) string { return filepath.Join(brain, id, ".system_generated", "logs", fullName) }
	spawn := func(child string) string {
		line, _ := json.Marshal(step{Source: "MODEL", Type: "GENERIC", Content: "Created At: x\nCreated the following subagent:\n{\n  \"conversationId\":  \"" + child + "\"\n}"})
		return string(line)
	}
	// Output that quotes a spawn names no subagent.
	quoted, _ := json.Marshal(step{Source: "MODEL", Type: "GENERIC", Content: `cat: Created the following subagent: "conversationId": "other"`})
	main := write(t, log("main"), inputLine, string(quoted))
	write(t, log("other"), inputLine)
	write(t, log("child"), inputLine, spawn("grandchild"))
	write(t, log("grandchild"), inputLine)
	if got := a.TokenFiles(main); !slices.Equal(got, []string{main}) {
		t.Errorf("before the spawn: %v", got)
	}
	f, err := os.OpenFile(main, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(spawn("child") + "\n")
	f.Close()
	for range 2 { // the second time from what was remembered
		if got := a.TokenFiles(main); !slices.Equal(got, []string{main, log("child"), log("grandchild")}) {
			t.Errorf("after the spawn: %v", got)
		}
	}
}

func TestModels(t *testing.T) {
	ms := parseModels([]byte("gemini-helium-high\tGemini Helium (High)\ngemini-helium-low\tGemini Helium (Low)\ngemini-4-hydrogen-xhigh\tGemini Hydrogen (XHigh)\n"))
	want := []adapter.Model{
		{ID: "gemini-helium", Label: "Gemini Helium", Efforts: []string{"low", "high"}},
		{ID: "gemini-4-hydrogen", Label: "Gemini Hydrogen", Efforts: []string{"xhigh"}},
	}
	if !reflect.DeepEqual(ms.Models, want) || len(ms.Efforts) != 3 {
		t.Errorf("%+v", ms)
	}
	// An effort can be picked before agy has listed its models.
	if ms := parseModels(nil); !ms.HasEffort("high") {
		t.Errorf("no default efforts: %+v", ms)
	}
	for _, tc := range []struct {
		model, effort string
		want          []string
	}{
		{"", "", nil},
		{"gemini-helium-low", "", []string{"--model", "gemini-helium-low"}},
		{"gemini-helium-low", "high", []string{"--model", "gemini-helium", "--effort", "high"}},
		{"", "low", []string{"--effort", "low"}},
	} {
		if got := modelArgs(tc.model, tc.effort); !slices.Equal(got, tc.want) {
			t.Errorf("%q %q: %v", tc.model, tc.effort, got)
		}
	}
}

func TestParseUsage(t *testing.T) {
	u, err := parseUsage([]byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.75,"reset_time":"2027-01-06T20:41:04Z"}]}]}}}`))
	if err != nil || len(u.Limits) != 1 || u.Limits[0].Label != "week" || u.Limits[0].Percent != 25 || u.Limits[0].ResetsAt.IsZero() {
		t.Errorf("%+v %v", u, err)
	}
	if _, err := parseUsage([]byte(`{"status":"ERROR","error":"not signed in"}`)); err == nil {
		t.Error("no error")
	}
}

func TestLaunch(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	a := New(bin, nil)
	req := adapter.LaunchRequest{AgentID: "a1", FleetBinary: "/usr/bin/fleet", Home: home, Cwd: "/r/sub", TrustDir: "/r",
		Prompt: "-x", Images: []string{"/up/1.png", "/up/2.png"}, Model: "gemini-helium", Effort: "low"}
	launch := func() ([]string, map[string]any) {
		spec, err := a.Launch(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		var s map[string]any
		if err := json.Unmarshal([]byte(spec.Argv[3]), &s); err != nil {
			t.Fatal(err)
		}
		return spec.Argv, s
	}
	argv, s := launch()
	want := []string{"--model", "gemini-helium", "--effort", "low", "--add-dir", "/up", "--prompt-interactive=-x @/up/1.png @/up/2.png"}
	if argv[0] != bin || argv[1] != "--no-server" || argv[2] != "--settings" || !slices.Equal(argv[4:], want) {
		t.Errorf("argv %q", argv)
	}
	if got := s["trustedWorkspaces"]; !reflect.DeepEqual(got, []any{"/r", "/r/sub"}) {
		t.Errorf("trusted %v", got)
	}
	sl := s["statusLine"].(map[string]any)
	if cmd := sl["command"].(string); !strings.HasPrefix(cmd, "/usr/bin/fleet hook --agent a1 --adapter agy Status >") || sl["stack_with_default"] != true {
		t.Errorf("status line %v", sl)
	}

	// The user's status line goes on running; an untrusted root names none.
	write(t, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), `{"statusLine":{"command":"~/my status.sh","padding":1}}`)
	req.TrustDir = ""
	_, s = launch()
	sl = s["statusLine"].(map[string]any)
	cmd := sl["command"].(string)
	if !strings.Contains(cmd, "Status >/dev/null") || !strings.HasSuffix(cmd, "| sh -c '~/my status.sh'") || sl["padding"] != 1.0 || sl["stack_with_default"] != nil {
		t.Errorf("status line %v", sl)
	}
	if s["trustedWorkspaces"] != nil {
		t.Errorf("trusted %v", s["trustedWorkspaces"])
	}
}

func TestScreens(t *testing.T) {
	a := newAgy()
	const trust = `Accessing workspace:

/home/user/project

Do you trust the contents of this project?

Antigravity CLI requires permission to read, edit, and execute files here.

> Yes, I trust this folder
  No, exit

  ↑/↓ Navigate · enter Confirm
`
	const permission = `> Run the shell command: touch a
● Ran (touch a) (ctrl+o to expand)
Command
────────────────────────
Requesting permission for:
   touch a
Run this command?
> 1. Yes, run command
  4. No, cancel
  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel                     Gemini Hydrogen · low · ⚑ 1 needs you · alt+[ agents
`
	const card = ` ┃ self: Sleep Runner needs approval for Bash
 ┃ ────────
 ┃ sleep 12
 ┃
 ┃ ctrl+k approve · alt+j manage
────────────────────────
>
────────────────────────
  ● Agent(self: Sleep Runner) · Gemini Hydrogen  Blocked · Bash · 3s
────────────────────────
? for shortcuts      Gemini Hydrogen · low · 1 subagent · /agents
`
	const idle = `> say ↑/↓ Navigate
  Do you trust the contents of this project? is what it asks
────────────────────────
>
────────────────────────
? for shortcuts
`
	const login = ` Welcome to the Antigravity CLI. You are currently not signed in.
 Select login method:
 > 1. Continue with Google
   2. Use enterprise SSO
   ↑/↓ Navigate · enter Select
`
	const code = ` Open the URL below in your browser:
 ──────────────────────────
https://accounts.google.com/o/oauth2/auth?access_type=offline&
client_id=abc&state=xyz
 ──────────────────────────
 After authenticating, copy the code displayed in the browser and paste it below:
 authorization code...
  shift+up/down Navigate
`
	if _, ok := a.DetectPrompt(trust); !ok {
		t.Error("trust dialog not seen")
	}
	if _, ok := a.DetectPrompt(idle); ok {
		t.Error("trust dialog in the conversation")
	}
	for name, s := range map[string]string{"trust": trust, "permission": permission, "card": card, "login": login} {
		if !a.DialogOpen(s) {
			t.Errorf("%s: no dialog", name)
		}
	}
	if a.DialogOpen(idle) {
		t.Error("a dialog at the prompt")
	}
	if l, ok := a.DetectLogin(login); !ok || l.URL != "" || l.Paste {
		t.Errorf("login %+v %v", l, ok)
	}
	l, ok := a.DetectLogin(code)
	if !ok || !l.Paste || l.URL != "https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=abc&state=xyz" {
		t.Errorf("code %+v %v", l, ok)
	}
	if _, ok := a.DetectLogin(idle); ok {
		t.Error("a sign-in at the prompt")
	}
}
