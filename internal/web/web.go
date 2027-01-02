// Package web serves the daemon's dashboard: the embedded single page under
// static/, a WebSocket (/ws) that streams this daemon's agents, paired
// devices, roots and the fleet daemons seen on the LAN, and a small admin
// API under /api/ (see admin.go) to browse this machine's folders, add or
// remove roots, and start, follow, type into and stop agents (agents.go),
// here or on other fleets holding the same fleet key (see peers.go).
//
// It serves plain HTTP. Viewing needs no auth; the admin API needs the
// token `fleet web` prints. Requests must name this machine in their Host
// (an IP, localhost or its hostname, see allowedHost) so other sites cannot
// reach it through DNS rebinding, and the WebSocket keeps coder/websocket's
// same-origin check.
//
// The hub holds ONE agent subscription for the whole server, not one per
// browser tab: it keeps the current state and fans out JSON messages to
// every WebSocket client. A client whose buffer fills up is dropped, never
// waited for. Devices and LAN peers are only polled while a client is
// connected; a request that needs the peers without one browses then
// (hub.freshPeers).
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/ask"
	"fleet/internal/config"
	"fleet/internal/discovery"
	"fleet/internal/gateway"
	"fleet/internal/skills"
	"fleet/internal/workflow"
)

const (
	writeTimeout    = 5 * time.Second
	shutdownTimeout = 2 * time.Second
	devicePoll      = 2 * time.Second
	peerPoll        = 10 * time.Second
	browseTimeout   = 3 * time.Second
	// peerMisses is how many consecutive browses may miss a peer before it
	// leaves the list.
	peerMisses = 2
	// minPeerPrefix is the shortest id prefix that names a peer.
	minPeerPrefix = 4
	// clientBuffer is the per-client message backlog beyond the snapshot.
	clientBuffer = 256
)

// pingEvery is how often an idle socket carries a "ping" message. The
// browser cannot see WebSocket ping frames, so a plain message is what
// lets it tell a quiet connection from a dead one (it gives up after a
// few missed). A var for the tests.
var pingEvery = 15 * time.Second

var pingMsg = []byte(`{"type":"ping"}`)

// csp lets the page frame itself (the split view shows a second session in
// a frame), and no other site frame it.
const csp = "default-src 'self'; connect-src 'self'; img-src 'self' data:; media-src 'self' blob:; frame-src 'self' blob:; style-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'self'; form-action 'none'"

// netmapCSP is the policy of netmap.html, the hidden frame that draws the
// network map: Mermaid needs inline styles to measure and draw, which the
// dashboard itself keeps forbidding.
const netmapCSP = "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; frame-ancestors 'self'; form-action 'none'"

// Source is what the dashboard shows; the daemon implements it.
type Source interface {
	// Info describes this daemon.
	Info() Info
	// SubscribeAgents streams AgentUpserted events for every agent, then
	// SnapshotDone, then live AgentUpserted, AgentRemoved and RootsChanged.
	// The channel is closed if the subscriber was dropped as too slow.
	SubscribeAgents() (events <-chan *fleetv1.Event, cancel func())
	// Devices lists the paired devices.
	Devices() []Device
	// Roots lists the configured roots.
	Roots() []*fleetv1.Root
	// WorkDir is the work folder, where folder pickers open and new
	// folders go (fleetv1.SetWorkDirRequest): the home directory when none
	// is set.
	WorkDir() string
	// SetWorkDir sets the work folder ("" for the home directory) and
	// returns it. Errors meant for the user are *Error.
	SetWorkDir(path string) (string, error)
	// Settings changes the daemon's settings that are set in req and
	// returns them all (fleetv1.SettingsRequest).
	Settings(req *fleetv1.SettingsRequest) (*fleetv1.Settings, error)
	// ListRepos lists GitHub repositories to start a project from: the
	// account's own when query is "", else a search
	// (fleetv1.ListReposRequest). Errors meant for the user are *Error.
	ListRepos(ctx context.Context, query string) (*fleetv1.ListReposResponse, error)
	// CloneRepo clones a GitHub repository and adds it as a root
	// (fleetv1.CloneRepoRequest). Errors meant for the user are *Error.
	CloneRepo(ctx context.Context, req *fleetv1.CloneRepoRequest) (*fleetv1.CloneRepoResponse, error)
	// AddRoot adds a root. Errors meant for the user are *Error.
	AddRoot(req *fleetv1.AddRootRequest) (*fleetv1.Root, error)
	// UpdateRoot replaces a root by name. Errors meant for the user are *Error.
	UpdateRoot(name string, req *fleetv1.AddRootRequest) (*fleetv1.Root, error)
	// RemoveRoot removes a root by name. Errors meant for the user are *Error.
	RemoveRoot(name string) error
	// Adapters lists the agent adapters.
	Adapters(ctx context.Context) []Adapter
	// Usage lists the agent CLIs whose account has plan limits or is
	// known, whether they are installed, which account they are logged in
	// with, and how much of the limits is used.
	Usage(ctx context.Context) []AgentUsage
	// Tokens reports the tokens the sessions of this machine used in the
	// last days days, today included (0: ever).
	Tokens(days int) TokenReport
	// HostStats reads how this machine is doing.
	HostStats(ctx context.Context) *fleetv1.HostStats
	// Update reports how the daemon keeps itself up to date, and can
	// change that (see fleetv1.UpdateRequest).
	Update(ctx context.Context, req *fleetv1.UpdateRequest) (*fleetv1.UpdateStatus, error)
	// UploadDir is where uploaded files go (see uploads.go), a folder
	// agents can read, sandboxed ones too; "" takes no uploads.
	UploadDir() string

	// ReceiveMessage delivers a message from another fleet machine to an
	// agent here (fleetv1.SendMessageRequest.machine, messages.go) and
	// returns it as kept here, with its receiver.
	ReceiveMessage(ctx context.Context, m RemoteMessage) (*fleetv1.BusMessage, *fleetv1.Agent, error)
	// MessageState takes what another fleet machine says became of a
	// message sent there: a 404 *Error when no message st.ID went there.
	MessageState(st RemoteState) error

	// Agents lists every agent, finished ones included.
	Agents() []*fleetv1.Agent
	// RunAgent starts an agent. Errors meant for the user are *Error, here
	// and below.
	RunAgent(ctx context.Context, req *fleetv1.RunAgentRequest) (*fleetv1.Agent, error)
	// StopAgent kills an agent's session.
	StopAgent(ctx context.Context, req *fleetv1.KillAgentRequest) (*fleetv1.KillAgentResponse, error)
	// SendInput attaches images to a live agent's prompt, types text into
	// its terminal, then Enter if submit, then presses keys (tmux key
	// names). While the agent shows a dialog, images are refused and Enter
	// after text is held back (it would pick the dialog's highlighted
	// option), which held reports.
	SendInput(ctx context.Context, agent, text string, submit bool, keys []string, images [][]byte) (held bool, err error)
	// Interrupt interrupts the turn a live agent is working on, as Esc in
	// its terminal does, and returns it; interrupted reports that its
	// transcript recorded the interruption (the agent is idle then).
	Interrupt(ctx context.Context, agent string) (a *fleetv1.Agent, interrupted bool, err error)
	// Screen is the visible terminal screen of a live agent.
	Screen(ctx context.Context, agent string) (Screen, error)
	// Chat finds an agent's transcript.
	Chat(agent string) (Chat, error)
	// Workflows returns an agent and the workflow runs of its session.
	Workflows(agent string) (*fleetv1.Agent, []workflow.Run, error)
	// WorkflowChat finds the transcript of agent sub of an agent's
	// workflow run run.
	WorkflowChat(agent, run, sub string) (Chat, error)
	// SwitchModel switches a live agent's session to another model and/or
	// effort ("" keeps the current one), for that session only.
	SwitchModel(ctx context.Context, agent, model, effort string) (*Model, error)
	// Answer answers the questions id the agent waits on (Chat.Asks).
	Answer(agent, id string, a ask.Answer) error
	// Permit allows or denies the permission request id of an agent
	// (Agent.Permissions).
	Permit(agent, id string, d adapter.Decision) error
	// SetAutoResume switches resuming a live agent after a usage limit
	// (auto non-nil) and/or resumes it now, and returns it.
	SetAutoResume(ctx context.Context, agent string, auto *bool, now bool) (*fleetv1.Agent, error)
	// SetNote sets or ("") clears the note on an agent and returns it.
	SetNote(agent, note string) (*fleetv1.Agent, error)
	// SetSnooze puts a live agent aside for d, or wakes it (0), and
	// returns it (fleetv1.Agent.snoozed_until_ms).
	SetSnooze(agent string, d time.Duration) (*fleetv1.Agent, error)
	// SetPinned pins a live agent to the top of the lists, or unpins it,
	// and returns it (fleetv1.Agent.pinned_at_ms).
	SetPinned(agent string, pinned bool) (*fleetv1.Agent, error)
	// EditQueue adds a message to a live agent's queue, removes one, or
	// pauses or resumes the queue, and returns the agent
	// (fleetv1.EditQueueRequest).
	EditQueue(req *fleetv1.EditQueueRequest) (*fleetv1.Agent, error)
	// EditSecrets shares secrets with a live agent or deletes them
	// (fleetv1.EditSecretsRequest).
	EditSecrets(req *fleetv1.EditSecretsRequest) (*fleetv1.EditSecretsResponse, error)
	// MergePull merges a pull request an agent created and returns it
	// after (fleetv1.MergePullRequestRequest).
	MergePull(ctx context.Context, req *fleetv1.MergePullRequestRequest) (*fleetv1.PullRequest, error)
	// RefreshPulls looks up the agents' open pull requests on GitHub now
	// and returns the agents that have pull requests.
	RefreshPulls(ctx context.Context) []*fleetv1.Agent
	// PullDetail looks up what pull request pr (its URL or number) of an
	// agent has beyond its status, and returns its status too, as it was
	// looked up with it.
	PullDetail(ctx context.Context, agent, pr string) (*fleetv1.PullRequest, *PullDetail, error)
	// Git reads, fetches, pulls or pushes an agent's checkout
	// (fleetv1.GitRequest).
	Git(ctx context.Context, req *fleetv1.GitRequest) (*fleetv1.GitResponse, error)
}

// BrowseFunc finds fleet daemons on the LAN and the tailnet
// (discovery.BrowseAll).
type BrowseFunc func(ctx context.Context, timeout time.Duration) ([]discovery.Found, error)

// Options configures New.
type Options struct {
	// Addr is the listen address, e.g. "0.0.0.0:7421".
	Addr   string
	Source Source
	// TokenPath is the admin token file (see LoadOrCreateToken). Empty
	// disables the admin API.
	TokenPath string
	// KeyPath is the fleet key file: daemons holding the same key manage
	// each other through their dashboards (see peers.go). Empty disables it.
	KeyPath string
	// PushKeyPath (the VAPID key) and PushSubsPath (the browsers'
	// subscriptions) enable Web Push (push.go). Empty disables it.
	PushKeyPath  string
	PushSubsPath string
	// LabelsPath keeps the names and stars the dashboard gives the
	// fleet's machines (labels.go). Empty disables them.
	LabelsPath string
	// GroupsPath keeps the dashboard's folder groups (groups.go). Empty
	// disables them.
	GroupsPath string
	// Skills is this machine's shared skills, kept the same as the other
	// daemons' holding the fleet key (skills.go). Nil shares none.
	Skills *skills.Store
	// Teams is this daemon's membership in teams (teams.go). Nil has none.
	Teams *gateway.Gateway
	// Speech is the speech-to-text service behind the dashboard's
	// microphone button (speech.go). Its zero value has none.
	Speech Speech
	// Board is this daemon's end of the fleet's board (board.go). Nil has
	// none.
	Board Board
	Log   *slog.Logger
	// Browse defaults to discovery.BrowseAll on this dashboard's port and
	// the default one. Tests replace it.
	Browse BrowseFunc
}

// Server is the dashboard's HTTP server.
type Server struct {
	opts Options
	// host is the literal host of Addr, accepted as a Host header.
	host string
	// hostname is this machine's hostname (first label), accepted as the
	// first label of a Host header.
	hostname string
	hub      *hub
	wg       sync.WaitGroup
	// nonces and peerHTTP serve requests between daemons (peers.go).
	nonces   nonces
	peerHTTP *http.Client
	// linkKey signs links to files (raw.go), anew with each start.
	linkKey [32]byte
	// push sends notifications; nil when disabled.
	push *pusher
	// index remembers what was read from transcripts (index.go).
	index indexCache
	// webPort is the port Serve listens on, for the hello.
	webPort int
	// skillKick asks skillLoop for a round now.
	skillKick chan struct{}
	// labels names and stars machines; nil when disabled.
	labels *labelStore
	// groups puts folders in groups; nil when disabled.
	groups *groupStore
	// relay holds requests to the board until its keeper polls (board.go).
	relay boardRelay
	// starts are the agents the page started lately (once.go).
	starts starts
}

// Ports are the dashboard ports to look for on the tailnet
// (discovery.BrowseTailnet): own, this dashboard's, and the default one.
func Ports(own string) []int {
	_, def, _ := net.SplitHostPort(config.DefaultWeb)
	var out []int
	for _, s := range []string{own, def} {
		if p, err := strconv.Atoi(s); err == nil && p > 0 && p <= 65535 && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// CheckAddr returns an error unless addr is host:port.
func CheckAddr(addr string) error {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("web address %q: %w", addr, err)
	}
	return nil
}

// New validates opts.Addr and returns a server that is not listening yet.
func New(opts Options) (*Server, error) {
	if err := CheckAddr(opts.Addr); err != nil {
		return nil, err
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	host, port, _ := net.SplitHostPort(opts.Addr)
	if opts.Browse == nil {
		ports := Ports(port)
		opts.Browse = func(ctx context.Context, timeout time.Duration) ([]discovery.Found, error) {
			return discovery.BrowseAll(ctx, timeout, ports)
		}
	}
	s := &Server{opts: opts, host: strings.ToLower(host), peerHTTP: newPeerClient(), skillKick: make(chan struct{}, 1)}
	if _, err := rand.Read(s.linkKey[:]); err != nil {
		return nil, err
	}
	if hn, err := os.Hostname(); err == nil {
		s.hostname = firstLabel(hn)
	}
	s.hub = newHub(opts.Source, opts.Browse, opts.Log)
	if s.push = newPusher(opts.PushKeyPath, opts.PushSubsPath, opts.Log); s.push != nil {
		s.hub.notify = s.push.notify
	}
	if opts.LabelsPath != "" {
		var err error
		if s.labels, err = openLabels(opts.LabelsPath); err != nil {
			opts.Log.Warn("machine names unreadable, starting without", "path", opts.LabelsPath, "err", err)
			s.labels = &labelStore{path: opts.LabelsPath, m: map[string]MachineLabel{}}
		}
		s.hub.labels = labelsMsg(s.labels.all())
	}
	if opts.GroupsPath != "" {
		var err error
		if s.groups, err = openGroups(opts.GroupsPath); err != nil {
			opts.Log.Warn("folder groups unreadable, starting without", "path", opts.GroupsPath, "err", err)
			s.groups = &groupStore{path: opts.GroupsPath, list: []FolderGroup{}}
		}
		s.hub.groups = groupsMsg(s.groups.all())
	}
	return s, nil
}

// Serve serves on ln (listening on Addr) until ctx is cancelled, then
// shuts the server down and closes every WebSocket.
func (s *Server) Serve(ctx context.Context, ln net.Listener) {
	s.opts.Log.Info("web ui", "url", "http://"+ln.Addr().String()+"/")
	if a, ok := ln.Addr().(*net.TCPAddr); ok {
		s.webPort = a.Port
	}
	s.start(ctx)
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.opts.Log.Warn("web ui stopped", "err", err)
	}
	// Shutdown does not track hijacked WebSocket connections: the hub
	// closes them when ctx ends; wait for that.
	s.wg.Wait()
}

// start runs the hub until ctx ends.
func (s *Server) start(ctx context.Context) {
	s.hub.ctx = ctx
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.hub.run(ctx)
	}()
	if s.opts.Skills != nil && s.opts.KeyPath != "" {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.skillLoop(ctx)
		}()
	}
}

// handler routes /ws, /api/ and the static files, behind the Host check
// and the security headers.
func (s *Server) handler() http.Handler {
	files := http.FileServer(http.FS(staticFS))
	api := s.apiHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		if !s.allowedHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/ws":
			s.serveWS(w, r)
		default:
			if r.URL.Path == "/netmap.html" {
				h.Set("Content-Security-Policy", netmapCSP)
			}
			if !serveAsset(w, r) {
				files.ServeHTTP(w, r)
			}
		}
	})
}

// allowedHost reports whether the Host header names this machine: an IP,
// localhost, the listen host, or a name whose first label is the hostname
// ("zerox", "zerox.local", "zerox.tailnet.ts.net"). Anything else is a
// foreign name pointed at us (DNS rebinding).
func (s *Server) allowedHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	switch {
	case host == "localhost", host == s.host, net.ParseIP(host) != nil:
		return true
	case s.hostname != "" && firstLabel(host) == s.hostname:
		return true
	}
	return false
}

// firstLabel returns the lowercased first DNS label of name.
func firstLabel(name string) string {
	label, _, _ := strings.Cut(strings.ToLower(name), ".")
	return label
}

// serveWS streams the snapshot and then live messages to one browser, with
// a "ping" when it has been quiet for pingEvery, or when the browser asks
// for one: any message from it does. That is how a page back in front finds
// out at once whether its socket survived.
func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil) // same-origin check stays on
	if err != nil {
		return // Accept wrote the response
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1024)
	ctx, cancel := context.WithCancel(s.hub.ctx)
	defer cancel()
	asked := make(chan struct{}, 1)
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return // closed, by either side
			}
			select {
			case asked <- struct{}{}:
			default: // one answer is on its way
			}
		}
	}()
	c := s.hub.join(ctx)
	if c == nil {
		conn.Close(websocket.StatusGoingAway, "server stopping")
		return
	}
	defer s.hub.leave(c)
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		var b []byte
		select {
		case m, ok := <-c.send:
			if !ok { // dropped as slow, or the server stops
				conn.Close(websocket.StatusGoingAway, c.reason)
				return
			}
			b = m
			ping.Reset(pingEvery)
		case <-ping.C:
			b = pingMsg
		case <-asked:
			b = pingMsg
		case <-ctx.Done():
			return
		}
		wctx, cancel := context.WithTimeout(ctx, writeTimeout)
		err := conn.Write(wctx, websocket.MessageText, b)
		cancel()
		if err != nil {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Messages (server -> browser). Timestamps are ms since the epoch; slices
// are never nil so they encode as [].

// Info describes this daemon ("hello").
type Info struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Hostname    string `json:"hostname"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	StartedAtMs int64  `json:"startedAtMs"`
	// Listen is the effective TLS listen address, or "off".
	Listen string `json:"listen"`
	// MDNS reports whether the daemon advertises itself.
	MDNS bool `json:"mdns"`
}

// Device is a paired device.
type Device struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Platform     string `json:"platform"`
	PairedAtMs   int64  `json:"pairedAtMs"`
	LastSeenAtMs int64  `json:"lastSeenAtMs"`
	Connected    bool   `json:"connected"`
}

// Peer is a fleet daemon on the LAN.
type Peer struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Host  string   `json:"host"`
	Addrs []string `json:"addrs"`
	Port  int      `json:"port"`
	// WebPort is the port of the peer's dashboard, 0 if it does not
	// advertise one.
	WebPort int  `json:"webPort"`
	Self    bool `json:"self"`
	// Via is the network requests to it take: viaLocal, viaTailnet, or ""
	// when that is not known.
	Via string `json:"via,omitempty"`
}

// The networks between two machines (Peer.Via).
const (
	viaLocal   = "local"
	viaTailnet = "tailnet"
)

// viaAddr is the network the address a of p is on.
func (p Peer) viaAddr(a string) string {
	switch {
	case discovery.IsTailnet(a):
		return viaTailnet
	case p.Via == viaLocal:
		return viaLocal
	}
	return ""
}

// Root is an allowed folder.
type Root struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Adapters []string `json:"adapters"`
	Trust    bool     `json:"trust"`
}

// Agent is an agent, with enums as lowercase names.
type Agent struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Adapter         string `json:"adapter"`
	Path            string `json:"path"`
	Root            string `json:"root"`
	Cwd             string `json:"cwd"`
	Isolation       string `json:"isolation"`
	Branch          string `json:"branch"`
	State           string `json:"state"`
	StateDetail     string `json:"stateDetail"`
	ExitCode        *int32 `json:"exitCode"`
	CreatedAtMs     int64  `json:"createdAtMs"`
	UpdatedAtMs     int64  `json:"updatedAtMs"`
	AttachedClients int32  `json:"attachedClients"`
	Sandbox         string `json:"sandbox"`
	CloneURL        string `json:"cloneUrl"`
	// Worktree is the agent's worktree or clone, until it is removed.
	Worktree string `json:"worktree"`
	// UsageLimit is set while a usage limit stopped the agent.
	UsageLimit *AgentLimit `json:"usageLimit,omitempty"`
	// PullRequests are the GitHub pull requests it created, oldest first.
	PullRequests []PullRequest `json:"pullRequests"`
	// Git is the git state of its checkout; nil outside a repository.
	Git *GitStatus `json:"git,omitempty"`
	// Note is what the user noted on it, "" if nothing.
	Note string `json:"note"`
	// SnoozedUntilMs is until when the user put it aside, 0 if not.
	SnoozedUntilMs int64 `json:"snoozedUntilMs"`
	// PinnedAtMs is when the user pinned it to the top, 0 if not.
	PinnedAtMs int64 `json:"pinnedAtMs"`
	// Title is the conversation's title, "" before its first message.
	Title string `json:"title"`
	// Model is the model its session runs at, "" if unknown.
	Model string `json:"model"`
	// Queue is what the user queued for it, next first; QueuePaused holds
	// it (after Stop).
	Queue       []QueuedMessage `json:"queue"`
	QueuePaused bool            `json:"queuePaused"`
	// Secrets are the names of the secrets shared with it, sorted.
	Secrets []string `json:"secrets"`
	// Permissions are the tool calls it waits to be allowed to make, in
	// the order its CLI asks, in short: viewing needs no token, and what a
	// call writes may be secret. GET .../permissions has them in full,
	// POST .../permit answers them.
	Permissions []Permission `json:"permissions"`
	// Task is the tracker ticket it was started for, nil if none.
	Task *AgentTask `json:"task,omitempty"`
}

// Permission is a tool call an agent waits to be allowed to make
// (fleetv1.PermissionRequest). In Agent it has only its id, tool,
// summary, subagent and time (the summary is the agent's state detail
// meanwhile); permissionOf fills in the rest.
type Permission struct {
	ID       string `json:"id"`
	Tool     string `json:"tool"`
	Summary  string `json:"summary"`
	Subagent string `json:"subagent,omitempty"`
	// AskedAtMs is when the agent asked.
	AskedAtMs int64 `json:"askedAtMs"`
	// Target is the file, folder or address the call is about.
	Target string `json:"target,omitempty"`
	// Body is what the call does; BodyKind ("command", "diff", "json",
	// "text") says how to show it.
	Body        string `json:"body,omitempty"`
	BodyKind    string `json:"bodyKind,omitempty"`
	Description string `json:"description,omitempty"`
	// Always lists what allowing it always also allows from now on; none
	// when that is no choice.
	Always []string `json:"always,omitempty"`
}

// permissionOf is p in full.
func permissionOf(p *fleetv1.PermissionRequest) Permission {
	return Permission{
		ID: p.Id, Tool: p.Tool, Summary: p.Summary, Subagent: p.Subagent, AskedAtMs: p.AskedAtMs,
		Target: p.Target, Body: p.Body, BodyKind: p.BodyKind, Description: p.Description, Always: p.Always,
	}
}

// AgentTask is the ticket of a task tracker an agent works
// (fleetv1.AgentTask).
type AgentTask struct {
	Source string `json:"source"`
	Kind   string `json:"kind"`
	Key    string `json:"key"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	// Keys are all its tickets, in the order worked.
	Keys []string `json:"keys"`
}

// QueuedMessage is a message in an agent's queue (fleetv1.QueuedMessage).
type QueuedMessage struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	AddedAtMs int64  `json:"addedAtMs"`
	// From is the agent that sent it with fleet msg; Reply marks its
	// answer to a message this agent sent.
	From  string `json:"from,omitempty"`
	Reply bool   `json:"reply,omitempty"`
}

// GitStatus is the git state of an agent's checkout (fleetv1.GitStatus).
type GitStatus struct {
	Dir         string `json:"dir"`
	Branch      string `json:"branch"`
	Head        string `json:"head"`
	HeadSubject string `json:"headSubject"`
	HeadTimeMs  int64  `json:"headTimeMs"`
	Upstream    string `json:"upstream"`
	Ahead       int32  `json:"ahead"`
	Behind      int32  `json:"behind"`
	Base        string `json:"base"`
	BaseAhead   int32  `json:"baseAhead"`
	BaseBehind  int32  `json:"baseBehind"`
	Changed     int32  `json:"changed"`
	Conflicts   int32  `json:"conflicts"`
	Operation   string `json:"operation"`
	Remote      string `json:"remote"`
	FetchedAtMs int64  `json:"fetchedAtMs"`
	CheckedAtMs int64  `json:"checkedAtMs"`
	Detail      string `json:"detail"`
	// DefaultBranch: the upstream is the remote's default branch.
	DefaultBranch bool `json:"defaultBranch,omitempty"`
	// MainDir is set in a linked git worktree: the repository's main
	// checkout.
	MainDir string `json:"mainDir,omitempty"`
}

func gitOf(g *fleetv1.GitStatus) *GitStatus {
	if g == nil {
		return nil
	}
	return &GitStatus{
		Dir: g.Dir, Branch: g.Branch, Head: g.Head, HeadSubject: g.HeadSubject, HeadTimeMs: g.HeadTimeMs,
		Upstream: g.Upstream, Ahead: g.Ahead, Behind: g.Behind,
		Base: g.Base, BaseAhead: g.BaseAhead, BaseBehind: g.BaseBehind,
		Changed: g.Changed, Conflicts: g.Conflicts, Operation: g.Operation, Remote: g.Remote,
		FetchedAtMs: g.FetchedAtMs, CheckedAtMs: g.CheckedAtMs, Detail: g.Detail, DefaultBranch: g.DefaultBranch,
		MainDir: g.MainDir,
	}
}

// PullRequest is a pull request an agent created (fleetv1.PullRequest).
type PullRequest struct {
	URL    string `json:"url"`
	Repo   string `json:"repo"`
	Number int32  `json:"number"`
	Title  string `json:"title"`
	// State is "open", "merged", "closed", or "unspecified" until looked up.
	State          string `json:"state"`
	Draft          bool   `json:"draft"`
	HeadBranch     string `json:"headBranch"`
	BaseBranch     string `json:"baseBranch"`
	MergeState     string `json:"mergeState"`
	Checks         string `json:"checks"` // "unspecified" (none), "pending", "passing", "failing"
	ReviewDecision string `json:"reviewDecision"`
	Additions      int32  `json:"additions"`
	Deletions      int32  `json:"deletions"`
	ChangedFiles   int32  `json:"changedFiles"`
	CreatedAtMs    int64  `json:"createdAtMs"`
	MergedAtMs     int64  `json:"mergedAtMs"`
	CheckedAtMs    int64  `json:"checkedAtMs"`
	Detail         string `json:"detail"`
	// MergeMethods are "squash", "merge", "rebase", preferred first.
	MergeMethods []string `json:"mergeMethods"`
	// UpdatedAtMs is when it last changed on GitHub; 0 if not looked up.
	UpdatedAtMs int64 `json:"updatedAtMs"`
	// How many of its checks passed (or were skipped), failed and run.
	ChecksPassed  int32 `json:"checksPassed"`
	ChecksFailed  int32 `json:"checksFailed"`
	ChecksPending int32 `json:"checksPending"`
	// FailedChecks names the failed checks, at most 5.
	FailedChecks []string     `json:"failedChecks"`
	Reviews      []PullReview `json:"reviews"`
	Comments     int32        `json:"comments"`
	Commits      int32        `json:"commits"`
	Labels       []string     `json:"labels"`
	// AutoMerge is the method GitHub merges it with once it may: "squash",
	// "merge", "rebase"; "" when auto-merge is off.
	AutoMerge string `json:"autoMerge"`
}

// PullReview is a reviewer of a pull request (fleetv1.PullReview): State
// is "approved", "changes_requested", "commented" or "requested".
type PullReview struct {
	Login string `json:"login"`
	State string `json:"state"`
}

func pullOf(p *fleetv1.PullRequest) PullRequest {
	out := PullRequest{
		URL: p.Url, Repo: p.Repo, Number: p.Number, Title: p.Title,
		State: enumName(p.State, "PULL_REQUEST_STATE_"), Draft: p.Draft,
		HeadBranch: p.HeadBranch, BaseBranch: p.BaseBranch, MergeState: p.MergeState,
		Checks: enumName(p.Checks, "CHECKS_STATE_"), ReviewDecision: p.ReviewDecision,
		Additions: p.Additions, Deletions: p.Deletions, ChangedFiles: p.ChangedFiles,
		CreatedAtMs: p.CreatedAtMs, MergedAtMs: p.MergedAtMs, CheckedAtMs: p.CheckedAtMs,
		Detail: p.Detail, MergeMethods: []string{},
		UpdatedAtMs: p.UpdatedAtMs, ChecksPassed: p.ChecksPassed, ChecksFailed: p.ChecksFailed, ChecksPending: p.ChecksPending,
		FailedChecks: nonNil(p.FailedChecks), Reviews: make([]PullReview, 0, len(p.Reviews)),
		Comments: p.Comments, Commits: p.Commits, Labels: nonNil(p.Labels),
	}
	for _, m := range p.MergeMethods {
		out.MergeMethods = append(out.MergeMethods, enumName(m, "MERGE_METHOD_"))
	}
	for _, r := range p.Reviews {
		out.Reviews = append(out.Reviews, PullReview{Login: r.Login, State: r.State})
	}
	if p.AutoMerge != fleetv1.MergeMethod_MERGE_METHOD_UNSPECIFIED {
		out.AutoMerge = enumName(p.AutoMerge, "MERGE_METHOD_")
	}
	return out
}

// AgentLimit is a usage limit that stopped an agent (fleetv1.UsageLimit).
type AgentLimit struct {
	Window     string `json:"window"`
	ResetsAtMs int64  `json:"resetsAtMs"`
	ResumeAtMs int64  `json:"resumeAtMs"`
	AutoResume bool   `json:"autoResume"`
	Detail     string `json:"detail"`
}

// enumName turns AGENT_STATE_NEEDS_INPUT into "needs_input".
func enumName(s fmt.Stringer, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), prefix))
}

func agentOf(a *fleetv1.Agent) Agent {
	out := Agent{
		ID: a.Id, Name: a.Name, Adapter: a.Adapter, Path: a.Path, Root: a.Root, Cwd: a.Cwd,
		Isolation:   enumName(a.Isolation, "ISOLATION_"),
		Branch:      a.Branch,
		State:       enumName(a.State, "AGENT_STATE_"),
		StateDetail: a.StateDetail,
		CreatedAtMs: a.CreatedAtMs, UpdatedAtMs: a.UpdatedAtMs,
		AttachedClients: a.AttachedClients,
		Sandbox:         enumName(a.Sandbox, "SANDBOX_"),
		CloneURL:        a.CloneUrl,
		Worktree:        a.Worktree,
		PullRequests:    make([]PullRequest, 0, len(a.PullRequests)),
		Git:             gitOf(a.Git),
		Note:            a.Note,
		SnoozedUntilMs:  a.SnoozedUntilMs,
		PinnedAtMs:      a.PinnedAtMs,
		Model:           a.Model,
		Title:           a.Title,
		Queue:           make([]QueuedMessage, 0, len(a.Queue)),
		QueuePaused:     a.QueuePaused,
		Secrets:         nonNil(a.Secrets),
		Permissions:     make([]Permission, 0, len(a.Permissions)),
	}
	for _, p := range a.Permissions {
		out.Permissions = append(out.Permissions, Permission{ID: p.Id, Tool: p.Tool, Summary: p.Summary, Subagent: p.Subagent, AskedAtMs: p.AskedAtMs})
	}
	for _, q := range a.Queue {
		out.Queue = append(out.Queue, QueuedMessage{ID: q.Id, Text: q.Text, AddedAtMs: q.AddedAtMs, From: q.From, Reply: q.Reply})
	}
	if t := a.Task; t != nil {
		out.Task = &AgentTask{Source: t.Source, Kind: t.Kind, Key: t.Key, Title: t.Title, URL: t.Url, Keys: t.Keys}
	}
	for _, p := range a.PullRequests {
		out.PullRequests = append(out.PullRequests, pullOf(p))
	}
	if a.HasExitCode {
		code := a.ExitCode
		out.ExitCode = &code
	}
	if l := a.UsageLimit; l != nil {
		out.UsageLimit = &AgentLimit{
			Window: l.Window, ResetsAtMs: l.ResetsAtMs, ResumeAtMs: l.ResumeAtMs,
			AutoResume: l.AutoResume, Detail: l.Detail,
		}
	}
	return out
}

func rootsOf(roots []*fleetv1.Root) []Root {
	out := make([]Root, 0, len(roots))
	for _, r := range roots {
		out = append(out, Root{Name: r.Name, Path: r.Path, Adapters: nonNil(r.Adapters), Trust: r.Trust})
	}
	return out
}

// rootsMsg is the roots message: the roots and the work folder.
func rootsMsg(roots []*fleetv1.Root, workDir string) []byte {
	b := encode("roots", "roots", rootsOf(roots))
	wd, _ := json.Marshal(workDir)
	return append(append(append(b[:len(b)-1], `,"workDir":`...), wd...), '}')
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// encode builds {"type":typ,key:v} (key may be empty for no payload).
func encode(typ, key string, v any) []byte {
	b := []byte(`{"type":"` + typ + `"`)
	if key != "" {
		p, err := json.Marshal(v)
		if err != nil {
			panic(err) // only plain structs are encoded
		}
		b = append(append(b, `,"`+key+`":`...), p...)
	}
	return append(b, '}')
}

// ---------------------------------------------------------------------------
// Hub

// client is one WebSocket connection's outbox.
type client struct {
	send chan []byte
	// reason is the close reason once send is closed.
	reason string
}

type agentEntry struct {
	createdAtMs int64
	state       string
	limit       *AgentLimit
	// pulls is how many of its pull requests were looked up.
	pulls int
	// snoozed is until when the user put it aside (Unix ms), 0 if not.
	snoozed int64
	msg     []byte
}

type peerEntry struct {
	peer   Peer
	misses int
}

type hub struct {
	src    Source
	browse BrowseFunc
	log    *slog.Logger
	// ctx is the server's lifetime, set before run.
	ctx context.Context
	// ready is closed once the first agent snapshot is in.
	ready     chan struct{}
	readyOnce sync.Once

	mu      sync.Mutex
	closed  bool
	clients map[*client]struct{}
	conns   sync.WaitGroup
	// stopPoll ends the device and peer pollers (running while clients > 0).
	stopPoll context.CancelFunc
	agents   map[string]agentEntry
	roots    []byte
	devices  []byte
	peers    []byte
	// labels is the "labels" message: machine names and stars (labels.go).
	labels []byte
	// groups is the "groups" message: the folder groups (groups.go).
	groups []byte
	// board is the "board" message, and asked the questions on the board
	// with when to tell the user of each, zero once told (board.go).
	board   []byte
	asked   map[string]time.Time
	peerSet map[string]*peerEntry
	// browsed is set once the first mDNS browse finished; "peers" messages
	// carry it as "complete" so the browser does not take the LAN list
	// arriving after a self-only list for newly added fleets.
	browsed bool
	// notify, if set, is told about agents that need the user (notice).
	notify func(Notice)
	// done holds the "is done" notices waiting for the agent to stay
	// idle (holdDoneLocked), by agent id; doneWait is how long.
	done     map[string]*time.Timer
	doneWait time.Duration
}

func newHub(src Source, browse BrowseFunc, log *slog.Logger) *hub {
	return &hub{
		src: src, browse: browse, log: log,
		ready:    make(chan struct{}),
		clients:  map[*client]struct{}{},
		agents:   map[string]agentEntry{},
		peerSet:  map[string]*peerEntry{},
		done:     map[string]*time.Timer{},
		doneWait: doneWait,
	}
}

// run follows the agent subscription (resubscribing if dropped) until ctx
// ends, then closes every client and waits for their handlers.
func (h *hub) run(ctx context.Context) {
	for ctx.Err() == nil {
		// Subscribe first, then read the roots: the subscription's snapshot
		// has no roots, and any later change is queued on it.
		events, cancel := h.src.SubscribeAgents()
		roots := rootsMsg(h.src.Roots(), h.src.WorkDir())
		h.mu.Lock()
		if !bytes.Equal(h.roots, roots) {
			h.roots = roots
			h.broadcastLocked(roots)
		}
		h.mu.Unlock()
		h.follow(ctx, events)
		cancel()
		if ctx.Err() == nil {
			h.log.Warn("web ui: agent subscription dropped, resubscribing")
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	h.mu.Lock()
	h.closed = true
	for c := range h.clients {
		h.dropLocked(c, "server stopping")
	}
	h.mu.Unlock()
	h.conns.Wait()
}

// follow applies events until the channel closes or ctx ends. Agents that
// are missing from a (re)subscription's snapshot are removed.
func (h *hub) follow(ctx context.Context, events <-chan *fleetv1.Event) {
	seen := map[string]bool{}
	for {
		var ev *fleetv1.Event
		var ok bool
		select {
		case <-ctx.Done():
			return
		case ev, ok = <-events:
			if !ok {
				return
			}
		}
		h.mu.Lock()
		switch k := ev.Kind.(type) {
		case *fleetv1.Event_AgentUpserted:
			a := agentOf(k.AgentUpserted)
			if seen != nil {
				seen[a.ID] = true
			}
			msg := encode("agent", "agent", a)
			prev, ok := h.agents[a.ID]
			if !ok || !bytes.Equal(prev.msg, msg) {
				h.agents[a.ID] = agentEntry{createdAtMs: a.CreatedAtMs, state: a.State, limit: a.UsageLimit, pulls: lookedUp(a.PullRequests), snoozed: a.SnoozedUntilMs, msg: msg}
				h.broadcastLocked(msg)
			}
			// Only changes seen live count: a (re)subscription's snapshot
			// replays states the user may have seen long ago.
			if ok && seen == nil && h.notify != nil {
				h.noticeLocked(prev, a)
			}
		case *fleetv1.Event_AgentRemoved:
			h.removeAgentLocked(k.AgentRemoved)
		case *fleetv1.Event_RootsChanged:
			h.roots = rootsMsg(k.RootsChanged.GetRoots(), k.RootsChanged.GetWorkDir())
			h.broadcastLocked(h.roots)
		case *fleetv1.Event_SnapshotDone:
			for id := range h.agents {
				if seen != nil && !seen[id] {
					h.removeAgentLocked(id)
				}
			}
			seen = nil
			h.readyOnce.Do(func() { close(h.ready) })
		}
		h.mu.Unlock()
	}
}

func (h *hub) removeAgentLocked(id string) {
	h.dropDoneLocked(id)
	if _, ok := h.agents[id]; ok {
		delete(h.agents, id)
		h.broadcastLocked(encode("agentRemoved", "id", id))
	}
}

// join registers a client, its outbox pre-filled with the snapshot. It
// returns nil if the server stops first.
func (h *hub) join(ctx context.Context) *client {
	select {
	case <-h.ready:
	case <-ctx.Done():
		return nil
	}
	hello := encode("hello", "server", h.src.Info())
	devices := encode("devices", "devices", nonNil(h.src.Devices()))
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.setDevicesLocked(devices)
	if h.peers == nil {
		h.peers = h.peersMsgLocked()
	}
	entries := make([]agentEntry, 0, len(h.agents))
	for _, e := range h.agents {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].createdAtMs != entries[j].createdAtMs {
			return entries[i].createdAtMs < entries[j].createdAtMs
		}
		return bytes.Compare(entries[i].msg, entries[j].msg) < 0
	})
	c := &client{send: make(chan []byte, len(entries)+8+clientBuffer)}
	for _, b := range [][]byte{hello, h.devices, h.peers, h.labels, h.groups, h.board, h.roots} {
		if b != nil {
			c.send <- b
		}
	}
	for _, e := range entries {
		c.send <- e.msg
	}
	c.send <- encode("snapshotDone", "", nil)
	h.clients[c] = struct{}{}
	h.conns.Add(1)
	if len(h.clients) == 1 {
		pctx, cancel := context.WithCancel(h.ctx)
		h.stopPoll = cancel
		go h.pollDevices(pctx)
		go h.pollPeers(pctx)
	}
	return c
}

// leave unregisters c (its handler ended).
func (h *hub) leave(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; ok {
		h.dropLocked(c, "")
	}
	h.conns.Done()
}

// dropLocked unregisters c and closes its outbox; the last client stops
// the pollers.
func (h *hub) dropLocked(c *client, reason string) {
	delete(h.clients, c)
	c.reason = reason
	close(c.send)
	if len(h.clients) == 0 && h.stopPoll != nil {
		h.stopPoll()
		h.stopPoll = nil
	}
}

// broadcastLocked queues msg for every client, dropping those that are
// too far behind.
func (h *hub) broadcastLocked(msg []byte) {
	for c := range h.clients {
		select {
		case c.send <- msg:
		default:
			h.log.Warn("web ui: dropping slow client")
			h.dropLocked(c, "too slow")
		}
	}
}

func (h *hub) setDevicesLocked(msg []byte) {
	if !bytes.Equal(h.devices, msg) {
		h.devices = msg
		h.broadcastLocked(msg)
	}
}

// pollDevices re-reads the paired devices until ctx ends.
func (h *hub) pollDevices(ctx context.Context) {
	t := time.NewTicker(devicePoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		msg := encode("devices", "devices", nonNil(h.src.Devices()))
		h.mu.Lock()
		h.setDevicesLocked(msg)
		h.mu.Unlock()
	}
}

// pollPeers browses mDNS now and then every peerPoll until ctx ends. A peer
// stays listed until peerMisses consecutive browses missed it.
func (h *hub) pollPeers(ctx context.Context) {
	t := time.NewTicker(peerPoll)
	defer t.Stop()
	for {
		found, err := h.browse(ctx, browseTimeout)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.log.Debug("web ui: mdns browse failed", "err", err)
		}
		h.mu.Lock()
		if err == nil {
			h.updatePeersLocked(found)
		}
		h.browsed = true
		if msg := h.peersMsgLocked(); !bytes.Equal(h.peers, msg) {
			h.peers = msg
			h.broadcastLocked(msg)
		}
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *hub) updatePeersLocked(found []discovery.Found) {
	seen := map[string]bool{}
	for _, f := range found {
		key := f.ServerID
		if key == "" {
			key = "instance:" + f.Instance
		}
		seen[key] = true
		h.peerSet[key] = &peerEntry{peer: Peer{
			ID: f.ServerID, Name: f.Name, Host: f.Host, Addrs: nonNil(f.Addrs), Port: f.Port, WebPort: f.WebPort,
			Via: viaOf(f),
		}}
	}
	for key, e := range h.peerSet {
		if !seen[key] {
			if e.misses++; e.misses >= peerMisses {
				delete(h.peerSet, key)
			}
		}
	}
}

// viaOf is the Peer.Via of a daemon found.
func viaOf(f discovery.Found) string {
	switch {
	case f.Local:
		return viaLocal
	case len(f.Addrs) > 0 && discovery.IsTailnet(f.Addrs[0]):
		return viaTailnet
	}
	return ""
}

// leftNetwork puts addr, where peer id no longer answers, behind its other
// addresses until a browse finds it on this machine's network again: the
// next requests go straight to the tailnet.
func (h *hub) leftNetwork(id, addr string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.peerSet[id]
	if !ok || e.peer.Via != viaLocal || e.peer.Addrs[0] != addr {
		return
	}
	p := e.peer
	p.Addrs = append(slices.Clone(p.Addrs[1:]), addr)
	p.Via = viaOf(discovery.Found{Addrs: p.Addrs})
	h.peerSet[id] = &peerEntry{peer: p, misses: e.misses}
}

// freshPeers brings the peer list up to date for a request that needs it
// without a dashboard open: the pollers keep it current only while a
// browser is connected (join), so without one, or before their first
// browse, it browses now.
func (h *hub) freshPeers(ctx context.Context) {
	h.mu.Lock()
	polled := h.stopPoll != nil && h.browsed
	h.mu.Unlock()
	if polled {
		return
	}
	found, err := h.browse(ctx, browseTimeout)
	if err != nil {
		h.log.Debug("web ui: mdns browse failed", "err", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.updatePeersLocked(found)
	h.browsed = true
	if msg := h.peersMsgLocked(); !bytes.Equal(h.peers, msg) {
		h.peers = msg
		h.broadcastLocked(msg)
	}
}

// peer returns the fleet daemon id seen on the LAN, never this one.
func (h *hub) peer(id string) (Peer, bool) {
	if id == "" || id == h.src.Info().ID {
		return Peer{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.peerSet[id]
	if !ok {
		return Peer{}, false
	}
	return e.peer, true
}

// errSelf means a machine named for a peer is this one.
var errSelf = errors.New("that is this machine: name another one of the fleet")

// findPeer finds the fleet daemon ref names among those seen on the
// network, as a person or agent would name it: its id or a prefix of it
// (at least minPeerPrefix digits), its name or its host name, in any case.
// The errors say what went wrong in words for the user.
func (h *hub) findPeer(ref string) (Peer, error) {
	info := h.src.Info()
	h.mu.Lock()
	defer h.mu.Unlock()
	if ref == "" {
		return Peer{}, errors.New("name the machine to send the file to")
	}
	var peers []Peer
	for _, e := range h.peerSet {
		if e.peer.ID != "" && e.peer.ID != info.ID {
			peers = append(peers, e.peer)
		}
	}
	for _, p := range peers {
		if p.ID == ref {
			return p, nil
		}
	}
	if ref == info.ID || strings.EqualFold(ref, info.Name) {
		return Peer{}, errSelf
	}
	match := func(ok func(Peer) bool) []Peer {
		var out []Peer
		for _, p := range peers {
			if ok(p) {
				out = append(out, p)
			}
		}
		return out
	}
	found := match(func(p Peer) bool { return strings.EqualFold(p.Name, ref) })
	// This machine's host name only after the peers' names: two daemons
	// may share a host.
	if len(found) == 0 && strings.EqualFold(ref, info.Hostname) {
		return Peer{}, errSelf
	}
	if len(found) == 0 {
		// "macbook" names macbook.local. as well.
		ref := strings.TrimSuffix(ref, ".")
		found = match(func(p Peer) bool {
			h := strings.TrimSuffix(p.Host, ".")
			short, _, _ := strings.Cut(h, ".")
			return strings.EqualFold(h, ref) || strings.EqualFold(short, ref)
		})
	}
	if len(found) == 0 && len(ref) >= minPeerPrefix {
		found = match(func(p Peer) bool { return strings.HasPrefix(p.ID, strings.ToLower(ref)) })
	}
	names := func(ps []Peer) string {
		var out []string
		for _, p := range ps {
			n := p.Name
			if n == "" {
				n = p.Host
			}
			out = append(out, n+" ("+p.ID[:min(len(p.ID), 12)]+")")
		}
		sort.Strings(out)
		return strings.Join(out, ", ")
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return Peer{}, fmt.Errorf("%q names several machines: %s; use the id", ref, names(found))
	case !h.browsed:
		return Peer{}, errors.New("still looking for the fleet's machines on the network: try again in a few seconds")
	case len(peers) == 0:
		return Peer{}, fmt.Errorf("no machine %q on the network: this daemon sees no other fleet daemon", ref)
	}
	return Peer{}, fmt.Errorf("no machine %q on the network; it sees %s", ref, names(peers))
}

// peersMsgLocked is the "peers" message for the current peer list.
func (h *hub) peersMsgLocked() []byte {
	b, err := json.Marshal(struct {
		Type     string `json:"type"`
		Peers    []Peer `json:"peers"`
		Complete bool   `json:"complete"`
	}{"peers", h.peerListLocked(), h.browsed})
	if err != nil {
		panic(err) // only plain structs are encoded
	}
	return b
}

// peerListLocked is the peer list, this daemon first, then by name. The
// self entry always comes from Info: mDNS TXT records are unauthenticated
// and our server id is public on the LAN, so records claiming it are
// dropped rather than trusted to describe this daemon.
func (h *hub) peerListLocked() []Peer {
	info := h.src.Info()
	self := Peer{ID: info.ID, Name: info.Name, Host: info.Hostname, Addrs: []string{}, Self: true}
	if _, port, err := net.SplitHostPort(info.Listen); err == nil {
		self.Port, _ = strconv.Atoi(port)
	}
	out := []Peer{}
	for _, e := range h.peerSet {
		if info.ID != "" && e.peer.ID == info.ID {
			continue
		}
		out = append(out, e.peer)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID+out[i].Host < out[j].ID+out[j].Host
	})
	return append([]Peer{self}, out...)
}
