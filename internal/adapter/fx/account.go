package fx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fleet/internal/adapter"
)

var _ adapter.Usager = (*fx)(nil)

// Usage implements adapter.Usager by asking fx, which spends no quota.
// Only what it reports for a Grok subscription is known.
func (f *fx) Usage(ctx context.Context) (*adapter.Usage, error) {
	bin, err := f.bin.Find()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := runCLI(ctx, bin, "usage", "--json")
	if err != nil {
		return nil, fmt.Errorf("fx usage: %w", err)
	}
	return parseUsage(out)
}

func parseUsage(data []byte) (*adapter.Usage, error) {
	var r struct {
		Source string `json:"source"`
		Grok   *struct {
			Percent  *float64 `json:"used_percent"`
			Period   string   `json:"period"`
			ResetsAt int64    `json:"resets_at_ms"`
			Settings struct {
				Plan string `json:"plan"`
			} `json:"settings"`
		} `json:"grok"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("reading fx's usage: %w", err)
	}
	g := r.Grok
	if g == nil || g.Percent == nil {
		return nil, errors.New("fx reports no plan limits fleet can read for " + r.Source)
	}
	l := adapter.UsageLimit{Label: g.Period, Percent: min(100, max(0, *g.Percent))}
	if l.Label == "weekly" {
		l.Label = "week"
	}
	if g.ResetsAt > 0 {
		l.ResetsAt = time.UnixMilli(g.ResetsAt)
	}
	return &adapter.Usage{Plan: g.Settings.Plan, Limits: []adapter.UsageLimit{l}}, nil
}
