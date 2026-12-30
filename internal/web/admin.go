package web

// Admin API: the folder picker and root management behind /api/; the
// routes for agents are in agents.go.
//
// Viewing the dashboard needs nothing; changing it needs the admin token
// that `fleet web` prints as a link. The page keeps the token in
// localStorage, which is per origin (port included, unlike cookies), and
// sends it as "Authorization: Bearer <token>". No cookie means no ambient
// credential, so cross-site requests (CSRF) carry nothing that works.
//
// The token lives in a file (Options.TokenPath) and is read on every
// admin request, so `fleet web --rotate` signs every browser out at once
// without restarting the daemon. Other daemons holding the same fleet key
// reach the same routes with signed requests (peers.go). Someone who knows
// the token or the fleet key can also type it into the page, which trades
// it for the token at POST /api/unlock.

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/discovery"
)

const (
	// maxDirEntries caps a folder listing.
	maxDirEntries = 2000
	// maxBody caps request bodies.
	maxBody = 64 << 10
	// adaptersTimeout bounds adapter detection (it runs the CLIs).
	adaptersTimeout = 5 * time.Second
	// usageTimeout bounds detection plus asking the providers for usage.
	usageTimeout = 10 * time.Second
	// hostTimeout bounds reading the machine's stats.
	hostTimeout = 5 * time.Second
	// updateTimeout bounds looking for a fleet release and installing it.
	updateTimeout = 100 * time.Second
	// reposTimeout bounds listing or searching GitHub repositories (a few
	// gh calls); cloneTimeout cloning one, which the daemon carries on
	// with when the browser stops waiting.
	reposTimeout = 40 * time.Second
	cloneTimeout = 11 * time.Minute
)

// Error is a Source error shown to the user with an HTTP status.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// Dir is a folder listing for the root picker.
type Dir struct {
	// Path is absolute and symlink-resolved.
	Path string `json:"path"`
	// Parent is "" at the filesystem root.
	Parent string `json:"parent"`
	Home   string `json:"home"`
	// Work is the work folder (Source.WorkDir).
	Work    string     `json:"work"`
	Entries []DirEntry `json:"entries"`
	// Truncated is set when entries were cut at maxDirEntries.
	Truncated bool `json:"truncated"`
}

// DirEntry is a subfolder.
type DirEntry struct {
	Name string `json:"name"`
	// Git is set when the folder has a .git entry.
	Git bool `json:"git"`
}

// Adapter is an agent adapter a root can be limited to.
type Adapter struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	// Images is set when images can be attached to the initial prompt.
	Images bool `json:"images"`
	// Models and Efforts are what an agent can be started with; empty
	// when the adapter offers no choice.
	Models  []ModelChoice  `json:"models"`
	Efforts []EffortChoice `json:"efforts"`
}

// AgentUsage is an agent CLI on this machine and how much of its account's
// plan limits is used.
type AgentUsage struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	// Reason explains why it is not available.
	Reason string `json:"reason,omitempty"`
	// Plan names the subscription, e.g. "max 20x".
	Plan string `json:"plan,omitempty"`
	// Account is who the CLI is logged in with; nil if unknown.
	Account *AgentAccount `json:"account,omitempty"`
	Limits  []UsageLimit  `json:"limits"`
	// NoUsage is set when fleet cannot ask the CLI's provider for usage:
	// Limits are unknown then, not empty.
	NoUsage bool `json:"noUsage,omitempty"`
	// Error is why the usage is unknown, or, with Limits, why they could
	// not be renewed.
	Error string `json:"error,omitempty"`
	// AsOfMs is when the provider told Limits (Unix ms); 0 if it never did.
	AsOfMs int64 `json:"asOfMs,omitempty"`
}

// AgentAccount is the account an agent CLI is logged in with.
type AgentAccount struct {
	Email string `json:"email"`
	// Org names the organization or workspace, if not a personal one.
	Org string `json:"org,omitempty"`
}

// UsageLimit is one usage window of a plan, e.g. the 5-hour session.
type UsageLimit struct {
	Label string `json:"label"`
	// Model names the model the window counts ("Fable"); empty if it
	// counts every model.
	Model   string  `json:"model,omitempty"`
	Percent float64 `json:"percent"`
	// ResetsAtMs is when it starts over (Unix ms); 0 if unknown.
	ResetsAtMs int64 `json:"resetsAtMs,omitempty"`
}

// HostStats is how a fleet's machine is doing (fleetv1.HostStats): what it
// is, its load, memory and disks. Sizes are in bytes, times Unix ms.
type HostStats struct {
	ReadAtMs   int64  `json:"readAtMs"`
	Hostname   string `json:"hostname"`
	OSName     string `json:"osName"`
	Kernel     string `json:"kernel"`
	CPUModel   string `json:"cpuModel"`
	CPUs       int32  `json:"cpus"`
	BootedAtMs int64  `json:"bootedAtMs"`
	// Load is the load average over 1, 5 and 15 minutes.
	Load            [3]float64 `json:"load"`
	MemoryTotal     uint64     `json:"memoryTotal"`
	MemoryAvailable uint64     `json:"memoryAvailable"`
	SwapTotal       uint64     `json:"swapTotal"`
	SwapUsed        uint64     `json:"swapUsed"`
	Disks           []HostDisk `json:"disks"`
	// Link is the last speed test of the machine's internet connection.
	Link *HostLink `json:"link,omitempty"`
}

// HostLink is a speed test's result, in bits per second.
type HostLink struct {
	TestedAtMs int64   `json:"testedAtMs"`
	DownBps    float64 `json:"downBps"`
	UpBps      float64 `json:"upBps"`
}

// HostDisk is the space of a filesystem; Available is what users other
// than root may still write.
type HostDisk struct {
	Mount     string `json:"mount"`
	Total     uint64 `json:"total"`
	Used      uint64 `json:"used"`
	Available uint64 `json:"available"`
}

func hostStatsOf(h *fleetv1.HostStats) HostStats {
	out := HostStats{
		ReadAtMs: h.GetReadAtMs(), Hostname: h.GetHostname(), OSName: h.GetOsName(), Kernel: h.GetKernel(),
		CPUModel: h.GetCpuModel(), CPUs: h.GetCpus(), BootedAtMs: h.GetBootedAtMs(),
		Load:        [3]float64{h.GetLoad1(), h.GetLoad5(), h.GetLoad15()},
		MemoryTotal: h.GetMemoryTotal(), MemoryAvailable: h.GetMemoryAvailable(),
		SwapTotal: h.GetSwapTotal(), SwapUsed: h.GetSwapUsed(),
		Disks: make([]HostDisk, 0, len(h.GetDisks())),
	}
	if l := h.GetLink(); l != nil {
		out.Link = &HostLink{TestedAtMs: l.GetTestedAtMs(), DownBps: l.GetDownBps(), UpBps: l.GetUpBps()}
	}
	for _, d := range h.GetDisks() {
		out.Disks = append(out.Disks, HostDisk{Mount: d.Mount, Total: d.Total, Used: d.Used, Available: d.Available})
	}
	return out
}

// ---------------------------------------------------------------------------
// Token

// LoadOrCreateToken returns the admin token stored at path, creating it
// (mode 0600) if the file is missing or empty.
func LoadOrCreateToken(path string) (string, error) {
	if tok, err := readToken(path); err == nil && tok != "" {
		return tok, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return RotateToken(path)
}

// RotateToken stores a new random admin token at path and returns it.
// Browsers holding the old one lose admin rights on their next request.
func RotateToken(path string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b[:])
	if err := writeFileAtomic(path, []byte(tok+"\n")); err != nil {
		return "", fmt.Errorf("write web token: %w", err)
	}
	return tok, nil
}

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// writeFileAtomic writes data to a 0600 temp file next to path and renames
// it into place.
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
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// hasToken reports whether r carries the current admin token.
func (s *Server) hasToken(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && holds(s.opts.TokenPath, got)
}

// holds reports whether got is the non-empty secret stored at path.
func holds(path, got string) bool {
	if path == "" || got == "" {
		return false
	}
	want, err := readToken(path)
	if err != nil || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// ---------------------------------------------------------------------------
// Routes

// apiHandler routes /api/. /api/session, /api/nonce, /api/unlock and
// /api/hello are open; the rest needs the admin token, a link signed for
// one file (raw.go), or a request signed with the fleet key (see peers.go),
// which reaches this daemon's own routes only.
func (s *Server) apiHandler() http.Handler {
	admin := http.NewServeMux()
	admin.HandleFunc("GET /api/fs", s.apiListDir)
	admin.HandleFunc("POST /api/fs", s.apiMakeDir)
	admin.HandleFunc("GET /api/adapters", s.apiAdapters)
	admin.HandleFunc("GET /api/usage", s.apiUsage)
	admin.HandleFunc("GET /api/tokens", s.apiTokens)
	admin.HandleFunc("GET /api/host", s.apiHostStats)
	admin.HandleFunc("GET /api/update", s.apiUpdate)
	admin.HandleFunc("POST /api/update", s.apiUpdate)
	admin.HandleFunc("GET /api/roots", s.apiRoots)
	admin.HandleFunc("POST /api/roots", s.apiAddRoot)
	admin.HandleFunc("PUT /api/roots/{name}", s.apiUpdateRoot)
	admin.HandleFunc("DELETE /api/roots/{name}", s.apiRemoveRoot)
	admin.HandleFunc("PUT /api/workdir", s.apiSetWorkDir)
	admin.HandleFunc("GET /api/settings", s.apiSettings)
	admin.HandleFunc("PUT /api/settings", s.apiSettings)
	admin.HandleFunc("PUT /api/machines/{id}", s.apiSetLabel)
	admin.HandleFunc("PUT /api/groups", s.apiSetGroups)
	admin.HandleFunc("GET /api/repos", s.apiRepos)
	admin.HandleFunc("POST /api/repos/clone", s.apiCloneRepo)
	admin.HandleFunc("POST /api/uploads", s.apiUpload)
	admin.HandleFunc("GET /api/agents", s.apiAgents)
	admin.HandleFunc("POST /api/agents", s.apiRunAgent)
	admin.HandleFunc("GET /api/agents/{id}/chat", s.apiChat)
	admin.HandleFunc("GET /api/agents/{id}/screen", s.apiScreen)
	admin.HandleFunc("POST /api/agents/{id}/input", s.apiInput)
	admin.HandleFunc("POST /api/agents/{id}/interrupt", s.apiInterrupt)
	admin.HandleFunc("GET /api/agents/{id}/image", s.apiImage)
	admin.HandleFunc("GET /api/agents/{id}/media", s.apiMedia)
	admin.HandleFunc("GET /api/agents/{id}/files", s.apiFiles)
	admin.HandleFunc("GET /api/agents/{id}/file", s.apiFile)
	admin.HandleFunc("GET /api/agents/{id}/raw", s.apiRaw)
	admin.HandleFunc("GET /api/agents/{id}/dir", s.apiDir)
	admin.HandleFunc("POST /api/agents/{id}/send", s.apiSendFile)
	admin.HandleFunc("POST /api/agents/{id}/answer", s.apiAnswer)
	admin.HandleFunc("GET /api/agents/{id}/permissions", s.apiPermissions)
	admin.HandleFunc("POST /api/agents/{id}/permit", s.apiPermit)
	admin.HandleFunc("POST /api/agents/{id}/model", s.apiSwitchModel)
	admin.HandleFunc("POST /api/agents/{id}/resume", s.apiResume)
	admin.HandleFunc("POST /api/agents/{id}/note", s.apiNote)
	admin.HandleFunc("POST /api/agents/{id}/snooze", s.apiSnooze)
	admin.HandleFunc("POST /api/agents/{id}/pin", s.apiPinAgent)
	admin.HandleFunc("POST /api/agents/{id}/secrets", s.apiSecrets)
	admin.HandleFunc("POST /api/agents/{id}/queue", s.apiQueue)
	admin.HandleFunc("POST /api/agents/{id}/merge", s.apiMerge)
	admin.HandleFunc("POST /api/pulls/refresh", s.apiRefreshPulls)
	admin.HandleFunc("POST /api/transcribe", s.apiTranscribe)
	admin.HandleFunc("GET /api/agents/{id}/pull", s.apiPullDetail)
	admin.HandleFunc("POST /api/agents/{id}/git", s.apiGit)
	admin.HandleFunc("POST /api/agents/{id}/stop", s.apiStopAgent)
	admin.HandleFunc("GET /api/skills", s.apiSkills)
	admin.HandleFunc("GET /api/skills/{name}", s.apiSkill)
	admin.HandleFunc("POST /api/skills/sync", s.apiSkillSync)
	admin.HandleFunc("GET /api/workflows", s.apiWorkflows)
	admin.HandleFunc("POST /api/messages", s.apiReceiveMessage)
	admin.HandleFunc("POST /api/messages/{id}/state", s.apiMessageState)
	admin.HandleFunc("GET /api/board/keeper", s.apiBoardKeeper)
	admin.HandleFunc("POST /api/board/call", s.apiBoardCall)
	admin.HandleFunc("POST /api/board/relay", s.apiBoardRelay)
	admin.HandleFunc("POST /api/board/relay/{id}", s.apiBoardAnswer)
	admin.HandleFunc("GET /api/agents/{id}/workflows", s.apiAgentWorkflows)
	admin.HandleFunc("GET /api/agents/{id}/workflows/{run}/agents/{sub}/chat", s.apiWorkflowChat)
	admin.HandleFunc("GET /api/agents/{id}/workflows/{run}/agents/{sub}/image", s.apiWorkflowImage)
	browser := http.NewServeMux()
	browser.HandleFunc("GET /api/join", s.apiJoin)
	browser.HandleFunc("GET /api/push", s.apiPushKey)
	browser.HandleFunc("POST /api/push/subscribe", s.apiPushSubscribe)
	browser.HandleFunc("POST /api/push/unsubscribe", s.apiPushUnsubscribe)
	browser.HandleFunc("POST /api/push/test", s.apiPushTest)
	browser.HandleFunc("/api/hosts/{id}/{rest...}", s.apiHost)
	browser.HandleFunc("GET /api/peers", s.apiPeers)
	browser.HandleFunc("POST /api/send", s.apiSend)
	browser.HandleFunc("POST /api/links", s.apiLink)
	browser.HandleFunc("POST /api/board", s.apiBoard)
	s.teamRoutes(browser)
	browser.Handle("/", admin)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/api/nonce":
			s.apiNonce(w, r)
			return
		case "/api/unlock":
			s.apiUnlock(w, r)
			return
		case discovery.HelloPath:
			s.apiHello(w, r)
			return
		}
		token := s.hasToken(r) || s.linked(r)
		peer := false
		if !token && isPeerRequest(r) {
			r.Body = http.MaxBytesReader(w, r.Body, bodyLimit(r.URL.Path))
			peer = s.peerAuthed(r)
		}
		switch {
		case r.URL.Path == "/api/session":
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			// speech: this machine transcribes (POST /api/transcribe).
			// startOnce: it knows a start asked for again (once.go).
			writeJSON(w, http.StatusOK, map[string]bool{"admin": token || peer, "speech": (token || peer) && s.opts.Speech.Endpoint != "", "startOnce": true})
		case token:
			browser.ServeHTTP(w, r)
		case peer:
			admin.ServeHTTP(w, r)
		case isPeerRequest(r):
			writeError(w, http.StatusUnauthorized, "not signed with this fleet's key")
		default:
			writeError(w, http.StatusUnauthorized, "admin token required: run `fleet web` on the server")
		}
	})
}

// apiHello describes this daemon to dashboards looking for it on the
// tailnet (discovery.BrowseTailnet): what mDNS TXT records tell the LAN.
func (s *Server) apiHello(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	info := s.opts.Source.Info()
	h := discovery.Hello{V: 1, ID: info.ID, Name: info.Name, Web: s.webPort}
	if _, port, err := net.SplitHostPort(info.Listen); err == nil {
		h.Port, _ = strconv.Atoi(port)
	}
	// Only the tailnet learns this machine's other addresses: one of them
	// may be on a network the asker is on too, which is the faster way.
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && discovery.IsTailnet(ip) {
		h.Addrs = discovery.OwnAddrs()
	}
	writeJSON(w, http.StatusOK, h)
}

// apiUnlock trades a secret typed into the page for the admin token: the
// token itself, or the fleet key. The fleet key is worth admin rights here
// anyway, since it signs requests to this daemon (peers.go). Guessing the
// token here is no easier than with a Bearer header on /api/session.
func (s *Server) apiUnlock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.opts.TokenPath == "" {
		writeError(w, http.StatusNotFound, "this fleet has no admin access")
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	key := strings.TrimSpace(req.Key)
	if !holds(s.opts.TokenPath, key) && !holds(s.opts.KeyPath, key) {
		writeError(w, http.StatusForbidden, "that is neither this fleet's key nor its admin token")
		return
	}
	tok, err := LoadOrCreateToken(s.opts.TokenPath)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

// apiRoots answers {"roots", "workDir"}.
func (s *Server) apiRoots(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Roots   []Root `json:"roots"`
		WorkDir string `json:"workDir"`
	}{rootsOf(s.opts.Source.Roots()), s.opts.Source.WorkDir()})
}

// apiSettings answers the daemon's settings, {"pullOnStart"}; a PUT changes
// those in its body first.
func (s *Server) apiSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PullOnStart *bool `json:"pullOnStart"`
	}
	if r.Method == http.MethodPut && !decode(w, r, &req) {
		return
	}
	st, err := s.opts.Source.Settings(&fleetv1.SettingsRequest{PullOnStart: req.PullOnStart})
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"pullOnStart": st.GetPullOnStart()})
}

// apiSetWorkDir sets the work folder to {"path"} ("" for the home
// directory) and answers {"workDir"}.
func (s *Server) apiSetWorkDir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &req) {
		return
	}
	wd, err := s.opts.Source.SetWorkDir(req.Path)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"workDir": wd})
}

// Repo is a GitHub repository to start a project from (fleetv1.Repo).
type Repo struct {
	FullName    string `json:"fullName"`
	Description string `json:"description,omitempty"`
	Private     bool   `json:"private,omitempty"`
	Fork        bool   `json:"fork,omitempty"`
	Archived    bool   `json:"archived,omitempty"`
	PushedAtMs  int64  `json:"pushedAtMs,omitempty"`
	URL         string `json:"url,omitempty"`
	CanPush     bool   `json:"canPush,omitempty"`
	// LocalPath is a folder on the machine that already is a clone of it.
	LocalPath string `json:"localPath,omitempty"`
}

// apiRepos answers {"repos", "login", "workDir"}: the GitHub repositories
// of the account the machine's gh is signed in as, or with ?q= a search.
func (s *Server) apiRepos(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), reposTimeout)
	defer cancel()
	res, err := s.opts.Source.ListRepos(ctx, r.URL.Query().Get("q"))
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	repos := make([]Repo, 0, len(res.GetRepos()))
	for _, x := range res.GetRepos() {
		repos = append(repos, Repo{
			FullName: x.GetFullName(), Description: x.GetDescription(), Private: x.GetPrivate(), Fork: x.GetFork(),
			Archived: x.GetArchived(), PushedAtMs: x.GetPushedAtMs(), URL: x.GetUrl(), CanPush: x.GetCanPush(), LocalPath: x.GetLocalPath(),
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Repos   []Repo `json:"repos"`
		Login   string `json:"login"`
		WorkDir string `json:"workDir"`
	}{repos, res.GetLogin(), res.GetWorkDir()})
}

// apiCloneRepo clones {"repo", "path", "trust", "adapters"} and answers
// {"root", "existed"} with the root it is in.
func (s *Server) apiCloneRepo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Repo     string   `json:"repo"`
		Path     string   `json:"path"`
		Trust    bool     `json:"trust"`
		Adapters []string `json:"adapters"`
	}
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), cloneTimeout)
	defer cancel()
	res, err := s.opts.Source.CloneRepo(ctx, &fleetv1.CloneRepoRequest{Repo: req.Repo, Path: req.Path, Trust: req.Trust, Adapters: req.Adapters})
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	status := http.StatusCreated
	if res.GetExisted() {
		status = http.StatusOK
	}
	writeJSON(w, status, struct {
		Root    Root `json:"root"`
		Existed bool `json:"existed"`
	}{rootsOf([]*fleetv1.Root{res.GetRoot()})[0], res.GetExisted()})
}

func (s *Server) apiListDir(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	dir, err := listDir(q.Get("path"), s.opts.Source.WorkDir(), q.Get("hidden") == "1")
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dir)
}

// apiMakeDir creates the folder {"path"} and answers {"path"} with its
// real path, for a new root or a folder to start in.
func (s *Server) apiMakeDir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	path, err := makeDir(req.Path)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"path": path})
}

func (s *Server) apiAdapters(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), adaptersTimeout)
	defer cancel()
	writeJSON(w, http.StatusOK, map[string][]Adapter{"adapters": nonNil(s.opts.Source.Adapters(ctx))})
}

func (s *Server) apiUsage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), usageTimeout)
	defer cancel()
	writeJSON(w, http.StatusOK, map[string][]AgentUsage{"agents": nonNil(s.opts.Source.Usage(ctx))})
}

// apiHostStats answers {"host": HostStats}: how this machine is doing.
func (s *Server) apiHostStats(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), hostTimeout)
	defer cancel()
	writeJSON(w, http.StatusOK, map[string]HostStats{"host": hostStatsOf(s.opts.Source.HostStats(ctx))})
}

// UpdateStatus is where a fleet daemon stands with updates
// (fleetv1.UpdateStatus).
type UpdateStatus struct {
	Version     string `json:"version"`
	Auto        bool   `json:"auto"`
	Unsupported string `json:"unsupported,omitempty"`
	Latest      string `json:"latest,omitempty"`
	CheckedAtMs int64  `json:"checkedAtMs,omitempty"`
	Installed   string `json:"installed,omitempty"`
	Error       string `json:"error,omitempty"`
}

// apiUpdate answers {"update": UpdateStatus}. POST {"auto": bool} turns
// automatic updates on or off, {"check": true} looks for a newer release,
// {"install": true} installs it (the daemon restarts on it once no agent
// works).
func (s *Server) apiUpdate(w http.ResponseWriter, r *http.Request) {
	var req fleetv1.UpdateRequest
	if r.Method == http.MethodPost {
		var body struct {
			Auto    *bool `json:"auto"`
			Check   bool  `json:"check"`
			Install bool  `json:"install"`
		}
		if !decode(w, r, &body) {
			return
		}
		req.Check, req.Install = body.Check, body.Install
		if body.Auto != nil {
			req.SetAuto, req.Auto = true, *body.Auto
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), updateTimeout)
	defer cancel()
	st, err := s.opts.Source.Update(ctx, &req)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]UpdateStatus{"update": {
		Version: st.GetVersion(), Auto: st.GetAuto(), Unsupported: st.GetUnsupported(), Latest: st.GetLatest(),
		CheckedAtMs: st.GetCheckedAtMs(), Installed: st.GetInstalled(), Error: st.GetError(),
	}})
}

func (s *Server) apiAddRoot(w http.ResponseWriter, r *http.Request) {
	s.apiSaveRoot(w, r, false)
}

func (s *Server) apiUpdateRoot(w http.ResponseWriter, r *http.Request) {
	s.apiSaveRoot(w, r, true)
}

func (s *Server) apiSaveRoot(w http.ResponseWriter, r *http.Request, update bool) {
	var req struct {
		Path     string   `json:"path"`
		Name     string   `json:"name"`
		Adapters []string `json:"adapters"`
		Trust    bool     `json:"trust"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	input := &fleetv1.AddRootRequest{
		Path: req.Path, Name: strings.TrimSpace(req.Name), Adapters: req.Adapters, Trust: req.Trust,
	}
	var root *fleetv1.Root
	var err error
	status := http.StatusCreated
	if update {
		root, err = s.opts.Source.UpdateRoot(r.PathValue("name"), input)
		status = http.StatusOK
	} else {
		root, err = s.opts.Source.AddRoot(input)
	}
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, status, map[string]Root{"root": rootsOf([]*fleetv1.Root{root})[0]})
}

func (s *Server) apiRemoveRoot(w http.ResponseWriter, r *http.Request) {
	if err := s.opts.Source.RemoveRoot(r.PathValue("name")); err != nil {
		s.writeSourceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeSourceError sends an *Error as is and hides anything else.
func (s *Server) writeSourceError(w http.ResponseWriter, err error) {
	var e *Error
	if errors.As(err, &e) {
		writeError(w, e.Status, e.Msg)
		return
	}
	s.opts.Log.Warn("web ui: request failed", "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// gzipFrom is the size from which a JSON reply is worth gzipping.
const gzipFrom = 1 << 10

// replyJSON writes body, the JSON reply to a GET the page repeats: with an
// ETag, 304 to a caller that has it already, and gzipped to one that takes
// it. The page asks every machine for its sessions every few seconds, and
// those lists are long and mostly the same as before.
func replyJSON(w http.ResponseWriter, r *http.Request, body []byte) {
	sum := sha256.Sum256(body)
	tag := `W/"` + hex.EncodeToString(sum[:8]) + `"` // weak: the same for both encodings
	h := w.Header()
	h.Set("ETag", tag)
	h.Add("Vary", "Accept-Encoding")
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	if len(body) < gzipFrom || !acceptsGzip(r) {
		_, _ = w.Write(body)
		return
	}
	h.Set("Content-Encoding", "gzip")
	zw, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	_, _ = zw.Write(body)
	_ = zw.Close()
}

// replyValue is replyJSON for a value.
func replyValue(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encoding the reply failed")
		return
	}
	replyJSON(w, r, body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// ---------------------------------------------------------------------------
// Folder listing

// listDir lists the subfolders of path ("" = the work folder work, else
// the home directory), for picking a new root anywhere on this machine.
// Symlinks to folders are listed like folders.
func listDir(path, work string, hidden bool) (Dir, error) {
	home, _ := os.UserHomeDir()
	if work == "" {
		work = home
	}
	if path == "" {
		path = work
		if path == "" {
			path = string(filepath.Separator)
		}
	}
	if !filepath.IsAbs(path) {
		return Dir{}, &Error{http.StatusBadRequest, fmt.Sprintf("%q is not an absolute path", path)}
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return Dir{}, fsError(path, err)
	}
	if fi, err := os.Stat(real); err != nil {
		return Dir{}, fsError(real, err)
	} else if !fi.IsDir() {
		return Dir{}, &Error{http.StatusBadRequest, real + " is not a folder"}
	}
	ents, err := os.ReadDir(real)
	if err != nil {
		return Dir{}, fsError(real, err)
	}
	out := Dir{Path: real, Home: home, Work: work, Entries: []DirEntry{}}
	if parent := filepath.Dir(real); parent != real {
		out.Parent = parent
	}
	for _, e := range ents {
		name := e.Name()
		if !hidden && strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(real, name)
		if !e.IsDir() {
			if e.Type()&fs.ModeSymlink == 0 {
				continue
			}
			if fi, err := os.Stat(full); err != nil || !fi.IsDir() {
				continue
			}
		}
		_, gitErr := os.Lstat(filepath.Join(full, ".git"))
		out.Entries = append(out.Entries, DirEntry{Name: name, Git: gitErr == nil})
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := strings.ToLower(out.Entries[i].Name), strings.ToLower(out.Entries[j].Name)
		if a != b {
			return a < b
		}
		return out.Entries[i].Name < out.Entries[j].Name
	})
	if len(out.Entries) > maxDirEntries {
		out.Entries, out.Truncated = out.Entries[:maxDirEntries], true
	}
	return out, nil
}

// makeDir creates the folder path, absolute or under "~/", and the
// folders leading to it. It must not exist yet: a new folder is asked for.
func makeDir(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", &Error{http.StatusBadRequest, "no home directory to put " + path + " in"}
		}
		path = filepath.Join(home, path[1:])
	}
	if !filepath.IsAbs(path) {
		return "", &Error{http.StatusBadRequest, fmt.Sprintf("%q is not an absolute path", path)}
	}
	path = filepath.Clean(path)
	if _, err := os.Lstat(path); err == nil {
		return "", &Error{http.StatusConflict, path + " already exists"}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fsError(path, err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		if errors.Is(err, syscall.ENOTDIR) {
			return "", &Error{http.StatusBadRequest, path + ": a file is in the way"}
		}
		return "", fsError(path, err)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fsError(path, err)
	}
	return real, nil
}

// fsError maps a filesystem error on path to an *Error.
func fsError(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &Error{http.StatusNotFound, path + ": no such folder"}
	case errors.Is(err, fs.ErrPermission):
		return &Error{http.StatusForbidden, path + ": permission denied"}
	}
	return &Error{http.StatusBadRequest, err.Error()}
}
