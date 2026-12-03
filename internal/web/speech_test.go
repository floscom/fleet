package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"fleet/internal/discovery"
)

// heard is what the fake speech service received.
type heard struct {
	path, file, fileType, model, format string
	audio                               []byte
}

// fakeSpeech is a speech service like OpenAI's: it answers text, or fail
// with status and reply when status is set.
func fakeSpeech(t *testing.T, text string, status int, reply string) (*httptest.Server, *heard) {
	t.Helper()
	got := &heard{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path = r.URL.Path
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			t.Errorf("speech service: %v", err)
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Errorf("speech service: no file: %v", err)
		} else {
			got.file, got.fileType = h.Filename, h.Header.Get("Content-Type")
			got.audio, _ = io.ReadAll(f)
		}
		got.model, got.format = r.FormValue("model"), r.FormValue("response_format")
		if status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, reply)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"text": text})
	}))
	t.Cleanup(ts.Close)
	return ts, got
}

// postAudio POSTs audio of type ctype to path and returns the status and
// the decoded reply.
func postAudio(t *testing.T, ts *httptest.Server, path, token, ctype string, audio []byte) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+path, bytes.NewReader(audio))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestTranscribe(t *testing.T) {
	speech, got := fakeSpeech(t, " Hello, fleet. \n", 0, "")
	tokPath := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath,
		Speech: Speech{Endpoint: speech.URL + "/v1/", Model: "fluid"}})

	// More than the 64 KB other requests may carry.
	audio := bytes.Repeat([]byte("RIFF"), 50_000)
	code, out := postAudio(t, ts, "/api/transcribe", tok, "audio/wav", audio)
	if code != 200 || out["text"] != "Hello, fleet." {
		t.Fatalf("transcribe: %d %v", code, out)
	}
	if got.path != "/v1/audio/transcriptions" || got.file != "speech.wav" || got.fileType != "audio/wav" ||
		got.model != "fluid" || got.format != "json" || !bytes.Equal(got.audio, audio) {
		t.Fatalf("the service got %s %s %s model=%q format=%q, %d bytes", got.path, got.file, got.fileType, got.model, got.format, len(got.audio))
	}

	// The name follows the type; an unknown type is sent as WAV.
	for ctype, name := range map[string]string{"audio/webm;codecs=opus": "speech.webm", "audio/mp4": "speech.m4a", "application/octet-stream": "speech.wav", "": "speech.wav"} {
		if code, out := postAudio(t, ts, "/api/transcribe", tok, ctype, []byte("x")); code != 200 || got.file != name {
			t.Errorf("%q: %d %v, sent as %s", ctype, code, out, got.file)
		}
	}

	if code, _ := postAudio(t, ts, "/api/transcribe", "", "audio/wav", audio); code != 401 {
		t.Errorf("without token: %d", code)
	}
	if code, out := postAudio(t, ts, "/api/transcribe", tok, "audio/wav", nil); code != 400 {
		t.Errorf("no audio: %d %v", code, out)
	}
	if code, out := postAudio(t, ts, "/api/transcribe", tok, "audio/wav", make([]byte, maxSpeech+1)); code != 413 {
		t.Errorf("too long: %d %v", code, out)
	}

	var sess map[string]bool
	if api(t, ts, "GET", "/api/session", tok, "", &sess); !sess["admin"] || !sess["speech"] {
		t.Errorf("session with token: %v", sess)
	}
	if api(t, ts, "GET", "/api/session", "", "", &sess); sess["admin"] || sess["speech"] {
		t.Errorf("session without token: %v", sess)
	}
}

func TestTranscribeFails(t *testing.T) {
	tokPath := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(tokPath)

	// The service's own reason reaches the dashboard, in OpenAI's shape or FastAPI's.
	for reply, reason := range map[string]string{
		`{"error":{"message":"could not read the audio","code":400}}`: "could not read the audio",
		`{"detail":"Not Found"}`: "Not Found",
		`not json`:               "no reason given",
	} {
		speech, _ := fakeSpeech(t, "", 400, reply)
		ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, Speech: Speech{Endpoint: speech.URL}})
		code, out := postAudio(t, ts, "/api/transcribe", tok, "audio/wav", []byte("x"))
		if msg, _ := out["error"].(string); code != 502 || !strings.Contains(msg, reason) {
			t.Errorf("%s: %d %v", reply, code, out)
		}
	}

	// A service that is down.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	ts := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, Speech: Speech{Endpoint: down.URL}})
	if code, out := postAudio(t, ts, "/api/transcribe", tok, "audio/wav", []byte("x")); code != 502 {
		t.Errorf("service down: %d %v", code, out)
	}

	// No service on this machine.
	ts = startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath})
	if code, out := postAudio(t, ts, "/api/transcribe", tok, "audio/wav", []byte("x")); code != 404 {
		t.Errorf("no service: %d %v", code, out)
	}
	var sess map[string]bool
	if api(t, ts, "GET", "/api/session", tok, "", &sess); !sess["admin"] || sess["speech"] {
		t.Errorf("session without a service: %v", sess)
	}
}

// A dashboard whose machine has no speech service uses another machine's.
func TestTranscribeThroughPeer(t *testing.T) {
	speech, got := fakeSpeech(t, "from the other machine", 0, "")
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	bSrc := newFakeSource()
	bSrc.id = "b-id"
	b := startServerOpts(t, Options{Source: bSrc, KeyPath: keyPath, Speech: Speech{Endpoint: speech.URL}})
	h, port := hostPort(t, b)
	found := []discovery.Found{{ServerID: "b-id", Name: "b", Addrs: []string{h}, WebPort: port}}
	tokPath := filepath.Join(dir, "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	a := startServerOpts(t, Options{Source: newFakeSource(), TokenPath: tokPath, KeyPath: keyPath,
		Browse: func(context.Context, time.Duration) ([]discovery.Found, error) { return found, nil }})

	// Peers are known once a browser is connected and the browse is done.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL(a), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {a.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	for {
		var m msg
		if err := wsjson.Read(ctx, ws, &m); err != nil {
			t.Fatal(err)
		}
		if m.Type == "peers" && m.Complete {
			break
		}
	}

	var sess map[string]bool
	if api(t, a, "GET", "/api/session", tok, "", &sess); sess["speech"] {
		t.Errorf("a has no service: %v", sess)
	}
	if api(t, a, "GET", "/api/hosts/b-id/session", tok, "", &sess); !sess["admin"] || !sess["speech"] {
		t.Errorf("b has one: %v", sess)
	}
	// Past the 64 KB of other forwarded requests; the type survives in ?type=.
	audio := bytes.Repeat([]byte("webm"), 100_000)
	code, out := postAudio(t, a, "/api/hosts/b-id/transcribe?type=audio%2Fwebm%3Bcodecs%3Dopus", tok, "audio/webm;codecs=opus", audio)
	if code != 200 || out["text"] != "from the other machine" || !bytes.Equal(got.audio, audio) || got.file != "speech.webm" {
		t.Fatalf("through b: %d %v, the service got %d bytes as %s", code, out, len(got.audio), got.file)
	}
}
