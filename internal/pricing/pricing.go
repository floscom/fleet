// Package pricing tells what tokens cost at the providers' API list
// prices, so the dashboard can say what the tokens used on a subscription
// are worth. The prices are those of Vercel's AI Gateway, as its CLI
// lists them (`ai models --json`): a snapshot is built in, and a daemon
// that finds the CLI reads them anew now and then.
package pricing

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fleet/internal/adapter"
)

//go:generate go run ./gen

//go:embed prices.json
var snapshot []byte

// Rates are a model's prices in USD per token.
type Rates struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	CacheRead float64 `json:"cacheRead"`
	// CacheWrite is to write to the prompt cache (kept five minutes where
	// there is a choice), CacheWrite1h to have it kept for an hour.
	CacheWrite   float64 `json:"cacheWrite"`
	CacheWrite1h float64 `json:"cacheWrite1h"`
}

// Table is the prices of models by their Gateway id ("anthropic/claude-…"),
// read at AtMs (Unix ms).
type Table struct {
	AtMs   int64            `json:"atMs"`
	Models map[string]Rates `json:"models"`
}

// Cost is what tokens are worth in USD, by their kind.
type Cost struct {
	Input      float64 `json:"input"`
	CacheWrite float64 `json:"cacheWrite"`
	CacheRead  float64 `json:"cacheRead"`
	Output     float64 `json:"output"`
}

// Add adds o to c.
func (c *Cost) Add(o Cost) {
	c.Input += o.Input
	c.CacheWrite += o.CacheWrite
	c.CacheRead += o.CacheRead
	c.Output += o.Output
}

// Total is the whole of c.
func (c Cost) Total() float64 { return c.Input + c.CacheWrite + c.CacheRead + c.Output }

// Cost is what t is worth at r.
func (r Rates) Cost(t adapter.Tokens) Cost {
	hour := min(t.CacheWrite1h, t.CacheWrite)
	return Cost{
		Input:      float64(t.Input) * r.Input,
		CacheWrite: float64(t.CacheWrite-hour)*r.CacheWrite + float64(hour)*r.CacheWrite1h,
		CacheRead:  float64(t.CacheRead) * r.CacheRead,
		Output:     float64(t.Output) * r.Output,
	}
}

// Snapshot is the built-in table.
func Snapshot() Table {
	var t Table
	if err := json.Unmarshal(snapshot, &t); err != nil || t.Models == nil {
		return Table{Models: map[string]Rates{}}
	}
	return t
}

// Merge returns t with newer's models added or repriced; a model newer
// does not list keeps its price.
func (t Table) Merge(newer Table) Table {
	out := Table{AtMs: max(t.AtMs, newer.AtMs), Models: maps.Clone(t.Models)}
	if out.Models == nil {
		out.Models = map[string]Rates{}
	}
	maps.Copy(out.Models, newer.Models)
	return out
}

// creators are those whose models the agent CLIs use.
var creators = map[string]bool{"anthropic": true, "openai": true, "google": true}

// Parse reads the output of `ai models --json`, listed at at. The base
// prices are taken: surcharges for long prompts are not counted.
func Parse(raw []byte, at time.Time) (Table, error) {
	var models []struct {
		ID      string `json:"id"`
		Creator string `json:"creator"`
		Type    string `json:"type"`
		Pricing struct {
			Input      string `json:"input"`
			Output     string `json:"output"`
			CacheRead  string `json:"input_cache_read"`
			CacheWrite string `json:"input_cache_write"`
		} `json:"pricing"`
	}
	if err := json.Unmarshal(raw, &models); err != nil {
		return Table{}, err
	}
	t := Table{AtMs: at.UnixMilli(), Models: map[string]Rates{}}
	price := func(s string, or float64) float64 {
		if v, err := strconv.ParseFloat(s, 64); err == nil && v >= 0 {
			return v
		}
		return or
	}
	for _, m := range models {
		if m.Type != "language" || !creators[m.Creator] {
			continue
		}
		r := Rates{Input: price(m.Pricing.Input, -1), Output: price(m.Pricing.Output, -1)}
		if r.Input < 0 || r.Output < 0 {
			continue
		}
		r.CacheRead = price(m.Pricing.CacheRead, r.Input)
		r.CacheWrite = price(m.Pricing.CacheWrite, r.Input)
		r.CacheWrite1h = r.CacheWrite
		// The Gateway lists the five minute price. Anthropic charges
		// twice the input price to keep a prefix for an hour, which is
		// what Claude Code does for a session's own prompts.
		if m.Creator == "anthropic" {
			r.CacheWrite1h = 2 * r.Input
		}
		t.Models[m.ID] = r
	}
	if len(t.Models) == 0 {
		return Table{}, errors.New("no priced models in the list")
	}
	return t, nil
}

var (
	// A model's date ("claude-haiku-4-5-20251001") and, as Claude Code
	// writes it, the context window ("claude-opus-5-6[1m]").
	dateSuffix = regexp.MustCompile(`(-\d{8}|@\d{8})?(\[[^\]]*\])?$`)
	// The CLIs write claude-opus-5-6 where the Gateway has claude-opus-5.6.
	dashVersion = regexp.MustCompile(`-(\d{1,2})-(\d{1,2})(-|$)`)
	openAI      = regexp.MustCompile(`^(gpt|codex|o\d)`)
	// What a CLI may add to a model's name: Antigravity the effort
	// ("gemini-4-hydrogen-low"), and a preview's name.
	nameExtra = regexp.MustCompile(`-(preview|thinking|none|low|medium|high|xhigh|max)$`)
)

// Lookup finds the prices of the model an agent CLI calls name.
func (t Table) Lookup(name string) (Rates, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if r, ok := t.Models[name]; ok {
		return r, true
	}
	if _, after, ok := strings.Cut(name, "anthropic."); ok { // Bedrock's ids
		name = after
	}
	name = dateSuffix.ReplaceAllString(name, "")
	name = dashVersion.ReplaceAllString(name, "-$1.$2$3")
	var creator string
	switch {
	case strings.HasPrefix(name, "claude"):
		creator = "anthropic/"
	case strings.HasPrefix(name, "gemini"), strings.HasPrefix(name, "gemma"):
		creator = "google/"
	case openAI.MatchString(name):
		creator = "openai/"
	default:
		return Rates{}, false
	}
	// A listed name may end like that itself ("gpt-5.1-codex-max"): the
	// endings are taken off only while none is found.
	for {
		if r, ok := t.Models[creator+name]; ok {
			return r, true
		}
		shorter := nameExtra.ReplaceAllString(name, "")
		if shorter == name {
			return Rates{}, false
		}
		name = shorter
	}
}

// List runs `ai models --json`, the AI CLI's list of the Gateway's models
// (it needs no key). An error says the CLI is not installed, or failed.
func List(ctx context.Context) ([]byte, error) {
	bin, err := exec.LookPath("ai")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, "models", "--json")
	cmd.WaitDelay = time.Second
	return cmd.Output()
}
