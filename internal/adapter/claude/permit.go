package claude

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
)

// maxBody bounds PermissionRequest.Body: it travels with the agent to
// every dashboard.
const maxBody = 8 << 10

var _ adapter.Permitter = (*claude)(nil)

// permitPayload is what a PermissionRequest hook reads of its payload:
//
//	{"tool_name": "Bash", "tool_input": {"command": "npm test", ...},
//	 "permission_suggestions": [{"type": "addRules", "rules": [{"toolName":
//	 "Bash", "ruleContent": "npm test:*"}], "behavior": "allow",
//	 "destination": "localSettings"}], "agent_id": "..."}
//
// The suggestions are what the dialog's "Yes, and don't ask again" adds;
// the hook's decision can apply them as they are (updatedPermissions).
type permitPayload struct {
	ToolName    string            `json:"tool_name"`
	ToolInput   json.RawMessage   `json:"tool_input"`
	Suggestions []json.RawMessage `json:"permission_suggestions"`
}

// Permission returns the tool call a PermissionRequest asks to be allowed
// (adapter.Permitter). AskUserQuestion asks questions instead (Questions).
func (c *claude) Permission(ev adapter.HookEvent) (*fleetv1.PermissionRequest, bool) {
	if ev.Event != "PermissionRequest" {
		return nil, false
	}
	var p payload
	var pp permitPayload
	if json.Unmarshal(ev.Payload, &p) != nil || json.Unmarshal(ev.Payload, &pp) != nil ||
		p.ToolName == "" || p.ToolName == "AskUserQuestion" {
		return nil, false
	}
	var in map[string]any
	_ = json.Unmarshal(p.ToolInput, &in)
	r := &fleetv1.PermissionRequest{Tool: p.ToolName, Summary: callSummary(p)}
	str := func(k string) string {
		s, _ := in[k].(string)
		return s
	}
	for _, k := range []string{"file_path", "notebook_path", "path", "url"} {
		if r.Target = str(k); r.Target != "" {
			break
		}
	}
	r.Description = oneLine(str("description"))
	switch {
	case str("command") != "":
		r.Body, r.BodyKind = str("command"), "command"
	case in["old_string"] != nil || in["new_string"] != nil:
		r.Body, r.BodyKind = lineDiff(str("old_string"), str("new_string")), "diff"
	case in["edits"] != nil:
		r.Body, r.BodyKind = editsDiff(in["edits"]), "diff"
	case str("content") != "":
		r.Body, r.BodyKind = str("content"), "text"
	case str("new_source") != "":
		r.Body, r.BodyKind = str("new_source"), "text"
	case str("plan") != "":
		r.Body, r.BodyKind = str("plan"), "text"
	case str("url") != "":
		r.Body, r.BodyKind = str("prompt"), "text"
	case str("query") != "":
		r.Body, r.BodyKind = str("query"), "text"
	case len(in) > 0 && !(len(in) == 1 && r.Target != ""):
		b, _ := json.MarshalIndent(in, "", "  ")
		r.Body, r.BodyKind = string(b), "json"
	}
	if r.Body == "" {
		r.BodyKind = ""
	}
	r.Body = cut(r.Body, maxBody)
	for _, s := range pp.Suggestions {
		if t := suggestionText(s); t != "" {
			r.Always = append(r.Always, t)
		}
	}
	return r, true
}

// PermitOutput answers a PermissionRequest hook with d. Allowed always, the
// call's permission suggestions are applied as they are, as the dialog's
// "Yes, and don't ask again" does; ExitPlanMode takes its input back, as
// Claude Code wants for it. A denial tells Claude why.
func (c *claude) PermitOutput(ev adapter.HookEvent, d adapter.Decision) ([]byte, error) {
	var p permitPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return nil, err
	}
	decision := map[string]any{}
	if d.Allow {
		decision["behavior"] = "allow"
		if d.Always && len(p.Suggestions) > 0 {
			decision["updatedPermissions"] = p.Suggestions
		}
		if p.ToolName == "ExitPlanMode" && len(p.ToolInput) > 0 {
			decision["updatedInput"] = p.ToolInput
		}
	} else {
		msg := "The user denied this tool call."
		if m := strings.TrimSpace(d.Message); m != "" {
			msg = "The user denied this tool call and wrote:\n\n" + m
		}
		decision["behavior"] = "deny"
		decision["message"] = msg
	}
	return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PermissionRequest",
		"decision":      decision,
	}})
}

// suggestion is one permission update entry of permission_suggestions.
type suggestion struct {
	Type  string `json:"type"`
	Rules []struct {
		ToolName    string `json:"toolName"`
		RuleContent string `json:"ruleContent"`
	} `json:"rules"`
	Behavior    string   `json:"behavior"`
	Mode        string   `json:"mode"`
	Directories []string `json:"directories"`
	Destination string   `json:"destination"`
}

// suggestionText says in plain words what applying a permission
// suggestion allows, e.g. "Bash commands that start with “npm test”, in
// this project (.claude/settings.local.json)". Entries it has no words for are shown as they are: whoever
// allows always must see all it does.
func suggestionText(raw json.RawMessage) string {
	var s suggestion
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	where := map[string]string{
		"session":         "for this session",
		"cliArg":          "for this session",
		"localSettings":   "in this project (.claude/settings.local.json)",
		"projectSettings": "in this project, for everyone (.claude/settings.json)",
		"userSettings":    "in all your projects (~/.claude/settings.json)",
	}[s.Destination]
	if where == "" && s.Destination != "" {
		where = "in " + s.Destination
	}
	join := func(what string) string {
		if where == "" {
			return what
		}
		return what + ", " + where
	}
	switch {
	case s.Type == "addRules" && s.Behavior == "allow" && len(s.Rules) > 0:
		var parts []string
		for _, r := range s.Rules {
			parts = append(parts, ruleText(r.ToolName, r.RuleContent))
		}
		return join(strings.Join(parts, "; "))
	case s.Type == "setMode" && s.Mode != "":
		what := map[string]string{
			"acceptEdits":       "Accept every file edit without asking",
			"bypassPermissions": "Skip every permission check",
			"dontAsk":           "Deny whatever is not allowed already, without asking",
			"plan":              "Switch to plan mode",
			"auto":              "Let Claude decide what to allow",
			"default":           "Ask for permission as usual",
		}[s.Mode]
		if what == "" {
			what = "Switch to the " + s.Mode + " permission mode"
		}
		return join(what)
	case s.Type == "addDirectories" && len(s.Directories) > 0:
		return join("Access to files in " + strings.Join(s.Directories, ", "))
	}
	return oneLine(string(raw))
}

// ruleText says what a permission rule Tool(content) matches.
func ruleText(tool, content string) string {
	switch {
	case content == "":
		if strings.HasPrefix(tool, "mcp__") {
			return "every call of " + tool
		}
		return "every " + tool + " call"
	case tool == "Bash" && strings.HasSuffix(content, ":*"):
		return "Bash commands that start with “" + strings.TrimSuffix(content, ":*") + "”"
	case tool == "Bash" && !strings.ContainsAny(content, "*?"):
		return "the Bash command “" + content + "”"
	case tool == "WebFetch" && strings.HasPrefix(content, "domain:"):
		return "fetching pages from " + strings.TrimPrefix(content, "domain:")
	}
	return tool + "(" + content + ")"
}

// lineDiff shows the change from old to new as lines that start with "-"
// (removed), "+" (added) or " " (the same lines around them).
func lineDiff(old, new string) string {
	a, b := splitLines(old), splitLines(new)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	var out []string
	for _, l := range a[:pre] {
		out = append(out, " "+l)
	}
	for _, l := range a[pre : len(a)-suf] {
		out = append(out, "-"+l)
	}
	for _, l := range b[pre : len(b)-suf] {
		out = append(out, "+"+l)
	}
	for _, l := range a[len(a)-suf:] {
		out = append(out, " "+l)
	}
	return strings.Join(out, "\n")
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// editsDiff is lineDiff for each edit of a MultiEdit call.
func editsDiff(v any) string {
	edits, _ := v.([]any)
	var out []string
	for _, e := range edits {
		m, _ := e.(map[string]any)
		old, _ := m["old_string"].(string)
		new, _ := m["new_string"].(string)
		out = append(out, lineDiff(old, new))
	}
	return strings.Join(out, "\n …\n")
}

// cut shortens s to at most n bytes on a rune boundary, saying so.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const more = "\n… (cut)"
	i := n - len(more)
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + more
}

// oneLine joins s's lines and cuts it to a line's length.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = cut(s, 300)
		s = strings.TrimSuffix(s, "\n… (cut)") + "…"
	}
	return s
}
