package agy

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

// status is what fleet reads of the JSON agy pipes to its status line.
type status struct {
	// AgentState is idle, working, tool_use, reviewing, authenticating,
	// initializing or error.
	AgentState string `json:"agent_state"`
	// Confirm is set while a permission dialog waits, the agent's own or a
	// subagent's.
	Confirm        bool   `json:"tool_confirmation_pending"`
	ConversationID string `json:"conversation_id"`
	TranscriptPath string `json:"transcript_path"`
	Subagents      []struct {
		Status string `json:"status"` // running, waiting, completed
	} `json:"subagents"`
}

// HandleHook maps a status line report to an agent state:
//
//	tool_confirmation_pending         -> NEEDS_INPUT
//	tool_use, an ask_question pending -> NEEDS_INPUT
//	working, tool_use                 -> WORKING
//	idle, a subagent still running    -> WORKING
//	idle, error                       -> IDLE
//	reviewing                         -> NEEDS_INPUT
//
// Every report says all there is to say about the state, so one without a
// dialog closes the dialog an earlier one opened. agy reports no
// tool_confirmation_pending for a question, which fleet finds in the
// transcript.
func (a *agy) HandleHook(ev adapter.HookEvent) (adapter.StateUpdate, bool) {
	var s status
	if ev.Event != statusEvent || json.Unmarshal(ev.Payload, &s) != nil {
		return adapter.StateUpdate{}, false
	}
	var u adapter.StateUpdate
	if s.ConversationID != "" {
		u.SessionID, u.Transcript = s.ConversationID, fullTranscript(s.TranscriptPath)
	}
	switch {
	case s.Confirm:
		u.State, u.Detail = fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT, permissionDetail(s, u.Transcript)
	case s.AgentState == "working":
		u.State = fleetv1.AgentState_AGENT_STATE_WORKING
	case s.AgentState == "tool_use":
		u.State = fleetv1.AgentState_AGENT_STATE_WORKING
		if c, ok := pendingCall(u.Transcript); ok && c.Name == "ask_question" {
			u.State, u.Detail = fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT, questionDetail(c)
		}
	case s.AgentState == "reviewing":
		u.State, u.Detail = fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT, "Antigravity waits for your review; answer in its terminal"
	case s.AgentState == "idle" || s.AgentState == "error":
		u.State = fleetv1.AgentState_AGENT_STATE_IDLE
		for _, sub := range s.Subagents {
			if sub.Status == "running" {
				u.State = fleetv1.AgentState_AGENT_STATE_WORKING
			}
		}
	default:
		return adapter.StateUpdate{}, false
	}
	return u, true
}

// fullTranscript is the transcript fleet reads for the one agy reports:
// transcript.jsonl shortens long values and quotes a tool call's arguments,
// transcript_full.jsonl beside it has them as they were.
func fullTranscript(path string) string {
	if filepath.Base(path) != "transcript.jsonl" {
		return path
	}
	return filepath.Join(filepath.Dir(path), fullName)
}

// permissionDetail sums up what a permission dialog asks: the agent's own
// pending call, or else a subagent's.
func permissionDetail(s status, transcript string) string {
	for _, sub := range s.Subagents {
		if sub.Status == "waiting" {
			return "A subagent asks for permission; answer in its terminal"
		}
	}
	c, ok := pendingCall(transcript)
	if !ok {
		return "Antigravity asks for permission; answer in its terminal"
	}
	if cmd := c.arg("CommandLine"); cmd != "" {
		return hookcmd.Truncate("Antigravity asks to run: " + cmd)
	}
	return hookcmd.Truncate(strings.TrimSpace("Antigravity asks permission: " + c.Name + " " + c.subject()))
}

func questionDetail(c toolCall) string {
	if qs := c.questions(); len(qs) > 0 {
		return hookcmd.Truncate("Antigravity asks: " + qs[0])
	}
	return "Antigravity asks a question; answer in its terminal"
}

// pendingWindow is how much of a transcript's end is searched for the tool
// call a dialog is about.
const pendingWindow = 1 << 20

// pendingCall is the first tool call of the last reply that has no result
// yet. The results of the calls of the reply at step N are the steps N+1,
// N+2, ... in the calls' order.
func pendingCall(path string) (toolCall, bool) {
	if path == "" {
		return toolCall{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return toolCall{}, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return toolCall{}, false
	} else if fi.Size() > pendingWindow {
		if _, err := f.Seek(-pendingWindow, io.SeekEnd); err != nil {
			return toolCall{}, false
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, pendingWindow))
	if err != nil {
		return toolCall{}, false
	}
	var calls []toolCall
	var at int
	done := map[int]bool{}
	for _, line := range bytes.Split(data, []byte("\n")) {
		var s step
		if json.Unmarshal(line, &s) != nil {
			continue
		}
		switch s.Type {
		case typeReply, typeInput:
			calls, at, done = s.ToolCalls, s.StepIndex, map[int]bool{}
		default:
			done[s.StepIndex] = true
		}
	}
	for i, c := range calls {
		if !done[at+1+i] {
			return c, true
		}
	}
	return toolCall{}, false
}
