package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBoardConfig(t *testing.T) {
	load := func(body string) (BoardConfig, error) {
		t.Helper()
		h := setHome(t)
		if err := os.MkdirAll(h, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load()
		if err != nil {
			return BoardConfig{}, err
		}
		return c.Board, nil
	}
	for body, want := range map[string]struct {
		max   int
		close time.Duration
	}{
		"": {DefaultBoardMaxAgents, DefaultTaskCloseAfter},
		"[board]\nmax_agents = 2\nclose_after = \"30m\"\n": {2, 30 * time.Minute},
		"[board]\nclose_after = \"off\"\n":                 {DefaultBoardMaxAgents, 0},
	} {
		b, err := load(body)
		if err != nil || b.MaxAgentsOrDefault() != want.max || b.CloseAfterOrDefault() != want.close {
			t.Errorf("%q: %+v, %v", body, b, err)
		}
	}
	if _, err := load("[board]\nclose_after = \"never\"\n"); err == nil || !strings.Contains(err.Error(), "[board]: close_after is a duration") {
		t.Errorf("a bad close_after: %v", err)
	}
}
