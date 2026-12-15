package web

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/discovery"
)

// links asks ts for the links of a file, as the page does.
func links(t *testing.T, ts *httptest.Server, tok, host, agent, path string) (show, save string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"host": host, "agent": agent, "path": path})
	var l struct{ URL, Download string }
	if code := api(t, ts, "POST", "/api/links", tok, string(body), &l); code != 200 || l.URL == "" || l.Download == "" {
		t.Fatalf("links: %d %+v", code, l)
	}
	return l.URL, l.Download
}

// get fetches uri without a token, as a <video> does.
func get(t *testing.T, ts *httptest.Server, uri, ranges string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+uri, nil)
	if ranges != "" {
		req.Header.Set("Range", ranges)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

// bigVideo writes a video one byte too large for apiFile: a hole between
// its first bytes and its last.
func bigVideo(t *testing.T, path string) (size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	size = maxFile + 1
	f.WriteString("\x00\x00\x00\x18ftypmp42")
	if _, err := f.WriteAt([]byte("the end"), size-7); err != nil {
		t.Fatal(err)
	}
	return size
}

func TestRawLinks(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	os.MkdirAll(dir, 0o755)
	video := filepath.Join(dir, "Grüße & co.mp4")
	size := bigVideo(t, video)
	os.WriteFile(filepath.Join(base, "secret.txt"), []byte("secret"), 0o644)
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", Cwd: dir}
	tokPath := filepath.Join(base, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	s, ts := startServerWith(t, Options{Source: src, TokenPath: tokPath})

	var fr fileReply
	if code := api(t, ts, "GET", "/api/agents/a1/file?path="+url.QueryEscape(video), tok, "", &fr); code != 200 || !fr.Big || fr.Data != nil || fr.Type != "video/mp4" {
		t.Fatalf("file: %d big=%v type=%q, %d bytes", code, fr.Big, fr.Type, len(fr.Data))
	}

	show, save := links(t, ts, tok, "", "a1", video)
	resp, body := get(t, ts, show, "bytes=-7")
	if resp.StatusCode != 206 || body != "the end" || resp.Header.Get("Content-Type") != "video/mp4" ||
		resp.Header.Get("Content-Range") != "bytes "+strconv.FormatInt(size-7, 10)+"-"+strconv.FormatInt(size-1, 10)+"/"+strconv.FormatInt(size, 10) {
		t.Fatalf("range: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if d := resp.Header.Get("Content-Disposition"); d != "inline; filename*=utf-8''Gr%C3%BC%C3%9Fe%20&%20co.mp4" {
		t.Errorf("disposition %q", d)
	}
	if resp, body = get(t, ts, save, ""); resp.StatusCode != 200 || int64(len(body)) != size || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("download: %d, %d bytes, %v", resp.StatusCode, len(body), resp.Header)
	}

	// A link opens its file only, and only while it works.
	late := "/api/agents/a1/raw?exp=" + strconv.FormatInt(time.Now().Add(-time.Second).Unix(), 10) + "&path=" + url.QueryEscape(video)
	for name, uri := range map[string]string{
		"no signature":     strings.Split(show, sigParam)[0],
		"another file":     strings.Replace(show, "co.mp4", "new.mp4", 1),
		"later expiry":     strings.Replace(show, "exp=", "exp=1", 1),
		"another route":    strings.Replace(show, "/raw?", "/file?", 1),
		"something added":  show + "&path=" + url.QueryEscape(filepath.Join(base, "secret.txt")),
		"bad signature":    strings.Split(show, sigParam)[0] + sigParam + "zz",
		"empty signature":  strings.Split(show, sigParam)[0] + sigParam,
		"expired":          late + sigParam + hex.EncodeToString(s.linkMAC(tok, late)),
		"other daemon key": strings.Split(show, sigParam)[0] + sigParam + hex.EncodeToString((&Server{}).linkMAC(tok, strings.Split(show, sigParam)[0])),
	} {
		if resp, _ := get(t, ts, uri, ""); resp.StatusCode != 401 {
			t.Errorf("%s: %d, want 401", name, resp.StatusCode)
		}
	}
	if resp, err := http.Post(ts.URL+show, "", nil); err != nil || resp.StatusCode != 401 {
		t.Errorf("POST: %v %v", resp, err)
	}
	// Signing needs the token; what may be read is checked on reading.
	if code := api(t, ts, "POST", "/api/links", "", `{"agent":"a1","path":"/x"}`, nil); code != 401 {
		t.Errorf("links without the token: %d", code)
	}
	if code := api(t, ts, "POST", "/api/links", tok, `{"agent":"a1","path":"x"}`, nil); code != 400 {
		t.Errorf("relative path: %d", code)
	}
	for path, want := range map[string]int{
		filepath.Join(base, "secret.txt"): 404,
		filepath.Join(dir, "missing.mp4"): 404,
		dir:                               400,
	} {
		uri, _ := links(t, ts, tok, "", "a1", path)
		if resp, body := get(t, ts, uri, ""); resp.StatusCode != want || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: %d %s, want %d", path, resp.StatusCode, body, want)
		}
	}
	// `fleet web --rotate` ends the links given out.
	RotateToken(tokPath)
	if resp, _ := get(t, ts, show, "bytes=0-0"); resp.StatusCode != 401 {
		t.Errorf("after a new token: %d", resp.StatusCode)
	}
}

func TestRawType(t *testing.T) {
	for _, tt := range []struct {
		typ  string
		text bool
		want string
	}{
		{"video/mp4", false, "video/mp4"},
		{"video/quicktime", false, "video/quicktime"},
		{"audio/x-wav", false, "audio/x-wav"},
		{"image/png", false, "image/png"},
		{"application/pdf", true, "application/pdf"},
		{"video/mp2t", true, plainText}, // a .ts of TypeScript
		{"text/html; charset=utf-8", true, plainText},
		{"text/html; charset=utf-8", false, anyBytes},
		{"image/svg+xml", true, plainText},
		{"image/svg+xml", false, anyBytes},
		{"application/zip", false, anyBytes},
		{"", false, anyBytes},
	} {
		if got := rawType(tt.typ, tt.text); got != tt.want {
			t.Errorf("rawType(%q, %v) = %q, want %q", tt.typ, tt.text, got, tt.want)
		}
	}
}

// TestRawRelayed plays a video of a session on another machine.
func TestRawRelayed(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	work := filepath.Join(dir, "work")
	os.MkdirAll(work, 0o755)
	video := filepath.Join(work, "clip.mp4")
	size := bigVideo(t, video)
	bSrc := newFakeSource()
	bSrc.id = "b-id"
	bSrc.agent = &fleetv1.Agent{Id: "a1", Cwd: work}
	b := startServerOpts(t, Options{Source: bSrc, KeyPath: keyPath})
	// old is a daemon without the raw route.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/nonce" {
			writeJSON(w, http.StatusOK, map[string]string{"nonce": "n"})
			return
		}
		http.NotFound(w, r)
	}))
	defer old.Close()
	bHost, bPort := hostPort(t, b)
	oldHost, oldPort := hostPort(t, old)
	found := []discovery.Found{
		{ServerID: "b-id", Name: "b", Addrs: []string{bHost}, WebPort: bPort},
		{ServerID: "old-id", Name: "old", Addrs: []string{oldHost}, WebPort: oldPort},
	}
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	a := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, KeyPath: keyPath,
		Browse: func(context.Context, time.Duration) ([]discovery.Found, error) { return found, nil }})
	waitPeers(t, a)

	show, save := links(t, a, tok, "b-id", "a1", video)
	resp, body := get(t, a, show, "bytes=-7")
	if resp.StatusCode != 206 || body != "the end" || resp.ContentLength != 7 || resp.Header.Get("Content-Type") != "video/mp4" || resp.Header.Get("Content-Range") == "" {
		t.Fatalf("range: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp, body = get(t, a, save, ""); resp.StatusCode != 200 || int64(len(body)) != size || resp.ContentLength != size || resp.Header.Get("Content-Disposition") != "attachment; filename=clip.mp4" {
		t.Fatalf("download: %d, %d bytes, %v", resp.StatusCode, len(body), resp.Header)
	}
	if resp, _ = get(t, a, show, "bytes="+strconv.FormatInt(size, 10)+"-"); resp.StatusCode != 416 {
		t.Errorf("range past the end: %d", resp.StatusCode)
	}
	missing, _ := links(t, a, tok, "b-id", "a1", filepath.Join(work, "missing.mp4"))
	if resp, body = get(t, a, missing, ""); resp.StatusCode != 404 || !strings.Contains(body, "not a file of this session") && !strings.Contains(body, "gone") {
		t.Errorf("missing: %d %s", resp.StatusCode, body)
	}
	onOld, _ := links(t, a, tok, "old-id", "a1", video)
	if resp, body = get(t, a, onOld, ""); resp.StatusCode != 404 || !strings.Contains(body, "not supported by the fleet version there") {
		t.Errorf("older daemon: %d %s", resp.StatusCode, body)
	}
	// The link is this daemon's: the other one does not take it.
	if resp, _ = get(t, b, strings.Replace(show, "/hosts/b-id", "", 1), ""); resp.StatusCode != 401 {
		t.Errorf("link used on the peer: %d", resp.StatusCode)
	}
}
