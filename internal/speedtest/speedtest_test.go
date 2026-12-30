package speedtest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestRun(t *testing.T) {
	var down, up atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/__down":
			n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
			down.Add(int64(n))
			_, _ = w.Write(make([]byte, n))
		case "/__up":
			n, _ := io.Copy(io.Discard, r.Body)
			up.Add(n)
		}
	}))
	defer srv.Close()
	tester := Tester{URL: srv.URL, Window: 200 * time.Millisecond, Streams: 3, MaxDown: 3e6, MaxUp: 2e6}
	r, err := tester.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Down <= 0 || r.Up <= 0 {
		t.Fatalf("got %+v", r)
	}
	// The limits hold.
	if d, u := down.Load(), up.Load(); d == 0 || d > 3e6 || u == 0 || u > 2e6 {
		t.Fatalf("moved %d down and %d up", d, u)
	}
}

func TestRunRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	tester := Tester{URL: srv.URL, Window: 100 * time.Millisecond, Streams: 2, MaxDown: 1e6, MaxUp: 1e6}
	if r, err := tester.Run(context.Background()); err == nil {
		t.Fatalf("got %+v from a server that refuses", r)
	}
}
