package daemon

// The tokens agents use (adapter.TokenCounter): the daemon follows every
// session's transcript, and those of its subagents, and adds up what each
// reply used per day and model, for the dashboard's Tokens view and the
// chat. The counts outlive the agent: a day's sum does not shrink when a
// session is deleted.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/internal/adapter"
	"fleet/internal/transcript"
	"fleet/internal/web"
)

const (
	// tokenInterval is how often transcripts are read for tokens.
	tokenInterval = 5 * time.Second
	// tokenScanMax bounds the bytes read per round, over all sessions: the
	// first round after an upgrade finds every session's history.
	tokenScanMax = 256 << 20
	// tokenSaveEvery is how often the ledger is written at most. What a
	// crash loses is counted again.
	tokenSaveEvery = time.Minute
	// maxTokenSessions is how many sessions a report lists.
	maxTokenSessions = 200
	// tokenLedgerVersion changes when more is read from a transcript:
	// sessions counted before are then counted anew while their files are
	// there. 1 tells the writes an hour in the cache apart.
	tokenLedgerVersion = 1
)

// dayTokens is what was used by day (YYYY-MM-DD, local time) and model.
type dayTokens map[string]map[string]adapter.Tokens

func (d dayTokens) add(day, model string, t adapter.Tokens) {
	if d[day] == nil {
		d[day] = map[string]adapter.Tokens{}
	}
	sum := d[day][model]
	sum.Add(t)
	d[day][model] = sum
}

// tokenSession is what the session of one transcript used.
type tokenSession struct {
	// Agents are the ids of the agents that ran it: more than one if it was
	// resumed.
	Agents []string `json:"agents"`
	// The last of them, for when fleet no longer lists it.
	Adapter string `json:"adapter"`
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Path    string `json:"path,omitempty"`
	// Size is how many bytes its files had when they were counted.
	Size   int64     `json:"size"`
	V      int       `json:"v,omitempty"` // the tokenLedgerVersion counted with
	LastMs int64     `json:"last_ms,omitempty"`
	Days   dayTokens `json:"days"`
}

// tokenLedger keeps what every session used, in path across restarts.
type tokenLedger struct {
	path string

	mu       sync.Mutex
	loaded   bool
	sessions map[string]*tokenSession // by transcript
	counting bool                     // sessions wait to be read for the first time
	dirty    bool
	saved    time.Time

	// Only tokenLoop's: how far the sessions going on were read, and the
	// finished agents whose sessions are counted.
	scans   map[string]*tokenScan // by transcript
	settled map[string]bool       // by agent id
}

// tokenScan is how far the files of a session were read. It is not kept
// across restarts: a session that went on is then counted anew.
type tokenScan struct {
	size   int64 // of the files, when last read
	files  map[string]*tokenFile
	seen   map[uint64]struct{} // hashes of the ids of the replies counted
	days   dayTokens
	lastMs int64
}

type tokenFile struct {
	off   int64
	state adapter.TokenScan
}

// load reads the ledger's file, once; l.mu is held.
func (l *tokenLedger) load() {
	if l.loaded {
		return
	}
	l.loaded = true
	l.sessions = map[string]*tokenSession{}
	if l.path == "" {
		return
	}
	raw, err := os.ReadFile(l.path)
	if err != nil {
		return
	}
	var m map[string]*tokenSession
	if json.Unmarshal(raw, &m) != nil {
		return // counted anew
	}
	for path, s := range m {
		if s != nil {
			l.sessions[path] = s
		}
	}
}

// save writes the ledger's file if something changed and the last time is
// tokenSaveEvery ago, or now.
func (l *tokenLedger) save(now bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" || !l.dirty || !now && time.Since(l.saved) < tokenSaveEvery {
		return nil
	}
	raw, err := json.Marshal(l.sessions)
	if err != nil {
		return err
	}
	l.saved = time.Now()
	if err := writeFileAtomic(l.path, raw); err != nil {
		return err
	}
	l.dirty = false
	return nil
}

// tokenLoop counts tokens until ctx is cancelled.
func (m *manager) tokenLoop(ctx context.Context) {
	t := time.NewTicker(tokenInterval)
	defer t.Stop()
	for {
		m.countTokens(ctx, tokenScanMax)
		if err := m.d.tokens.save(ctx.Err() != nil); err != nil {
			m.d.log.Warn("saving the token counts failed", "err", err)
		}
		select {
		case <-ctx.Done():
			_ = m.d.tokens.save(true)
			return
		case <-t.C:
		}
	}
}

// tokenJob is a transcript to count and the agents whose session it is.
type tokenJob struct {
	files  sessionFiles // of the agent that ran it last
	agents []string
	live   bool
}

// countTokens reads what the agents' transcripts gained, live agents'
// first, at most about budget bytes.
func (m *manager) countTokens(ctx context.Context, budget int64) {
	l := &m.d.tokens
	if l.settled == nil {
		l.settled, l.scans = map[string]bool{}, map[string]*tokenScan{}
	}
	type ref struct {
		id      string
		live    bool
		created int64
	}
	var refs []ref
	busy := false
	m.mu.Lock()
	for _, a := range m.agents {
		switch live := a.live(); {
		case a.busy:
			busy = true
		case live:
			delete(l.settled, a.ID)
			refs = append(refs, ref{a.ID, true, a.CreatedAtMs})
		case a.Transcript != "" && !l.settled[a.ID]:
			refs = append(refs, ref{a.ID, false, a.CreatedAtMs})
		}
	}
	for id := range l.settled {
		if m.agents[id] == nil {
			delete(l.settled, id)
		}
	}
	m.mu.Unlock()
	slices.SortFunc(refs, func(a, b ref) int { return cmp.Compare(a.created, b.created) })

	jobs := map[string]*tokenJob{}
	var order []string
	for _, r := range refs {
		s, err := m.session(r.id)
		if err != nil {
			continue
		}
		if _, ok := s.t.(adapter.TokenCounter); !ok || s.path == "" {
			if !r.live {
				l.settled[r.id] = true
			}
			continue
		}
		j := jobs[s.path]
		if j == nil {
			j = &tokenJob{}
			jobs[s.path] = j
			order = append(order, s.path)
		}
		j.files, j.live = s, j.live || r.live
		j.agents = append(j.agents, r.id)
	}
	slices.SortStableFunc(order, func(a, b string) int {
		switch la, lb := jobs[a].live, jobs[b].live; {
		case la == lb:
			return 0
		case la:
			return -1
		}
		return 1
	})
	// Nobody runs these anymore: a session left with /clear, or deleted.
	for path := range l.scans {
		if jobs[path] == nil && !busy {
			delete(l.scans, path)
		}
	}
	counting := false
	for _, path := range order {
		if ctx.Err() != nil {
			return
		}
		if budget <= 0 {
			counting = true
			break
		}
		j := jobs[path]
		n, done := l.count(j, budget)
		budget -= n
		if !done {
			counting = true
		} else if !j.live {
			delete(l.scans, path)
			for _, id := range j.agents {
				l.settled[id] = true
			}
		}
	}
	l.mu.Lock()
	l.counting = counting
	l.mu.Unlock()
}

// count reads what the files of job j gained, at most about limit bytes. It
// returns how much it read, and whether it read all of it: only then the
// session's counts change.
func (l *tokenLedger) count(j *tokenJob, limit int64) (read int64, done bool) {
	path := j.files.path
	counter := j.files.t.(adapter.TokenCounter)
	var files []string
	var size int64
	for _, f := range counter.TokenFiles(path) {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() && inTranscriptDir(j.files.dir, f) {
			files = append(files, f)
			size += fi.Size()
		}
	}
	scan := l.scans[path]
	if scan == nil {
		// Counted before a restart, and nothing came since. Fewer bytes
		// than then: the CLI cleaned old transcripts up, the counts stay.
		l.mu.Lock()
		l.load()
		s := l.sessions[path]
		l.mu.Unlock()
		if s != nil && (size < s.Size || size == s.Size && s.V == tokenLedgerVersion) {
			l.publish(j, nil)
			return 0, true
		}
		scan = &tokenScan{files: map[string]*tokenFile{}, seen: map[uint64]struct{}{}, days: dayTokens{}}
		l.scans[path] = scan
	}
	if size == scan.size {
		l.publish(j, nil)
		return 0, true
	}
	for _, f := range files {
		tf := scan.files[f]
		if tf == nil {
			tf = &tokenFile{}
			scan.files[f] = tf
		}
		parse := func(line []byte) []transcript.Entry {
			if u, ok := counter.TokenLine(line, &tf.state); ok {
				scan.add(u)
			}
			return nil
		}
		for {
			if read >= limit {
				return read, false
			}
			p, err := transcript.Forward(f, tf.off, parse)
			if errors.Is(err, transcript.ErrShrunk) {
				delete(l.scans, path) // rewritten: from the start next time
				return read, false
			}
			read += p.End - tf.off
			tf.off = p.End
			if err != nil || !p.More {
				break
			}
		}
	}
	scan.size = size
	l.publish(j, scan)
	return read, true
}

// add counts u, unless its reply is counted already.
func (s *tokenScan) add(u adapter.TokenUse) {
	if u.ID != "" {
		h := fnv.New64a()
		h.Write([]byte(u.ID))
		id := h.Sum64()
		if _, ok := s.seen[id]; ok {
			return
		}
		s.seen[id] = struct{}{}
	}
	ms := u.TimeMs
	if ms == 0 {
		ms = cmp.Or(s.lastMs, time.Now().UnixMilli())
	}
	s.lastMs = max(s.lastMs, ms)
	s.days.add(time.UnixMilli(ms).Format(time.DateOnly), u.Model, u.Tokens)
}

// publish makes scan the counts of job j's session (nil: they are as they
// were), and notes who runs it.
func (l *tokenLedger) publish(j *tokenJob, scan *tokenScan) {
	a := j.files.agent
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	s := l.sessions[j.files.path]
	if s == nil {
		if scan == nil || len(scan.days) == 0 {
			return
		}
		s = &tokenSession{}
		l.sessions[j.files.path] = s
	}
	if scan != nil {
		s.Size, s.V, s.LastMs, s.Days = scan.size, tokenLedgerVersion, scan.lastMs, dayTokens{}
		for day, models := range scan.days {
			for model, t := range models {
				s.Days.add(day, model, t)
			}
		}
		l.dirty = true
	}
	for _, id := range j.agents {
		if !slices.Contains(s.Agents, id) {
			s.Agents = append(s.Agents, id)
			l.dirty = true
		}
	}
	if s.Adapter != a.Adapter || s.Name != a.Name || s.Title != a.Title || s.Path != a.Path {
		s.Adapter, s.Name, s.Title, s.Path = a.Adapter, a.Name, a.Title, a.Path
		l.dirty = true
	}
}

// agentTokens is what agent id used in all its sessions, and what that is
// worth in USD; ok is false while nothing is counted.
func (m *manager) agentTokens(id string) (sum adapter.Tokens, cost float64, ok bool) {
	prices := m.d.prices.current()
	l := &m.d.tokens
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	for _, s := range l.sessions {
		if !slices.Contains(s.Agents, id) {
			continue
		}
		for _, models := range s.Days {
			for model, t := range models {
				sum.Add(t)
				if r, known := prices.Lookup(model); known {
					cost += r.Cost(t).Total()
				}
				ok = true
			}
		}
	}
	return sum, cost, ok
}

// tokenReport adds up what was used in the last days days until now, today
// included; days 0 is ever.
func (m *manager) tokenReport(days int, now time.Time) web.TokenReport {
	r := web.TokenReport{
		Today: now.Format(time.DateOnly), Days: days,
		ByDay: []web.TokenDay{}, ByModel: []web.TokenModel{}, Sessions: []web.TokenSession{},
	}
	from := ""
	if days > 0 {
		from = now.AddDate(0, 0, 1-days).Format(time.DateOnly)
	}
	created := map[string]int64{}
	m.mu.Lock()
	for id, a := range m.agents {
		created[id] = a.CreatedAtMs
	}
	m.mu.Unlock()
	prices := m.d.prices.current()
	r.PricesAtMs = prices.AtMs
	unpriced := map[string]bool{}

	type modelKey struct{ adapter, model string }
	byDay := map[string]adapter.Tokens{}
	byModel := map[modelKey]adapter.Tokens{}
	dayCost := map[string]float64{}
	modelCost := map[modelKey]float64{}
	type session struct {
		web.TokenSession
		models map[string]int64
	}
	byAgent := map[string]*session{}

	l := &m.d.tokens
	l.mu.Lock()
	l.load()
	r.Counting = l.counting
	for _, s := range l.sessions {
		var sum adapter.Tokens
		var cost float64
		models := map[string]int64{}
		for day, ms := range s.Days {
			if day < from {
				continue
			}
			for model, t := range ms {
				sum.Add(t)
				models[model] += t.New()
				d, k := byDay[day], modelKey{s.Adapter, model}
				d.Add(t)
				byDay[day] = d
				mt := byModel[k]
				mt.Add(t)
				byModel[k] = mt
				rates, known := prices.Lookup(model)
				if !known {
					unpriced[model] = true
					continue
				}
				c := rates.Cost(t)
				r.Cost.Add(c)
				cost += c.Total()
				dayCost[day] += c.Total()
				modelCost[k] += c.Total()
			}
		}
		if len(models) == 0 || len(s.Agents) == 0 {
			continue
		}
		// Of the agents that ran it, the newest fleet still lists.
		id, listed := s.Agents[len(s.Agents)-1], false
		for _, a := range s.Agents {
			if at, ok := created[a]; ok && (!listed || at > created[id]) {
				id, listed = a, true
			}
		}
		// An agent has several sessions after /clear: they are one row.
		x := byAgent[id]
		if x == nil {
			x = &session{models: map[string]int64{}}
			x.Agent, x.Gone = id, !listed
			byAgent[id] = x
		}
		if x.Name == "" || s.LastMs > x.LastMs {
			x.Name, x.Title, x.Adapter, x.Path, x.LastMs = s.Name, s.Title, s.Adapter, s.Path, s.LastMs
		}
		x.Tokens.Add(sum)
		x.Cost += cost
		for model, n := range models {
			x.models[model] += n
		}
	}
	l.mu.Unlock()

	for day, t := range byDay {
		r.ByDay = append(r.ByDay, web.TokenDay{Day: day, Tokens: t, Cost: dayCost[day]})
	}
	slices.SortFunc(r.ByDay, func(a, b web.TokenDay) int { return strings.Compare(a.Day, b.Day) })
	for k, t := range byModel {
		r.ByModel = append(r.ByModel, web.TokenModel{Adapter: k.adapter, Model: k.model, Tokens: t, Cost: modelCost[k]})
	}
	slices.SortFunc(r.ByModel, func(a, b web.TokenModel) int {
		return cmp.Or(cmp.Compare(b.Tokens.New(), a.Tokens.New()), strings.Compare(a.Adapter+a.Model, b.Adapter+b.Model))
	})
	for _, x := range byAgent {
		most := int64(-1)
		for model, n := range x.models {
			if n > most || n == most && model < x.Model {
				x.Model, most = model, n
			}
		}
		r.Sessions = append(r.Sessions, x.TokenSession)
	}
	slices.SortFunc(r.Sessions, func(a, b web.TokenSession) int {
		return cmp.Or(cmp.Compare(b.Tokens.New(), a.Tokens.New()), strings.Compare(a.Agent, b.Agent))
	})
	r.Unpriced = slices.Sorted(maps.Keys(unpriced))
	r.SessionCount = len(r.Sessions)
	if len(r.Sessions) > maxTokenSessions {
		r.Sessions = r.Sessions[:maxTokenSessions]
	}
	return r
}
