package web

import (
	"net/http"
	"testing"
)

// The frame that draws the network map may use inline styles; nothing else.
func TestNetmapHeaders(t *testing.T) {
	ts := startServer(t, newFakeSource())
	for path, want := range map[string]string{
		"/netmap.html":     netmapCSP,
		"/netmap.js":       csp,
		"/mermaid.tiny.js": csp,
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Security-Policy"); got != want {
			t.Errorf("%s: CSP = %q", path, got)
		}
	}
}
