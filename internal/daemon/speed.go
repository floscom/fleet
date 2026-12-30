package daemon

// The machine's internet connection (internal/speedtest), measured every
// few hours and shown with its other stats: speed_test in config.toml.

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// Variables for tests.
var (
	// speedEvery is how old a measurement may get before the next one.
	speedEvery = 6 * time.Hour
	// speedCheck is how often the daemon looks whether it is; the first
	// test is this long after the start.
	speedCheck = time.Minute
	// speedRetry is how long it waits after a test that failed.
	speedRetry = 30 * time.Minute
)

type speedReading struct {
	AtMs int64   `json:"atMs"`
	Down float64 `json:"downBps"`
	Up   float64 `json:"upBps"`
}

// speedKeeper keeps the last measurement, in path across restarts.
type speedKeeper struct {
	path string

	mu     sync.Mutex
	loaded bool
	last   speedReading
}

// load reads the file, once; k.mu is held.
func (k *speedKeeper) load() {
	if k.loaded {
		return
	}
	k.loaded = true
	if k.path == "" {
		return
	}
	if raw, err := os.ReadFile(k.path); err == nil {
		var r speedReading
		if json.Unmarshal(raw, &r) == nil {
			k.last = r
		}
	}
}

func (k *speedKeeper) reading() speedReading {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.load()
	return k.last
}

func (k *speedKeeper) set(r speedReading) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.loaded, k.last = true, r
	if k.path == "" {
		return nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeFileAtomic(k.path, raw)
}

// linkStats is the last measurement; nil until there is one, and while the
// tests are off.
func (d *daemon) linkStats() *fleetv1.LinkSpeed {
	r := d.speed.reading()
	if r.AtMs == 0 || !d.config().SpeedTestOn() {
		return nil
	}
	return &fleetv1.LinkSpeed{TestedAtMs: r.AtMs, DownBps: r.Down, UpBps: r.Up}
}

// speedLoop tests the connection when the last test is old, until ctx is
// cancelled.
func (d *daemon) speedLoop(ctx context.Context) {
	if d.opts.SpeedTest == nil {
		return
	}
	t := time.NewTicker(speedCheck)
	defer t.Stop()
	var failed time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// The wall clock: a laptop's timers stand still while it sleeps.
		due := time.Since(time.UnixMilli(d.speed.reading().AtMs)) >= speedEvery
		if !due || !d.config().SpeedTestOn() || !failed.IsZero() && time.Since(failed) < speedRetry {
			continue
		}
		r, err := d.opts.SpeedTest(ctx)
		if err != nil {
			failed = time.Now()
			if ctx.Err() == nil {
				d.log.Info("the speed test failed", "err", err)
			}
			continue
		}
		failed = time.Time{}
		if err := d.speed.set(speedReading{AtMs: time.Now().UnixMilli(), Down: r.Down, Up: r.Up}); err != nil {
			d.log.Warn("saving the speed test failed", "err", err)
		}
	}
}
