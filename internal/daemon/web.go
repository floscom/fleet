package daemon

import (
	"context"
	"net/http"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/ask"
	"fleet/internal/web"
	"fleet/internal/workflow"
)

// webSource shows the daemon on the web dashboard (web.Source).
type webSource struct {
	d *daemon
	// listen is the effective TLS listen address or "off"; mdns reports
	// whether the daemon advertises itself.
	listen string
	mdns   bool
}

func (s *webSource) Info() web.Info {
	i := s.d.info()
	return web.Info{
		ID: i.ServerId, Name: i.ServerName, Version: i.DaemonVersion, Hostname: i.Hostname,
		OS: i.Os, Arch: i.Arch, StartedAtMs: i.StartedAtMs, Listen: s.listen, MDNS: s.mdns,
	}
}

func (s *webSource) SubscribeAgents() (<-chan *fleetv1.Event, func()) {
	sub := s.d.agents.subscribe()
	return sub.ch, func() { s.d.agents.unsubscribe(sub) }
}

func (s *webSource) Devices() []web.Device {
	devs := s.d.listDevices()
	out := make([]web.Device, 0, len(devs))
	for _, dev := range devs {
		out = append(out, web.Device{
			ID: dev.Id, Name: dev.Name, Platform: dev.Platform,
			PairedAtMs: dev.PairedAtMs, LastSeenAtMs: dev.LastSeenAtMs, Connected: dev.Connected,
		})
	}
	return out
}

func (s *webSource) Roots() []*fleetv1.Root { return s.d.roots() }

func (s *webSource) WorkDir() string { return s.d.workDir() }

func (s *webSource) SetWorkDir(path string) (string, error) {
	w, err := s.d.setWorkDir(path)
	return w, webError(err)
}

func (s *webSource) ListRepos(ctx context.Context, query string) (*fleetv1.ListReposResponse, error) {
	r, err := s.d.listRepos(ctx, &fleetv1.ListReposRequest{Query: query})
	return r, webError(err)
}

func (s *webSource) CloneRepo(ctx context.Context, req *fleetv1.CloneRepoRequest) (*fleetv1.CloneRepoResponse, error) {
	r, err := s.d.cloneRepo(ctx, req)
	return r, webError(err)
}

func (s *webSource) AddRoot(req *fleetv1.AddRootRequest) (*fleetv1.Root, error) {
	r, err := s.d.addRoot(req)
	return r, webError(err)
}

func (s *webSource) UpdateRoot(name string, req *fleetv1.AddRootRequest) (*fleetv1.Root, error) {
	r, err := s.d.updateRoot(name, req)
	return r, webError(err)
}

func (s *webSource) RemoveRoot(name string) error {
	return webError(s.d.removeRoot(name))
}

func (s *webSource) Adapters(ctx context.Context) []web.Adapter {
	list := s.d.listAdapters(ctx).GetAdapters()
	out := make([]web.Adapter, 0, len(list))
	for _, a := range list {
		wa := web.Adapter{
			ID: a.Id, Name: a.DisplayName, Available: a.Available,
			Images: a.GetCapabilities().GetInitialImages(),
			Models: []web.ModelChoice{}, Efforts: []web.EffortChoice{},
		}
		for _, m := range a.Models {
			wa.Models = append(wa.Models, web.ModelChoice{ID: m.Id, Label: m.Label, Efforts: nonNilStrings(m.Efforts)})
		}
		for _, e := range a.Efforts {
			wa.Efforts = append(wa.Efforts, web.EffortChoice{ID: e.Id, Label: e.Label})
		}
		out = append(out, wa)
	}
	return out
}

func (s *webSource) Tokens(days int) web.TokenReport { return s.d.agents.tokenReport(days, time.Now()) }

func (s *webSource) HostStats(ctx context.Context) *fleetv1.HostStats {
	return s.d.hostStats(ctx)
}

func (s *webSource) Settings(req *fleetv1.SettingsRequest) (*fleetv1.Settings, error) {
	return s.d.editSettings(req)
}

func (s *webSource) Update(ctx context.Context, req *fleetv1.UpdateRequest) (*fleetv1.UpdateStatus, error) {
	return s.d.handleUpdate(ctx, req)
}

func (s *webSource) UploadDir() string { return uploadsDir(s.d.config()) }

func (s *webSource) Usage(ctx context.Context) []web.AgentUsage {
	var out []web.AgentUsage
	for _, u := range s.d.agentUsages(ctx) {
		a := u.adapter
		_, usager := a.(adapter.Usager)
		if _, ok := a.(adapter.Accounter); !ok && !usager {
			continue
		}
		wu := web.AgentUsage{
			ID: a.ID(), Name: a.DisplayName(), Available: u.det.Available,
			Version: u.det.Version, Reason: u.det.Reason, Limits: []web.UsageLimit{},
			NoUsage: !usager,
		}
		if !u.at.IsZero() {
			wu.AsOfMs = u.at.UnixMilli()
		}
		if u.err != nil {
			wu.Error = u.err.Error()
		}
		if acc := u.account; acc != nil {
			wu.Account = &web.AgentAccount{Email: acc.Email, Org: acc.Org}
		}
		if u.usage != nil {
			wu.Plan = u.usage.Plan
			for _, l := range u.usage.Limits {
				wl := web.UsageLimit{Label: l.Label, Model: l.Model, Percent: l.Percent}
				if !l.ResetsAt.IsZero() {
					wl.ResetsAtMs = l.ResetsAt.UnixMilli()
				}
				wu.Limits = append(wu.Limits, wl)
			}
		}
		out = append(out, wu)
	}
	return out
}

// webModel shows a session's model on the dashboard.
func webModel(info ModelInfo) *web.Model {
	m := &web.Model{
		Model: info.Model, Name: info.Name, Effort: info.Effort, Switch: info.Switch,
		Models: []web.ModelChoice{}, Efforts: []web.EffortChoice{},
	}
	for _, c := range info.Choices.Models {
		m.Models = append(m.Models, web.ModelChoice{ID: c.ID, Label: c.Label, Efforts: nonNilStrings(c.Efforts)})
	}
	for _, e := range info.Choices.Efforts {
		m.Efforts = append(m.Efforts, web.EffortChoice{ID: e.ID, Label: e.Label})
	}
	return m
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *webSource) SwitchModel(ctx context.Context, agent, model, effort string) (*web.Model, error) {
	info, err := s.d.agents.switchModel(ctx, agent, model, effort)
	if err != nil {
		return nil, webError(err)
	}
	return webModel(info), nil
}

func (s *webSource) SetAutoResume(ctx context.Context, agent string, auto *bool, now bool) (*fleetv1.Agent, error) {
	a, err := s.d.agents.setAutoResume(ctx, agent, auto, now)
	return a, webError(err)
}

func (s *webSource) SetNote(agent, note string) (*fleetv1.Agent, error) {
	a, err := s.d.agents.setNote(agent, note)
	return a, webError(err)
}

func (s *webSource) SetSnooze(agent string, d time.Duration) (*fleetv1.Agent, error) {
	a, err := s.d.agents.setSnooze(agent, d)
	return a, webError(err)
}

func (s *webSource) SetPinned(agent string, pinned bool) (*fleetv1.Agent, error) {
	a, err := s.d.agents.setPinned(agent, pinned)
	return a, webError(err)
}

func (s *webSource) EditQueue(req *fleetv1.EditQueueRequest) (*fleetv1.Agent, error) {
	a, err := s.d.agents.editQueue(req)
	return a, webError(err)
}

func (s *webSource) EditSecrets(req *fleetv1.EditSecretsRequest) (*fleetv1.EditSecretsResponse, error) {
	r, err := s.d.agents.editSecrets(req)
	return r, webError(err)
}

func (s *webSource) MergePull(ctx context.Context, req *fleetv1.MergePullRequestRequest) (*fleetv1.PullRequest, error) {
	p, err := s.d.agents.mergePull(ctx, req)
	return p, webError(err)
}

func (s *webSource) RefreshPulls(ctx context.Context) []*fleetv1.Agent {
	return s.d.agents.refreshPulls(ctx)
}

func (s *webSource) PullDetail(ctx context.Context, agent, pr string) (*fleetv1.PullRequest, *web.PullDetail, error) {
	p, d, err := s.d.agents.pullDetail(ctx, agent, pr)
	return p, d, webError(err)
}

func (s *webSource) Git(ctx context.Context, req *fleetv1.GitRequest) (*fleetv1.GitResponse, error) {
	r, err := s.d.agents.gitAction(ctx, req)
	return r, webError(err)
}

func (s *webSource) Agents() []*fleetv1.Agent { return s.d.agents.list(true) }

func (s *webSource) RunAgent(ctx context.Context, req *fleetv1.RunAgentRequest) (*fleetv1.Agent, error) {
	a, err := s.d.agents.run(ctx, req)
	return a, webError(err)
}

func (s *webSource) StopAgent(ctx context.Context, req *fleetv1.KillAgentRequest) (*fleetv1.KillAgentResponse, error) {
	r, err := s.d.agents.kill(ctx, req)
	return r, webError(err)
}

func (s *webSource) SendInput(ctx context.Context, agent, text string, submit bool, keys []string, images [][]byte) (bool, error) {
	if _, err := s.d.agents.attachImages(ctx, agent, images, true); err != nil {
		return false, webError(err)
	}
	held, err := s.d.agents.sendInput(ctx, agent, text, submit, true, keys)
	return held, webError(err)
}

func (s *webSource) Interrupt(ctx context.Context, agent string) (*fleetv1.Agent, bool, error) {
	a, done, err := s.d.agents.interrupt(ctx, agent)
	return a, done, webError(err)
}

func (s *webSource) Screen(ctx context.Context, agent string) (web.Screen, error) {
	screen, login, err := s.d.agents.screenLogin(ctx, agent)
	if err != nil {
		return web.Screen{}, webError(err)
	}
	out := web.Screen{Text: screen}
	if login != nil {
		out.Login = &web.Login{Detail: login.Detail, URL: login.URL, Code: login.Code, Paste: login.Paste, Local: login.Local}
	}
	return out, nil
}

func (s *webSource) Chat(agent string) (web.Chat, error) {
	a, path, parse, err := s.d.agents.chat(agent)
	if err != nil {
		return web.Chat{}, webError(err)
	}
	c := web.Chat{Agent: a, Path: path, Parse: parse, Image: s.imager(a), Asks: s.d.agents.asksOf(a.GetId()), StartedAtMs: s.d.agents.startedAt(a.GetId())}
	if info, ok, err := s.d.agents.model(a.GetId()); err == nil && ok {
		c.Model = webModel(info)
	}
	if t, cost, ok := s.d.agents.agentTokens(a.GetId()); ok {
		c.Tokens, c.Cost = &t, cost
	}
	return c, nil
}

// imager reads the images of agent a's transcripts, if its adapter keeps
// any there.
func (s *webSource) imager(a *fleetv1.Agent) func([]byte, int) (string, []byte, bool) {
	ad, _ := s.d.opts.Adapters.Get(a.GetAdapter())
	if im, ok := ad.(adapter.TranscriptImager); ok {
		return im.TranscriptImage
	}
	return nil
}

func (s *webSource) Answer(agent, id string, a ask.Answer) error {
	return webError(s.d.agents.answer(agent, id, a))
}

func (s *webSource) Permit(agent, id string, d adapter.Decision) error {
	return webError(s.d.agents.permit(agent, id, d))
}

func (s *webSource) Workflows(agent string) (*fleetv1.Agent, []workflow.Run, error) {
	a, runs, err := s.d.agents.workflows(agent)
	return a, runs, webError(err)
}

func (s *webSource) WorkflowChat(agent, run, sub string) (web.Chat, error) {
	a, path, parse, err := s.d.agents.workflowChat(agent, run, sub)
	if err != nil {
		return web.Chat{}, webError(err)
	}
	return web.Chat{Agent: a, Path: path, Parse: parse, Image: s.imager(a)}, nil
}

// webError turns a protocol error into a *web.Error the page may show;
// anything else stays internal.
func webError(err error) error {
	if err == nil {
		return nil
	}
	code, msg := errorCode(err)
	switch code {
	case codeNotFound:
		return &web.Error{Status: http.StatusNotFound, Msg: msg}
	case codeInvalid, codeOutside, codeExists:
		return &web.Error{Status: http.StatusBadRequest, Msg: msg}
	case codeDenied:
		return &web.Error{Status: http.StatusForbidden, Msg: msg}
	case codeUnavailable:
		return &web.Error{Status: http.StatusServiceUnavailable, Msg: msg}
	}
	return err
}

func (s *webSource) ReceiveMessage(ctx context.Context, m web.RemoteMessage) (*fleetv1.BusMessage, *fleetv1.Agent, error) {
	b, a, err := s.d.agents.receiveMessage(ctx, m)
	return b, a, webError(err)
}

func (s *webSource) MessageState(st web.RemoteState) error {
	return webError(s.d.agents.messageState(st))
}
