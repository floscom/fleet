package web

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

// api sends method path with an optional bearer token and JSON body, and
// decodes the JSON reply into out (if non-nil).
func api(t *testing.T, ts *httptest.Server, method, path, token, body string, out any) int {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s %s: content type %q", method, path, ct)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: decode: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

func TestToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	tok, err := LoadOrCreateToken(path)
	if err != nil || len(tok) != 64 {
		t.Fatalf("token %q: %v", tok, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", fi, err)
	}
	if again, _ := LoadOrCreateToken(path); again != tok {
		t.Fatal("LoadOrCreateToken replaced an existing token")
	}
	if rotated, _ := RotateToken(path); rotated == tok || len(rotated) != 64 {
		t.Fatalf("rotated token %q", rotated)
	}
}

func TestAdminAuth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	src := newFakeSource()
	ts := startServerToken(t, src, path)

	var sess struct{ Admin bool }
	// No token file yet: nobody is admin, not even with an empty token.
	if code := api(t, ts, "GET", "/api/session", "x", "", &sess); code != 200 || sess.Admin {
		t.Fatalf("session without token file: %d %+v", code, sess)
	}
	tok, err := LoadOrCreateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token string
		admin bool
	}{{"", false}, {"wrong", false}, {tok[:63], false}, {tok, true}} {
		if code := api(t, ts, "GET", "/api/session", tc.token, "", &sess); code != 200 || sess.Admin != tc.admin {
			t.Fatalf("session with %q: %d %+v", tc.token, code, sess)
		}
	}

	// Every admin route refuses a missing or wrong token.
	for _, rt := range [][2]string{{"GET", "/api/fs"}, {"GET", "/api/adapters"}, {"GET", "/api/usage"}, {"GET", "/api/tokens"}, {"GET", "/api/host"}, {"GET", "/api/roots"}, {"POST", "/api/roots"},
		{"PUT", "/api/roots/code"}, {"DELETE", "/api/roots/code"}, {"GET", "/api/join"}, {"GET", "/api/hosts/peer-id/fs"}} {
		for _, bad := range []string{"", "wrong"} {
			var e struct{ Error string }
			if code := api(t, ts, rt[0], rt[1], bad, `{"path":"/"}`, &e); code != 401 || e.Error == "" {
				t.Fatalf("%s %s with %q: %d %+v", rt[0], rt[1], bad, code, e)
			}
		}
	}
	if len(src.added)+len(src.updated)+len(src.removed) != 0 {
		t.Fatalf("source changed without auth: %v %v %v", src.added, src.updated, src.removed)
	}

	// A cookie is not a credential.
	req, _ := http.NewRequest("POST", ts.URL+"/api/roots", strings.NewReader(`{"path":"/"}`))
	req.AddCookie(&http.Cookie{Name: "token", Value: tok})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("cookie auth: %d", resp.StatusCode)
	}

	// Rotating the token signs the old one out without a restart.
	if _, err := RotateToken(path); err != nil {
		t.Fatal(err)
	}
	if api(t, ts, "GET", "/api/session", tok, "", &sess); sess.Admin {
		t.Fatal("old token still admin after rotation")
	}
}

func TestUnlock(t *testing.T) {
	dir := t.TempDir()
	tokPath, keyPath := filepath.Join(dir, "web-token"), filepath.Join(dir, "fleet-key")
	ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, KeyPath: keyPath})
	unlock := func(body string) (int, string) {
		t.Helper()
		var v struct{ Token, Error string }
		code := api(t, ts, "POST", "/api/unlock", "", body, &v)
		return code, v.Token
	}

	key := strings.Repeat("5b", 32)
	// No key file yet: nothing unlocks.
	if code, tok := unlock(`{"key":"` + key + `"}`); code != 403 || tok != "" {
		t.Fatalf("unlock without key file: %d %q", code, tok)
	}
	must(t, SetToken(keyPath, key))

	// The fleet key unlocks and creates the admin token.
	code, tok := unlock(`{"key":" ` + key + `\n"}`)
	if code != 200 || !ValidKey(tok) || tok == key {
		t.Fatalf("unlock with fleet key: %d %q", code, tok)
	}
	if want, _ := readToken(tokPath); want != tok {
		t.Fatalf("unlock gave %q, token file holds %q", tok, want)
	}
	var sess struct{ Admin bool }
	if api(t, ts, "GET", "/api/session", tok, "", &sess); !sess.Admin {
		t.Fatal("token from unlock is not admin")
	}
	// So does the admin token itself, also one set by hand.
	if code, again := unlock(`{"key":"` + tok + `"}`); code != 200 || again != tok {
		t.Fatalf("unlock with admin token: %d %q", code, again)
	}
	must(t, os.WriteFile(tokPath, []byte("Ab3\n"), 0o600))
	if code, again := unlock(`{"key":"Ab3"}`); code != 200 || again != "Ab3" {
		t.Fatalf("unlock with a short admin token: %d %q", code, again)
	}
	if code, _ := unlock(`{"key":"ab3"}`); code != 403 {
		t.Fatalf("unlock with a short token in the wrong case: %d", code)
	}

	for _, bad := range []string{`{"key":""}`, `{"key":"` + key[:63] + `"}`, `{"key":"` + strings.ToUpper(key) + `"}`, `{}`} {
		if code, tok := unlock(bad); code != 403 || tok != "" {
			t.Fatalf("unlock %s: %d %q", bad, code, tok)
		}
	}
	if code, _ := unlock(`not json`); code != 400 {
		t.Fatalf("unlock with bad JSON: %d", code)
	}
	if code := api(t, ts, "GET", "/api/unlock", "", "", nil); code != 405 {
		t.Fatalf("GET /api/unlock: %d", code)
	}

	// A daemon without admin access has nothing to unlock.
	off := startServerOpts(t, Options{Source: newFakeSource(), KeyPath: keyPath})
	if code := api(t, off, "POST", "/api/unlock", "", `{"key":"`+key+`"}`, nil); code != 404 {
		t.Fatalf("unlock without TokenPath: %d", code)
	}
}

func TestAdminRoots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	src := newFakeSource()
	ts := startServerToken(t, src, path)

	var added struct{ Root Root }
	code := api(t, ts, "POST", "/api/roots", tok, `{"path":"/srv/code","name":" api ","adapters":["claude"],"trust":true}`, &added)
	if code != 201 || added.Root.Name != "api" || added.Root.Path != "/srv/code" || !added.Root.Trust {
		t.Fatalf("add: %d %+v", code, added)
	}
	want := &fleetv1.AddRootRequest{Path: "/srv/code", Name: "api", Adapters: []string{"claude"}, Trust: true}
	if len(src.added) != 1 || !reflect.DeepEqual(src.added[0].Adapters, want.Adapters) ||
		src.added[0].Path != want.Path || src.added[0].Name != want.Name || !src.added[0].Trust {
		t.Fatalf("source got %v", src.added)
	}

	var e struct{ Error string }
	if code := api(t, ts, "POST", "/api/roots", tok, `{nope`, &e); code != 400 {
		t.Fatalf("bad JSON: %d %+v", code, e)
	}
	// User errors keep their status and message; others are hidden.
	src.addErr = &Error{Status: 400, Msg: "/srv/code is already root \"api\""}
	if code := api(t, ts, "POST", "/api/roots", tok, `{"path":"/srv/code"}`, &e); code != 400 || !strings.Contains(e.Error, "already root") {
		t.Fatalf("duplicate: %d %+v", code, e)
	}
	src.addErr = io.ErrUnexpectedEOF
	if code := api(t, ts, "POST", "/api/roots", tok, `{"path":"/srv/code"}`, &e); code != 500 || e.Error != "internal error" {
		t.Fatalf("internal: %d %+v", code, e)
	}

	var updated struct{ Root Root }
	if code := api(t, ts, "PUT", "/api/roots/my%20root", tok, `{"path":"/srv/new","name":" renamed ","adapters":["claude"],"trust":true}`, &updated); code != 200 || updated.Root.Name != "renamed" || updated.Root.Path != "/srv/new" || !updated.Root.Trust {
		t.Fatalf("update: %d %+v", code, updated)
	}
	if len(src.updated) != 1 || src.updated[0].name != "my root" || src.updated[0].req.Name != "renamed" || src.updated[0].req.Path != "/srv/new" || !reflect.DeepEqual(src.updated[0].req.Adapters, []string{"claude"}) || !src.updated[0].req.Trust {
		t.Fatalf("source got updates %v", src.updated)
	}
	if code := api(t, ts, "PUT", "/api/roots/code", tok, `{nope`, &e); code != 400 || len(src.updated) != 1 {
		t.Fatalf("bad update JSON: %d %+v", code, e)
	}
	src.updateErr = &Error{Status: 404, Msg: `unknown root "gone"`}
	if code := api(t, ts, "PUT", "/api/roots/gone", tok, `{"path":"/srv/new"}`, &e); code != 404 || !strings.Contains(e.Error, "gone") {
		t.Fatalf("update unknown: %d %+v", code, e)
	}
	src.updateErr = &Error{Status: 400, Msg: `root "code" already exists`}
	if code := api(t, ts, "PUT", "/api/roots/my%20root", tok, `{"path":"/srv/new","name":"code"}`, &e); code != 400 || !strings.Contains(e.Error, "already exists") {
		t.Fatalf("update duplicate: %d %+v", code, e)
	}
	src.updateErr = io.ErrUnexpectedEOF
	if code := api(t, ts, "PUT", "/api/roots/code", tok, `{"path":"/srv/new"}`, &e); code != 500 || e.Error != "internal error" {
		t.Fatalf("update internal: %d %+v", code, e)
	}

	if code := api(t, ts, "DELETE", "/api/roots/my%20root", tok, "", nil); code != 204 {
		t.Fatalf("remove: %d", code)
	}
	src.removeErr = &Error{Status: 404, Msg: `unknown root "gone"`}
	if code := api(t, ts, "DELETE", "/api/roots/gone", tok, "", &e); code != 404 || !strings.Contains(e.Error, "gone") {
		t.Fatalf("remove unknown: %d %+v", code, e)
	}
	if !reflect.DeepEqual(src.removed, []string{"my root", "gone"}) {
		t.Fatalf("removed %v", src.removed)
	}
	var roots struct{ Roots []Root }
	if code := api(t, ts, "GET", "/api/roots", tok, "", &roots); code != 200 || len(roots.Roots) != 1 || roots.Roots[0].Name != "code" {
		t.Fatalf("GET /api/roots: %d %+v", code, roots)
	}

	var ad struct{ Adapters []Adapter }
	if code := api(t, ts, "GET", "/api/adapters", tok, "", &ad); code != 200 || len(ad.Adapters) != 1 || ad.Adapters[0].ID != "claude" {
		t.Fatalf("adapters: %d %+v", code, ad)
	}
	var us struct{ Agents []AgentUsage }
	if code := api(t, ts, "GET", "/api/usage", tok, "", &us); code != 200 || len(us.Agents) != 1 ||
		us.Agents[0].Plan != "max 20x" || len(us.Agents[0].Limits) != 1 || us.Agents[0].Limits[0].Percent != 18 {
		t.Fatalf("usage: %d %+v", code, us)
	}
	var hs struct{ Host HostStats }
	if code := api(t, ts, "GET", "/api/host", tok, "", &hs); code != 200 || hs.Host.Hostname != "studio" || hs.Host.CPUs != 8 ||
		hs.Host.Load != [3]float64{1.5, 0, 0} || hs.Host.MemoryAvailable != 40 || len(hs.Host.Disks) != 1 || hs.Host.Disks[0].Used != 9 {
		t.Fatalf("host: %d %+v", code, hs)
	}
	var tr TokenReport
	if code := api(t, ts, "GET", "/api/tokens", tok, "", &tr); code != 200 || tr.Days != 7 {
		t.Fatalf("tokens: %d %+v", code, tr)
	}
	if code := api(t, ts, "GET", "/api/tokens?days=0", tok, "", &tr); code != 200 || tr.Days != 0 {
		t.Fatalf("tokens ever: %d %+v", code, tr)
	}
	for _, bad := range []string{"-1", "x", "99999"} {
		var e struct{ Error string }
		if code := api(t, ts, "GET", "/api/tokens?days="+bad, tok, "", &e); code != 400 || e.Error == "" {
			t.Errorf("days=%s: %d %+v", bad, code, e)
		}
	}
	for _, rest := range []string{"host", "tokens"} {
		if !forwardable("GET", rest) {
			t.Errorf("GET %s is not forwarded to other fleets", rest)
		}
	}
}

func TestAdminListDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, newFakeSource(), path)

	dir := t.TempDir()
	for _, d := range []string{"beta", "Alpha", ".hidden", "repo/.git", "wt"} {
		must(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	must(t, os.WriteFile(filepath.Join(dir, "wt", ".git"), nil, 0o644)) // a worktree's .git file
	must(t, os.WriteFile(filepath.Join(dir, "file.txt"), nil, 0o644))
	must(t, os.Symlink(filepath.Join(dir, "beta"), filepath.Join(dir, "link")))
	must(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "broken")))
	must(t, os.Symlink(filepath.Join(dir, "file.txt"), filepath.Join(dir, "filelink")))
	real, _ := filepath.EvalSymlinks(dir)

	var got Dir
	if code := api(t, ts, "GET", "/api/fs?path="+dir, tok, "", &got); code != 200 {
		t.Fatalf("list: %d", code)
	}
	want := []DirEntry{{"Alpha", false}, {"beta", false}, {"link", false}, {"repo", true}, {"wt", true}}
	if got.Path != real || got.Parent != filepath.Dir(real) || !reflect.DeepEqual(got.Entries, want) || got.Truncated {
		t.Fatalf("list: %+v", got)
	}
	api(t, ts, "GET", "/api/fs?hidden=1&path="+dir, tok, "", &got)
	if len(got.Entries) != 6 || got.Entries[0].Name != ".hidden" {
		t.Fatalf("hidden: %+v", got.Entries)
	}
	// Through a symlink, the listing names the real folder.
	api(t, ts, "GET", "/api/fs?path="+filepath.Join(dir, "link"), tok, "", &got)
	if got.Path != filepath.Join(real, "beta") {
		t.Fatalf("symlinked path %q", got.Path)
	}
	api(t, ts, "GET", "/api/fs?path=/", tok, "", &got)
	if got.Path != "/" || got.Parent != "" {
		t.Fatalf("root: %+v", got)
	}
	// No path: the home directory.
	home, _ := os.UserHomeDir()
	api(t, ts, "GET", "/api/fs", tok, "", &got)
	if realHome, _ := filepath.EvalSymlinks(home); got.Path != realHome || got.Home != home {
		t.Fatalf("home: %+v", got)
	}

	// No path with a work folder: the work folder.
	src := newFakeSource()
	src.workDir = filepath.Join(real, "Alpha")
	ts2 := startServerToken(t, src, path)
	api(t, ts2, "GET", "/api/fs", tok, "", &got)
	if got.Path != src.workDir || got.Work != src.workDir || got.Home != home {
		t.Fatalf("work folder: %+v", got)
	}

	var e struct{ Error string }
	for p, status := range map[string]int{
		"relative/dir":                 400,
		filepath.Join(dir, "missing"):  404,
		filepath.Join(dir, "file.txt"): 400,
		filepath.Join(dir, "broken"):   404,
	} {
		if code := api(t, ts, "GET", "/api/fs?path="+p, tok, "", &e); code != status || e.Error == "" {
			t.Errorf("%s: %d %+v, want %d", p, code, e, status)
		}
	}
}

func TestAdminMakeDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, newFakeSource(), path)

	dir := t.TempDir()
	real, _ := filepath.EvalSymlinks(dir)
	must(t, os.WriteFile(filepath.Join(dir, "file.txt"), nil, 0o644))
	var got struct{ Path string }
	// The folders leading to it are made too.
	if code := api(t, ts, "POST", "/api/fs", tok, `{"path":"`+filepath.Join(dir, "a", "new")+`/"}`, &got); code != 201 || got.Path != filepath.Join(real, "a", "new") {
		t.Fatalf("make: %d %+v", code, got)
	}
	if fi, err := os.Stat(got.Path); err != nil || !fi.IsDir() {
		t.Fatalf("made: %v %v", fi, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	realHome, _ := filepath.EvalSymlinks(home)
	if code := api(t, ts, "POST", "/api/fs", tok, `{"path":" ~/proj "}`, &got); code != 201 || got.Path != filepath.Join(realHome, "proj") {
		t.Fatalf("under home: %d %+v", code, got)
	}

	var e struct{ Error string }
	for body, status := range map[string]int{
		`{"path":"` + filepath.Join(dir, "a") + `"}`:               409, // exists
		`{"path":"` + filepath.Join(dir, "file.txt") + `"}`:        409,
		`{"path":"` + filepath.Join(dir, "file.txt", "sub") + `"}`: 400,
		`{"path":"relative/dir"}`:                                  400,
		`{"path":""}`:                                              400,
		`not json`:                                                 400,
	} {
		if code := api(t, ts, "POST", "/api/fs", tok, body, &e); code != status || e.Error == "" {
			t.Errorf("%s: %d %+v, want %d", body, code, e, status)
		}
	}
	if code := api(t, ts, "POST", "/api/fs", "", `{"path":"`+filepath.Join(dir, "nope")+`"}`, &e); code != 401 {
		t.Fatalf("without the token: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("made without the token: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAdminWorkDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	src := newFakeSource()
	src.workDir = "/home/me"
	ts := startServerToken(t, src, path)

	var roots struct {
		Roots   []Root
		WorkDir string
	}
	if code := api(t, ts, "GET", "/api/roots", tok, "", &roots); code != 200 || roots.WorkDir != "/home/me" || len(roots.Roots) != 1 {
		t.Fatalf("roots: %d %+v", code, roots)
	}
	var set struct{ WorkDir string }
	if code := api(t, ts, "PUT", "/api/workdir", tok, `{"path":"/srv/data"}`, &set); code != 200 || set.WorkDir != "/srv/data" {
		t.Fatalf("set: %d %+v", code, set)
	}
	if code := api(t, ts, "PUT", "/api/workdir", "", `{"path":"/x"}`, nil); code != 401 && code != 403 {
		t.Fatalf("set without the token: %d", code)
	}
	src.workErr = &Error{http.StatusNotFound, "/nope: no such folder"}
	var e struct{ Error string }
	if code := api(t, ts, "PUT", "/api/workdir", tok, `{"path":"/nope"}`, &e); code != 404 || e.Error == "" {
		t.Fatalf("bad folder: %d %+v", code, e)
	}
	if !forwardable(http.MethodPut, "workdir") || forwardable(http.MethodDelete, "workdir") {
		t.Fatal("PUT workdir must reach other machines, DELETE not")
	}
}
