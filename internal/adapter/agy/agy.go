// Package agy is the adapter for Google's Antigravity CLI (`agy`), verified
// with 1.6.6.
//
// The agent runs agy's interactive TUI, with the initial prompt given as
// --prompt-interactive. Activity state comes from agy's status line, not from
// its hooks: hooks say nothing when a permission is refused or a turn is
// interrupted, and their config lives in ~/.gemini. The status line command
// runs on every change of the agent's state, and --settings gives it to one
// session only, so fleet writes nothing into agy's config (status.go).
//
// --settings also names the agent's directory as trusted for that launch, in
// roots the user marked as trusted; elsewhere DetectPrompt reports agy's
// question. --no-server keeps agy from attaching to a shared CLI server,
// whose environment the status line command and the agent's shell would get
// instead of the session's.
package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"fleet/internal/adapter"
	"fleet/internal/adapter/detect"
	"fleet/internal/adapter/hookcmd"
)

// ID is the adapter id.
const ID = "agy"

// statusEvent is the event the status line command reports to `fleet hook`.
const statusEvent = "Status"

type agy struct {
	bin       *detect.Binary
	extraArgs []string
	models    modelCache
	subagents subagentScan
}

// New returns the Antigravity adapter. binaryOverride replaces the binary
// search ("" searches PATH and well-known dirs); extraArgs are passed on
// every launch, before the request's own extra args.
func New(binaryOverride string, extraArgs []string) adapter.Adapter {
	return &agy{
		bin:       &detect.Binary{Name: "agy", Override: binaryOverride},
		extraArgs: extraArgs,
	}
}

func (a *agy) ID() string          { return ID }
func (a *agy) DisplayName() string { return "Antigravity CLI" }

// Capabilities: resume would need a session id in LaunchRequest.
func (a *agy) Capabilities() adapter.Capabilities {
	return adapter.Capabilities{ActivityState: true, InitialPrompt: true, InitialImages: true}
}

// Detect also starts reading the list of models, which takes agy a moment.
func (a *agy) Detect(ctx context.Context) adapter.Detection {
	d := a.bin.Detect(ctx)
	if d.Available {
		a.Models()
	}
	return d
}

// Launch returns
//
//	agy --no-server --settings <json> [extra...] [--model M] [--effort E]
//	    [--add-dir D...] [--prompt-interactive=<prompt>]
//
// The prompt goes in one word with the flag, so one starting with "-" is not
// read as a flag.
func (a *agy) Launch(ctx context.Context, req adapter.LaunchRequest) (*adapter.LaunchSpec, error) {
	if req.FleetBinary == "" {
		return nil, errors.New("agy: FleetBinary is required")
	}
	path := a.bin.Name
	if !req.Sandbox {
		var err error
		if path, err = a.bin.Find(); err != nil {
			return nil, fmt.Errorf("agy: %w", err)
		}
	}
	settings, err := sessionSettings(req)
	if err != nil {
		return nil, fmt.Errorf("agy: %w", err)
	}
	argv := []string{path, "--no-server", "--settings", settings}
	argv = append(argv, a.extraArgs...)
	argv = append(argv, req.ExtraArgs...)
	argv = append(argv, modelArgs(req.Model, req.Effort)...)

	prompt := req.Prompt
	var dirs []string
	for _, img := range req.Images {
		// agy reads a file @-mentioned in the prompt; its folder is added
		// to the workspace so that reading it asks no permission.
		prompt += " @" + img
		if d := filepath.Dir(img); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
			argv = append(argv, "--add-dir", d)
		}
	}
	if prompt = strings.TrimSpace(prompt); prompt != "" {
		argv = append(argv, "--prompt-interactive="+prompt)
	}
	return &adapter.LaunchSpec{Argv: argv}, nil
}

// statusLine is the statusLine object of agy's settings.
type statusLine struct {
	Type             string `json:"type,omitempty"`
	Command          string `json:"command,omitempty"`
	Padding          int    `json:"padding,omitempty"`
	Enabled          *bool  `json:"enabled,omitempty"`
	StackWithDefault bool   `json:"stack_with_default,omitempty"`
}

// sessionSettings is the --settings value of a launch: the status line that
// reports to fleet and, in a trusted root, the folder trust.
func sessionSettings(req adapter.LaunchRequest) (string, error) {
	report := hookcmd.Command(req.FleetBinary, req.AgentID, ID, statusEvent)
	sl := userStatusLine(req.Home)
	if sl.Command == "" || (sl.Enabled != nil && !*sl.Enabled) {
		// Print nothing below agy's own status line.
		sl = statusLine{Command: report + " >/dev/null 2>&1; exit 0", StackWithDefault: true}
	} else {
		// The user's own status line goes on showing what it did.
		sl.Command = `p=$(cat); printf '%s' "$p" | ` + report + ` >/dev/null 2>&1; printf '%s' "$p" | sh -c ` + hookcmd.Quote(sl.Command)
	}
	on := true
	sl.Type, sl.Enabled = "command", &on
	s := map[string]any{"statusLine": sl}
	if req.TrustDir != "" {
		// agy trusts no subfolder of a trusted one, so name both.
		dirs := []string{req.TrustDir}
		if req.Cwd != "" && req.Cwd != req.TrustDir {
			dirs = append(dirs, req.Cwd)
		}
		s["trustedWorkspaces"] = dirs
	}
	data, err := json.Marshal(s)
	return string(data), err
}

// userStatusLine is the status line of the user's settings, zero if none.
func userStatusLine(home string) statusLine {
	var f struct {
		StatusLine statusLine `json:"statusLine"`
	}
	if dir := dataDir(home); dir != "" {
		if raw, err := os.ReadFile(filepath.Join(dir, "settings.json")); err == nil {
			// statusLine may be a boolean, which agy reads as no command.
			_ = json.Unmarshal(raw, &f)
		}
	}
	return f.StatusLine
}

// dataDir is agy's directory for the home directory home ("" is the daemon
// user's).
func dataDir(home string) string {
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = h
	}
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// SkillsDir implements adapter.SkillDirer: agy loads user skills from
// ~/.agents/skills, the folder Codex and Gemini CLI read too.
func (a *agy) SkillsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}
