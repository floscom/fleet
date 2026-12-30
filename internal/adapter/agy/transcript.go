package agy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/internal/adapter"
	"fleet/internal/transcript"
)

// agy 1.6.6 appends a conversation's steps to
// <data dir>/brain/<id>/.system_generated/logs/transcript_full.jsonl, one a
// line, each with its step_index: USER_INPUT (the prompt, wrapped in
// <USER_REQUEST>), PLANNER_RESPONSE (a reply: text, tool calls, the model and
// its tokens), a step per tool result, and SYSTEM_MESSAGE (what agy tells the
// model itself, such as a subagent's message). A step stopped by the user has
// the status CANCELED. Subagents are conversations of their own.

var (
	_ adapter.Transcripter = (*agy)(nil)
	_ adapter.TokenCounter = (*agy)(nil)
)

const fullName = "transcript_full.jsonl"

// Step types.
const (
	typeInput  = "USER_INPUT"
	typeReply  = "PLANNER_RESPONSE"
	typeSystem = "SYSTEM_MESSAGE"
)

type step struct {
	StepIndex int        `json:"step_index"`
	Source    string     `json:"source"`
	Type      string     `json:"type"`
	Status    string     `json:"status"`
	CreatedAt string     `json:"created_at"`
	Content   string     `json:"content"`
	ToolCalls []toolCall `json:"tool_calls"`
	ExitCode  int        `json:"exit_code"`

	Model           string `json:"model"`
	ResponseID      string `json:"response_id"`
	InputTokens     int64  `json:"input_tokens"` // cached ones not included
	CacheReadTokens int64  `json:"cache_read_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
}

type toolCall struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args"`
}

// arg is the string argument k of the call, "" if it has none.
func (c toolCall) arg(k string) string {
	var s string
	_ = json.Unmarshal(c.Args[k], &s)
	return s
}

// subject is what the call is about: its command, path or the like.
func (c toolCall) subject() string {
	for _, k := range []string{"CommandLine", "Path", "Url", "Query", "Pattern", "Role", "toolSummary"} {
		if s := c.arg(k); s != "" {
			return s
		}
	}
	return ""
}

// questions are the questions of an ask_question call.
func (c toolCall) questions() []string {
	var qs []struct {
		Question string `json:"question"`
	}
	_ = json.Unmarshal(c.Args["questions"], &qs)
	var out []string
	for _, q := range qs {
		if q.Question != "" {
			out = append(out, q.Question)
		}
	}
	return out
}

// TranscriptDir implements adapter.Transcripter.
func (a *agy) TranscriptDir(home string) string {
	dir := dataDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "brain")
}

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// FindTranscript implements adapter.Transcripter.
func (a *agy) FindTranscript(dir, sessionID string) (string, bool) {
	if !sessionIDRe.MatchString(sessionID) {
		return "", false
	}
	p := filepath.Join(dir, sessionID, ".system_generated", "logs", fullName)
	if _, err := os.Stat(p); err != nil {
		return "", false
	}
	return p, true
}

// ParseTranscript implements adapter.Transcripter. A tool call and its result
// are steps of their own: the entry of call i of the reply at step N has the
// ID of step N+1+i.
func (a *agy) ParseTranscript(line []byte) []transcript.Entry {
	var s step
	if json.Unmarshal(line, &s) != nil || s.Type == "" {
		return nil
	}
	ts := timeMs(s.CreatedAt)
	var out []transcript.Entry
	switch {
	case s.Type == typeInput:
		text := userRequest(s.Content)
		if text == "" {
			return nil
		}
		if e, ok := transcript.FleetEntry(text); ok {
			e.TimeMs = ts
			return []transcript.Entry{e}
		}
		kind := transcript.User
		if strings.HasPrefix(text, "/") && !strings.Contains(strings.Fields(text)[0][1:], "/") {
			kind = transcript.Note
		}
		return []transcript.Entry{{Kind: kind, Text: transcript.Clip(text, transcript.MaxText), TimeMs: ts}}
	case s.Type == typeReply:
		if text := strings.TrimSpace(s.Content); text != "" {
			out = append(out, transcript.Entry{Kind: transcript.Assistant, Text: transcript.Clip(text, transcript.MaxText), TimeMs: ts})
		}
		for i, c := range s.ToolCalls {
			e := toolEntry(c)
			e.ID, e.TimeMs = strconv.Itoa(s.StepIndex+1+i), ts
			out = append(out, e)
		}
	case s.Type == typeSystem:
		if m := subagentMessage.FindStringSubmatch(s.Content); m != nil {
			out = append(out, transcript.Entry{Kind: transcript.Message, Name: "subagent",
				Output: transcript.Clip(strings.TrimSpace(m[1]), transcript.MaxOutput), TimeMs: ts})
		}
		return out
	case s.Source == "MODEL":
		out = append(out, transcript.Entry{Kind: transcript.Result, ID: strconv.Itoa(s.StepIndex),
			Output: transcript.Clip(resultText(s.Content), transcript.MaxOutput),
			Error:  s.Status == "ERROR" || s.Status == "CANCELED" || s.ExitCode != 0, TimeMs: ts})
	default:
		return nil
	}
	if s.Status == "CANCELED" {
		out = append(out, transcript.Entry{Kind: transcript.Note, Text: transcript.Interrupted, TimeMs: ts})
	}
	return out
}

var subagentMessage = regexp.MustCompile(`(?s)\[Message\] [^\n]*?content=(.*?)\s*</SYSTEM_MESSAGE>`)

// userRequest is what the user sent, without what agy adds around it.
func userRequest(content string) string {
	_, rest, ok := strings.Cut(content, "<USER_REQUEST>\n")
	if !ok {
		return strings.TrimSpace(content)
	}
	if i := strings.LastIndex(rest, "\n</USER_REQUEST>"); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSpace(rest)
}

// resultText is a tool result without the times agy puts before it.
func resultText(content string) string {
	for {
		line, rest, _ := strings.Cut(content, "\n")
		if !strings.HasPrefix(line, "Created At: ") && !strings.HasPrefix(line, "Completed At: ") {
			return strings.TrimSpace(content)
		}
		content = rest
	}
}

// toolEntry is the chat entry of a tool call.
func toolEntry(c toolCall) transcript.Entry {
	e := transcript.Entry{Kind: transcript.Tool, Name: c.Name}
	text := c.subject()
	if qs := c.questions(); len(qs) > 0 {
		text = qs[0]
	}
	e.Text, _, _ = strings.Cut(strings.TrimSpace(text), "\n")

	path := c.arg("Path")
	switch {
	case c.Name == "run_command":
		e.Detail = c.arg("CommandLine")
	case c.Name == "write_file" && path != "":
		e.Files, e.Detail = []string{path}, c.arg("Content")
	case c.Name == "edit_file" && path != "":
		e.Files, e.Detail = []string{path}, "- "+c.arg("Target")+"\n+ "+c.arg("Replacement")
	case len(c.Args) > 0:
		if b, err := json.MarshalIndent(c.Args, "", "  "); err == nil {
			e.Detail = string(b)
		}
	}
	e.Detail = transcript.Clip(e.Detail, transcript.MaxDetail)
	return e
}

func timeMs(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

var tokensMark = []byte(`"output_tokens"`)

// TokenLine implements adapter.TokenCounter: every reply counts its tokens.
func (a *agy) TokenLine(line []byte, _ *adapter.TokenScan) (adapter.TokenUse, bool) {
	if !bytes.Contains(line, tokensMark) {
		return adapter.TokenUse{}, false
	}
	var s step
	if json.Unmarshal(line, &s) != nil || s.Type != typeReply {
		return adapter.TokenUse{}, false
	}
	t := adapter.Tokens{Input: s.InputTokens, CacheRead: s.CacheReadTokens, Output: s.OutputTokens}
	if t == (adapter.Tokens{}) {
		return adapter.TokenUse{}, false
	}
	return adapter.TokenUse{ID: s.ResponseID, Model: s.Model, TimeMs: timeMs(s.CreatedAt), Tokens: t}, true
}

// subagentScan remembers which subagents each transcript started, reading
// only what was appended since.
type subagentScan struct {
	mu    sync.Mutex
	files map[string]*scanned
}

type scanned struct {
	off      int64
	children []string
}

// maxTokenFiles bounds the transcripts counted for one session.
const maxTokenFiles = 200

var (
	spawnMark = []byte("Created the following subagent")
	childRe   = regexp.MustCompile(`"conversationId":\s*"([A-Za-z0-9_-]{1,128})"`)
)

// TokenFiles implements adapter.TokenCounter: the transcript at path, and
// those of the subagents it and they started.
func (a *agy) TokenFiles(path string) []string {
	files := []string{path}
	// <brain>/<id>/.system_generated/logs/transcript_full.jsonl
	brain := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(path))))
	for i := 0; i < len(files) && len(files) < maxTokenFiles; i++ {
		for _, id := range a.subagents.children(files[i]) {
			p, ok := a.FindTranscript(brain, id)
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
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	s := sc.files[path]
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil
	} else if s == nil || fi.Size() < s.off {
		s = &scanned{}
		if sc.files == nil {
			sc.files = map[string]*scanned{}
		}
		sc.files[path] = s
	}
	if _, err := f.Seek(s.off, io.SeekStart); err != nil {
		return s.children
	}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return s.children // a line still being written is read next time
		}
		s.off += int64(len(line))
		if !bytes.Contains(line, spawnMark) {
			continue
		}
		var st step
		// Only the result of spawning counts, not output that quotes one.
		if json.Unmarshal(line, &st) != nil || st.Source != "MODEL" || st.Type == typeReply ||
			!strings.HasPrefix(resultText(st.Content), string(spawnMark)) {
			continue
		}
		for _, m := range childRe.FindAllStringSubmatch(st.Content, -1) {
			if !slices.Contains(s.children, m[1]) {
				s.children = append(s.children, m[1])
			}
		}
	}
}
