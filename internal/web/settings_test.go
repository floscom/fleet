package web

import (
	"path/filepath"
	"testing"
)

func TestSettingsRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-token")
	tok, _ := LoadOrCreateToken(path)
	ts := startServerToken(t, newFakeSource(), path)
	if code := api(t, ts, "PUT", "/api/settings", "wrong", `{"pullOnStart":false}`, nil); code != 401 {
		t.Fatalf("without admin: %d", code)
	}
	var s struct{ PullOnStart bool }
	if code := api(t, ts, "GET", "/api/settings", tok, "", &s); code != 200 || !s.PullOnStart {
		t.Fatalf("get: %d %+v", code, s)
	}
	if code := api(t, ts, "PUT", "/api/settings", tok, `{"pullOnStart":false}`, &s); code != 200 || s.PullOnStart {
		t.Fatalf("off: %d %+v", code, s)
	}
	if code := api(t, ts, "PUT", "/api/settings", tok, `{}`, &s); code != 200 || s.PullOnStart {
		t.Fatalf("no change: %d %+v", code, s)
	}
	if !forwardable("GET", "settings") || !forwardable("PUT", "settings") {
		t.Fatal("the settings of another fleet's daemon are not forwarded")
	}
}
