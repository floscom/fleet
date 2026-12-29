package web

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

// TestAgentsReply checks that the list of sessions, which the page asks for
// every few seconds, comes gzipped to a client that takes it, and answers
// 304 as long as it is the same.
func TestAgentsReply(t *testing.T) {
	src := newFakeSource()
	src.agent = &fleetv1.Agent{Id: "a1", Name: "one", Title: strings.Repeat("a long title ", 200)}
	tokPath := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(tokPath)
	ts := startServerOpts(t, Options{Source: src, TokenPath: tokPath})
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	get := func(hdr ...string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+"/api/agents", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, body
	}

	resp, plain := get()
	tag := resp.Header.Get("ETag")
	if resp.StatusCode != 200 || tag == "" || resp.Header.Get("Content-Encoding") != "" || !json.Valid(plain) {
		t.Fatalf("plain: %d, ETag %q, encoding %q", resp.StatusCode, tag, resp.Header.Get("Content-Encoding"))
	}
	resp, packed := get("Accept-Encoding", "gzip")
	if resp.Header.Get("Content-Encoding") != "gzip" || resp.Header.Get("Content-Type") != "application/json" || len(packed)*4 > len(plain) {
		t.Fatalf("gzip: %v, %d of %d bytes", resp.Header, len(packed), len(plain))
	}
	zr, err := gzip.NewReader(strings.NewReader(string(packed)))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != string(plain) {
		t.Fatal("the gzipped list differs from the plain one")
	}
	if resp, body := get("Accept-Encoding", "gzip", "If-None-Match", tag); resp.StatusCode != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("same list: %d with %d bytes, want 304", resp.StatusCode, len(body))
	}

	src.mu.Lock()
	src.agent = &fleetv1.Agent{Id: "a1", Name: "two"}
	src.mu.Unlock()
	resp, body := get("Accept-Encoding", "gzip", "If-None-Match", tag)
	if resp.StatusCode != 200 || resp.Header.Get("ETag") == tag || !strings.Contains(string(body), `"two"`) {
		t.Fatalf("changed list: %d, ETag %q: %s", resp.StatusCode, resp.Header.Get("ETag"), body)
	}
}
