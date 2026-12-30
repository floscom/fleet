// Package fx is the adapter for fx (fx.sh, `fx`), verified with 0.0.21
// signed in with a Grok subscription.
//
// The agent runs fx's interactive TUI, with the initial prompt as its
// argument. Stable fx runs no hooks, but it reports its state to a terminal
// multiplexer (Herdr) over a unix socket named by HERDR_SOCKET_PATH: the
// session's id at startup, then idle, working and blocked. Fleet gives
// every agent such a socket (adapter.Reporter), so nothing is written into
// ~/.fx. The chat comes from the session's log (transcript.go).
package fx

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fleet/internal/adapter"
	"fleet/internal/adapter/detect"
)

// ID is the adapter id.
const ID = "fx"

var (
	_ adapter.PromptDetector = (*fx)(nil)
	_ adapter.DialogDetector = (*fx)(nil)
	_ adapter.Interrupter    = (*fx)(nil)
	_ adapter.SkillDirer     = (*fx)(nil)
)

type fx struct {
	bin       *detect.Binary
	extraArgs []string
	models    modelCache
	subagents subagentScan
}

// New returns the fx adapter. binaryOverride replaces the binary search (""
// searches PATH and well-known dirs); extraArgs are passed on every launch,
// before the request's own extra args.
func New(binaryOverride string, extraArgs []string) adapter.Adapter {
	return &fx{
		bin:       &detect.Binary{Name: "fx", Override: binaryOverride},
		extraArgs: extraArgs,
	}
}

func (f *fx) ID() string          { return ID }
func (f *fx) DisplayName() string { return "fx" }

// Capabilities: resume would need a session id in LaunchRequest.
func (f *fx) Capabilities() adapter.Capabilities {
	return adapter.Capabilities{ActivityState: true, InitialPrompt: true, InitialImages: true}
}

// Detect also starts reading the list of models.
func (f *fx) Detect(ctx context.Context) adapter.Detection {
	d := f.bin.Detect(ctx)
	if d.Available {
		f.Models()
	}
	return d
}

// Launch returns
//
//	fx [extra...] [--model M] [--effort E] [-- <prompt>]
//
// fx attaches an image whose path the prompt names.
func (f *fx) Launch(_ context.Context, req adapter.LaunchRequest) (*adapter.LaunchSpec, error) {
	path := f.bin.Name
	if !req.Sandbox {
		var err error
		if path, err = f.bin.Find(); err != nil {
			return nil, fmt.Errorf("fx: %w", err)
		}
	}
	argv := append([]string{path}, f.extraArgs...)
	argv = append(argv, req.ExtraArgs...)
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	if req.Effort != "" {
		argv = append(argv, "--effort", req.Effort)
	}
	prompt := req.Prompt
	for _, img := range req.Images {
		prompt += " " + img
	}
	if prompt = strings.TrimSpace(prompt); prompt != "" {
		argv = append(argv, "--", prompt)
	}
	return &adapter.LaunchSpec{
		Argv:      argv,
		Env:       map[string]string{"HERDR_PANE_ID": req.AgentID, "FX_HERDR": "1"},
		ReportEnv: "HERDR_SOCKET_PATH",
	}, nil
}

// screenLines is how many non-blank lines at the bottom of the screen a
// dialog is looked for in.
const screenLines = 14

// DetectPrompt recognizes the sign-in choice fx starts with when it has no
// account.
func (f *fx) DetectPrompt(screen string) (string, bool) {
	bottom := adapter.BottomLines(screen, screenLines)
	if adapter.LineStarting(bottom, "Welcome to fx") >= 0 && adapter.LineStarting(bottom, "Choose a sign-in option") >= 0 {
		return "fx asks how to sign in; answer in its terminal", true
	}
	return "", false
}

// DialogOpen implements adapter.DialogDetector: the key hints under every
// list to pick from.
func (f *fx) DialogOpen(screen string) bool {
	for _, l := range adapter.BottomLines(screen, 3) {
		if strings.Contains(l, "↑↓ options") || strings.Contains(l, "↑↓ navigate") {
			return true
		}
	}
	return false
}

// InterruptKeys implements adapter.Interrupter: a working fx stops at the
// second Esc, a dialog at the first.
func (f *fx) InterruptKeys(dialog bool) []string {
	if dialog {
		return []string{"Escape"}
	}
	return []string{"Escape", "Escape"}
}

// dataDir is fx's directory for the home directory home ("" is the daemon
// user's, where FX_HOME names it).
func dataDir(home string) string {
	if home == "" {
		if d := os.Getenv("FX_HOME"); d != "" {
			return d
		}
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = h
	}
	return filepath.Join(home, ".fx")
}

// SkillsDir implements adapter.SkillDirer: fx loads user skills from
// ~/.agents/skills, the folder Codex and Gemini CLI read too.
func (f *fx) SkillsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}
