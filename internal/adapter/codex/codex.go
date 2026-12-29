// Package codex is the adapter for the OpenAI Codex CLI (`codex`).
//
// The agent runs Codex's interactive TUI. Activity state comes from Codex
// lifecycle hooks (the "hooks" feature, stable in 0.154), installed per
// launch with `-c hooks.<Event>=[...]` overrides so ~/.codex is never
// modified. Hooks give turn start, permission requests and turn end; the
// older `notify` program only reports turn completion and would replace the
// user's own notify setting, so it is not installed (HandleHook still
// understands its payload).
//
// Codex only runs hooks the user has trusted. Trust is recorded as
// hooks.state."<source>:<event>:<group>:<handler>".trusted_hash, a SHA-256 of
// the normalized hook definition. Launch computes those hashes for its own
// hooks and passes them as another -c override, so fleet's hooks run without
// a review prompt while the user's untrusted hooks stay untrusted. If a
// future Codex changes the hash scheme, the TUI shows its "Hooks need review"
// dialog instead and activity state is missing until the user trusts them.
//
// Codex also asks "Do you trust the contents of this directory?" (default
// "Yes, continue") in projects it has not seen. Trust is per git repository
// root (the main checkout covers its worktrees) or, outside git, per
// directory; parents do not count. In roots the user marked as trusted,
// Launch passes -c projects={"<dir>"={trust_level="trusted"}}, which Codex
// merges with the user's own projects (a dotted -c projects."<dir>".... key
// is not honoured). Elsewhere DetectPrompt reports the dialog. The startup
// update prompt is disabled because it would block the TUI and offers to run
// an installer.
package codex

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"fleet/internal/adapter"
	"fleet/internal/adapter/detect"
)

// ID is the adapter id.
const ID = "codex"

type codex struct {
	bin       *detect.Binary
	extraArgs []string
	// models is what was read of Codex's model list (model.go).
	models modelCache
	// heads are the rolloutHeads read, by file (tokens.go).
	heads sync.Map
}

// New returns the Codex adapter. binaryOverride replaces the binary search
// ("" searches PATH and well-known dirs); extraArgs are passed on every
// launch, before the request's own extra args.
func New(binaryOverride string, extraArgs []string) adapter.Adapter {
	return &codex{
		bin:       &detect.Binary{Name: "codex", Override: binaryOverride},
		extraArgs: extraArgs,
	}
}

func (c *codex) ID() string          { return ID }
func (c *codex) DisplayName() string { return "Codex" }

// Capabilities: resume would need a session id in LaunchRequest.
func (c *codex) Capabilities() adapter.Capabilities {
	return adapter.Capabilities{ActivityState: true, InitialPrompt: true, InitialImages: true, Instructions: true, MCPServers: true}
}

func (c *codex) Detect(ctx context.Context) adapter.Detection { return c.bin.Detect(ctx) }

// Launch returns
//
//	codex -c check_for_update_on_startup=false -c hooks.<Event>=... -c hooks.state=... [-c projects=...] [extra...] [-m M] [-c model_reasoning_effort=E] [-- prompt]
//
// Codex creates its session id lazily, so SessionID is left empty; it is
// learned from the SessionStart hook.
func (c *codex) Launch(ctx context.Context, req adapter.LaunchRequest) (*adapter.LaunchSpec, error) {
	if req.FleetBinary == "" {
		return nil, errors.New("codex: FleetBinary is required")
	}
	path := c.bin.Name
	if !req.Sandbox {
		var err error
		if path, err = c.bin.Find(); err != nil {
			return nil, fmt.Errorf("codex: %w", err)
		}
	}
	argv := []string{path, "-c", "check_for_update_on_startup=false"}
	for _, o := range HookOverrides(req.FleetBinary, req.AgentID) {
		argv = append(argv, "-c", o)
	}
	if req.TrustDir != "" {
		argv = append(argv, "-c", TrustOverride(req.TrustDir))
	}
	for _, s := range req.MCPServers {
		argv = append(argv, MCPOverrides(s)...)
	}
	if req.Instructions != "" {
		argv = append(argv, "-c", "developer_instructions="+tomlString(req.Instructions))
	}
	argv = append(argv, c.extraArgs...)
	argv = append(argv, req.ExtraArgs...)
	if req.Model != "" {
		argv = append(argv, "-m", req.Model)
	}
	if req.Effort != "" {
		argv = append(argv, "-c", "model_reasoning_effort="+tomlString(req.Effort))
	}
	for _, img := range req.Images {
		argv = append(argv, "--image="+img)
	}
	if req.Prompt != "" {
		// "--" keeps a prompt starting with "-" from being read as a flag.
		argv = append(argv, "--", req.Prompt)
	}
	return &adapter.LaunchSpec{Argv: argv}, nil
}

// MCPOverrides are the -c arguments that add the streamable HTTP MCP
// server s, replacing one of the same name in config.toml. Codex reads its
// bearer token from the environment variable s.TokenEnv.
func MCPOverrides(s adapter.MCPServer) []string {
	key := "mcp_servers." + tomlKey(s.Name)
	out := []string{"-c", key + ".url=" + tomlString(s.URL)}
	if s.TokenEnv != "" {
		out = append(out, "-c", key+".bearer_token_env_var="+tomlString(s.TokenEnv))
	}
	return out
}

// tomlKey quotes k as a TOML key unless it is a bare one.
func tomlKey(k string) string {
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return tomlString(k)
		}
	}
	if k == "" {
		return `""`
	}
	return k
}

// TrustOverride is the -c value that marks dir as a trusted project.
func TrustOverride(dir string) string {
	return fmt.Sprintf(`projects={%s={trust_level="trusted"}}`, tomlString(dir))
}

// DetectPrompt recognizes the startup dialogs that block Codex before any
// hook runs.
// They are drawn at the bottom of the screen; text higher up, or within a
// line, is conversation.
func (c *codex) DetectPrompt(screen string) (string, bool) {
	bottom := adapter.BottomLines(screen, loginLines)
	switch {
	case adapter.LineStarting(bottom, "Do you trust the contents of this directory?") >= 0:
		return "Codex asks whether to trust this directory; answer in its terminal", true
	case adapter.LineStarting(bottom, "Hooks need review") >= 0:
		return "Codex asks to review hooks; answer in its terminal", true
	}
	return "", false
}
