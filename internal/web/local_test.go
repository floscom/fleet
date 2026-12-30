package web

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"fleet/internal/discovery"
)

// also serves h at ip too, on the port of ts.
func also(t *testing.T, ts *httptest.Server, ip string, h http.Handler) {
	t.Helper()
	_, port := hostPort(t, ts)
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		t.Skipf("no loopback address %s here: %v", ip, err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
}

// A file goes over the network both machines are on; when the peer is not
// there any more, it goes the other way, and so do later requests at once.
func TestSendLocalFirst(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fleet-key")
	LoadOrCreateToken(keyPath)
	bSrc := newFakeSource()
	bSrc.id = "b-id"
	bSrc.uploadDir = filepath.Join(dir, "b-uploads")
	b := startServerOpts(t, Options{Source: bSrc, KeyPath: keyPath})
	h, port := hostPort(t, b)
	// Another daemon of the fleet has the address b had on the network.
	var asked atomic.Int32
	cSrc := newFakeSource()
	cSrc.id = "c-id"
	cs, _ := startServerWith(t, Options{Source: cSrc, KeyPath: keyPath})
	also(t, b, "127.0.0.2", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		cs.handler().ServeHTTP(w, r)
	}))

	file := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(file, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	send := func(addrs ...string) (*Server, func() string) {
		tokPath := filepath.Join(t.TempDir(), "web-token")
		tok, _ := LoadOrCreateToken(tokPath)
		s, a := startServerWith(t, Options{Source: newFakeSource(), TokenPath: tokPath, KeyPath: keyPath,
			Browse: func(context.Context, time.Duration) ([]discovery.Found, error) {
				return []discovery.Found{{ServerID: "b-id", Name: "b", Addrs: addrs, WebPort: port, Local: true}}, nil
			}})
		return s, func() string {
			var out struct{ Path, Via string }
			if code := api(t, a, "POST", "/api/send", tok, `{"path":"`+file+`","host":"b"}`, &out); code != 200 {
				t.Fatalf("send: %d %+v", code, out)
			}
			if got, err := os.ReadFile(out.Path); err != nil || string(got) != "payload" {
				t.Fatalf("arrived %q %v", got, err)
			}
			return out.Via
		}
	}

	_, run := send(h, "100.127.0.9")
	if via := run(); via != "local" {
		t.Errorf("via = %q, want local", via)
	}

	s, run := send("127.0.0.2", h)
	run()
	if asked.Load() != 1 {
		t.Fatalf("asked the first address %d times, want 1", asked.Load())
	}
	if p, _ := s.hub.peer("b-id"); !reflect.DeepEqual(p.Addrs, []string{h, "127.0.0.2"}) || p.Via != "" {
		t.Errorf("peer after its address was gone: %+v", p)
	}
	key, _ := LoadOrCreateToken(keyPath)
	p, _ := s.hub.peer("b-id")
	if code, _, err := s.forward(context.Background(), p, key, "GET", "/api/session", nil); code != 200 || err != nil {
		t.Fatalf("forward: %d %v", code, err)
	}
	if asked.Load() != 1 {
		t.Errorf("asked the address that is gone again")
	}
}

func TestViaOf(t *testing.T) {
	for want, f := range map[string]discovery.Found{
		"local":   {Local: true, Addrs: []string{"192.168.1.5", "100.79.0.1"}},
		"tailnet": {Addrs: []string{"100.79.0.1", "192.168.1.5"}},
		"":        {Addrs: []string{"192.168.1.5"}},
	} {
		if got := viaOf(f); got != want {
			t.Errorf("viaOf(%+v) = %q, want %q", f, got, want)
		}
	}
}

// Only askers on the tailnet learn the machine's addresses.
func TestHelloAddrs(t *testing.T) {
	s, err := New(Options{Addr: "127.0.0.1:0", Source: newFakeSource()})
	if err != nil {
		t.Fatal(err)
	}
	for from, want := range map[string][]string{
		"100.79.0.1:4000": discovery.OwnAddrs(), "192.168.1.5:4000": nil, "127.0.0.1:4000": nil, "203.0.113.5:4000": nil,
	} {
		r := httptest.NewRequest("GET", discovery.HelloPath, nil)
		r.RemoteAddr = from
		w := httptest.NewRecorder()
		s.apiHello(w, r)
		var h discovery.Hello
		if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil || len(h.Addrs) != len(want) || len(want) > 0 && !reflect.DeepEqual(h.Addrs, want) {
			t.Errorf("hello for %s: %v %v, want %v", from, h.Addrs, err, want)
		}
	}
}
