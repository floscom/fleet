package fx

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"fleet/internal/adapter"
)

// `fx models ls --json` lists the models of the active provider; fx's model
// catalogs say which efforts some of them take. A running session is not
// switched from the dashboard (no adapter.ModelSwitcher): /model is a
// picker.

var _ adapter.Modeler = (*fx)(nil)

// efforts are fx's --effort levels, least first.
var efforts = []adapter.Choice{
	{ID: "low", Label: "Low"}, {ID: "medium", Label: "Medium"}, {ID: "high", Label: "High"},
	{ID: "xhigh", Label: "Extra high"}, {ID: "max", Label: "Max"},
}

// defaultEfforts are those of a model no catalog describes.
var defaultEfforts = []string{"low", "medium", "high", "xhigh"}

// How long a list of models is kept, and how soon a failed read is retried.
const (
	modelTTL   = time.Hour
	modelRetry = time.Minute
)

// runCLI runs fx and returns its stdout. Tests replace it.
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

// Models implements adapter.Modeler. It never waits: the list is read in
// the background and is empty until then.
func (f *fx) Models() adapter.Models {
	c := &f.models
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loading && time.Now().After(c.next) {
		c.loading = true
		go f.loadModels()
	}
	if c.models.Efforts == nil {
		return parseModels(nil, nil)
	}
	return c.models
}

func (f *fx) loadModels() {
	var ms adapter.Models
	if bin, err := f.bin.Find(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if out, err := runCLI(ctx, bin, "models", "ls", "--json"); err == nil {
			ms = parseModels(out, catalogEfforts(dataDir("")))
		}
	}
	c := &f.models
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loading = false
	if len(ms.Models) == 0 {
		c.next = time.Now().Add(modelRetry)
		return
	}
	c.models, c.next = ms, time.Now().Add(modelTTL)
}

// catalogEfforts reads the efforts of the models in fx's catalogs.
func catalogEfforts(dir string) map[string][]string {
	out := map[string][]string{}
	files, _ := filepath.Glob(filepath.Join(dir, "model-catalog", "*.json"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var c struct {
			Models []struct {
				ID      string   `json:"id"`
				Efforts []string `json:"reasoning_efforts"`
			} `json:"models"`
		}
		if json.Unmarshal(data, &c) != nil {
			continue
		}
		for _, m := range c.Models {
			out[m.ID] = m.Efforts
		}
	}
	return out
}

// parseModels reads what `fx models ls --json` prints. known are the
// efforts of models a catalog describes.
func parseModels(data []byte, known map[string][]string) adapter.Models {
	var list struct {
		IDs []string `json:"ids"`
	}
	_ = json.Unmarshal(data, &list)
	var out adapter.Models
	used := map[string]bool{}
	for _, id := range list.IDs {
		es, ok := known[id]
		if !ok {
			es = defaultEfforts
		}
		m := adapter.Model{ID: id, Label: id, Efforts: []string{}}
		for _, e := range efforts {
			if slices.Contains(es, e.ID) {
				m.Efforts = append(m.Efforts, e.ID)
				used[e.ID] = true
			}
		}
		out.Models = append(out.Models, m)
	}
	out.Efforts = []adapter.Choice{}
	for _, e := range efforts {
		if used[e.ID] || len(out.Models) == 0 && slices.Contains(defaultEfforts, e.ID) {
			out.Efforts = append(out.Efforts, e)
		}
	}
	return out
}

// prefs is what a session runs at.
type prefs struct {
	Model  string `json:"model"`
	Effort string `json:"effort"` // "auto" if not chosen
}

var prefsMark = []byte(`"key":"prefs"`)

// ModelLine implements adapter.Modeler: the session records its
// preferences whenever they change.
func (f *fx) ModelLine(line []byte, m *adapter.SessionModel) {
	if !bytes.Contains(line, prefsMark) {
		return
	}
	var rec record
	var p prefs
	if json.Unmarshal(line, &rec) != nil || rec.Kind != "set" || json.Unmarshal(rec.Value, &p) != nil || p.Model == "" {
		return
	}
	m.Name, m.Model = p.Model, ""
	if _, ok := f.Models().Find(p.Model); ok {
		m.Model = p.Model
	}
	m.Effort = ""
	if slices.ContainsFunc(efforts, func(c adapter.Choice) bool { return c.ID == p.Effort }) {
		m.Effort = p.Effort
	}
}
