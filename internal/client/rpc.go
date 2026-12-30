package client

import (
	"context"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

// Ping round-trips a Ping.
func (c *Client) Ping(ctx context.Context) error {
	_, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Ping{Ping: &fleetv1.Ping{}}},
		(*fleetv1.ServerMessage).GetPong)
	return err
}

// GetInfo describes the daemon.
func (c *Client) GetInfo(ctx context.Context) (*fleetv1.GetInfoResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_GetInfo{GetInfo: &fleetv1.GetInfoRequest{}}},
		(*fleetv1.ServerMessage).GetGetInfo)
}

// GetHostStats reads how the daemon's machine is doing.
func (c *Client) GetHostStats(ctx context.Context) (*fleetv1.HostStats, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_GetHostStats{GetHostStats: &fleetv1.GetHostStatsRequest{}}},
		(*fleetv1.ServerMessage).GetGetHostStats)
	if err != nil {
		return nil, err
	}
	return r.GetStats(), nil
}

// ListAdapters lists the daemon's adapters.
func (c *Client) ListAdapters(ctx context.Context) ([]*fleetv1.AdapterInfo, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListAdapters{ListAdapters: &fleetv1.ListAdaptersRequest{}}},
		(*fleetv1.ServerMessage).GetListAdapters)
	return r.GetAdapters(), err
}

// ListRoots lists the configured roots.
func (c *Client) ListRoots(ctx context.Context) ([]*fleetv1.Root, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListRoots{ListRoots: &fleetv1.ListRootsRequest{}}},
		(*fleetv1.ServerMessage).GetListRoots)
	return r.GetRoots(), err
}

// WorkDir is the daemon's work folder (fleetv1.SetWorkDirRequest).
func (c *Client) WorkDir(ctx context.Context) (string, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListRoots{ListRoots: &fleetv1.ListRootsRequest{}}},
		(*fleetv1.ServerMessage).GetListRoots)
	return r.GetWorkDir(), err
}

// SetWorkDir sets the daemon's work folder ("" for its home directory)
// and returns it.
func (c *Client) SetWorkDir(ctx context.Context, path string) (string, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_SetWorkDir{SetWorkDir: &fleetv1.SetWorkDirRequest{Path: path}}},
		(*fleetv1.ServerMessage).GetSetWorkDir)
	return r.GetWorkDir(), err
}

// Settings changes the daemon's settings that are set in req and returns
// them all (fleetv1.SettingsRequest).
func (c *Client) Settings(ctx context.Context, req *fleetv1.SettingsRequest) (*fleetv1.Settings, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Settings{Settings: req}},
		(*fleetv1.ServerMessage).GetSettings)
	return r.GetSettings(), err
}

// ListRepos lists GitHub repositories the daemon host's gh sees: the
// account's own for an empty query, else a search (fleetv1.ListReposRequest).
func (c *Client) ListRepos(ctx context.Context, query string) (*fleetv1.ListReposResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListRepos{ListRepos: &fleetv1.ListReposRequest{Query: query}}},
		(*fleetv1.ServerMessage).GetListRepos)
}

// CloneRepo clones a GitHub repository on the daemon host and adds it as a
// root (fleetv1.CloneRepoRequest).
func (c *Client) CloneRepo(ctx context.Context, in *fleetv1.CloneRepoRequest) (*fleetv1.CloneRepoResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_CloneRepo{CloneRepo: in}},
		(*fleetv1.ServerMessage).GetCloneRepo)
}

// AddRoot adds a root. The path must be absolute on the daemon host.
func (c *Client) AddRoot(ctx context.Context, in *fleetv1.AddRootRequest) (*fleetv1.Root, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_AddRoot{AddRoot: in}},
		(*fleetv1.ServerMessage).GetAddRoot)
	return r.GetRoot(), err
}

// RemoveRoot removes a root by name.
func (c *Client) RemoveRoot(ctx context.Context, name string) error {
	_, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_RemoveRoot{RemoveRoot: &fleetv1.RemoveRootRequest{Name: name}}},
		(*fleetv1.ServerMessage).GetRemoveRoot)
	return err
}

// Browse lists sub-directories inside a root.
func (c *Client) Browse(ctx context.Context, in *fleetv1.BrowseRequest) (*fleetv1.BrowseResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Browse{Browse: in}},
		(*fleetv1.ServerMessage).GetBrowse)
}

// ListAgents lists live agents, plus finished ones if includeFinished.
func (c *Client) ListAgents(ctx context.Context, includeFinished bool) ([]*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListAgents{ListAgents: &fleetv1.ListAgentsRequest{IncludeFinished: includeFinished}}},
		(*fleetv1.ServerMessage).GetListAgents)
	return r.GetAgents(), err
}

// RunAgent starts an agent.
func (c *Client) RunAgent(ctx context.Context, in *fleetv1.RunAgentRequest) (*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_RunAgent{RunAgent: in}},
		(*fleetv1.ServerMessage).GetRunAgent)
	return r.GetAgent(), err
}

// KillAgent stops (and optionally forgets) an agent.
func (c *Client) KillAgent(ctx context.Context, in *fleetv1.KillAgentRequest) (*fleetv1.KillAgentResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_KillAgent{KillAgent: in}},
		(*fleetv1.ServerMessage).GetKillAgent)
}

// SetNote sets or ("") clears the note on an agent and returns the agent.
func (c *Client) SetNote(ctx context.Context, agent, note string) (*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_SetNote{SetNote: &fleetv1.SetNoteRequest{Agent: agent, Note: note}}},
		(*fleetv1.ServerMessage).GetSetNote)
	return r.GetAgent(), err
}

// EditQueue adds a message to an agent's queue, removes one, or pauses or
// resumes the queue, and returns the agent.
func (c *Client) EditQueue(ctx context.Context, in *fleetv1.EditQueueRequest) (*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EditQueue{EditQueue: in}},
		(*fleetv1.ServerMessage).GetEditQueue)
	return r.GetAgent(), err
}

// EditSecrets shares secrets with an agent or deletes them.
func (c *Client) EditSecrets(ctx context.Context, in *fleetv1.EditSecretsRequest) (*fleetv1.EditSecretsResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EditSecrets{EditSecrets: in}},
		(*fleetv1.ServerMessage).GetEditSecrets)
}

// SendText types text into an agent's terminal, pressing Enter if submit.
func (c *Client) SendText(ctx context.Context, agent, text string, submit bool) error {
	_, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_SendText{SendText: &fleetv1.SendTextRequest{Agent: agent, Text: text, Submit: submit}}},
		(*fleetv1.ServerMessage).GetSendText)
	return err
}

// InterruptAgent interrupts the turn an agent is working on, as Esc in its
// terminal does, and reports whether its transcript recorded that.
func (c *Client) InterruptAgent(ctx context.Context, agent string) (*fleetv1.Agent, bool, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_InterruptAgent{InterruptAgent: &fleetv1.InterruptAgentRequest{Agent: agent}}},
		(*fleetv1.ServerMessage).GetInterruptAgent)
	return r.GetAgent(), r.GetInterrupted(), err
}

// AttachImage attaches an image to the prompt an agent is composing and
// returns where the daemon saved it.
func (c *Client) AttachImage(ctx context.Context, agent string, data []byte) (string, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_AttachImage{AttachImage: &fleetv1.AttachImageRequest{Agent: agent, Data: data}}},
		(*fleetv1.ServerMessage).GetAttachImage)
	return r.GetPath(), err
}

// MergePullRequest merges a pull request an agent created and returns it
// as GitHub shows it after.
func (c *Client) MergePullRequest(ctx context.Context, in *fleetv1.MergePullRequestRequest) (*fleetv1.PullRequest, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_MergePullRequest{MergePullRequest: in}},
		(*fleetv1.ServerMessage).GetMergePullRequest)
	return r.GetPullRequest(), err
}

// Git reads, fetches, pulls or pushes an agent's checkout.
func (c *Client) Git(ctx context.Context, in *fleetv1.GitRequest) (*fleetv1.GitResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Git{Git: in}},
		(*fleetv1.ServerMessage).GetGit)
}

// CreatePairingCode issues a one-time pairing code. ttl <= 0 uses the
// daemon default.
func (c *Client) CreatePairingCode(ctx context.Context, ttl time.Duration) (*fleetv1.CreatePairingCodeResponse, error) {
	var secs uint32
	if ttl > 0 {
		secs = uint32((ttl + time.Second - 1) / time.Second)
	}
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_CreatePairingCode{CreatePairingCode: &fleetv1.CreatePairingCodeRequest{TtlSeconds: secs}}},
		(*fleetv1.ServerMessage).GetCreatePairingCode)
}

// ListDevices lists paired devices.
func (c *Client) ListDevices(ctx context.Context) ([]*fleetv1.Device, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListDevices{ListDevices: &fleetv1.ListDevicesRequest{}}},
		(*fleetv1.ServerMessage).GetListDevices)
	return r.GetDevices(), err
}

// RevokeDevice unpairs a device by id or name.
func (c *Client) RevokeDevice(ctx context.Context, device string) error {
	_, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_RevokeDevice{RevokeDevice: &fleetv1.RevokeDeviceRequest{Device: device}}},
		(*fleetv1.ServerMessage).GetRevokeDevice)
	return err
}

// Hook delivers an agent hook event (local socket only). With ev.Wait set
// it may wait for the user's answer to what the hook asks.
func (c *Client) Hook(ctx context.Context, ev *fleetv1.HookEvent) (*fleetv1.HookResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Hook{Hook: ev}},
		(*fleetv1.ServerMessage).GetHook)
}

// Subscribe starts the event stream. The daemon first sends one
// AgentUpserted per agent, then SnapshotDone, then live changes. The channel
// is closed when ctx is done or the connection ends. Keep reading it: a full
// channel stalls the connection.
func (c *Client) Subscribe(ctx context.Context) (<-chan *fleetv1.Event, error) {
	s := newStream[*fleetv1.Event](256)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.subs[s] = struct{}{}
	c.mu.Unlock()
	unsubscribe := func() {
		c.mu.Lock()
		delete(c.subs, s)
		c.mu.Unlock()
		s.close()
	}
	if _, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Subscribe{Subscribe: &fleetv1.SubscribeRequest{}}},
		(*fleetv1.ServerMessage).GetSubscribe); err != nil {
		unsubscribe()
		return nil, err
	}
	context.AfterFunc(ctx, unsubscribe)
	return s.ch, nil
}

// Update asks how the daemon keeps itself up to date, and can change that
// (see UpdateRequest).
func (c *Client) Update(ctx context.Context, req *fleetv1.UpdateRequest) (*fleetv1.UpdateStatus, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Update{Update: req}},
		(*fleetv1.ServerMessage).GetUpdate)
	if err != nil {
		return nil, err
	}
	return r.GetStatus(), nil
}

// ListTaskSources returns the task trackers the daemon takes work from.
func (c *Client) ListTaskSources(ctx context.Context) ([]*fleetv1.TaskSource, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListTaskSources{ListTaskSources: &fleetv1.ListTaskSourcesRequest{}}},
		(*fleetv1.ServerMessage).GetListTaskSources)
	return r.GetSources(), err
}

// StartTask starts an agent on ticket key of task source source ("" when
// there is one), or returns the live agent working it.
func (c *Client) StartTask(ctx context.Context, source, key string) (*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_StartTask{StartTask: &fleetv1.StartTaskRequest{Source: source, Key: key}}},
		(*fleetv1.ServerMessage).GetStartTask)
	return r.GetAgent(), err
}

// LinkTask links agent's session to ticket key of source ("" when there is
// one), or with unlink unlinks it, and returns the agent.
func (c *Client) LinkTask(ctx context.Context, agent, source, key string, unlink bool) (*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_LinkTask{LinkTask: &fleetv1.LinkTaskRequest{Agent: agent, Source: source, Key: key, Unlink: unlink}}},
		(*fleetv1.ServerMessage).GetLinkTask)
	return r.GetAgent(), err
}

// EndTaskSession ends agent's session on the task tracker of its tickets,
// else of source ("" when there is one), and returns the agent.
func (c *Client) EndTaskSession(ctx context.Context, agent, source string) (*fleetv1.Agent, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EndTaskSession{EndTaskSession: &fleetv1.EndTaskSessionRequest{Agent: agent, Source: source}}},
		(*fleetv1.ServerMessage).GetEndTaskSession)
	return r.GetAgent(), err
}

// SetupTaskSource creates the queue of task source source ("" when there
// is one) unless it has one, and returns it.
func (c *Client) SetupTaskSource(ctx context.Context, in *fleetv1.SetupTaskSourceRequest) (*fleetv1.SetupTaskSourceResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_SetupTaskSource{SetupTaskSource: in}},
		(*fleetv1.ServerMessage).GetSetupTaskSource)
}

// EditTasks changes the daemon's task sources ([[tasks]]) and returns them.
func (c *Client) EditTasks(ctx context.Context, in *fleetv1.EditTasksRequest) (*fleetv1.EditTasksResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EditTasks{EditTasks: in}},
		(*fleetv1.ServerMessage).GetEditTasks)
}

// SendMessage sends a message to another agent (or to the agent working in
// a folder, started for it if none does) and returns it with its receiver.
func (c *Client) SendMessage(ctx context.Context, in *fleetv1.SendMessageRequest) (*fleetv1.SendMessageResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_SendMessage{SendMessage: in}},
		(*fleetv1.ServerMessage).GetSendMessage)
}

// WaitMessage waits until message id is answered or failed, or timeout
// passed (0: no limit), and returns it as it is then.
func (c *Client) WaitMessage(ctx context.Context, id string, timeout time.Duration) (*fleetv1.BusMessage, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_WaitMessage{WaitMessage: &fleetv1.WaitMessageRequest{Id: id, TimeoutMs: uint64(timeout.Milliseconds())}}},
		(*fleetv1.ServerMessage).GetWaitMessage)
	return r.GetMessage(), err
}

// Board has the fleet's board answer req, wherever it is kept.
func (c *Client) Board(ctx context.Context, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	return unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Board{Board: req}}, (*fleetv1.ServerMessage).GetBoard)
}

// ListMessages lists the messages from or to agent (all if ""), newest
// first, at most limit (0: all).
func (c *Client) ListMessages(ctx context.Context, agent string, limit int) ([]*fleetv1.BusMessage, error) {
	r, err := unary(ctx, c, &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_ListMessages{ListMessages: &fleetv1.ListMessagesRequest{Agent: agent, Limit: uint32(limit)}}},
		(*fleetv1.ServerMessage).GetListMessages)
	return r.GetMessages(), err
}
