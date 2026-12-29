package codex

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fleet/internal/adapter"
)

var _ adapter.TokenCounter = (*codex)(nil)

// maxHead caps the first line of a rollout file: it holds the session's
// instructions.
const maxHead = 1 << 20

// rolloutHead is what the first line of a rollout file says about its
// session.
type rolloutHead struct {
	id, parent string // parent is the session that started it as a subagent
}

// TokenFiles implements adapter.TokenCounter: the session's rollout file
// and those of the subagents it started, and they started. Each has a file
// of its own in the folder of the day it started, and names its parent on
// its first line.
func (c *codex) TokenFiles(path string) []string {
	files := []string{path}
	own := c.head(path)
	if own.id == "" {
		return files
	}
	day := filepath.Dir(path)
	root := filepath.Dir(filepath.Dir(filepath.Dir(day)))
	children := map[string][]string{} // session id -> rollouts of its subagents
	ids := map[string]string{}        // rollout -> session id
	days, _ := filepath.Glob(filepath.Join(root, "[0-9]*", "[0-9]*", "[0-9]*"))
	for _, d := range days {
		if d < day { // subagents start after their parent
			continue
		}
		es, _ := os.ReadDir(d)
		for _, e := range es {
			if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "rollout-") || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			p := filepath.Join(d, e.Name())
			if h := c.head(p); h.parent != "" && p != path {
				children[h.parent] = append(children[h.parent], p)
				ids[p] = h.id
			}
		}
	}
	for next := []string{own.id}; len(next) > 0; next = next[1:] {
		for _, p := range children[next[0]] {
			files = append(files, p)
			if ids[p] != "" {
				next = append(next, ids[p])
			}
		}
		delete(children, next[0])
	}
	return files
}

// head reads the first line of the rollout file at path, once.
func (c *codex) head(path string) rolloutHead {
	if h, ok := c.heads.Load(path); ok {
		return h.(rolloutHead)
	}
	f, err := os.Open(path)
	if err != nil {
		return rolloutHead{}
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var line []byte
	for {
		b, err := r.ReadSlice('\n')
		line = append(line, b...)
		if err == nil {
			break
		}
		if err != bufio.ErrBufferFull || len(line) > maxHead {
			return rolloutHead{} // not written yet
		}
	}
	var l struct {
		Type    string `json:"type"`
		Payload struct {
			ID     string `json:"id"`
			Parent string `json:"parent_thread_id"`
		} `json:"payload"`
	}
	var h rolloutHead
	if decode(line, &l) && l.Type == "session_meta" {
		h = rolloutHead{id: l.Payload.ID, parent: l.Payload.Parent}
	}
	c.heads.Store(path, h)
	return h
}

var tokenCountMark = []byte(`"token_count"`)

// TokenLine implements adapter.TokenCounter. After each reply a token_count
// event gives what it used and the session's total; one with the total of
// the event before only brings news about the plan's limits. turn_context
// lines name the model.
func (c *codex) TokenLine(line []byte, s *adapter.TokenScan) (adapter.TokenUse, bool) {
	if bytes.Contains(line, turnContextMark) {
		var l struct {
			Type    string `json:"type"`
			Payload struct {
				Model string `json:"model"`
			} `json:"payload"`
		}
		if decode(line, &l) && l.Type == "turn_context" && l.Payload.Model != "" {
			s.Model = l.Payload.Model
		}
		return adapter.TokenUse{}, false
	}
	if !bytes.Contains(line, tokenCountMark) {
		return adapter.TokenUse{}, false
	}
	var l struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type string `json:"type"`
			Info struct {
				Total struct {
					Total int64 `json:"total_tokens"`
				} `json:"total_token_usage"`
				Last struct {
					Input      int64 `json:"input_tokens"` // cached ones included
					Cached     int64 `json:"cached_input_tokens"`
					CacheWrite int64 `json:"cache_write_input_tokens"`
					Output     int64 `json:"output_tokens"` // reasoning included
				} `json:"last_token_usage"`
			} `json:"info"`
		} `json:"payload"`
	}
	if !decode(line, &l) || l.Type != "event_msg" || l.Payload.Type != "token_count" {
		return adapter.TokenUse{}, false
	}
	info := l.Payload.Info
	if info.Total.Total == 0 || info.Total.Total == s.Total {
		return adapter.TokenUse{}, false
	}
	s.Total = info.Total.Total
	var ms int64
	if t, err := time.Parse(time.RFC3339Nano, l.Timestamp); err == nil {
		ms = t.UnixMilli()
	}
	return adapter.TokenUse{Model: s.Model, TimeMs: ms, Tokens: adapter.Tokens{
		Input:      max(0, info.Last.Input-info.Last.Cached-info.Last.CacheWrite),
		CacheWrite: info.Last.CacheWrite, CacheRead: info.Last.Cached, Output: info.Last.Output,
	}}, true
}
