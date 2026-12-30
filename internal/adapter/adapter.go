// Package adapter defines how fleet launches and observes a specific agent
// CLI (claude, codex, ...). To add an agent, implement Adapter in a new
// sub-package and register it in cmd/fleet (see Registry).
//
// Fleet is terminal-first: an adapter only has to produce the command line
// that runs the agent's own interactive TUI inside a tmux session. Everything
// else is optional:
//
//   - activity state (working / idle / needs input): install hooks that call
//     `fleet hook --agent <id> --adapter <adapter> <event>` and translate those
//     events in HandleHook.
//   - initial prompt, resume: advertise them in Capabilities.
//   - startup dialogs no hook reports (folder trust): implement
//     PromptDetector, and honour LaunchRequest.TrustDir to skip them.
//   - signing in from the dashboard: implement Loginer.
//   - sandboxes: honour LaunchRequest.Sandbox and LaunchRequest.Home.
//   - chat view: implement Transcripter, and report the transcript file in
//     StateUpdate.Transcript.
//   - input from the dashboard into dialogs: implement DialogDetector.
//   - workflows (subagents a session runs in the background): implement
//     Workflower.
//   - a choice of model and reasoning effort: implement Modeler, and
//     ModelSwitcher to switch a running session.
//   - questions answered in a form on the dashboard: implement Asker.
//   - permission dialogs answered with Allow and Deny on the dashboard:
//     implement Permitter.
//   - images in the chat: implement TranscriptImager.
//   - how much of the account's plan limits is used: implement Usager.
//   - which account the CLI is logged in with: implement Accounter.
//   - the tokens sessions use: implement TokenCounter.
//   - resuming sessions stopped by a usage limit once it resets: implement
//     Limiter.
//   - skills shared across the fleet: implement SkillDirer.
//   - state a CLI reports itself over a socket, instead of hooks: implement
//     Reporter and set LaunchSpec.ReportEnv.
//   - a CLI that Esc alone does not stop: implement Interrupter.
package adapter

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/ask"
	"fleet/internal/transcript"
	"fleet/internal/workflow"
)

// Adapter launches one kind of agent CLI.
type Adapter interface {
	// ID is the stable identifier used in the protocol, e.g. "claude".
	ID() string
	// DisplayName is shown in UIs, e.g. "Claude Code".
	DisplayName() string
	// Capabilities advertises optional features.
	Capabilities() Capabilities
	// Detect locates the CLI on this machine. It must be cheap enough to call
	// on every ListAdapters request (implementations may cache).
	Detect(ctx context.Context) Detection
	// Launch builds the command that runs the agent. It must not start any
	// process itself; the daemon runs Command inside tmux.
	Launch(ctx context.Context, req LaunchRequest) (*LaunchSpec, error)
	// HandleHook translates an event delivered by `fleet hook` into a state
	// change. Return ok=false to ignore the event.
	HandleHook(ev HookEvent) (update StateUpdate, ok bool)
}

// PromptDetector is implemented by adapters whose CLI can wait on a dialog
// that no hook reports, such as a folder trust prompt at startup. The daemon
// shows the visible screen of a starting agent to DetectPrompt and reports
// NEEDS_INPUT with the returned detail while it matches.
type PromptDetector interface {
	DetectPrompt(screen string) (detail string, ok bool)
}

// Loginer is implemented by adapters whose CLI signs the user in from its
// own terminal: it shows the address of a sign-in page, and may wait for a
// code that page gives. The daemon watches for it at startup and after
// input from the dashboard (/login); the dashboard shows the step as a link
// and a code field instead of a terminal full of wrapped text.
type Loginer interface {
	// DetectLogin reads the sign-in step the bottom of the screen shows,
	// ok=false if it shows none.
	DetectLogin(screen string) (l Login, ok bool)
}

// Login is a sign-in step a Loginer reads off the screen.
type Login struct {
	// Detail says what the CLI waits for, e.g. "Claude asks how to sign in".
	Detail string `json:"detail"`
	// URL is the sign-in page to open; "" while the CLI asks how to sign in.
	URL string `json:"url,omitempty"`
	// Code is a one-time code to enter on that page (device sign-in).
	Code string `json:"code,omitempty"`
	// Paste: the CLI waits for a code the page shows, typed into its
	// terminal.
	Paste bool `json:"paste,omitempty"`
	// Local: the page hands the sign-in to a server on the agent's own
	// machine (localhost), so only a browser on that machine completes it.
	Local bool `json:"local,omitempty"`
}

// DialogDetector is implemented by adapters that can tell from the screen
// whether the CLI shows a dialog (a question, a permission, a menu), where
// Enter picks the highlighted option instead of sending what was typed.
// The daemon does not press Enter after text typed into a dialog from the
// dashboard, and notices dialogs that closed without a hook saying so.
type DialogDetector interface {
	DialogOpen(screen string) bool
}

// WorkDetector is implemented by adapters whose hooks report work with a
// detail that can end without a hook: Claude compacting its conversation,
// cancelled with Esc. The daemon makes the agent idle once its screen no
// longer shows the work.
type WorkDetector interface {
	// WorkGone reports whether screen no longer shows the work of a
	// WORKING state with detail; false if detail names no such work.
	WorkGone(detail, screen string) bool
}

// Asker is implemented by adapters whose CLI asks the user questions with
// choices in a dialog and whose hook can answer them: the hook runs
// `fleet hook --wait` (hookcmd.WaitCommand), the dashboard shows the
// questions as a form, and the hook prints the answer. The dialog stays
// open in the terminal meanwhile: whichever answers first wins.
type Asker interface {
	// Questions returns the questions a hook event asks, ok=false if it
	// asks none the dashboard can answer.
	Questions(ev HookEvent) (qs []ask.Question, ok bool)
	// AnswerOutput is what the hook of ev prints to answer its questions
	// (a was checked against them).
	AnswerOutput(ev HookEvent, a ask.Answer) ([]byte, error)
}

// Permitter is implemented by adapters whose CLI asks permission for a
// tool call in a dialog and whose hook can answer it: the hook runs
// `fleet hook --wait`, the dashboard shows the request with Allow and Deny,
// and the hook prints the decision. As with Asker, the dialog stays open in
// the terminal meanwhile and whichever answers first wins.
type Permitter interface {
	// Permission returns the tool call a hook event asks permission for,
	// ok=false if it asks none the dashboard can answer. The daemon fills
	// in its Id, Subagent and AskedAtMs.
	Permission(ev HookEvent) (req *fleetv1.PermissionRequest, ok bool)
	// PermitOutput is what the hook of ev prints for the user's decision.
	PermitOutput(ev HookEvent, d Decision) ([]byte, error)
}

// Decision answers a permission request.
type Decision struct {
	// Allow lets the call run; else it is denied.
	Allow bool
	// Always, with Allow, also allows what the request's Always lists from
	// now on.
	Always bool
	// Message, with a denial, tells the agent why or what to do instead.
	Message string
}

// Reporter is implemented by adapters whose CLI reports its state itself,
// as JSON lines on a unix socket whose path it reads from the environment
// (LaunchSpec.ReportEnv). Each line reaches HandleHook as a ReportEvent.
type Reporter interface {
	// ReportReply is what to write back for a report, nil for nothing.
	ReportReply(report []byte) []byte
	// CurrentSession is the id of the session the CLI went on to from
	// sessionID without reporting it (such as after /clear), "" if it is
	// still in sessionID or that is unknown. home is as for TranscriptDir.
	CurrentSession(home, sessionID string) string
}

// ReportEvent is the HookEvent.Event of a Reporter's report.
const ReportEvent = "Report"

// Interrupter is implemented by adapters whose CLI is not interrupted by
// one Esc.
type Interrupter interface {
	// InterruptKeys are the keys that stop the turn, by tmux key name,
	// pressed one after the other. dialog is set while the CLI waits in one.
	InterruptKeys(dialog bool) []string
}

// TranscriptImager is implemented by Transcripters whose transcripts hold
// images inline (transcript.Image says where).
type TranscriptImager interface {
	// TranscriptImage returns image n of a transcript line: its media type
	// and data.
	TranscriptImage(line []byte, n int) (mediaType string, data []byte, ok bool)
}

// AuthProvider is implemented by adapters whose CLI keeps its login in a
// file. With [sandbox] auth, the daemon keeps that file in sync between the
// daemon user's home and the sandbox home, so sandboxed agents use the
// host's login.
type AuthProvider interface {
	// AuthFile is the credentials file for a home directory. home "" means
	// the daemon user's own, honouring the CLI's config dir variable.
	AuthFile(home string) string
	// LockAuth takes the lock the CLI holds while writing file, if it uses
	// one, so a sync never interleaves with the CLI's own write.
	LockAuth(ctx context.Context, file string) (unlock func(), err error)
}

// SkillDirer is implemented by adapters whose CLI loads skills (folders
// with a SKILL.md) from a folder of the user's. The daemon links the skills
// the fleet shares (package skills) into it.
type SkillDirer interface {
	// SkillsDir is the daemon user's skills folder, honouring the CLI's
	// config dir variable; "" if there is none.
	SkillsDir() string
}

// SkillDirs returns the skills folders of the adapters in r whose CLI is
// installed, without duplicates (Codex and Gemini CLI share one).
func SkillDirs(ctx context.Context, r *Registry) []string {
	var out []string
	for _, a := range r.All() {
		sd, ok := a.(SkillDirer)
		if !ok {
			continue
		}
		if dir := sd.SkillsDir(); dir != "" && !slices.Contains(out, dir) && a.Detect(ctx).Available {
			out = append(out, dir)
		}
	}
	return out
}

// Transcripter is implemented by adapters whose CLI writes the conversation
// to a transcript file (JSONL), which the dashboard shows as a chat.
type Transcripter interface {
	// TranscriptDir is the directory the CLI keeps its transcripts in, for
	// the home directory home ("" means the daemon user's own, honouring the
	// CLI's config dir variable). The daemon only reads transcripts inside it.
	TranscriptDir(home string) string
	// FindTranscript looks in dir (a TranscriptDir) for the transcript of
	// session sessionID, for agents whose hooks never reported its path.
	FindTranscript(dir, sessionID string) (path string, ok bool)
	// ParseTranscript turns one line of a transcript into chat entries.
	ParseTranscript(line []byte) []transcript.Entry
}

// Workflower is implemented by Transcripters whose CLI runs workflows:
// scripts that start many subagents, in phases, in the background of a
// session. The dashboard shows their progress and each subagent's
// transcript.
type Workflower interface {
	// Workflows lists the workflow runs of the session whose transcript is
	// at path, oldest first. It is called again and again while a run goes
	// on, so it should read only what changed.
	Workflows(path string) []workflow.Run
	// WorkflowTranscript returns the transcript of agent agent of run run
	// of that session, and the parser for its lines.
	WorkflowTranscript(path, run, agent string) (string, transcript.Parser, bool)
}

// Modeler is implemented by adapters whose CLI runs a chosen model at a
// chosen reasoning effort: Launch honours LaunchRequest.Model and .Effort,
// and the dashboard shows which ones a session runs at.
type Modeler interface {
	// Models lists the models and effort levels to offer.
	Models() Models
	// ModelLine updates m from one line of a session's transcript (see
	// Transcripter) that names the model or effort in use, such as a reply
	// or a switch to another model. It is given every line, in order; m
	// starts as what the agent was launched with.
	ModelLine(line []byte, m *SessionModel)
}

// ModelSwitcher is implemented by Modelers that can switch a running
// session to another model or effort, for that session only.
type ModelSwitcher interface {
	// SwitchModel switches the session running in term. model and effort
	// are IDs from Models; "" keeps the current one.
	SwitchModel(ctx context.Context, term Terminal, model, effort string) error
}

// Usager is implemented by adapters whose CLI logs into a subscription
// with usage limits (a 5-hour session, a week, ...): the dashboard shows
// how much of each the daemon user's account has used.
type Usager interface {
	// Usage asks the provider for the current usage of the account the CLI
	// is logged in with. Errors are shown to the user as the reason the
	// usage is unknown.
	Usage(ctx context.Context) (*Usage, error)
}

// Accounter is implemented by adapters whose CLI keeps the account it is
// logged in with in a local file: the dashboard shows it beside the usage.
type Accounter interface {
	// Account reads the account the CLI on this machine is logged in with;
	// nil if it is not logged in (or the login is somewhere fleet cannot
	// read, such as the OS keyring). It asks no server.
	Account() (*Account, error)
}

// Account is the account an agent CLI is logged in with.
type Account struct {
	// Email is the address the account signs in with.
	Email string
	// Org names the organization or workspace, if not a personal one.
	Org string
}

// Usage is how much of an account's plan limits is used.
type Usage struct {
	// Plan names the subscription, e.g. "max 20x"; may be empty.
	Plan   string
	Limits []UsageLimit
}

// UsageLimit is one usage window of a plan.
type UsageLimit struct {
	// Label names the window, e.g. "5h", "week" or "week Fable".
	Label string
	// Model names the model the window counts, as the provider does
	// ("Fable"); empty if it counts every model.
	Model string
	// Percent is how much of it is used, 0-100.
	Percent float64
	// ResetsAt is when the window starts over; zero if unknown.
	ResetsAt time.Time
}

// TokenCounter is implemented by Transcripters whose CLI records the
// tokens its sessions use: the dashboard shows them per session, model and
// day.
type TokenCounter interface {
	// TokenFiles lists the files that record the tokens of the session
	// whose transcript is at path: path itself, then the transcripts of its
	// subagents. It is called again and again while the session goes on.
	TokenFiles(path string) []string
	// TokenLine returns the tokens one line of such a file records, ok=false
	// if it records none. It is given every line of a file, in order; s,
	// zero at the start, is its own to keep what later lines need.
	TokenLine(line []byte, s *TokenScan) (u TokenUse, ok bool)
}

// TokenScan is what a TokenCounter keeps while it reads a file.
type TokenScan struct {
	// Model is the model named last, for CLIs that name it on lines of
	// their own.
	Model string
	// Total is the running total recorded last, for CLIs that keep one.
	Total int64
	// Prev are the running totals recorded last, for CLIs that keep one per
	// kind of token.
	Prev Tokens
}

// TokenUse is what one reply of a model used.
type TokenUse struct {
	// ID names the reply. A session counts an ID once, however many lines
	// and files repeat it; "" always counts.
	ID string
	// Model is the CLI's name for the model, e.g. "claude-opus-5-5"; ""
	// if unknown.
	Model string
	// TimeMs is when it was, ms since the epoch; 0 if unknown.
	TimeMs int64
	Tokens
}

// Tokens counts tokens. No token is in two of the fields.
type Tokens struct {
	// Input went to the model without coming from or going to its prompt
	// cache.
	Input int64 `json:"input"`
	// CacheWrite went to the model and into its prompt cache.
	CacheWrite int64 `json:"cacheWrite"`
	// CacheWrite1h is the part of CacheWrite the cache keeps for an hour,
	// which costs more than five minutes; 0 if the CLI does not say.
	CacheWrite1h int64 `json:"cacheWrite1h,omitempty"`
	// CacheRead came from the prompt cache: the conversation so far, read
	// again with every reply.
	CacheRead int64 `json:"cacheRead"`
	// Output is what the model wrote, its thinking included.
	Output int64 `json:"output"`
}

// Add adds o to t.
func (t *Tokens) Add(o Tokens) {
	t.Input += o.Input
	t.CacheWrite += o.CacheWrite
	t.CacheWrite1h += o.CacheWrite1h
	t.CacheRead += o.CacheRead
	t.Output += o.Output
}

// New is every token but those read from the cache.
func (t Tokens) New() int64 { return t.Input + t.CacheWrite + t.Output }

// Limiter is implemented by Transcripters whose CLI ends a turn when the
// account runs out of its plan's usage limits, and goes on with a new
// prompt once they reset. The daemon then types a message to resume the
// session (see config.LimitsConfig).
type Limiter interface {
	// LimitLine updates l from one line of a session's transcript: a turn
	// stopped by a usage limit sets it, anything showing the session went
	// on after it (a prompt, a reply) clears it. It is given every line, in
	// order, starting from a zero Limit.
	LimitLine(line []byte, l *Limit)
}

// ScreenLimiter is implemented by Limiters whose CLI may not write a turn
// stopped by a usage limit to its transcript, but shows it on the screen.
type ScreenLimiter interface {
	// LimitsOnScreen counts the turns stopped by a usage limit that screen
	// shows. One more than before means another turn was stopped.
	LimitsOnScreen(screen string) int
}

// Limit is whether a session's last turn was stopped by a usage limit.
type Limit struct {
	Hit bool
	// Window names the limit that ran out as Usage does ("5h", "week");
	// empty if unknown.
	Window string
	// ResetsAt is when it resets; zero if unknown.
	ResetsAt time.Time
}

// Terminal is the terminal of a live agent.
type Terminal interface {
	// Screen is its visible screen, as text.
	Screen(ctx context.Context) (string, error)
	// Type types text, then presses Enter if submit.
	Type(ctx context.Context, text string, submit bool) error
	// Press presses keys, by tmux key name ("Enter", "Down", "s").
	Press(ctx context.Context, keys ...string) error
}

// Models is what a Modeler offers.
type Models struct {
	Models []Model
	// Efforts are the reasoning effort levels, least first.
	Efforts []Choice
}

// Model is a model a Modeler offers.
type Model struct {
	ID, Label string
	// Efforts are the IDs of the efforts it runs at, none if it has no
	// effort levels.
	Efforts []string
}

// Choice is one of a list of options.
type Choice struct{ ID, Label string }

// SessionModel is the model and effort a session runs at.
type SessionModel struct {
	// Model is the ID of one of the Modeler's models, "" if unknown or none
	// matches; Name is what the CLI calls it, e.g. "claude-opus-5-5".
	Model, Name string
	// Effort is the ID of one of its efforts, "" if unknown or none.
	Effort string
}

// Find returns the model with ID id.
func (ms Models) Find(id string) (Model, bool) {
	for _, m := range ms.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// HasEffort reports whether id is one of the effort levels.
func (ms Models) HasEffort(id string) bool {
	for _, e := range ms.Efforts {
		if e.ID == id {
			return true
		}
	}
	return false
}

// Capabilities mirrors fleetv1.AdapterCapabilities.
type Capabilities struct {
	ActivityState bool
	InitialPrompt bool
	Resume        bool
	// InitialImages: LaunchRequest.Images are attached to the prompt.
	InitialImages bool
	// Instructions: LaunchRequest.Instructions go into the agent's system
	// prompt. Without it the daemon puts them before the prompt.
	Instructions bool
	// MCPServers: the agent gets LaunchRequest.MCPServers.
	MCPServers bool
}

// Proto converts to the wire type.
func (c Capabilities) Proto() *fleetv1.AdapterCapabilities {
	return &fleetv1.AdapterCapabilities{
		ActivityState: c.ActivityState,
		InitialPrompt: c.InitialPrompt,
		Resume:        c.Resume,
		InitialImages: c.InitialImages,
	}
}

// Detection is the result of Adapter.Detect.
type Detection struct {
	Available bool
	Path      string
	Version   string
	// Reason explains why Available is false.
	Reason string
}

// LaunchRequest is everything an adapter needs to build its command.
type LaunchRequest struct {
	// AgentID is the fleet agent id; pass it to `fleet hook --agent`.
	AgentID string
	// AgentName is the human-friendly agent name.
	AgentName string
	// Cwd is the directory the agent runs in (already validated).
	Cwd string
	// Prompt is the optional initial prompt.
	Prompt string
	// Images are paths of image files to attach to Prompt, for adapters
	// with InitialImages.
	Images []string
	// Instructions are added to the agent's system prompt, for adapters
	// with Capabilities.Instructions: what fleet tells the agent about the
	// work it was started for (a ticket of a task tracker, see package
	// tasks), kept apart from the prompt.
	Instructions string
	// MCPServers are MCP servers the agent gets for this session only, for
	// adapters with Capabilities.MCPServers. A server of the same name in
	// the user's own CLI config is replaced.
	MCPServers []MCPServer
	// Model and Effort are the model and reasoning effort to run at, for
	// Modelers: IDs from Models (Model may also be any name the CLI takes).
	// "" leaves it to the CLI's own default.
	Model, Effort string
	// ExtraArgs are appended verbatim.
	ExtraArgs []string
	// FleetBinary is the absolute path of the running fleet executable, for
	// hook commands.
	FleetBinary string
	// StateDir is a private per-agent directory the adapter may write to
	// (e.g. generated settings files). Removed when the agent is forgotten.
	StateDir string
	// TrustDir, if set, is a directory the user has chosen to trust: the
	// agent's git repository root (the main one for worktrees) or, outside
	// git, its directory. The adapter should keep the CLI from asking
	// whether to trust it.
	TrustDir string
	// Sandbox is set when the command runs in a container whose image
	// provides the CLI on its PATH: Argv[0] should be the bare command name,
	// and the CLI need not be installed on the host. Every path in this
	// request is the same inside the container.
	Sandbox bool
	// Home, if set, is the host directory the agent uses as its home
	// directory (HOME inside a sandbox). Per-user config the adapter writes,
	// such as folder trust, goes there instead of the daemon user's home.
	Home string
}

// MCPServer is a streamable HTTP MCP server.
type MCPServer struct {
	Name, URL string
	// TokenEnv names the environment variable holding the bearer token
	// sent to the server (the daemon sets it in the session); "" sends
	// none. The token itself never goes into a file or the command line.
	TokenEnv string
	// Trusted: the agent may call the server's tools without asking for
	// permission each time (what they may do is up to the server).
	Trusted bool
}

// LaunchSpec is the command the daemon runs in tmux.
type LaunchSpec struct {
	// Argv[0] should be an absolute path.
	Argv []string
	// Env is added to the agent's environment.
	Env map[string]string
	// UnsetEnv lists variables to remove from the inherited environment
	// (e.g. ANTHROPIC_API_KEY to avoid silent metered billing).
	UnsetEnv []string
	// SessionID is the adapter's own session id if known up front.
	SessionID string
	// ReportEnv names the environment variable a Reporter reads the path of
	// its report socket from; the daemon sets it.
	ReportEnv string
}

// HookEvent is what `fleet hook` delivered.
type HookEvent struct {
	AgentID string
	Event   string
	Payload []byte
	// Transcript is the session's transcript, for a ReportEvent: reports do
	// not name it. "" while there is none.
	Transcript string
}

// StateUpdate is a state change derived from a hook.
type StateUpdate struct {
	State fleetv1.AgentState
	// Detail is a short human-readable note (e.g. the permission being asked).
	Detail string
	// SessionID, if non-empty, records the adapter's session id.
	SessionID string
	// Transcript, if non-empty, is the session's transcript file as the CLI
	// sees it (inside a sandbox: a path in the container). See Transcripter.
	Transcript string
	// Subagent names the subagent the event came from, "" for the agent
	// itself, and Call the tool call it is about ("" if none, such as a
	// turn ending), summarized the same way by every event of that call.
	// Tool calls go on while a dialog waits for the user (in parallel, or
	// in background subagents), so a NEEDS_INPUT update opens a dialog for
	// its Subagent and Call, which only their own updates close.
	Subagent string
	Call     string
	// AsideStart marks the start of work the CLI also does between turns
	// (Claude compacting its conversation while idle), and AsideEnd its
	// end: the agent goes back to IDLE then if no turn was going on when
	// the work started, nor began since.
	AsideStart, AsideEnd bool
}

// Registry holds the adapters known to the daemon.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

// NewRegistry returns a registry containing as.
func NewRegistry(as ...Adapter) *Registry {
	r := &Registry{adapters: map[string]Adapter{}}
	for _, a := range as {
		r.Register(a)
	}
	return r
}

// Register adds or replaces an adapter.
func (r *Registry) Register(a Adapter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[a.ID()] = a
}

// Get returns the adapter with the given id.
func (r *Registry) Get(id string) (Adapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[id]
	return a, ok
}

// All returns adapters sorted by id.
func (r *Registry) All() []Adapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Adapter, 0, len(r.adapters))
	for _, a := range r.adapters {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}
