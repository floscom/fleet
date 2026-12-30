package fx

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"fleet/internal/adapter"
	"fleet/internal/transcript"
)

// fx 0.0.21 keeps a session in <data dir>/sessions/v2/<id>/log.jsonl, one
// record a line: "item" records hold the conversation (user, assistant,
// tool_running, tool_call, tool_result, model_call, ...), "set" records the
// session's preferences, title and running token totals. A subagent is a
// session of its own, named by a child_spawned record of its parent.

var (
	_ adapter.Transcripter = (*fx)(nil)
	_ adapter.TokenCounter = (*fx)(nil)
)

const logName = "log.jsonl"

type record struct {
	Kind string          `json:"kind"`
	TS   int64           `json:"ts"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
	// set
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
	// session_created
	Workspace string `json:"workspace"`
	Role      string `json:"role"`
	// child_spawned
	Child string `json:"child"`
}

type toolCall struct {
	CallID    string `json:"call_id"`
	Name      string `json:"tool_name"`
	Arguments string `json:"arguments_json"`
}

func (c toolCall) args() map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal([]byte(c.Arguments), &m)
	return m
}

// arg is the string argument k of the call, "" if it has none.
func (c toolCall) arg(k string) string {
	var s string
	_ = json.Unmarshal(c.args()[k], &s)
	return s
}

// subject is what the call is about: its command, path or the like.
func (c toolCall) subject() string {
	for _, k := range []string{"command", "path", "url", "query", "pattern", "name", "agent", "action"} {
		if s := c.arg(k); s != "" {
			return s
		}
	}
	return ""
}

// questions are the questions of an ask_user_question call.
func (c toolCall) questions() []string {
	var qs []struct {
		Question string `json:"question"`
	}
	_ = json.Unmarshal(c.args()["questions"], &qs)
	var out []string
	for _, q := range qs {
		if q.Question != "" {
			out = append(out, q.Question)
		}
	}
	return out
}

// TranscriptDir implements adapter.Transcripter.
func (f *fx) TranscriptDir(home string) string {
	dir := dataDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sessions", "v2")
}

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// FindTranscript implements adapter.Transcripter.
func (f *fx) FindTranscript(dir, sessionID string) (string, bool) {
	if !sessionIDRe.MatchString(sessionID) {
		return "", false
	}
	p := filepath.Join(dir, sessionID, logName)
	if _, err := os.Stat(p); err != nil {
		return "", false
	}
	return p, true
}

// ParseTranscript implements adapter.Transcripter. Tool calls are taken
// from tool_call, written with the reply once they ran: tool_running comes
// before the text of the reply that made them.
func (f *fx) ParseTranscript(line []byte) []transcript.Entry {
	var rec record
	if json.Unmarshal(line, &rec) != nil {
		return nil
	}
	e := transcript.Entry{TimeMs: rec.TS}
	if rec.Kind == "set" && rec.Key == "title" {
		e.Kind = transcript.Title
		if json.Unmarshal(rec.Value, &e.Text) != nil || e.Text == "" {
			return nil
		}
		return []transcript.Entry{e}
	}
	if rec.Kind != "item" {
		return nil
	}
	switch rec.Type {
	case "user", "assistant", "steering":
		var d struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(rec.Data, &d)
		text := strings.TrimSpace(d.Text)
		if text == "" {
			return nil
		}
		if rec.Type == "assistant" {
			e.Kind, e.Text = transcript.Assistant, transcript.Clip(text, transcript.MaxText)
			break
		}
		if m, ok := subagentMessage(text); ok {
			m.TimeMs = rec.TS
			return []transcript.Entry{m}
		}
		if fe, ok := transcript.FleetEntry(text); ok {
			fe.TimeMs = rec.TS
			return []transcript.Entry{fe}
		}
		e.Kind, e.Text = transcript.User, transcript.Clip(text, transcript.MaxText)
	case "tool_call":
		var c toolCall
		if json.Unmarshal(rec.Data, &c) != nil || c.Name == "" {
			return nil
		}
		t := toolEntry(c)
		t.TimeMs = rec.TS
		return []transcript.Entry{t}
	case "tool_result":
		var d struct {
			CallID  string `json:"call_id"`
			Status  string `json:"status"`
			Preview string `json:"preview"`
		}
		if json.Unmarshal(rec.Data, &d) != nil || d.CallID == "" {
			return nil
		}
		e.Kind, e.ID, e.Error = transcript.Result, d.CallID, d.Status != "success"
		out := d.Preview
		// A command's result is its state and output as JSON.
		var cmd struct {
			ExitCode *int    `json:"exit_code"`
			Output   *string `json:"output_delta"`
		}
		if json.Unmarshal([]byte(out), &cmd) == nil && cmd.Output != nil {
			out = *cmd.Output
			e.Error = e.Error || cmd.ExitCode != nil && *cmd.ExitCode != 0
		}
		e.Output = transcript.Clip(strings.TrimSpace(out), transcript.MaxOutput)
	case "cancelled_command":
		var c toolCall
		if json.Unmarshal(rec.Data, &c) != nil || c.CallID == "" {
			return nil
		}
		e.Kind, e.ID, e.Error, e.Output = transcript.Result, c.CallID, true, "cancelled"
	case "interruption":
		e.Kind, e.Text = transcript.Note, transcript.Interrupted
	default:
		return nil
	}
	return []transcript.Entry{e}
}

// subagentMessage reads what fx tells the model a subagent sent.
func subagentMessage(text string) (transcript.Entry, bool) {
	head, body, ok := strings.Cut(text, "\n")
	if !ok || !strings.HasPrefix(head, "Subagent ") || !strings.Contains(head, "untrusted agent output") {
		return transcript.Entry{}, false
	}
	var m struct {
		Agent   string `json:"agent"`
		Message string `json:"message"`
		Output  string `json:"output"`
	}
	if json.Unmarshal([]byte(body), &m) != nil {
		return transcript.Entry{}, false
	}
	out := strings.TrimSpace(m.Message + m.Output)
	return transcript.Entry{Kind: transcript.Message, Name: m.Agent, Output: transcript.Clip(out, transcript.MaxOutput)}, true
}

// toolEntry is the chat entry of a tool call.
func toolEntry(c toolCall) transcript.Entry {
	e := transcript.Entry{Kind: transcript.Tool, Name: c.Name, ID: c.CallID}
	text := c.subject()
	if qs := c.questions(); len(qs) > 0 {
		text = qs[0]
	}
	e.Text, _, _ = strings.Cut(strings.TrimSpace(text), "\n")

	path := c.arg("path")
	switch {
	case c.arg("command") != "":
		e.Detail = c.arg("command")
	case c.Name == "write_file" && path != "":
		e.Files, e.Detail = []string{path}, c.arg("content")
	case c.Name == "edit_file" && path != "":
		e.Files, e.Detail = []string{path}, "- "+c.arg("old_string")+"\n+ "+c.arg("new_string")
	default:
		var b bytes.Buffer
		if json.Indent(&b, []byte(c.Arguments), "", "  ") == nil {
			e.Detail = b.String()
		}
	}
	e.Detail = transcript.Clip(e.Detail, transcript.MaxDetail)
	return e
}

var tokenMarks = [][]byte{[]byte(`"key":"usage"`), []byte(`"key":"prefs"`)}

// TokenLine implements adapter.TokenCounter. After each reply fx records
// the session's totals so far, with cached tokens counted in the input.
func (f *fx) TokenLine(line []byte, s *adapter.TokenScan) (adapter.TokenUse, bool) {
	if !bytes.Contains(line, tokenMarks[0]) && !bytes.Contains(line, tokenMarks[1]) {
		return adapter.TokenUse{}, false
	}
	var rec record
	if json.Unmarshal(line, &rec) != nil || rec.Kind != "set" {
		return adapter.TokenUse{}, false
	}
	switch rec.Key {
	case "prefs":
		var p prefs
		if json.Unmarshal(rec.Value, &p) == nil && p.Model != "" {
			s.Model = p.Model
		}
	case "usage":
		var u struct {
			Input      int64 `json:"input_tokens"`
			Output     int64 `json:"output_tokens"`
			CacheRead  int64 `json:"cache_read_tokens"`
			CacheWrite int64 `json:"cache_write_tokens"`
		}
		if json.Unmarshal(rec.Value, &u) != nil {
			return adapter.TokenUse{}, false
		}
		total := adapter.Tokens{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
		prev := s.Prev
		s.Prev = total
		t := adapter.Tokens{
			CacheRead:  max(0, total.CacheRead-prev.CacheRead),
			CacheWrite: max(0, total.CacheWrite-prev.CacheWrite),
			Output:     max(0, total.Output-prev.Output),
		}
		t.Input = max(0, total.Input-prev.Input-t.CacheRead-t.CacheWrite)
		if t != (adapter.Tokens{}) {
			return adapter.TokenUse{Model: s.Model, TimeMs: rec.TS, Tokens: t}, true
		}
	}
	return adapter.TokenUse{}, false
}

// subagentScan remembers which subagents each log started, reading only
// what was appended since.
type subagentScan struct {
	mu    sync.Mutex
	files map[string]*scanned
}

type scanned struct {
	off      int64
	children []string
}

// maxTokenFiles bounds the logs counted for one session.
const maxTokenFiles = 200

var spawnMark = []byte(`"kind":"child_spawned"`)

// TokenFiles implements adapter.TokenCounter: the log at path, and those of
// the subagents it and they started.
func (f *fx) TokenFiles(path string) []string {
	files := []string{path}
	dir := filepath.Dir(filepath.Dir(path))
	for i := 0; i < len(files) && len(files) < maxTokenFiles; i++ {
		for _, id := range f.subagents.children(files[i]) {
			p, ok := f.FindTranscript(dir, id)
			if ok && !slices.Contains(files, p) {
				files = append(files, p)
			}
		}
	}
	return files
}

func (sc *subagentScan) children(path string) []string {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	s := sc.files[path]
	if fi, err := file.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil
	} else if s == nil || fi.Size() < s.off {
		s = &scanned{}
		if sc.files == nil {
			sc.files = map[string]*scanned{}
		}
		sc.files[path] = s
	}
	if _, err := file.Seek(s.off, io.SeekStart); err != nil {
		return s.children
	}
	r := bufio.NewReader(file)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return s.children // a line still being written is read next time
		}
		s.off += int64(len(line))
		if !bytes.Contains(line, spawnMark) {
			continue
		}
		var rec record
		if json.Unmarshal(line, &rec) == nil && rec.Child != "" && !slices.Contains(s.children, rec.Child) {
			s.children = append(s.children, rec.Child)
		}
	}
}
