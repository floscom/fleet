package claude

import (
	"encoding/json"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
)

func TestPermission(t *testing.T) {
	c := New("", nil).(adapter.Permitter)
	ev := func(payload string) adapter.HookEvent {
		return adapter.HookEvent{Event: "PermissionRequest", Payload: []byte(payload)}
	}
	for _, tc := range []struct {
		name, payload string
		want          *fleetv1.PermissionRequest
	}{{
		name: "bash",
		payload: `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"rm -rf node_modules","description":"Remove node_modules\ndirectory"},` +
			`"permission_suggestions":[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"rm -rf node_modules:*"}],"behavior":"allow","destination":"localSettings"}]}`,
		want: &fleetv1.PermissionRequest{Tool: "Bash", Summary: "Bash: rm -rf node_modules", Body: "rm -rf node_modules", BodyKind: "command",
			Description: "Remove node_modules directory",
			Always:      []string{"Bash commands that start with “rm -rf node_modules”, in this project (.claude/settings.local.json)"}},
	}, {
		name: "edit",
		payload: `{"tool_name":"Edit","tool_input":{"file_path":"/w/a.go","old_string":"a\nb\nc\n","new_string":"a\nB\nc\n"},` +
			`"permission_suggestions":[{"type":"setMode","mode":"acceptEdits","destination":"session"}],"agent_id":"sub"}`,
		want: &fleetv1.PermissionRequest{Tool: "Edit", Summary: "Edit: /w/a.go", Target: "/w/a.go", Body: " a\n-b\n+B\n c", BodyKind: "diff",
			Always: []string{"Accept every file edit without asking, for this session"}},
	}, {
		name:    "write",
		payload: `{"tool_name":"Write","tool_input":{"file_path":"/w/new.txt","content":"hello\n"}}`,
		want:    &fleetv1.PermissionRequest{Tool: "Write", Summary: "Write: /w/new.txt", Target: "/w/new.txt", Body: "hello\n", BodyKind: "text"},
	}, {
		name: "fetch",
		payload: `{"tool_name":"WebFetch","tool_input":{"url":"https://example.com/x","prompt":"Summarize it"},` +
			`"permission_suggestions":[{"type":"addRules","rules":[{"toolName":"WebFetch","ruleContent":"domain:example.com"}],"behavior":"allow","destination":"userSettings"}]}`,
		want: &fleetv1.PermissionRequest{Tool: "WebFetch", Summary: "WebFetch: https://example.com/x", Target: "https://example.com/x", Body: "Summarize it", BodyKind: "text",
			Always: []string{"fetching pages from example.com, in all your projects (~/.claude/settings.json)"}},
	}, {
		name: "mcp",
		payload: `{"tool_name":"mcp__github__create_issue","tool_input":{"repo":"o/r","title":"Bug"},` +
			`"permission_suggestions":[{"type":"addRules","rules":[{"toolName":"mcp__github__create_issue"}],"behavior":"allow","destination":"localSettings"},{"type":"weird"}]}`,
		want: &fleetv1.PermissionRequest{Tool: "mcp__github__create_issue", Summary: "mcp__github__create_issue", Body: "{\n  \"repo\": \"o/r\",\n  \"title\": \"Bug\"\n}", BodyKind: "json",
			Always: []string{"every call of mcp__github__create_issue, in this project (.claude/settings.local.json)", `{"type":"weird"}`}},
	}, {
		name:    "read outside the folder",
		payload: `{"tool_name":"Read","tool_input":{"file_path":"/etc/hosts"},"permission_suggestions":[{"type":"addDirectories","directories":["/etc"],"destination":"session"}]}`,
		want:    &fleetv1.PermissionRequest{Tool: "Read", Summary: "Read: /etc/hosts", Target: "/etc/hosts", Always: []string{"Access to files in /etc, for this session"}},
	}} {
		got, ok := c.Permission(ev(tc.payload))
		if !ok || got.String() != tc.want.String() {
			t.Errorf("%s:\n got %v\nwant %v", tc.name, got, tc.want)
		}
	}

	// Questions are asked, not permitted; other events ask nothing.
	for _, other := range []adapter.HookEvent{
		ev(`{"tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Q?"}]}}`),
		ev(`{"tool_input":{"command":"ls"}}`),
		{Event: "PreToolUse", Payload: []byte(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`)},
	} {
		if _, ok := c.Permission(other); ok {
			t.Errorf("Permission(%s %s) ok", other.Event, other.Payload)
		}
	}

	// A long body is cut.
	long, _ := json.Marshal(map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": "/f", "content": strings.Repeat("é", maxBody)}})
	if r, _ := c.Permission(ev(string(long))); len(r.Body) > maxBody || !strings.HasSuffix(r.Body, "(cut)") {
		t.Errorf("long body: %d bytes", len(r.Body))
	}
}

func TestPermitOutput(t *testing.T) {
	c := New("", nil).(adapter.Permitter)
	sugg := `[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"npm test:*"}],"behavior":"allow","destination":"localSettings"}]`
	bash := adapter.HookEvent{Event: "PermissionRequest", Payload: []byte(`{"tool_name":"Bash","tool_input":{"command":"npm test"},"permission_suggestions":` + sugg + `}`)}
	plan := adapter.HookEvent{Event: "PermissionRequest", Payload: []byte(`{"tool_name":"ExitPlanMode","tool_input":{"plan":"1. do it"}}`)}
	for _, tc := range []struct {
		name string
		ev   adapter.HookEvent
		d    adapter.Decision
		want string
	}{
		{"allow", bash, adapter.Decision{Allow: true}, `{"behavior":"allow"}`},
		{"allow always", bash, adapter.Decision{Allow: true, Always: true}, `{"behavior":"allow","updatedPermissions":` + sugg + `}`},
		{"deny", bash, adapter.Decision{}, `{"behavior":"deny","message":"The user denied this tool call."}`},
		{"deny with a message", bash, adapter.Decision{Message: " run the unit tests only "},
			`{"behavior":"deny","message":"The user denied this tool call and wrote:\n\nrun the unit tests only"}`},
		// ExitPlanMode wants its input back.
		{"plan", plan, adapter.Decision{Allow: true}, `{"behavior":"allow","updatedInput":{"plan":"1. do it"}}`},
	} {
		out, err := c.PermitOutput(tc.ev, tc.d)
		want := `{"hookSpecificOutput":{"decision":` + tc.want + `,"hookEventName":"PermissionRequest"}}`
		if err != nil || string(out) != want {
			t.Errorf("%s:\n got %s %v\nwant %s", tc.name, out, err, want)
		}
	}
}
