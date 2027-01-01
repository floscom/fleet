package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"fleet/internal/adapter"
	"fleet/internal/adapter/hookcmd"
	"fleet/internal/transcript"
)

// Claude Code (2.1.280) appends every event of a session as one JSON object
// per line to <config dir>/projects/<cwd, "/" and "." replaced by
// "-">/<session id>.jsonl. Subagents write to <session id>/subagents/ next
// to it; those files are not shown. Lines have a "type": "user" and
// "assistant" lines carry an API message, "system" lines notes such as a
// compacted conversation. A message that reaches the agent in the middle of
// a turn is no user line but an "attachment" of type queued_command;
// everything else (other attachments, queue-operation, last-prompt,
// cost-state, ...) is bookkeeping.

var _ adapter.Transcripter = (*claude)(nil)

// TranscriptDir implements adapter.Transcripter. Transcripts live in the
// config dir, like the credentials.
func (c *claude) TranscriptDir(home string) string {
	auth := c.AuthFile(home)
	if auth == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(auth), "projects")
}

// FindTranscript implements adapter.Transcripter: the session's file is in
// the project dir of the directory the agent started in. If several
// projects have it (a resumed session copied elsewhere), the most recently
// written wins.
func (c *claude) FindTranscript(dir, sessionID string) (string, bool) {
	if !validSessionID(sessionID) {
		return "", false
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*", sessionID+".jsonl"))
	return newest(matches)
}

// ParseTranscript implements adapter.Transcripter.
func (c *claude) ParseTranscript(line []byte) []transcript.Entry {
	return parseLine(line)
}

// validSessionID reports whether id is safe to use in a glob pattern: no
// path separators, dots or glob metacharacters.
func validSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// newest returns the most recently modified regular file of paths.
func newest(paths []string) (string, bool) {
	var best string
	var bestTime time.Time
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if best == "" || fi.ModTime().After(bestTime) {
			best, bestTime = p, fi.ModTime()
		}
	}
	return best, best != ""
}

// record is the part of a transcript line the chat needs.
type record struct {
	Type             string `json:"type"`
	Subtype          string `json:"subtype"`
	Timestamp        string `json:"timestamp"`
	IsSidechain      bool   `json:"isSidechain"`
	IsMeta           bool   `json:"isMeta"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	IsAPIError       bool   `json:"isApiErrorMessage"`
	AITitle          string `json:"aiTitle"`
	Message          struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`

	// system lines
	Content      json.RawMessage `json:"content"`
	Error        json.RawMessage `json:"error"`
	RetryAttempt int             `json:"retryAttempt"`
	MaxRetries   int             `json:"maxRetries"`

	// attachment lines
	Attachment attachment `json:"attachment"`
}

// attachment is the part of an attachment line the chat needs.
type attachment struct {
	Type   string          `json:"type"`
	Prompt json.RawMessage `json:"prompt"` // like a message's content
	IsMeta bool            `json:"isMeta"`
	Origin struct {
		Kind string `json:"kind"` // human, peer, task-notification
	} `json:"origin"`
}

// block is a content block of a message.
type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	Source    imageSource     `json:"source"`
	IsError   bool            `json:"is_error"`
}

// parseLine maps one transcript line to chat entries:
//
//	user text, slash command           -> User (images as "[image]")
//	user tool_result                   -> Result (ID = tool_use_id)
//	slash command output, interruption -> Note
//	task notification                  -> Task (ID = tool-use-id)
//	message from another agent         -> Message (Name = sender)
//	any of these sent in mid-turn      -> the same, MidTurn
//	assistant text                     -> Assistant
//	assistant tool_use                 -> Tool
//	assistant API error                -> Note
//	system compact_boundary, api_error,
//	  informational, local_command     -> Note
//	ai-title (the session's title)     -> Title
//
// Skipped: sidechain (subagent) and meta lines (injected skill text, image
// path notes, caveats; but not another agent's message sent in mid-turn),
// the compaction summary, thinking blocks, synthetic replies, and all other
// line types.
func parseLine(line []byte) []transcript.Entry {
	return parse(line, false)
}

// parseSidechain parses the transcript of a subagent, whose lines are all
// sidechains, like parseLine.
func parseSidechain(line []byte) []transcript.Entry {
	return parse(line, true)
}

func parse(line []byte, sidechain bool) []transcript.Entry {
	var r record
	if !decode(withoutImages(line), &r) || r.IsSidechain && !sidechain || r.IsMeta {
		return nil
	}
	var out []transcript.Entry
	switch r.Type {
	case "user":
		if !r.IsCompactSummary {
			out = userContent(r.Message.Content)
		}
	case "assistant":
		out = assistantContent(r)
	case "attachment":
		out = queuedContent(r.Attachment)
	case "system":
		out = systemLine(r)
	case "ai-title":
		if t := strings.TrimSpace(r.AITitle); t != "" {
			out = []transcript.Entry{{Kind: transcript.Title, Text: transcript.Clip(t, 200)}}
		}
	}
	if ts := timeMs(r.Timestamp); ts != 0 {
		for i := range out {
			out[i].TimeMs = ts
		}
	}
	return out
}

// decode is json.Unmarshal that tolerates fields of an unexpected type
// (they stay zero), so one odd field does not hide a whole line.
func decode(data []byte, v any) bool {
	var te *json.UnmarshalTypeError
	err := json.Unmarshal(data, v)
	return err == nil || errors.As(err, &te)
}

func timeMs(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func note(s string) []transcript.Entry {
	return []transcript.Entry{{Kind: transcript.Note, Text: transcript.Clip(s, transcript.MaxText)}}
}

// userContent maps a user message: a string, or blocks of text, images and
// tool results. Text and images of one message become one User entry.
func userContent(raw json.RawMessage) []transcript.Entry {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return userText(s)
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var out []transcript.Entry
	var parts []string
	var imgs []transcript.Image
	n := 0 // the line's images so far, numbered as TranscriptImage does
	flush := func() {
		if len(parts) > 0 || len(imgs) > 0 {
			out = append(out, transcript.Entry{Kind: transcript.User, Text: transcript.Clip(strings.Join(parts, "\n"), transcript.MaxText), Images: imgs})
			parts, imgs = nil, nil
		}
	}
	for _, raw := range blocks {
		var b block
		if !decode(raw, &b) {
			continue
		}
		switch b.Type {
		case "text":
			es := userText(b.Text)
			if len(es) == 1 && es[0].Kind == transcript.User {
				parts = append(parts, es[0].Text)
				continue
			}
			flush()
			out = append(out, es...)
		case "image":
			if b.Source.inline() {
				imgs = append(imgs, transcript.Image{N: n, Type: b.Source.MediaType})
				n++
			}
		case "tool_result":
			flush()
			text, ri := resultContent(b.Content, &n)
			out = append(out, transcript.Entry{Kind: transcript.Result, ID: b.ToolUseID, Output: text, Error: b.IsError, Images: ri})
		}
	}
	flush()
	return out
}

// queuedContent maps what Claude Code took from its queue while it was
// working: a message someone typed, one from another agent (marked meta, as
// the user did not write it) or a task notification.
func queuedContent(a attachment) []transcript.Entry {
	if a.Type != "queued_command" || a.IsMeta && a.Origin.Kind != "peer" {
		return nil
	}
	out := userContent(a.Prompt)
	for i := range out {
		out[i].MidTurn = true
	}
	return out
}

// userText maps user text. Claude Code records slash commands, their
// output, background task notifications, ! shell commands and
// interruptions as user text wrapped in pseudo-XML tags, and so are
// messages from other agents. A slash command is what the user typed
// ("/review the auth code"), so it stays a User entry; a task notification
// becomes a Task, a message from another agent a Message, the rest notes.
// Only a tag at the very start counts, so a prompt that merely mentions one
// stays a prompt.
func userText(s string) []transcript.Entry {
	s = unpaste(strings.TrimSpace(stripTag(s, "system-reminder")))
	if strings.HasPrefix(s, workflowTask) {
		s = framed(s)
	}
	if e, ok := transcript.FleetEntry(s); ok {
		return []transcript.Entry{e}
	}
	if es := peerMessages(s); es != nil {
		return es
	}
	switch {
	case s == "":
		return nil
	case strings.HasPrefix(s, "[Request interrupted by user"):
		return note(transcript.Interrupted)
	case strings.HasPrefix(s, "<command-name>"), strings.HasPrefix(s, "<command-message>"):
		name, _ := inner(s, "command-name")
		args, _ := inner(s, "command-args")
		if name == "" {
			name, _ = inner(s, "command-message")
		}
		cmd := strings.TrimSpace(strings.TrimSpace(name) + " " + strings.TrimSpace(args))
		if cmd == "" || strings.TrimSpace(name) == "/compact" {
			// /compact is written as typed when it starts, and again
			// after the compaction it did.
			return nil
		}
		return []transcript.Entry{{Kind: transcript.User, Text: transcript.Clip(cmd, transcript.MaxText)}}
	case strings.HasPrefix(s, "<local-command-stdout>"), strings.HasPrefix(s, "<local-command-stderr>"):
		return output(s, "local-command-stdout", "local-command-stderr")
	case strings.HasPrefix(s, "<local-command-caveat>"):
		return nil
	case strings.HasPrefix(s, "<task-notification>"):
		return taskEnd(s)
	case strings.HasPrefix(s, "<bash-input>"):
		cmd, _ := inner(s, "bash-input")
		return note("! " + strings.TrimSpace(cmd))
	case strings.HasPrefix(s, "<bash-stdout>"), strings.HasPrefix(s, "<bash-stderr>"):
		return output(s, "bash-stdout", "bash-stderr")
	}
	return []transcript.Entry{{Kind: transcript.User, Text: transcript.Clip(s, transcript.MaxText)}}
}

// pasteOpen starts a pasted text: Claude Code records a bracketed paste
// (multi-line text from fleet, the dashboard or a terminal) inside
// <pasted_content id="..."> ... </pasted_content id="...">.
var pasteOpen = regexp.MustCompile(`^<pasted_content(?:\s+id="[^"]*")?>`)

// unpaste returns the pasted text of a message that is one paste and
// nothing else, else s.
func unpaste(s string) string {
	open := pasteOpen.FindString(s)
	if open == "" {
		return s
	}
	rest := s[len(open):]
	end := strings.LastIndex(rest, "</pasted_content")
	if end < 0 || strings.Contains(rest[:end], "<pasted_content") {
		return s
	}
	tail := rest[end:]
	if gt := strings.IndexByte(tail, '>'); gt < 0 || strings.TrimSpace(tail[gt+1:]) != "" {
		return s
	}
	return strings.TrimSpace(rest[:end])
}

// workflowTask starts the task of a workflow agent.
const workflowTask = "[Workflow harness"

// framed is the text the harness framed: after a header about where it
// came from, every line indented by two spaces. A workflow agent's task
// and a subagent's report are framed so.
func framed(s string) string {
	_, text, ok := strings.Cut(s, "follows:\n")
	if !ok {
		return s
	}
	return strings.TrimSpace(strings.ReplaceAll("\n"+text, "\n  ", "\n"))
}

// peerIntro starts a message from another session. After the messages
// comes advice for the model on how far to trust them.
const peerIntro = "Another Claude session sent a message:"

// peerTag matches the start of a message from another agent: a teammate
// of an agent team, a subagent handing back its report, or another
// session. One user turn may hold several.
var peerTag = regexp.MustCompile(`^<(teammate-message|agent-message|cross-session-message)((?:\s+[\w-]+="[^"]*")*)\s*>`)

var peerAttr = regexp.MustCompile(`([\w-]+)="([^"]*)"`)

// peerMessages maps the messages from other agents s starts with, or
// returns nil if it starts with none.
func peerMessages(s string) []transcript.Entry {
	s = strings.TrimSpace(strings.TrimPrefix(s, peerIntro))
	var out []transcript.Entry
	for {
		m := peerTag.FindStringSubmatch(s)
		if m == nil {
			return out
		}
		body, rest, ok := strings.Cut(s[len(m[0]):], "</"+m[1]+">")
		if !ok {
			return out
		}
		attrs := map[string]string{}
		for _, a := range peerAttr.FindAllStringSubmatch(m[2], -1) {
			attrs[a[1]] = html.UnescapeString(a[2])
		}
		out = append(out, peerMessage(attrs, strings.TrimSpace(body)))
		s = strings.TrimSpace(rest)
	}
}

// peerMessage maps one message. A teammate that goes idle says so in
// JSON, with what it last reported.
func peerMessage(attrs map[string]string, body string) transcript.Entry {
	from := attrs["teammate_id"]
	if from == "" {
		from = attrs["from-name"]
	}
	if from == "" {
		from = attrs["from"]
	}
	e := transcript.Entry{Kind: transcript.Message, Name: from, Text: attrs["summary"], Output: body, Color: attrs["color"]}
	if strings.HasPrefix(body, "[Subagent hand-back]") {
		e.Output = framed(body)
		if e.Text == "" {
			e.Text = "Subagent report"
		}
	}
	var n struct {
		Type, Summary, Result, FailureReason string
	}
	if strings.HasPrefix(body, "{") && json.Unmarshal([]byte(body), &n) == nil && n.Type == "idle_notification" {
		if e.Text == "" {
			e.Text = n.Summary
		}
		e.Output = n.Result
		if n.FailureReason != "" {
			e.Error = true
			if e.Output == "" {
				e.Output = n.FailureReason
			}
		}
		if e.Output == "" && e.Text == "" {
			e.Text = "idle"
		}
	}
	e.Text = transcript.Clip(e.Text, transcript.MaxText)
	e.Output = transcript.Clip(e.Output, transcript.MaxOutput)
	return e
}

// taskEnd maps the notification that a background task ended. Its summary
// and result are HTML-escaped.
func taskEnd(s string) []transcript.Entry {
	field := func(tag string) string {
		v, _ := inner(s, tag)
		return strings.TrimSpace(html.UnescapeString(v))
	}
	e := transcript.Entry{
		Kind:   transcript.Task,
		ID:     field("tool-use-id"),
		Name:   field("status"),
		Text:   transcript.Clip(field("summary"), transcript.MaxText),
		Output: transcript.Clip(field("result"), transcript.MaxOutput),
	}
	if e.Text == "" {
		e.Text = "background task finished"
	}
	e.Error = e.Name == "failed"
	return []transcript.Entry{e}
}

// sgr matches a terminal color or style escape.
var sgr = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// output makes a note of the non-empty contents of the given tags, without
// their terminal colors. /compact's output is left out: the compaction has
// a note of its own.
func output(s string, tags ...string) []transcript.Entry {
	var parts []string
	for _, t := range tags {
		v, _ := inner(s, t)
		if v = sgr.ReplaceAllString(v, ""); strings.TrimSpace(v) != "" {
			parts = append(parts, strings.Trim(v, "\r\n"))
		}
	}
	if len(parts) == 0 || strings.HasPrefix(parts[0], "Compacted (ctrl+o") {
		return nil
	}
	return []transcript.Entry{{Kind: transcript.Note, Text: transcript.Clip(strings.Join(parts, "\n"), transcript.MaxOutput)}}
}

// inner returns the text between the first <tag> and the </tag> after it.
func inner(s, tag string) (string, bool) {
	_, rest, ok := strings.Cut(s, "<"+tag+">")
	if !ok {
		return "", false
	}
	v, _, ok := strings.Cut(rest, "</"+tag+">")
	return v, ok
}

// stripTag removes every <tag>...</tag> from s.
func stripTag(s, tag string) string {
	open, end := "<"+tag+">", "</"+tag+">"
	for {
		i := strings.Index(s, open)
		if i < 0 {
			return s
		}
		j := strings.Index(s[i:], end)
		if j < 0 {
			return s
		}
		s = s[:i] + s[i+j+len(end):]
	}
}

// resultContent is the text and the images of a tool result: a string, or
// text, image and tool reference blocks. n numbers the images of the line
// (see userContent). Claude Code appends system reminders to some results
// (they are for the model) and wraps tool errors in a tag.
func resultContent(raw json.RawMessage, n *int) (string, []transcript.Image) {
	var s string
	var imgs []transcript.Image
	if json.Unmarshal(raw, &s) != nil {
		var blocks []struct {
			Type     string      `json:"type"`
			Text     string      `json:"text"`
			ToolName string      `json:"tool_name"`
			Source   imageSource `json:"source"`
		}
		_ = json.Unmarshal(raw, &blocks)
		parts := make([]string, 0, len(blocks))
		for _, b := range blocks {
			switch {
			case b.Type == "text":
				parts = append(parts, b.Text)
			case b.Type == "tool_reference":
				parts = append(parts, b.ToolName)
			case b.Type == "image" && b.Source.inline():
				imgs = append(imgs, transcript.Image{N: *n, Type: b.Source.MediaType})
				*n++
			default:
				parts = append(parts, "["+b.Type+"]")
			}
		}
		s = strings.Join(parts, "\n")
	}
	s = stripTag(s, "system-reminder")
	if strings.HasPrefix(strings.TrimSpace(s), "<tool_use_error>") {
		s, _ = inner(s, "tool_use_error")
	}
	return transcript.Clip(strings.Trim(s, "\r\n"), transcript.MaxOutput), imgs
}

// assistantContent maps an assistant message. API errors are recorded as
// synthetic assistant messages; other synthetic ones ("No response
// requested.") are not the model's.
func assistantContent(r record) []transcript.Entry {
	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		s = strings.TrimSpace(s)
		switch {
		case s == "":
			return nil
		case r.IsAPIError:
			return note(s)
		case r.Message.Model == "<synthetic>":
			return nil
		}
		return []transcript.Entry{{Kind: transcript.Assistant, Text: transcript.Clip(s, transcript.MaxText)}}
	}
	var blocks []json.RawMessage
	if json.Unmarshal(r.Message.Content, &blocks) != nil {
		return nil
	}
	var out []transcript.Entry
	for _, raw := range blocks {
		var b block
		if !decode(raw, &b) {
			continue
		}
		switch b.Type {
		case "text":
			text := strings.TrimSpace(b.Text)
			switch {
			case text == "":
			case r.IsAPIError:
				out = append(out, note(text)...)
			case r.Message.Model != "<synthetic>":
				out = append(out, transcript.Entry{Kind: transcript.Assistant, Text: transcript.Clip(text, transcript.MaxText)})
			}
		case "tool_use":
			if b.Name != "" {
				out = append(out, toolUse(b.ID, b.Name, b.Input))
			}
		}
	}
	return out
}

// systemLine maps a system line. Retried API errors are shown because the
// agent looks stuck meanwhile; stop hook summaries, turn durations, recaps
// and remote control status are not.
func systemLine(r record) []transcript.Entry {
	var content string
	_ = json.Unmarshal(r.Content, &content)
	switch r.Subtype {
	case "compact_boundary":
		return note(transcript.Compacted)
	case "api_error":
		var e struct {
			Formatted string `json:"formatted"`
			Message   string `json:"message"`
		}
		_ = json.Unmarshal(r.Error, &e)
		msg := e.Formatted
		if msg == "" {
			msg = transcript.OneLine(e.Message)
		}
		if msg == "" {
			msg = "request failed"
		}
		text := "API error: " + msg
		if r.MaxRetries > 0 {
			text += fmt.Sprintf(", retrying (%d/%d)", r.RetryAttempt, r.MaxRetries)
		}
		return note(text)
	case "informational":
		if content = strings.TrimSpace(content); content != "" {
			return note(content)
		}
	case "local_command":
		// A slash command and its output, like the user lines above; a
		// command line without tags (an unknown command) never reached the
		// model, so it is a note too.
		out := userText(content)
		for i := range out {
			out[i].Kind = transcript.Note
		}
		return out
	}
	return nil
}

// toolUse maps a tool call. Text is a one-line summary of its input, Detail
// the input in full: the command, a diff, the file content, or the input
// JSON.
func toolUse(id, name string, input json.RawMessage) transcript.Entry {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	str := func(k string) string {
		s, _ := in[k].(string)
		return s
	}
	e := transcript.Entry{Kind: transcript.Tool, ID: id, Name: name}

	var text string
	switch name {
	case "Bash":
		text = str("command")
	case "Read":
		text = str("file_path")
	case "Write", "Edit", "MultiEdit":
		text = str("file_path")
		e.Files = nonEmpty(text)
	case "NotebookRead":
		text = str("notebook_path")
	case "NotebookEdit":
		text = str("notebook_path")
		e.Files = nonEmpty(text)
	case "Grep", "Glob":
		text = str("pattern")
		if p := str("path"); text != "" && p != "" {
			text += " in " + p
		}
	case "WebFetch":
		text = str("url")
	case "WebSearch", "ToolSearch":
		text = str("query")
	case "Task", "Agent", "Monitor":
		text = str("description")
	case "Workflow":
		// A script (its meta names it), a saved script, or a named one.
		name, desc, _ := scriptMeta([]byte(str("script")))
		if name == "" {
			name = str("name")
		}
		if name == "" && str("scriptPath") != "" {
			name = filepath.Base(str("scriptPath"))
		}
		text = strings.TrimPrefix(name+": "+desc, ": ")
		text = strings.TrimSuffix(text, ": ")
	case "Skill":
		text = strings.TrimSpace(str("skill") + " " + str("args"))
	case "TaskCreate":
		text = str("subject")
	case "ExitPlanMode":
		text = strings.TrimLeft(strings.TrimSpace(str("plan")), "# ") // its heading
	case "TodoWrite":
		if todos, ok := in["todos"].([]any); ok {
			text = plural(len(todos), "todo")
		}
	case "AskUserQuestion":
		if qs, ok := in["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				text, _ = q["question"].(string)
			}
		}
	}
	if text == "" {
		text = compactJSON(input)
	}
	e.Text = hookcmd.Truncate(text)

	var detail string
	switch name {
	case "Bash":
		detail = str("command")
	case "Edit":
		detail = diff(str("old_string"), str("new_string"))
	case "MultiEdit":
		edits, _ := in["edits"].([]any)
		var hunks []string
		for _, ed := range edits {
			if m, ok := ed.(map[string]any); ok {
				o, _ := m["old_string"].(string)
				n, _ := m["new_string"].(string)
				hunks = append(hunks, "@@\n"+diff(o, n))
			}
		}
		detail = strings.Join(hunks, "\n")
	case "Write":
		detail = str("content")
	case "Workflow":
		detail = str("script")
	case "ExitPlanMode":
		detail = str("plan")
	}
	if detail == "" {
		detail = indentJSON(input)
	}
	limit := transcript.MaxDetail
	if name == "Workflow" {
		limit = transcript.MaxText // the script is what the chat shows of a run
	}
	if detail = transcript.Clip(detail, limit); detail != e.Text {
		e.Detail = detail
	}
	return e
}

// nonEmpty is a list of s, or none if s is empty.
func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// diff shows an edit as removed and added lines.
func diff(old, new string) string {
	var b strings.Builder
	for _, l := range lines(old) {
		b.WriteString("-" + l + "\n")
	}
	for _, l := range lines(new) {
		b.WriteString("+" + l + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// compactJSON returns raw on one line, or "" for an empty object.
func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil || b.String() == "{}" || b.String() == "null" {
		return ""
	}
	return b.String()
}

// indentJSON returns raw indented, or "" for an empty object.
func indentJSON(raw json.RawMessage) string {
	if compactJSON(raw) == "" {
		return ""
	}
	var b bytes.Buffer
	_ = json.Indent(&b, raw, "", "  ")
	return b.String()
}
