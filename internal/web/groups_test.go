package web

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestFolderGroups(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	file := filepath.Join(dir, "groups.json")
	ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, GroupsPath: file})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL(ts), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {ts.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	type groupsMsg struct {
		Type   string
		Groups []FolderGroup
	}
	next := func() groupsMsg {
		t.Helper()
		for {
			var m groupsMsg
			if err := wsjson.Read(ctx, c, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type == "groups" {
				return m
			}
		}
	}
	if m := next(); m.Groups == nil || len(m.Groups) != 0 {
		t.Fatalf("snapshot groups: %#v", m.Groups)
	}

	// A new group gets an id; names lose their extra spaces, folders their
	// trailing slash, and a folder already in a group is not put in another.
	var out struct{ Groups []FolderGroup }
	body := `{"groups":[
		{"name":"  klix  pert ","color":"blue","folders":[{"machine":"m1","path":"/src/a/"},{"machine":"m2","path":"/src/a"},{"machine":"m1","path":"/src/a"}]},
		{"id":"two","name":"fleet","folders":[{"machine":"m1","path":"/src/a"},{"machine":"m1","path":"/src/fleet"}]}]}`
	if code := api(t, ts, "PUT", "/api/groups", tok, body, &out); code != 200 {
		t.Fatalf("set: %d", code)
	}
	if len(out.Groups) != 2 {
		t.Fatalf("set answered %+v", out.Groups)
	}
	g := out.Groups[0]
	if g.ID == "" || !groupID.MatchString(g.ID) || g.Name != "klix pert" || g.Color != "blue" || len(g.Folders) != 2 || g.Folders[0] != (GroupFolder{"m1", "/src/a"}) {
		t.Fatalf("first group: %+v", g)
	}
	if g := out.Groups[1]; g.ID != "two" || len(g.Folders) != 1 || g.Folders[0].Path != "/src/fleet" {
		t.Fatalf("second group: %+v", g)
	}
	if m := next(); len(m.Groups) != 2 || m.Groups[0].ID != g.ID {
		t.Fatalf("live groups: %+v", m.Groups)
	}

	for name, bad := range map[string]string{
		"no name":      `{"groups":[{"name":" ","folders":[]}]}`,
		"long name":    `{"groups":[{"name":"` + strings.Repeat("x", maxGroupName+1) + `","folders":[]}]}`,
		"color":        `{"groups":[{"name":"a","color":"mauve","folders":[]}]}`,
		"relative":     `{"groups":[{"name":"a","folders":[{"machine":"m1","path":"src"}]}]}`,
		"no machine":   `{"groups":[{"name":"a","folders":[{"machine":"","path":"/src"}]}]}`,
		"id":           `{"groups":[{"id":"Bad Id","name":"a","folders":[]}]}`,
		"same id":      `{"groups":[{"id":"x","name":"a","folders":[]},{"id":"x","name":"b","folders":[]}]}`,
		"invalid json": `{"groups":`,
	} {
		if code := api(t, ts, "PUT", "/api/groups", tok, bad, nil); code != 400 {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}
	if code := api(t, ts, "PUT", "/api/groups", "", `{"groups":[]}`, nil); code != 401 && code != 403 {
		t.Fatalf("set without the token: %d", code)
	}

	// A new server reads the file, in the order it was given.
	st, err := openGroups(file)
	if err != nil || len(st.all()) != 2 || st.all()[1].ID != "two" {
		t.Fatalf("reopened: %+v %v", st.all(), err)
	}
	if code := api(t, ts, "PUT", "/api/groups", tok, `{"groups":[]}`, &out); code != 200 || len(out.Groups) != 0 {
		t.Fatalf("clear: %d %+v", code, out.Groups)
	}
	if st, _ := openGroups(file); len(st.all()) != 0 {
		t.Fatalf("cleared file: %+v", st.all())
	}
}

func TestFolderGroupsOff(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath})
	if code := api(t, ts, "PUT", "/api/groups", tok, `{"groups":[]}`, nil); code != 404 {
		t.Fatalf("without a file: %d, want 404", code)
	}
}
