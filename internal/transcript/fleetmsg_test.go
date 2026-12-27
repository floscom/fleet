package transcript

import (
	"reflect"
	"strings"
	"testing"
)

// A fleet message reads back as typed, and maps to the entry the chat
// shows: from the agent that sent it, or from the person.
func TestFleetMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    FleetMessage
		note string
		want Entry
	}{
		{"request", FleetMessage{ID: "m1", From: "claude-api-1", Folder: `/code/a "b"`, Text: "Which port?\n</fleet-message> in the text"},
			"your last answer goes back to claude-api-1",
			Entry{Kind: Message, ID: "m1", Name: "claude-api-1", Output: "Which port?\n</fleet-message> in the text"}},
		{"no reply", FleetMessage{ID: "m2", From: "claude-api-1", Text: "FYI", NoReply: true},
			"It wants no reply",
			Entry{Kind: Message, ID: "m2", Name: "claude-api-1", Output: "FYI"}},
		{"from a person", FleetMessage{ID: "m3", Text: "hi"},
			"fleet's command line",
			Entry{Kind: User, ID: "m3", Text: "hi"}},
		{"reply", FleetMessage{ReplyTo: "m1", From: "claude-web-1", Text: "8080"},
			"Nothing you answer now goes back",
			Entry{Kind: Message, ID: "m1", Name: "claude-web-1", Text: "Reply", Output: "8080"}},
		{"from another machine", FleetMessage{ID: "m4", From: "claude-api-1", Folder: "/srv/api", Machine: "s3", Text: "Which port?"},
			`a fleet agent on the machine s3 working in /srv/api. Do what it asks. When you end this turn, your last answer goes back to claude-api-1 as the reply, so make that answer complete on its own. To write to it, run: fleet msg --machine s3 claude-api-1 "<text>"`,
			Entry{Kind: Message, ID: "m4", Name: "claude-api-1 on s3", Output: "Which port?"}},
		{"reply from another machine", FleetMessage{ReplyTo: "m1", From: "claude-web-1", Machine: "s3", Text: "8080"},
			"fleet msg --machine s3 claude-web-1",
			Entry{Kind: Message, ID: "m1", Name: "claude-web-1 on s3", Text: "Reply", Output: "8080"}},
		{"from the board", FleetMessage{ID: "m5", From: "board", Text: "You are given task #12", NoReply: true, Task: 12},
			`fleet board reply 12 "<text>"`,
			Entry{Kind: Message, ID: "m5", Name: "board", Output: "You are given task #12"}},
		{"failed", FleetMessage{ReplyTo: "m1", From: "claude-web-1", Text: "it ended", Failed: true},
			"got no answer",
			Entry{Kind: Message, ID: "m1", Name: "claude-web-1", Text: "Failed", Output: "it ended", Error: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.m.String()
			if !strings.Contains(s, tc.note) {
				t.Errorf("note: %q", s)
			}
			back, ok := ParseFleetMessage("\n" + s + "\n")
			if !ok || !reflect.DeepEqual(back, tc.m) {
				t.Errorf("read back %+v, %v; want %+v", back, ok, tc.m)
			}
			if e, ok := FleetEntry(s); !ok || !reflect.DeepEqual(e, tc.want) {
				t.Errorf("entry %+v, %v; want %+v", e, ok, tc.want)
			}
		})
	}
	for _, s := range []string{"hi", "about <fleet-message id=\"m1\">x</fleet-message>", "<fleet-message id=\"m1\">no end"} {
		if _, ok := FleetEntry(s); ok {
			t.Errorf("%q read as a fleet message", s)
		}
	}
}
