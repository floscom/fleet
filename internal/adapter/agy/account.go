package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fleet/internal/adapter"
)

var (
	_ adapter.Accounter = (*agy)(nil)
	_ adapter.Usager    = (*agy)(nil)
)

// Account implements adapter.Accounter. agy keeps the login in its data
// directory; only the address and domain are read from it. Where it uses the
// OS keyring instead, there is no file.
func (a *agy) Account() (*adapter.Account, error) {
	dir := dataDir("")
	if dir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "antigravity-oauth-token-unified"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		Email  string `json:"id_token_email"`
		Domain string `json:"id_token_hd"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return nil, errors.New("reading the account: the login file is not JSON")
	}
	if f.Email == "" {
		return nil, nil
	}
	return &adapter.Account{Email: f.Email, Org: f.Domain}, nil
}

// Usage implements adapter.Usager by asking agy, which spends no quota.
func (a *agy) Usage(ctx context.Context) (*adapter.Usage, error) {
	bin, err := a.bin.Find()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := runCLI(ctx, bin, "usage", "--json")
	if err != nil {
		return nil, fmt.Errorf("agy usage: %w", err)
	}
	return parseUsage(out)
}

func parseUsage(data []byte) (*adapter.Usage, error) {
	var r struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window    string    `json:"window"`
						Remaining *float64  `json:"remaining_fraction"`
						ResetTime time.Time `json:"reset_time"`
						Disabled  bool      `json:"disabled"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("reading agy's usage: %w", err)
	}
	if r.Status != "SUCCESS" {
		return nil, fmt.Errorf("agy usage failed: %s", r.Error)
	}
	groups := r.Command.Data.Groups
	u := &adapter.Usage{}
	for _, g := range groups {
		for _, b := range g.Buckets {
			if b.Disabled || b.Remaining == nil {
				continue
			}
			l := adapter.UsageLimit{Label: b.Window, Percent: min(100, max(0, (1-*b.Remaining)*100)), ResetsAt: b.ResetTime}
			if l.Label == "weekly" {
				l.Label = "week"
			}
			if len(groups) > 1 {
				l.Model = strings.TrimSuffix(g.Name, " Models")
				l.Label += " " + l.Model
			}
			u.Limits = append(u.Limits, l)
		}
	}
	if len(u.Limits) == 0 {
		return nil, errors.New("agy reported no usage limits")
	}
	return u, nil
}
