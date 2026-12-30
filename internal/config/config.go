// Package config owns fleet's on-disk layout and config.toml.
//
// Layout (FLEET_HOME, default ~/.fleet, mode 0700):
//
//	config.toml        user config (roots, listen and web addresses, name)
//	fleet.sock         local control socket (mode 0600)
//	daemon.pid         pid of the running daemon
//	daemon.log         daemon log when started via `fleet start` or `fleet service`
//	identity/          server TLS key+cert, client device key (0600)
//	devices.json       paired devices (0600)
//	web-token          web dashboard admin token (0600, see web.LoadOrCreateToken)
//	servers.json       daemons this machine has paired with as a client (0600)
//	machines.json      names and stars the dashboard gives the fleet's machines
//	agents.json        agent registry (0600)
//	agents/<id>/       per-agent state dir (adapter files)
//	worktrees/         git worktrees created for agents
//	clones/            repositories cloned for agents (CLONE isolation)
//	sandbox/           what Docker sandboxes mount ([sandbox] dir, see SandboxConfig)
//	skills/            skills shared with the fleet, linked into each agent CLI (package skills)
//	skills.json        what is known of each shared skill, deleted ones included
//	tasks.json         where each task source's polling stands, tickets waiting (package tasks)
//	board.json         which machine keeps the fleet's board
//	board.db           the board, on the machine that keeps it (0600, package board)
//	teams/<team id>/   a team this daemon created or joined (package gateway, 0700):
//	  member-key.json  this fleet's member key in the team (0600)
//	  state.json       trusted roster, team keys, invite secrets, subscriptions (0600)
//	  pending/         updates held back by a pin, decrypted (<bundle>.tar.gz, 0600)
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	fleetv1 "fleet/gen/fleetv1"

	"github.com/BurntSushi/toml"
)

// DefaultListen is the default TCP listen address for remote clients.
const DefaultListen = "0.0.0.0:7420"

// DefaultWeb is the default address of the web dashboard.
const DefaultWeb = "0.0.0.0:7421"

// Config is config.toml.
type Config struct {
	// Name shown to clients and in mDNS. Default: hostname.
	Name string `toml:"name"`
	// Listen is the TCP address for remote (TLS) clients. "" or "off" disables it.
	Listen string `toml:"listen"`
	// Web is the address of the web dashboard (plain HTTP; viewing needs
	// no auth, managing roots needs the web-token). "" means DefaultWeb,
	// "off" disables it.
	Web string `toml:"web,omitempty"`
	// MDNS enables LAN advertisement. Default true.
	MDNS *bool `toml:"mdns"`
	// StayAwake keeps the machine from sleeping while agents have work to
	// do (macOS: caffeinate). Default true.
	StayAwake *bool `toml:"stay_awake,omitempty"`
	// AutoUpdate installs new fleet releases and restarts the daemon on
	// them once no agent works. Default true.
	AutoUpdate *bool `toml:"auto_update,omitempty"`
	// PullOnStart: an agent starting on a branch that is behind its remote
	// is asked to pull first. Default true.
	PullOnStart *bool `toml:"pull_on_start,omitempty"`
	// SpeedTest measures the internet connection every few hours, to show
	// it with the machine's stats. Default true.
	SpeedTest *bool `toml:"speed_test,omitempty"`
	// TmuxSocket is the tmux -L socket name. Default: DefaultTmuxSocket.
	TmuxSocket string `toml:"tmux_socket"`
	// DefaultIsolation: "worktree" (default; falls back to pinned outside git) or "pinned".
	DefaultIsolation string `toml:"default_isolation"`
	// WorkDir is where the agents' projects live on this machine: folder
	// pickers open here and new folders go here by default. It is not a
	// root. Absolute, or "~/..."; "" means the home directory.
	WorkDir string `toml:"work_dir,omitempty"`
	Roots   []Root `toml:"root"`
	// Adapter-specific overrides, e.g. [adapter.claude] binary = "/opt/claude".
	Adapters map[string]AdapterConfig `toml:"adapter"`
	// Sandbox configures Docker sandboxes ([sandbox]).
	Sandbox SandboxConfig `toml:"sandbox,omitempty"`
	// Limits configures what happens to agents stopped by a usage limit
	// ([limits]).
	Limits LimitsConfig `toml:"limits,omitempty"`
	// Tasks are the task trackers fleet takes work from ([[tasks]]).
	Tasks []TaskSource `toml:"tasks,omitempty"`
	// Speech is the speech-to-text service behind the dashboard's
	// microphone button ([speech]).
	Speech SpeechConfig `toml:"speech,omitempty"`
	// Board is what this machine does for the fleet's board ([board]).
	Board BoardConfig `toml:"board,omitempty"`
}

// SpeechConfig is the [speech] table: a speech-to-text service with
// OpenAI's transcription API (POST <endpoint>/audio/transcriptions) that
// turns what is said into the dashboard's message boxes into text.
type SpeechConfig struct {
	// Endpoint is the API's base URL, e.g. "http://127.0.0.1:8970/v1".
	// Empty: this machine has none, and the dashboard uses another
	// machine's of the fleet, if one has it.
	Endpoint string `toml:"endpoint,omitempty"`
	// Model is sent as the request's model. Empty sends none: a service
	// with one model needs none.
	Model string `toml:"model,omitempty"`
}

// DefaultResumeMessage is what is typed into a session to resume it once
// the usage limit that stopped it resets.
const DefaultResumeMessage = "continue"

// LimitsConfig is the [limits] table.
type LimitsConfig struct {
	// AutoResume: an agent stopped by a usage limit of its account is
	// resumed once the limit resets. Default true; the dashboard switches
	// it per agent.
	AutoResume *bool `toml:"auto_resume,omitempty"`
	// Message is typed into the session to resume it. Default
	// DefaultResumeMessage.
	Message string `toml:"message,omitempty"`
}

// AutoResumeOn reports the effective auto_resume setting.
func (l LimitsConfig) AutoResumeOn() bool { return l.AutoResume == nil || *l.AutoResume }

// MessageOrDefault returns Message or DefaultResumeMessage.
func (l LimitsConfig) MessageOrDefault() string {
	if strings.TrimSpace(l.Message) == "" {
		return DefaultResumeMessage
	}
	return l.Message
}

// DefaultSandboxImage is the image `fleet sandbox build` creates.
const DefaultSandboxImage = "fleet-agent:latest"

// DefaultSandboxEnv lists the daemon environment variables passed into
// sandboxes when [sandbox] env is not set: credentials agents commonly need
// that cannot be read from the host's files inside a container. Claude
// Code's ANTHROPIC_API_KEY is deliberately missing (it switches to metered
// billing); add it to env to opt in.
var DefaultSandboxEnv = []string{"CLAUDE_CODE_OAUTH_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}

// SandboxConfig is the [sandbox] table.
type SandboxConfig struct {
	// Default is the sandbox of agents that do not ask for one: "none"
	// (default) or "docker".
	Default string `toml:"default,omitempty"`
	// Image is the Docker image. Default DefaultSandboxImage.
	Image string `toml:"image,omitempty"`
	// Network is passed to docker run --network. Default: Docker's bridge.
	Network string `toml:"network,omitempty"`
	// Env names daemon environment variables to pass into containers (when
	// set). nil means DefaultSandboxEnv.
	Env []string `toml:"env,omitempty"`
	// Args are extra docker run arguments, e.g. ["--memory=8g", "--cpus=4"].
	Args []string `toml:"args,omitempty"`
	// Docker is the docker CLI. Default "docker" from PATH.
	Docker string `toml:"docker,omitempty"`
	// Auth lists adapters whose host login sandboxed agents share, e.g.
	// ["claude", "codex"]: the daemon keeps their credentials file in sync
	// between the daemon user's home and the sandbox home.
	Auth []string `toml:"auth,omitempty"`
	// Dir holds everything containers mount from fleet: worktrees and
	// clones of sandboxed agents (worktrees/, clones/), their state dirs
	// (agents/<id>/), the sandbox HOME (home/) and a copy of the fleet
	// binary (bin/). Docker must be able to see it: a snap-packaged Docker
	// cannot see hidden folders such as ~/.fleet. A leading "~/" is
	// expanded. Default <FLEET_HOME>/sandbox.
	Dir string `toml:"dir,omitempty"`
}

// DirOrDefault returns Dir, with "~/" expanded, or <FLEET_HOME>/sandbox.
func (s SandboxConfig) DirOrDefault() string {
	switch {
	case s.Dir == "":
		return Path("sandbox")
	case strings.HasPrefix(s.Dir, "~/"):
		if u, err := os.UserHomeDir(); err == nil {
			return filepath.Join(u, s.Dir[2:])
		}
	}
	return filepath.Clean(s.Dir)
}

// ImageOrDefault returns Image or DefaultSandboxImage.
func (s SandboxConfig) ImageOrDefault() string {
	if s.Image == "" {
		return DefaultSandboxImage
	}
	return s.Image
}

// EnvOrDefault returns Env or DefaultSandboxEnv.
func (s SandboxConfig) EnvOrDefault() []string {
	if s.Env == nil {
		return DefaultSandboxEnv
	}
	return s.Env
}

// DockerOrDefault returns Docker or "docker".
func (s SandboxConfig) DockerOrDefault() string {
	if s.Docker == "" {
		return "docker"
	}
	return s.Docker
}

// Root is an allowed folder.
type Root struct {
	Name     string   `toml:"name"`
	Path     string   `toml:"path"`
	Adapters []string `toml:"adapters,omitempty"`
	// Trust pre-accepts the agent CLIs' folder trust prompt for agents
	// started here (see fleetv1.Root.trust).
	Trust bool `toml:"trust,omitempty"`
}

// AdapterConfig overrides adapter behaviour.
type AdapterConfig struct {
	Binary string   `toml:"binary"`
	Args   []string `toml:"args"`
}

// Proto converts a root to the wire type.
func (r Root) Proto() *fleetv1.Root {
	return &fleetv1.Root{Name: r.Name, Path: r.Path, Adapters: r.Adapters, Trust: r.Trust}
}

// ErrOutsideRoots is returned when a path is not inside any root.
var ErrOutsideRoots = errors.New("path is outside the configured roots")

// ErrUnknownRoot is returned for a root name that is not configured.
var ErrUnknownRoot = errors.New("no root named")

// Home returns FLEET_HOME or ~/.fleet (not created).
func Home() (string, error) {
	if h := os.Getenv("FLEET_HOME"); h != "" {
		return filepath.Abs(h)
	}
	u, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	return filepath.Join(u, ".fleet"), nil
}

// EnsureHome creates the home dir (0700) and returns it.
func EnsureHome() (string, error) {
	h, err := Home()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(h, 0o700); err != nil {
		return "", err
	}
	return h, nil
}

// Path joins elem onto Home. Panics only if Home fails; callers validated Home at startup.
func Path(elem ...string) string {
	h, err := Home()
	if err != nil {
		panic(err)
	}
	return filepath.Join(append([]string{h}, elem...)...)
}

// DefaultTmuxSocket is "fleet" for the default home (~/.fleet) and
// "fleet-<hash of FLEET_HOME>" otherwise, so a daemon on another home never
// shares (and reaps) the tmux server of the main daemon.
func DefaultTmuxSocket() string {
	h, err := Home()
	if err != nil {
		return "fleet"
	}
	if u, err := os.UserHomeDir(); err == nil && h == filepath.Join(u, ".fleet") {
		return "fleet"
	}
	sum := sha256.Sum256([]byte(h))
	return "fleet-" + hex.EncodeToString(sum[:4])
}

// SocketPath is Path("fleet.sock").
func SocketPath() string { return Path("fleet.sock") }

// Load reads config.toml, applying defaults. A missing file yields defaults.
func Load() (*Config, error) {
	h, err := Home()
	if err != nil {
		return nil, err
	}
	c := &Config{}
	md, err := toml.DecodeFile(filepath.Join(h, "config.toml"), c)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		md = toml.MetaData{}
	case err != nil:
		return nil, fmt.Errorf("config.toml: %w", err)
	}
	if !md.IsDefined("listen") {
		c.Listen = DefaultListen
	}
	if md.IsDefined("sandbox", "env") && c.Sandbox.Env == nil {
		c.Sandbox.Env = []string{} // env = [] passes nothing
	}
	if c.Sandbox.Dir != "" && !filepath.IsAbs(c.Sandbox.Dir) && !strings.HasPrefix(c.Sandbox.Dir, "~/") {
		return nil, fmt.Errorf("config.toml: [sandbox] dir must be absolute or start with ~/, not %q", c.Sandbox.Dir)
	}
	if c.WorkDir != "" && !filepath.IsAbs(c.WorkDir) && c.WorkDir != "~" && !strings.HasPrefix(c.WorkDir, "~/") {
		return nil, fmt.Errorf("config.toml: work_dir must be absolute or start with ~/, not %q", c.WorkDir)
	}
	switch c.Sandbox.Default {
	case "", "none", "docker":
	default:
		return nil, fmt.Errorf("config.toml: [sandbox] default must be \"none\" or \"docker\", not %q", c.Sandbox.Default)
	}
	if err := c.checkTasks(); err != nil {
		return nil, fmt.Errorf("config.toml: %w", err)
	}
	if err := c.Board.check(); err != nil {
		return nil, fmt.Errorf("config.toml: %w", err)
	}
	c.applyDefaults()
	return c, nil
}

func (c *Config) applyDefaults() {
	if c.Name == "" {
		if hn, err := os.Hostname(); err == nil {
			c.Name = hn
		} else {
			c.Name = "fleet"
		}
	}
	if c.TmuxSocket == "" {
		c.TmuxSocket = DefaultTmuxSocket()
	}
	if c.DefaultIsolation == "" {
		c.DefaultIsolation = "worktree"
	}
}

// Save writes config.toml atomically (temp file + rename, 0600).
func (c *Config) Save() error {
	h, err := EnsureHome()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	return writeFileAtomic(filepath.Join(h, "config.toml"), buf.Bytes())
}

// MDNSEnabled reports the effective mdns setting.
func (c *Config) MDNSEnabled() bool { return c.MDNS == nil || *c.MDNS }

// StayAwakeOn reports the effective stay_awake setting.
func (c Config) StayAwakeOn() bool { return c.StayAwake == nil || *c.StayAwake }

// AutoUpdateOn reports the effective auto_update setting.
func (c Config) AutoUpdateOn() bool { return c.AutoUpdate == nil || *c.AutoUpdate }

// PullOnStartOn reports the effective pull_on_start setting.
func (c Config) PullOnStartOn() bool { return c.PullOnStart == nil || *c.PullOnStart }

// SpeedTestOn reports the effective speed_test setting.
func (c Config) SpeedTestOn() bool { return c.SpeedTest == nil || *c.SpeedTest }

// WorkDirOrHome returns the work folder (WorkDir with "~" expanded,
// symlink-resolved), or the home directory when none is set or it is not
// a folder (anymore). "" when there is neither.
func (c Config) WorkDirOrHome() string {
	home, _ := os.UserHomeDir()
	p := c.WorkDir
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home == "" {
			return ""
		}
		p = filepath.Join(home, p[1:])
	}
	if p != "" {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			if fi, err := os.Stat(real); err == nil && fi.IsDir() {
				return real
			}
		}
	}
	return home
}

// SetWorkDir validates path (absolute or "~/...", an existing folder) and
// makes it WorkDir, symlink-resolved; "" goes back to the home directory.
// It does not Save.
func (c *Config) SetWorkDir(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		c.WorkDir = ""
		return nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("no home directory to find %s in", path)
		}
		path = filepath.Join(home, path[1:])
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("work folder must be an absolute path: %q", path)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no folder %s: %w", path, fs.ErrNotExist)
	} else if err != nil {
		return err
	}
	if fi, err := os.Stat(real); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", real)
	}
	c.WorkDir = real
	return nil
}

// writeFileAtomic writes data to a temp file next to path (0600), syncs it
// and renames it into place.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
