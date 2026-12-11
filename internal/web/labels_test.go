package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestMachineLabels(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	labels := filepath.Join(dir, "machines.json")
	ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, LabelsPath: labels})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(ts), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {ts.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	type labelsMsg struct {
		Type   string
		Labels map[string]MachineLabel
	}
	next := func() labelsMsg {
		t.Helper()
		for {
			var m labelsMsg
			if err := wsjson.Read(ctx, c, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type == "labels" {
				return m
			}
		}
	}
	if m := next(); len(m.Labels) != 0 {
		t.Fatalf("snapshot labels: %+v", m.Labels)
	}

	var out struct{ Labels map[string]MachineLabel }
	if code := api(t, ts, "PUT", "/api/machines/peer-id", tok, `{"name":"  the   attic ","star":true}`, &out); code != 200 {
		t.Fatalf("set: %d", code)
	}
	if got := out.Labels["peer-id"]; got != (MachineLabel{Name: "the attic", Star: true}) {
		t.Fatalf("set answered %+v", out.Labels)
	}
	if m := next(); m.Labels["peer-id"].Name != "the attic" {
		t.Fatalf("live labels: %+v", m.Labels)
	}
	b, _ := os.ReadFile(labels)
	var saved map[string]MachineLabel
	if err := json.Unmarshal(b, &saved); err != nil || !saved["peer-id"].Star {
		t.Fatalf("file: %s %v", b, err)
	}

	if code := api(t, ts, "PUT", "/api/machines/peer-id", "", `{"star":true}`, nil); code != 401 && code != 403 {
		t.Fatalf("set without the token: %d", code)
	}
	if code := api(t, ts, "PUT", "/api/machines/peer-id", tok, `{"name":"`+strings.Repeat("x", maxLabelName+1)+`"}`, nil); code != 400 {
		t.Fatalf("long name: %d", code)
	}

	// The zero label removes the machine's entry; a new server reads the file.
	out.Labels = nil
	if code := api(t, ts, "PUT", "/api/machines/peer-id", tok, `{}`, &out); code != 200 || len(out.Labels) != 0 {
		t.Fatalf("clear: %d %+v", code, out.Labels)
	}
	api(t, ts, "PUT", "/api/machines/self-id", tok, `{"star":true}`, nil)
	st, err := openLabels(labels)
	if err != nil || len(st.all()) != 1 || !st.all()["self-id"].Star {
		t.Fatalf("reopened: %+v %v", st.all(), err)
	}
}
