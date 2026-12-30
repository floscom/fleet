package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/discovery"
)

// noise is n bytes gzip cannot make smaller.
func noise(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

func TestGzipPays(t *testing.T) {
	text := []byte(strings.Repeat("a line of a log, and one more\n", 20000))
	mixed := append(noise(4<<20), bytes.Repeat(text, 20)...) // an archive header says little
	for _, tt := range []struct {
		name string
		data []byte
		want bool
	}{
		{"empty", nil, false},
		{"tiny", text[:100], false},
		{"one sample", text[:5000], true},
		{"text", text, true},
		{"small noise", noise(5000), false},
		// Samples of these overlap: not to be taken for repeats.
		{"noise, a bit over a sample", noise(sampleSize + 100), false},
		{"noise, two samples", noise(2*sampleSize + 9000), false},
		{"noise", noise(3 << 20), false},
		{"noise, then text", mixed, true},
	} {
		if got := gzipPays(bytes.NewReader(tt.data), int64(len(tt.data))); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// wire is a daemon seen from the network: it counts the bytes of the
// uploads it gets and of the files it serves.
type wire struct {
	mu       sync.Mutex
	encoding string // Content-Encoding of the last one
	n        int64
	old      bool // answers nonces like a daemon that takes no gzip
}

func (c *wire) last() (string, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.encoding, c.n
}

type countBody struct {
	io.ReadCloser
	c *wire
}

func (b countBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.c.mu.Lock()
	b.c.n += int64(n)
	b.c.mu.Unlock()
	return n, err
}

type countResponse struct {
	http.ResponseWriter
	c *wire
}

func (w countResponse) Write(p []byte) (int, error) {
	w.c.mu.Lock()
	w.c.encoding = w.Header().Get("Content-Encoding")
	w.c.n += int64(len(p))
	w.c.mu.Unlock()
	return w.ResponseWriter.Write(p)
}

func (c *wire) server(t *testing.T, s *Server) *httptest.Server {
	h := s.handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/nonce" && c.old:
			nonce, _ := s.nonces.issue()
			writeJSON(w, http.StatusOK, map[string]string{"nonce": nonce})
			return
		case uploadPath(r.URL.Path):
			c.mu.Lock()
			c.encoding, c.n = r.Header.Get("Content-Encoding"), 0
			c.mu.Unlock()
			r.Body = countBody{r.Body, c}
		case strings.HasSuffix(r.URL.Path, "/raw"):
			c.mu.Lock()
			c.encoding, c.n = "", 0
			c.mu.Unlock()
			w = countResponse{w, c}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestGzipBetweenDaemons sends, uploads and downloads files between two
// daemons, and looks at what crossed the network.
func TestGzipBetweenDaemons(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	work := filepath.Join(dir, "work")
	os.MkdirAll(work, 0o755)

	bSrc := newFakeSource()
	bSrc.id = "b-id"
	bSrc.uploadDir = filepath.Join(dir, "b-uploads")
	bSrc.agent = &fleetv1.Agent{Id: "a1", Cwd: work}
	oldSrc := newFakeSource()
	oldSrc.id = "old-id"
	oldSrc.uploadDir = filepath.Join(dir, "old-uploads")
	now, old := &wire{}, &wire{old: true}
	var found []discovery.Found
	for c, src := range map[*wire]*fakeSource{now: bSrc, old: oldSrc} {
		s, _ := startServerWith(t, Options{Source: src, KeyPath: keyPath})
		id := src.id
		h, port := hostPort(t, c.server(t, s))
		found = append(found, discovery.Found{ServerID: id, Name: id, Addrs: []string{h}, WebPort: port})
	}
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	aSrc := newFakeSource()
	aSrc.id = "a-id"
	aSrc.uploadDir = filepath.Join(dir, "a-uploads")
	a := startServerOpts(t, Options{Source: aSrc, TokenPath: tokPath, KeyPath: keyPath,
		Browse: func(context.Context, time.Duration) ([]discovery.Found, error) { return found, nil }})
	waitPeers(t, a)

	text := []byte(strings.Repeat("a line of a log, and one more\n", 100000))
	clip := noise(3 << 20)
	textFile, clipFile := filepath.Join(work, "app.log"), filepath.Join(work, "clip.bin")
	os.WriteFile(textFile, text, 0o644)
	os.WriteFile(clipFile, clip, 0o644)

	check := func(what string, c *wire, gz bool, size int) {
		t.Helper()
		enc, n := c.last()
		switch {
		case gz && (enc != "gzip" || n == 0 || n > int64(size)/5):
			t.Errorf("%s: %d of %d bytes sent, encoding %q, want them gzipped", what, n, size, enc)
		case !gz && (enc != "" || n != int64(size)):
			t.Errorf("%s: %d of %d bytes sent, encoding %q, want them plain", what, n, size, enc)
		}
	}
	saved := func(what, path string, size int64, want []byte) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) || size != int64(len(want)) {
			t.Errorf("%s: saved %d bytes, said %d, want %d (%v)", what, len(got), size, len(want), err)
		}
	}

	// fleet cp.
	var r struct {
		Path, Error string
		Size        int64
	}
	send := func(path, host string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"path": path, "host": host})
		if code := api(t, a, "POST", "/api/send", tok, string(body), &r); code != 200 {
			t.Fatalf("send %s to %s: %d %+v", path, host, code, r)
		}
	}
	send(textFile, "old-id")
	saved("text to an older daemon", r.Path, r.Size, text)
	check("text to an older daemon", old, false, len(text))
	send(textFile, "b-id")
	saved("text", r.Path, r.Size, text)
	check("text", now, true, len(text))
	send(clipFile, "b-id")
	saved("clip", r.Path, r.Size, clip)
	check("clip", now, false, len(clip))

	// A dashboard's upload for the other machine.
	req, _ := http.NewRequest("POST", a.URL+"/api/hosts/b-id/uploads?name=big.csv", bytes.NewReader(text))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || resp.StatusCode != 201 {
		t.Fatalf("upload: %d %+v %v", resp.StatusCode, r, err)
	}
	saved("upload", r.Path, r.Size, text)
	check("upload", now, true, len(text))

	// Downloads: the browser gets the plain file and its size.
	for _, f := range []struct {
		path string
		data []byte
		gz   bool
	}{{textFile, text, true}, {clipFile, clip, false}} {
		show, _ := links(t, a, tok, "b-id", "a1", f.path)
		resp, got := get(t, a, show, "")
		if resp.StatusCode != 200 || got != string(f.data) || resp.ContentLength != int64(len(f.data)) || resp.Header.Get(rawSizeHeader) != "" {
			t.Errorf("download %s: %d, %d bytes, %v", f.path, resp.StatusCode, len(got), resp.Header)
		}
		check("download "+f.path, now, f.gz, len(f.data))
		// A part of it goes plain; unchanged, nothing does.
		if resp, got := get(t, a, show, "bytes=5-9"); resp.StatusCode != 206 || got != string(f.data[5:10]) {
			t.Errorf("part of %s: %d %q", f.path, resp.StatusCode, got)
		}
		check("part of "+f.path, now, false, 5)
		req, _ := http.NewRequest("GET", a.URL+show, nil)
		req.Header.Set("If-Modified-Since", resp.Header.Get("Last-Modified"))
		same, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		same.Body.Close()
		if same.StatusCode != http.StatusNotModified {
			t.Errorf("unchanged %s: %d", f.path, same.StatusCode)
		}
		check("unchanged "+f.path, now, false, 0)
	}
}

// TestSendTooLarge: a file over the limit is refused before it is sent.
func TestSendTooLarge(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	big := filepath.Join(dir, "big.log")
	f, _ := os.Create(big)
	if err := f.Truncate(maxUpload + 1); err != nil {
		t.Skip("no sparse files here:", err)
	}
	f.Close()
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	src := newFakeSource()
	src.id = "a-id"
	a := startServerOpts(t, Options{Source: src, TokenPath: tokPath, KeyPath: keyPath,
		Browse: func(context.Context, time.Duration) ([]discovery.Found, error) {
			return []discovery.Found{{ServerID: "b-id", Name: "b", Addrs: []string{"127.0.0.1"}, WebPort: 1}}, nil
		}})
	var e struct{ Error string }
	if code := api(t, a, "POST", "/api/send", tok, `{"path":"`+big+`","host":"b"}`, &e); code != 413 || !strings.Contains(e.Error, "4 GiB") {
		t.Fatalf("send: %d %+v", code, e)
	}
}

// TestSignedGzipUpload: the signature is over the file, not over how it
// was sent, and nothing damaged is kept.
func TestSignedGzipUpload(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	key, _ := LoadOrCreateToken(keyPath)
	src := newFakeSource()
	src.id = "b-id"
	src.uploadDir = filepath.Join(dir, "uploads")
	ts := startServerOpts(t, Options{Source: src, KeyPath: keyPath})
	pack := func(s string) string {
		b, err := io.ReadAll(gzipped(strings.NewReader(s)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	sum := sha256.Sum256([]byte("the log"))
	good := pack("the log")
	for _, tt := range []struct {
		name, body, encoding string
		want                 int
	}{
		{"good", good, "gzip", 201},
		{"another file", pack("tampered"), "gzip", 401},
		{"more after it", good + pack("!"), "gzip", 401},
		{"cut short", good[:len(good)-6], "gzip", 400},
		{"not gzip", "the log", "gzip", 400},
		{"encoding dropped", good, "", 401},
	} {
		nonce := getNonce(t, ts)
		req, _ := http.NewRequest("POST", ts.URL+"/api/uploads?name=app.log", strings.NewReader(tt.body))
		mac := peerMACSum(key, "b-id", nonce, "POST", req.URL.RequestURI(), sum[:])
		req.Header.Set("Authorization", peerScheme+nonce+"."+hex.EncodeToString(mac))
		req.Header.Set(bodyHashHeader, hex.EncodeToString(sum[:]))
		if tt.encoding != "" {
			req.Header.Set("Content-Encoding", tt.encoding)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s: %d, want %d", tt.name, resp.StatusCode, tt.want)
		}
	}
	if entries, _ := os.ReadDir(src.uploadDir); len(entries) != 1 {
		t.Errorf("upload dir holds %d files, want 1", len(entries))
	}
}
