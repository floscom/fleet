package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/config"
	"fleet/internal/worktree"
)

// maxBrowseEntries caps a BrowseResponse.
const maxBrowseEntries = 2000

// errClose is returned by a handler to close the connection after replying.
var errClose = errors.New("close connection")

// handle processes one client message. It returns false when the connection
// must be closed.
func (c *conn) handle(m *fleetv1.ClientMessage) (keep bool) {
	id := m.GetId()
	defer func() {
		if r := recover(); r != nil {
			c.d.log.Error("panic in handler", "panic", r, "stack", string(debug.Stack()))
			keep = c.sendError(id, codeInternal, "internal error") == nil
		}
	}()
	err := c.dispatch(id, m)
	if err == nil {
		return true
	}
	if errors.Is(err, errClose) {
		return false
	}
	if id == 0 {
		// Fire-and-forget messages (TerminalInput, TerminalResize) get no
		// reply: the client has no request to match an Error to.
		c.d.log.Debug("dropped message failed", "request", fmt.Sprintf("%T", m.GetMsg()), "err", err)
		return true
	}
	code, msg := errorCode(err)
	if code == codeInternal {
		c.d.log.Warn("request failed", "request", fmt.Sprintf("%T", m.GetMsg()), "err", err)
	}
	return c.sendError(id, code, msg) == nil
}

// dispatch enforces authentication and routes to the handler, which sends
// its own reply. A returned error is sent as an Error reply.
func (c *conn) dispatch(id uint64, m *fleetv1.ClientMessage) error {
	if c.hookAgent != "" {
		switch msg := m.GetMsg().(type) {
		case *fleetv1.ClientMessage_Ping:
		case *fleetv1.ClientMessage_Hook:
			msg.Hook.AgentId = c.hookAgent
		case *fleetv1.ClientMessage_SendMessage, *fleetv1.ClientMessage_WaitMessage, *fleetv1.ClientMessage_ListMessages:
			return errf(codeDenied, "an agent in a sandbox cannot send messages to other agents")
		case *fleetv1.ClientMessage_Board:
			return errf(codeDenied, "an agent in a sandbox cannot use the fleet's board")
		default:
			return errf(codeDenied, "this socket only accepts hook events")
		}
	}
	switch msg := m.GetMsg().(type) {
	case *fleetv1.ClientMessage_Ping:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Pong{Pong: &fleetv1.Pong{}}})
	case *fleetv1.ClientMessage_Pair:
		return c.handlePair(id, msg.Pair)
	case *fleetv1.ClientMessage_Auth:
		return c.handleAuth(id, msg.Auth)
	case nil:
		return errf(codeInvalid, "empty message")
	}

	authed, deviceID := c.identity()
	if !authed {
		return errf(codeUnauth, "authenticate or pair first")
	}
	if deviceID != "" {
		// The device may have been revoked while this connection was
		// authenticating, after handleRevoke looked for its connections.
		if _, ok := c.d.devices.Get(deviceID); !ok {
			if id != 0 {
				c.sendError(id, codeUnauth, "device revoked")
			}
			return errClose
		}
		c.d.devices.Touch(deviceID, time.Now())
	}
	d := c.d
	switch msg := m.GetMsg().(type) {
	case *fleetv1.ClientMessage_GetInfo:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_GetInfo{GetInfo: d.info()}})
	case *fleetv1.ClientMessage_GetHostStats:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_GetHostStats{GetHostStats: &fleetv1.GetHostStatsResponse{Stats: d.hostStats(c.ctx)}}})
	case *fleetv1.ClientMessage_Update:
		st, err := d.handleUpdate(c.ctx, msg.Update)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Update{Update: &fleetv1.UpdateResponse{Status: st}}})
	case *fleetv1.ClientMessage_ListAdapters:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListAdapters{ListAdapters: d.listAdapters(c.ctx)}})
	case *fleetv1.ClientMessage_ListRoots:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListRoots{ListRoots: &fleetv1.ListRootsResponse{Roots: d.roots(), WorkDir: d.workDir()}}})
	case *fleetv1.ClientMessage_Settings:
		s, err := d.editSettings(msg.Settings)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Settings{Settings: &fleetv1.SettingsResponse{Settings: s}}})
	case *fleetv1.ClientMessage_SetWorkDir:
		w, err := d.setWorkDir(msg.SetWorkDir.GetPath())
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_SetWorkDir{SetWorkDir: &fleetv1.SetWorkDirResponse{WorkDir: w}}})
	case *fleetv1.ClientMessage_ListRepos:
		r, err := d.listRepos(c.ctx, msg.ListRepos)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListRepos{ListRepos: r}})
	case *fleetv1.ClientMessage_CloneRepo:
		r, err := d.cloneRepo(c.ctx, msg.CloneRepo)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_CloneRepo{CloneRepo: r}})
	case *fleetv1.ClientMessage_ListTaskSources:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListTaskSources{ListTaskSources: &fleetv1.ListTaskSourcesResponse{Sources: d.tasks.listSources()}}})
	case *fleetv1.ClientMessage_LinkTask:
		r := msg.LinkTask
		a, err := d.tasks.link(c.ctx, r.GetAgent(), r.GetSource(), r.GetKey(), r.GetUnlink())
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_LinkTask{LinkTask: &fleetv1.LinkTaskResponse{Agent: a}}})
	case *fleetv1.ClientMessage_EndTaskSession:
		r := msg.EndTaskSession
		a, err := d.tasks.endNow(c.ctx, r.GetAgent(), r.GetSource())
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_EndTaskSession{EndTaskSession: &fleetv1.EndTaskSessionResponse{Agent: a}}})
	case *fleetv1.ClientMessage_StartTask:
		a, err := d.tasks.startTask(c.ctx, msg.StartTask.GetSource(), msg.StartTask.GetKey())
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_StartTask{StartTask: &fleetv1.StartTaskResponse{Agent: a}}})
	case *fleetv1.ClientMessage_SetupTaskSource:
		r := msg.SetupTaskSource
		hook, created, note, err := d.tasks.setupQueue(c.ctx, r.GetSource(), time.Duration(r.GetQuietMinutes())*time.Minute, time.Duration(r.GetMaxMinutes())*time.Minute)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_SetupTaskSource{SetupTaskSource: &fleetv1.SetupTaskSourceResponse{Webhook: hook, Created: created, Note: note}}})
	case *fleetv1.ClientMessage_EditTasks:
		r, err := d.editTasks(c.ctx, msg.EditTasks)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_EditTasks{EditTasks: r}})
	case *fleetv1.ClientMessage_AddRoot:
		r, err := d.addRoot(msg.AddRoot)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_AddRoot{AddRoot: &fleetv1.AddRootResponse{Root: r}}})
	case *fleetv1.ClientMessage_RemoveRoot:
		if err := d.removeRoot(msg.RemoveRoot.GetName()); err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_RemoveRoot{RemoveRoot: &fleetv1.RemoveRootResponse{}}})
	case *fleetv1.ClientMessage_Browse:
		r, err := d.browse(msg.Browse)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Browse{Browse: r}})

	case *fleetv1.ClientMessage_ListAgents:
		agents := d.agents.list(msg.ListAgents.GetIncludeFinished())
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListAgents{ListAgents: &fleetv1.ListAgentsResponse{Agents: agents}}})
	case *fleetv1.ClientMessage_RunAgent:
		a, err := d.agents.run(c.ctx, msg.RunAgent)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_RunAgent{RunAgent: &fleetv1.RunAgentResponse{Agent: a}}})
	case *fleetv1.ClientMessage_KillAgent:
		r, err := d.agents.kill(c.ctx, msg.KillAgent)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_KillAgent{KillAgent: r}})
	case *fleetv1.ClientMessage_SendText:
		if err := d.agents.sendText(c.ctx, msg.SendText); err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_SendText{SendText: &fleetv1.SendTextResponse{}}})
	case *fleetv1.ClientMessage_InterruptAgent:
		a, done, err := d.agents.interrupt(c.ctx, msg.InterruptAgent.GetAgent())
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_InterruptAgent{InterruptAgent: &fleetv1.InterruptAgentResponse{Agent: a, Interrupted: done}}})
	case *fleetv1.ClientMessage_AttachImage:
		r, err := d.agents.attachImage(c.ctx, msg.AttachImage)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_AttachImage{AttachImage: r}})
	case *fleetv1.ClientMessage_MergePullRequest:
		p, err := d.agents.mergePull(c.ctx, msg.MergePullRequest)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_MergePullRequest{MergePullRequest: &fleetv1.MergePullRequestResponse{PullRequest: p}}})
	case *fleetv1.ClientMessage_Git:
		r, err := d.agents.gitAction(c.ctx, msg.Git)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Git{Git: r}})
	case *fleetv1.ClientMessage_EditQueue:
		a, err := d.agents.editQueue(msg.EditQueue)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_EditQueue{EditQueue: &fleetv1.EditQueueResponse{Agent: a}}})
	case *fleetv1.ClientMessage_EditSecrets:
		r, err := d.agents.editSecrets(msg.EditSecrets)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_EditSecrets{EditSecrets: r}})
	case *fleetv1.ClientMessage_SendMessage:
		b, a, err := d.agents.sendMessage(c.ctx, msg.SendMessage)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_SendMessage{SendMessage: &fleetv1.SendMessageResponse{Message: b, Agent: a}}})
	case *fleetv1.ClientMessage_WaitMessage:
		return c.handleWaitMessage(id, msg.WaitMessage)
	case *fleetv1.ClientMessage_Board:
		return c.handleBoard(id, msg.Board)
	case *fleetv1.ClientMessage_ListMessages:
		list, err := d.agents.listMessages(msg.ListMessages.GetAgent(), int(msg.ListMessages.GetLimit()))
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListMessages{ListMessages: &fleetv1.ListMessagesResponse{Messages: list}}})
	case *fleetv1.ClientMessage_SetNote:
		a, err := d.agents.setNote(msg.SetNote.GetAgent(), msg.SetNote.GetNote())
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_SetNote{SetNote: &fleetv1.SetNoteResponse{Agent: a}}})
	case *fleetv1.ClientMessage_Subscribe:
		return c.handleSubscribe(id)

	case *fleetv1.ClientMessage_Attach:
		return c.handleAttach(id, msg.Attach)
	case *fleetv1.ClientMessage_TerminalInput:
		return c.handleInput(id, msg.TerminalInput)
	case *fleetv1.ClientMessage_TerminalResize:
		return c.handleResize(id, msg.TerminalResize)
	case *fleetv1.ClientMessage_Detach:
		return c.handleDetach(id, msg.Detach)

	case *fleetv1.ClientMessage_CreatePairingCode:
		return c.handleCreatePairingCode(id, msg.CreatePairingCode)
	case *fleetv1.ClientMessage_ListDevices:
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_ListDevices{ListDevices: &fleetv1.ListDevicesResponse{Devices: d.listDevices()}}})
	case *fleetv1.ClientMessage_RevokeDevice:
		return c.handleRevoke(id, msg.RevokeDevice)

	case *fleetv1.ClientMessage_Hook:
		if !c.local {
			return errf(codeUnauth, "hook events are only accepted on the local socket")
		}
		out, err := d.agents.hook(c.ctx, msg.Hook)
		if err != nil {
			return err
		}
		return c.reply(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Hook{Hook: &fleetv1.HookResponse{Output: out}}})
	}
	return errf(codeInvalid, "unsupported message %T", m.GetMsg())
}

// handleWaitMessage waits for a message's reply without holding up the
// connection's other requests: the connection's end (its context) is
// what tells the bus that nobody waits any more.
func (c *conn) handleWaitMessage(id uint64, req *fleetv1.WaitMessageRequest) error {
	if id == 0 {
		return errf(codeInvalid, "a wait needs a request id")
	}
	timeout := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	go func() {
		b, taken, err := c.d.agents.waitMessage(c.ctx, req.GetId(), timeout)
		if err != nil {
			code, msg := errorCode(err)
			c.sendError(id, code, msg)
			return
		}
		err = c.send(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_WaitMessage{WaitMessage: &fleetv1.WaitMessageResponse{Message: b}}})
		taken(err == nil && c.ctx.Err() == nil)
	}()
	return nil
}

// handleBoard answers a request to the board without holding up the
// connection's other requests: it may wait, or go to another machine.
func (c *conn) handleBoard(id uint64, req *fleetv1.BoardRequest) error {
	if id == 0 {
		return errf(codeInvalid, "a request to the board needs a request id")
	}
	go func() {
		resp, err := c.d.board.ask(c.ctx, req.GetFrom(), req)
		if err != nil {
			code, msg := errorCode(err)
			c.sendError(id, code, msg)
			return
		}
		_ = c.send(id, &fleetv1.ServerMessage{Msg: &fleetv1.ServerMessage_Board{Board: resp}})
	}()
	return nil
}

// reply sends a response with the request id. A write failure closes the
// connection.
func (c *conn) reply(id uint64, m *fleetv1.ServerMessage) error {
	if err := c.send(id, m); err != nil {
		return errClose
	}
	return nil
}

func (d *daemon) info() *fleetv1.GetInfoResponse {
	host, _ := os.Hostname()
	return &fleetv1.GetInfoResponse{
		ServerId:      d.server.ID,
		ServerName:    d.config().Name,
		DaemonVersion: d.opts.Version,
		Hostname:      host,
		Os:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		StartedAtMs:   d.started.UnixMilli(),
	}
}

// ---------------------------------------------------------------------------
// Roots and browsing

func (d *daemon) roots() []*fleetv1.Root {
	cfg := d.config()
	out := make([]*fleetv1.Root, 0, len(cfg.Roots))
	for _, r := range cfg.Roots {
		out = append(out, r.Proto())
	}
	return out
}

// broadcastRoots tells subscribers the roots and the work folder.
func (d *daemon) broadcastRoots() {
	d.agents.broadcastRoots(&fleetv1.RootsChanged{Roots: d.roots(), WorkDir: d.workDir()})
}

// workDir is the work folder (fleetv1.SetWorkDirRequest).
func (d *daemon) workDir() string { return d.config().WorkDirOrHome() }

// setWorkDir sets the work folder, "" for the home directory, and returns
// it.
func (d *daemon) setWorkDir(path string) (string, error) {
	d.cfgMu.Lock()
	old := d.cfg.WorkDir
	if err := d.cfg.SetWorkDir(path); err != nil {
		d.cfgMu.Unlock()
		if errors.Is(err, fs.ErrNotExist) {
			return "", errf(codeNotFound, "%v", err)
		}
		return "", errf(codeInvalid, "%v", err)
	}
	if err := d.cfg.Save(); err != nil {
		d.cfg.WorkDir = old
		d.cfgMu.Unlock()
		return "", fmt.Errorf("save config: %w", err)
	}
	d.cfgMu.Unlock()
	w := d.workDir()
	d.log.Info("work folder set", "path", w)
	d.broadcastRoots()
	return w, nil
}

func (d *daemon) addRoot(req *fleetv1.AddRootRequest) (*fleetv1.Root, error) {
	if !filepath.IsAbs(req.GetPath()) {
		return nil, errf(codeInvalid, "root path must be absolute: %q", req.GetPath())
	}
	for _, a := range req.GetAdapters() {
		if _, ok := d.opts.Adapters.Get(a); !ok {
			return nil, errf(codeNotFound, "unknown adapter %q", a)
		}
	}
	d.cfgMu.Lock()
	r, err := d.cfg.AddRoot(config.Root{Path: req.GetPath(), Name: req.GetName(), Adapters: req.GetAdapters(), Trust: req.GetTrust()})
	if err == nil {
		if err = d.cfg.Save(); err != nil {
			_ = d.cfg.RemoveRoot(r.Name)
			err = fmt.Errorf("save config: %w", err)
			d.cfgMu.Unlock()
			return nil, err
		}
	}
	d.cfgMu.Unlock()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errf(codeNotFound, "%v", err)
		}
		return nil, errf(codeInvalid, "%v", err)
	}
	d.log.Info("root added", "name", r.Name, "path", r.Path)
	d.broadcastRoots()
	return r.Proto(), nil
}

// ensureRoots adds each of roots that is not a root yet (Options.Roots).
func (d *daemon) ensureRoots(roots []config.Root) error {
	for _, r := range roots {
		cfg := d.config()
		if old, ok := cfg.RootByPath(r.Path); ok {
			d.log.Info("root already configured", "name", old.Name, "path", old.Path, "trust", old.Trust)
			if r.Trust && !old.Trust {
				d.log.Warn("root is not trusted; --trust only applies to new roots", "name", old.Name)
			}
			continue
		}
		if _, err := d.addRoot(&fleetv1.AddRootRequest{Path: r.Path, Name: r.Name, Adapters: r.Adapters, Trust: r.Trust}); err != nil {
			return fmt.Errorf("add root %s: %w", r.Path, err)
		}
	}
	return nil
}

func (d *daemon) updateRoot(name string, req *fleetv1.AddRootRequest) (*fleetv1.Root, error) {
	if !filepath.IsAbs(req.GetPath()) {
		return nil, errf(codeInvalid, "root path must be absolute: %q", req.GetPath())
	}
	for _, a := range req.GetAdapters() {
		if _, ok := d.opts.Adapters.Get(a); !ok {
			return nil, errf(codeNotFound, "unknown adapter %q", a)
		}
	}
	d.cfgMu.Lock()
	old := append([]config.Root(nil), d.cfg.Roots...)
	r, err := d.cfg.UpdateRoot(name, config.Root{Path: req.GetPath(), Name: req.GetName(), Adapters: req.GetAdapters(), Trust: req.GetTrust()})
	if err != nil {
		d.cfgMu.Unlock()
		return nil, resolveErr(err)
	}
	if err := d.cfg.Save(); err != nil {
		d.cfg.Roots = old
		d.cfgMu.Unlock()
		return nil, fmt.Errorf("save config: %w", err)
	}
	d.cfgMu.Unlock()
	d.log.Info("root updated", "previousName", name, "name", r.Name, "path", r.Path)
	d.broadcastRoots()
	return r.Proto(), nil
}

func (d *daemon) removeRoot(name string) error {
	d.cfgMu.Lock()
	old := append([]config.Root(nil), d.cfg.Roots...)
	if err := d.cfg.RemoveRoot(name); err != nil {
		d.cfgMu.Unlock()
		return resolveErr(err)
	}
	if err := d.cfg.Save(); err != nil {
		d.cfg.Roots = old
		d.cfgMu.Unlock()
		return fmt.Errorf("save config: %w", err)
	}
	d.cfgMu.Unlock()
	d.log.Info("root removed", "name", name)
	d.broadcastRoots()
	return nil
}

// resolveErr maps config.Resolve errors to protocol errors.
func resolveErr(err error) error {
	switch {
	case errors.Is(err, config.ErrOutsideRoots):
		return errf(codeOutside, "%v", err)
	case errors.Is(err, config.ErrUnknownRoot), errors.Is(err, fs.ErrNotExist):
		return errf(codeNotFound, "%v", err)
	default:
		return errf(codeInvalid, "%v", err)
	}
}

func (d *daemon) browse(req *fleetv1.BrowseRequest) (*fleetv1.BrowseResponse, error) {
	if req.GetRoot() == "" {
		return nil, errf(codeInvalid, "root is required")
	}
	cfg := d.config()
	root, dir, err := cfg.Resolve(req.GetRoot(), req.GetPath(), "")
	if err != nil {
		return nil, resolveErr(err)
	}
	rootReal, err := filepath.EvalSymlinks(root.Path)
	if err != nil {
		return nil, resolveErr(err)
	}
	rel, err := filepath.Rel(rootReal, dir)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		rel = ""
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, resolveErr(err)
	}
	live := d.agents.livePaths()
	resp := &fleetv1.BrowseResponse{Root: root.Name, Path: filepath.ToSlash(rel)}
	for _, e := range ents {
		name := e.Name()
		if !req.GetIncludeHidden() && strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(dir, name)
		if !e.IsDir() {
			if e.Type()&fs.ModeSymlink == 0 {
				continue
			}
			// Symlinked directories are listed only if they stay inside the root.
			target, err := filepath.EvalSymlinks(full)
			if err != nil || !within(rootReal, target) {
				continue
			}
			if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
				continue
			}
			full = target
		}
		de := &fleetv1.DirEntry{Name: name}
		// IsRepoRoot short-circuits on a .git entry; checking it first avoids
		// spawning git for every plain directory.
		if _, err := os.Lstat(filepath.Join(full, ".git")); err == nil {
			de.IsGitRepo = worktree.IsRepoRoot(full)
		}
		for _, p := range live {
			if within(full, p) {
				de.AgentCount++
			}
		}
		resp.Entries = append(resp.Entries, de)
	}
	sort.Slice(resp.Entries, func(i, j int) bool { return resp.Entries[i].Name < resp.Entries[j].Name })
	if len(resp.Entries) > maxBrowseEntries {
		resp.Entries = resp.Entries[:maxBrowseEntries]
	}
	return resp, nil
}

// within reports whether target equals root or lies below it.
func within(root, target string) bool {
	if target == root {
		return true
	}
	return strings.HasPrefix(target, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}
