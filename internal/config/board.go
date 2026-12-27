package config

import (
	"fmt"
	"time"
)

// DefaultBoardMaxAgents is how many agents a machine runs at once for tasks
// of the fleet's board.
const DefaultBoardMaxAgents = 4

// BoardConfig is the [board] table: what this machine does for the fleet's
// board (`fleet board`).
type BoardConfig struct {
	// MaxAgents is how many agents run here at once for tasks assigned to
	// this machine's roots; further tasks wait. Default
	// DefaultBoardMaxAgents.
	MaxAgents int `toml:"max_agents,omitempty"`
	// CloseAfter is how long an agent started for a task may be idle after
	// the task is finished before it is closed (its chat and worktree
	// stay): a duration such as "30m", or "off". Default
	// DefaultTaskCloseAfter.
	CloseAfter string `toml:"close_after,omitempty"`
}

// MaxAgentsOrDefault returns MaxAgents or DefaultBoardMaxAgents.
func (b BoardConfig) MaxAgentsOrDefault() int {
	if b.MaxAgents <= 0 {
		return DefaultBoardMaxAgents
	}
	return b.MaxAgents
}

// CloseAfterOrDefault returns CloseAfter as a duration, 0 for "off".
func (b BoardConfig) CloseAfterOrDefault() time.Duration {
	d, err := parseCloseAfter(b.CloseAfter)
	if err != nil {
		return 0 // Load refuses it
	}
	return d
}

func (b BoardConfig) check() error {
	if _, err := parseCloseAfter(b.CloseAfter); err != nil {
		return fmt.Errorf("[board]: %w", err)
	}
	return nil
}
