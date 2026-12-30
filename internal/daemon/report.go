package daemon

import (
	"bufio"
	"bytes"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/internal/adapter"
)

// The socket an agent CLI that reports its own state writes to
// (adapter.Reporter): one per agent, in its state directory, listed in
// hookLns under reportKey+id.
const (
	reportSocket = "report.sock"
	reportKey    = "report:"
	// maxReport bounds one report line.
	maxReport = 64 << 10
)

// openReportSocket listens on the agent's report socket and returns its
// path.
func (m *manager) openReportSocket(id, stateDir string) (string, error) {
	path := filepath.Join(stateDir, reportSocket)
	ln, err := listenUnix(path)
	if err != nil {
		return "", err
	}
	m.hookMu.Lock()
	if old := m.hookLns[reportKey+id]; old != nil {
		old.Close()
	}
	m.hookLns[reportKey+id] = ln
	m.hookMu.Unlock()
	m.hookWG.Add(1)
	go func() {
		defer m.hookWG.Done()
		m.serveReports(ln, id)
	}()
	return path, nil
}

// serveReports reads reports until ln closes. Connections are handled one
// at a time: a CLI's reports apply in the order it sent them.
func (m *manager) serveReports(ln net.Listener, id string) {
	for {
		nc, err := ln.Accept()
		if err != nil {
			if m.d.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			m.d.log.Warn("accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_ = nc.SetDeadline(time.Now().Add(2 * time.Second))
		sc := bufio.NewScanner(nc)
		sc.Buffer(nil, maxReport)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			if reply := m.report(id, bytes.Clone(line)); reply != nil {
				if _, err := nc.Write(append(reply, '\n')); err != nil {
					break
				}
			}
		}
		nc.Close()
	}
}

// report applies one report of agent id and returns the reply to it.
func (m *manager) report(id string, line []byte) []byte {
	s, err := m.session(id)
	if err != nil {
		return nil
	}
	m.mu.Lock()
	a, err := m.find(id)
	if err != nil || !a.live() {
		m.mu.Unlock()
		return nil
	}
	adapterID, sessionID, home := a.Adapter, a.SessionID, a.home()
	m.mu.Unlock()
	ad, ok := m.d.opts.Adapters.Get(adapterID)
	if !ok {
		return nil
	}
	r, ok := ad.(adapter.Reporter)
	if !ok {
		return nil
	}
	if next := r.CurrentSession(home, sessionID); next != "" {
		m.mu.Lock()
		m.applyHookLocked(a, ad, adapter.StateUpdate{SessionID: next})
		m.mu.Unlock()
		if s, err = m.session(id); err != nil {
			return nil
		}
	}
	upd, ok := ad.HandleHook(adapter.HookEvent{AgentID: id, Event: adapter.ReportEvent, Payload: line, Transcript: s.path})
	if ok {
		m.mu.Lock()
		m.applyHookLocked(a, ad, upd)
		m.mu.Unlock()
	}
	return r.ReportReply(line)
}

// closeDeadReportSockets closes the report sockets of agents that ended.
func (m *manager) closeDeadReportSockets() {
	m.hookMu.Lock()
	var ids []string
	for key := range m.hookLns {
		if id, ok := strings.CutPrefix(key, reportKey); ok {
			ids = append(ids, id)
		}
	}
	m.hookMu.Unlock()
	if len(ids) == 0 {
		return
	}
	m.mu.Lock()
	ids = slices.DeleteFunc(ids, func(id string) bool {
		a, ok := m.agents[id]
		return ok && a.live()
	})
	m.mu.Unlock()
	for _, id := range ids {
		m.closeListener(reportKey + id)
	}
}
