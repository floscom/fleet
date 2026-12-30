package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/internal/adapter"
)

// `agy models` lists one line per model and effort, "<model>-<effort>\t<Label>
// (<Effort>)", and the CLI takes either that id as --model, or the model and
// --effort. Its /model picker saves the pick as the default for every later
// session, so a running session is not switched from the dashboard (no
// adapter.ModelSwitcher).

var _ adapter.Modeler = (*agy)(nil)

// efforts are agy's --effort levels, least first.
var efforts = []adapter.Choice{
	{ID: "none", Label: "None"}, {ID: "low", Label: "Low"}, {ID: "medium", Label: "Medium"},
	{ID: "high", Label: "High"}, {ID: "xhigh", Label: "Extra high"}, {ID: "max", Label: "Max"},
}

// defaultEfforts are offered until agy has listed its models.
var defaultEfforts = []string{"low", "medium", "high", "xhigh"}

// How long a list of models is kept, and how soon a failed read is retried.
const (
	modelTTL   = time.Hour
	modelRetry = time.Minute
)

// runCLI runs agy and returns its stdout. Tests replace it.
var runCLI = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = os.TempDir()
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

type modelCache struct {
	mu      sync.Mutex
	loading bool
	next    time.Time // when to read the list again
	models  adapter.Models
}

// Models implements adapter.Modeler. It never waits: asking agy takes a
// server round trip, so the list is read in the background and is empty
// until then.
func (a *agy) Models() adapter.Models {
	c := &a.models
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loading && time.Now().After(c.next) {
		c.loading = true
		go a.loadModels()
	}
	if c.models.Efforts == nil {
		return parseModels(nil)
	}
	return c.models
}

func (a *agy) loadModels() {
	var ms adapter.Models
	if bin, err := a.bin.Find(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if out, err := runCLI(ctx, bin, "models"); err == nil {
			ms = parseModels(out)
		}
	}
	c := &a.models
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loading = false
	if len(ms.Models) == 0 {
		c.next = time.Now().Add(modelRetry)
		return
	}
	c.models, c.next = ms, time.Now().Add(modelTTL)
}

// splitEffort splits a model id that ends in an effort into the two.
func splitEffort(id string) (model, effort string) {
	for _, e := range efforts {
		if m, ok := strings.CutSuffix(id, "-"+e.ID); ok && m != "" {
			return m, e.ID
		}
	}
	return id, ""
}

// modelArgs are the flags for a launch at model and effort. agy refuses an id
// naming one effort beside --effort naming another.
func modelArgs(model, effort string) []string {
	var args []string
	if effort != "" {
		model, _ = splitEffort(model)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	return args
}

// parseModels reads what `agy models` prints, grouped by model.
func parseModels(data []byte) adapter.Models {
	var out adapter.Models
	used := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		id, label, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || id == "" {
			continue
		}
		model, effort := splitEffort(id)
		if i := strings.LastIndex(label, " ("); effort != "" && i > 0 {
			label = label[:i]
		}
		i := slices.IndexFunc(out.Models, func(m adapter.Model) bool { return m.ID == model })
		if i < 0 {
			i = len(out.Models)
			out.Models = append(out.Models, adapter.Model{ID: model, Label: strings.TrimSpace(label), Efforts: []string{}})
		}
		if effort != "" && !slices.Contains(out.Models[i].Efforts, effort) {
			out.Models[i].Efforts = append(out.Models[i].Efforts, effort)
			used[effort] = true
		}
	}
	if len(out.Models) == 0 {
		for _, e := range defaultEfforts {
			used[e] = true
		}
	}
	rank := func(id string) int {
		return slices.IndexFunc(efforts, func(c adapter.Choice) bool { return c.ID == id })
	}
	for i := range out.Models {
		slices.SortFunc(out.Models[i].Efforts, func(x, y string) int { return rank(x) - rank(y) })
	}
	out.Efforts = []adapter.Choice{}
	for _, e := range efforts {
		if used[e.ID] {
			out.Efforts = append(out.Efforts, e)
		}
	}
	return out
}

var modelMark = []byte(`"model"`)

// ModelLine implements adapter.Modeler: every reply names its model, with
// the effort in the name.
func (a *agy) ModelLine(line []byte, m *adapter.SessionModel) {
	if !bytes.Contains(line, modelMark) {
		return
	}
	var s step
	if json.Unmarshal(line, &s) != nil || s.Type != typeReply || s.Model == "" {
		return
	}
	model, effort := splitEffort(s.Model)
	m.Name, m.Model = s.Model, ""
	if effort != "" {
		m.Effort = effort
	}
	if _, ok := a.Models().Find(model); ok {
		m.Model = model
	}
}
