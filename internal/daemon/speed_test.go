package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"fleet/internal/config"
	"fleet/internal/speedtest"
)

// TestSpeedLoop: a test is run when the last is old, its result is shown
// and kept, and one that failed is not tried again right away.
func TestSpeedLoop(t *testing.T) {
	was, wasRetry := speedCheck, speedRetry
	speedCheck, speedRetry = 5*time.Millisecond, time.Hour
	t.Cleanup(func() { speedCheck, speedRetry = was, wasRetry })

	path := filepath.Join(t.TempDir(), "speed.json")
	run := func(err error) (*daemon, *atomic.Int32) {
		var runs atomic.Int32
		d := &daemon{cfg: &config.Config{}, speed: speedKeeper{path: path}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		d.opts.SpeedTest = func(context.Context) (speedtest.Result, error) {
			runs.Add(1)
			return speedtest.Result{Down: 2e8, Up: 5e7}, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		d.speedLoop(ctx)
		return d, &runs
	}

	d, runs := run(errors.New("offline"))
	if runs.Load() != 1 || d.linkStats() != nil {
		t.Fatalf("failing: %d runs, %v", runs.Load(), d.linkStats())
	}
	d, runs = run(nil)
	l := d.linkStats()
	if runs.Load() != 1 || l == nil || l.DownBps != 2e8 || l.UpBps != 5e7 || l.TestedAtMs == 0 {
		t.Fatalf("%d runs, %v", runs.Load(), l)
	}
	// A daemon that starts again has it, and does not test so soon.
	d, runs = run(nil)
	if l := d.linkStats(); runs.Load() != 0 || l == nil || l.DownBps != 2e8 {
		t.Fatalf("after a restart: %d runs, %v", runs.Load(), l)
	}
	off := false
	d.cfg.SpeedTest = &off
	if l := d.linkStats(); l != nil {
		t.Fatalf("off, yet %v", l)
	}
}
