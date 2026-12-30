package fx

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/adapter/hookcmd"
)

var _ adapter.Reporter = (*fx)(nil)

// report is a request of Herdr's socket protocol, as fx sends it.
type report struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params struct {
		State        string `json:"state"` // idle, working, blocked
		CustomStatus string `json:"custom_status"`
		SessionID    string `json:"agent_session_id"`
	} `json:"params"`
}

// HandleHook maps a report to an agent state:
//
//	pane.report_agent_session -> the session id
//	pane.report_agent working -> WORKING
//	pane.report_agent idle    -> IDLE
//	pane.report_agent blocked -> NEEDS_INPUT ("permission" or "question")
func (f *fx) HandleHook(ev adapter.HookEvent) (adapter.StateUpdate, bool) {
	var r report
	if ev.Event != adapter.ReportEvent || json.Unmarshal(ev.Payload, &r) != nil {
		return adapter.StateUpdate{}, false
	}
	var u adapter.StateUpdate
	switch r.Method {
	case "pane.report_agent_session":
		if !sessionIDRe.MatchString(r.Params.SessionID) {
			return u, false
		}
		u.SessionID = r.Params.SessionID
	case "pane.report_agent":
		switch r.Params.State {
		case "working":
			u.State = fleetv1.AgentState_AGENT_STATE_WORKING
		case "idle":
			u.State = fleetv1.AgentState_AGENT_STATE_IDLE
		case "blocked":
			u.State = fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT
			u.Detail = blockedDetail(r.Params.CustomStatus, ev.Transcript)
		default:
			return u, false
		}
	default:
		return u, false
	}
	return u, true
}

// ReportReply implements adapter.Reporter.
func (f *fx) ReportReply(line []byte) []byte {
	var r report
	if json.Unmarshal(line, &r) != nil {
		return nil
	}
	b, err := json.Marshal(map[string]any{"id": r.ID, "result": map[string]any{}})
	if err != nil {
		return nil
	}
	return b
}

// blockedDetail sums up what a dialog asks, from the tool call that waits.
func blockedDetail(status, transcript string) string {
	c, ok := pendingCall(transcript)
	switch {
	case status == "question":
		if ok {
			if qs := c.questions(); len(qs) > 0 {
				return hookcmd.Truncate("fx asks: " + qs[0])
			}
		}
		return "fx asks a question; answer in its terminal"
	case ok && c.arg("command") != "":
		return hookcmd.Truncate("fx asks to run: " + c.arg("command"))
	case ok:
		return hookcmd.Truncate(strings.TrimSpace("fx asks permission: " + c.Name + " " + c.subject()))
	}
	return "fx asks for permission; answer in its terminal"
}

// pendingWindow is how much of a log's end is searched for the tool call a
// dialog is about.
const pendingWindow = 1 << 20

// tail returns the complete lines within the last max bytes of path.
func tail(path string, max int64) [][]byte {
	if path == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	cut := fi.Size() > max
	if cut {
		if _, err := file.Seek(-max, io.SeekEnd); err != nil {
			return nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(file, max))
	if err != nil {
		return nil
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	if cut && len(lines) > 0 {
		lines = lines[1:]
	}
	return lines
}

// pendingCall is the oldest tool call of the log that started and has no
// result yet.
func pendingCall(path string) (toolCall, bool) {
	var calls []toolCall
	done := map[string]bool{}
	for _, line := range tail(path, pendingWindow) {
		var rec record
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		switch {
		case rec.Kind == "turn_started":
			calls = nil
		case rec.Type == "tool_running":
			var c toolCall
			if json.Unmarshal(rec.Data, &c) == nil {
				calls = append(calls, c)
			}
		case rec.Type == "tool_result":
			var c toolCall
			if json.Unmarshal(rec.Data, &c) == nil {
				done[c.CallID] = true
			}
		}
	}
	for _, c := range calls {
		if !done[c.CallID] {
			return c, true
		}
	}
	return toolCall{}, false
}

// firstRecord is the first line of the log at path.
func firstRecord(path string) (record, bool) {
	file, err := os.Open(path)
	if err != nil {
		return record{}, false
	}
	defer file.Close()
	var rec record
	return rec, json.NewDecoder(io.LimitReader(file, 64<<10)).Decode(&rec) == nil
}

// closedAt is when the session whose log is at path was closed, ok=false if
// it is open.
func closedAt(path string) (int64, bool) {
	lines := tail(path, 4<<10)
	if len(lines) == 0 {
		return 0, false
	}
	var rec record
	if json.Unmarshal(lines[len(lines)-1], &rec) != nil || rec.Kind != "closed" {
		return 0, false
	}
	return rec.TS, true
}

// CurrentSession implements adapter.Reporter. fx reports a session only at
// startup: after /clear or /resume it closes that one and writes another of
// the same workspace, the newest one written since.
func (f *fx) CurrentSession(home, sessionID string) string {
	dir := f.TranscriptDir(home)
	old, ok := f.FindTranscript(dir, sessionID)
	if !ok {
		return ""
	}
	closed, ok := closedAt(old)
	if !ok {
		return ""
	}
	first, ok := firstRecord(old)
	if !ok || first.Workspace == "" {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestAt := "", closed
	for _, e := range entries {
		if !e.IsDir() || e.Name() == sessionID {
			continue
		}
		path := filepath.Join(dir, e.Name(), logName)
		fi, err := os.Stat(path)
		if err != nil || fi.ModTime().UnixMilli() < bestAt {
			continue
		}
		rec, ok := firstRecord(path)
		if !ok || rec.Role != "root" || rec.Workspace != first.Workspace {
			continue
		}
		if _, ok := closedAt(path); ok {
			continue
		}
		best, bestAt = e.Name(), fi.ModTime().UnixMilli()
	}
	return best
}
