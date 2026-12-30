package daemon

// Starting on the newest commits (pull_on_start in config.toml): before an
// agent starts, the daemon fetches, and if the branch it starts on lacks
// commits its remote has, the first prompt asks the agent to pull them
// before anything else. The agent does it, not the daemon: it sees what
// git says, and the user sees it in the chat.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	// startFetchTimeout bounds the fetch a start waits for. Without an
	// answer by then, what was fetched last has to do.
	startFetchTimeout = 8 * time.Second
	// startFetchFresh is how long a fetch is good for: several agents
	// started at once need one.
	startFetchFresh = 20 * time.Second
	// pullMark starts the line pullLine makes.
	pullMark = "Newest commits first: "
)

// pullLine asks agent a, about to start in checkout dir, to pull; "" when
// there is nothing to pull, or no telling. from is the checkout a new
// worktree was branched from, "" for none.
func (m *manager) pullLine(ctx context.Context, a agentRec, dir, from string) string {
	st, err := readGit(ctx, dir)
	if err != nil || st.Remote == "" || st.Branch == "" || st.Operation != "" || st.Conflicts > 0 {
		return ""
	}
	if other := m.workingIn(a.ID, st.Dir); other != "" {
		return "" // a pull would change the files under its hands
	}
	if time.Since(time.UnixMilli(st.FetchedAtMs)) > startFetchFresh {
		if _, err := runGit(ctx, st.Dir, startFetchTimeout, "fetch", "--quiet", st.Remote); err != nil {
			m.d.log.Info("no fetch before the start", "agent", a.ID, "err", err)
		}
	}
	ref := pullRef(ctx, st, from)
	if ref == "" {
		return ""
	}
	ahead, behind := aheadBehind(ctx, st.Dir, ref)
	if behind == 0 || ref == st.Base && ahead > 0 {
		// Up to date, or a branch with work of its own: bringing the
		// default branch into that is a merge, not a pull.
		return ""
	}
	cmd := "git pull --ff-only"
	switch {
	case a.Sandbox == sandboxDocker:
		cmd = "git merge --ff-only " + ref // fetched just now; the container may have no access
	case ref != st.Upstream:
		cmd += " " + st.Remote + " " + strings.TrimPrefix(ref, st.Remote+"/")
	}
	has := ""
	if ahead > 0 {
		has = fmt.Sprintf(" (and has %s of its own)", commits(ahead))
	}
	return fmt.Sprintf("%sthe branch %s here is %s behind %s%s, so run `%s` before anything else. If git refuses, leave the checkout as it is and tell me why.",
		pullMark, st.Branch, commits(behind), ref, has, cmd)
}

// pullRef is the remote branch the checkout st takes its commits from: the
// upstream of its branch, else that of the branch checked out in from if
// the two are at the same commit (st was just branched from it), else the
// remote's default branch.
func pullRef(ctx context.Context, st *fleetv1.GitStatus, from string) string {
	remote := func(ref string) bool { return strings.HasPrefix(ref, st.Remote+"/") }
	if remote(st.Upstream) {
		return st.Upstream
	}
	if from != "" {
		up, err := runGit(ctx, from, gitReadTimeout, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
		if err == nil && remote(up) && commitAt(ctx, from) == commitAt(ctx, st.Dir) {
			return up
		}
	}
	return st.Base
}

// commitAt is the commit checked out in dir, "" if unknown.
func commitAt(ctx context.Context, dir string) string {
	c, err := runGit(ctx, dir, gitReadTimeout, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return ""
	}
	return c
}

// aheadBehind counts the commits HEAD in dir has and ref lacks, and the
// other way round; 0 if it cannot tell.
func aheadBehind(ctx context.Context, dir, ref string) (ahead, behind int) {
	out, err := runGit(ctx, dir, gitReadTimeout, "rev-list", "--left-right", "--count", "HEAD..."+ref)
	if f := strings.Fields(out); err == nil && len(f) == 2 {
		ahead, _ = strconv.Atoi(f[0])
		behind, _ = strconv.Atoi(f[1])
	}
	return ahead, behind
}

func commits(n int) string {
	if n == 1 {
		return "1 commit"
	}
	return strconv.Itoa(n) + " commits"
}

// withPull adds pullLine's line to the first prompt, or, when that is a
// slash command (whose arguments it would become), to the system prompt if
// the adapter takes one.
func withPull(line, prompt, instructions string, canInstruct bool) (string, string) {
	switch {
	case line == "":
	case strings.TrimSpace(prompt) == "":
		prompt = line + " Then wait for my next message."
	case !strings.HasPrefix(strings.TrimSpace(prompt), "/"):
		prompt += "\n\n" + line
	case canInstruct:
		instructions = strings.TrimSpace(instructions + "\n\n" + line)
	}
	return prompt, instructions
}

// settings are the settings clients can change (fleetv1.SettingsRequest).
func (d *daemon) settings() *fleetv1.Settings {
	return &fleetv1.Settings{PullOnStart: d.config().PullOnStartOn()}
}

// editSettings changes the settings req names and returns them all.
func (d *daemon) editSettings(req *fleetv1.SettingsRequest) (*fleetv1.Settings, error) {
	if req.PullOnStart != nil {
		on := req.GetPullOnStart()
		d.cfgMu.Lock()
		old := d.cfg.PullOnStart
		d.cfg.PullOnStart = &on
		if err := d.cfg.Save(); err != nil {
			d.cfg.PullOnStart = old
			d.cfgMu.Unlock()
			return nil, fmt.Errorf("save config: %w", err)
		}
		d.cfgMu.Unlock()
		d.log.Info("setting changed", "pull_on_start", on)
	}
	return d.settings(), nil
}
