package daemon

// The prices the Tokens view counts with (internal/pricing): the built-in
// table, and on top of it what the AI CLI lists, read anew once a day.

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	"fleet/internal/pricing"
)

// Variables for tests.
var (
	// priceEvery is how old the prices may get before they are read anew.
	priceEvery = 24 * time.Hour
	// priceCheck is how often the daemon looks whether they are.
	priceCheck = time.Hour
)

// priceTimeout bounds one run of the AI CLI.
const priceTimeout = time.Minute

// priceKeeper keeps what was read, in path across restarts.
type priceKeeper struct {
	path string

	mu     sync.Mutex
	loaded bool
	read   pricing.Table // from the CLI
	table  pricing.Table // the built-in one and read
}

// load reads the file, once; p.mu is held.
func (p *priceKeeper) load() {
	if p.loaded {
		return
	}
	p.loaded = true
	if p.path != "" {
		if raw, err := os.ReadFile(p.path); err == nil {
			var t pricing.Table
			if json.Unmarshal(raw, &t) == nil {
				p.read = t
			}
		}
	}
	p.combine()
}

// combine lays the newer of the built-in table and the read one over the
// other: an update of fleet may be newer than what was read last.
func (p *priceKeeper) combine() {
	built := pricing.Snapshot()
	if p.read.AtMs > built.AtMs {
		p.table = built.Merge(p.read)
	} else {
		p.table = p.read.Merge(built)
	}
}

// current is the table to price with. It is not changed after it is
// returned.
func (p *priceKeeper) current() pricing.Table {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	return p.table
}

// age is how long ago the CLI was read.
func (p *priceKeeper) age() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	return time.Since(time.UnixMilli(p.read.AtMs))
}

// take keeps the models listed in raw, the CLI's output.
func (p *priceKeeper) take(raw []byte, now time.Time) error {
	t, err := pricing.Parse(raw, now)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	p.read = p.read.Merge(t)
	p.combine()
	if p.path == "" {
		return nil
	}
	out, err := json.Marshal(p.read)
	if err != nil {
		return err
	}
	return writeFileAtomic(p.path, out)
}

// priceLoop reads the prices when they are old, until ctx is cancelled.
// Without the CLI the built-in table stays.
func (d *daemon) priceLoop(ctx context.Context) {
	if d.opts.Models == nil {
		return
	}
	t := time.NewTicker(priceCheck)
	defer t.Stop()
	for {
		if d.prices.age() >= priceEvery {
			run, cancel := context.WithTimeout(ctx, priceTimeout)
			raw, err := d.opts.Models(run)
			cancel()
			if err == nil {
				err = d.prices.take(raw, time.Now())
			}
			if err != nil && ctx.Err() == nil {
				d.log.Info("could not read model prices with the AI CLI, using those known", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
