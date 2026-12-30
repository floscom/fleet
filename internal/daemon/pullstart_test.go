package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/adapter"
	"fleet/internal/config"
)

// gitEnvT gives the test a git identity and a home of its own.
func gitEnvT(t *testing.T) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "gitconfig")
	os.WriteFile(cfg, []byte("[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return dir
}

// originT makes a remote with one commit on main, a clone of it at work,
// and one at seed to push from.
func originT(t *testing.T, dir, work string) (seed string) {
	t.Helper()
	origin := filepath.Join(dir, "origin.git")
	gitT(t, dir, "init", "-q", "--bare", origin)
	seed = filepath.Join(dir, "seed")
	gitT(t, dir, "clone", "-q", origin, seed)
	commitT(t, seed, "a.txt", "one\n")
	gitT(t, seed, "push", "-q", "origin", "main")
	gitT(t, dir, "clone", "-q", origin, work)
	return seed
}

func TestPullLine(t *testing.T) {
	dir := gitEnvT(t)
	work := filepath.Join(dir, "work")
	seed := originT(t, dir, work)
	d := &daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	m := &manager{d: d, agents: map[string]*agentRec{}, subs: map[*subscriber]struct{}{}}
	d.agents = m
	ctx := context.Background()
	line := func(dir, from string) string { return m.pullLine(ctx, agentRec{ID: "new"}, dir, from) }
	expect := func(what, got string, want ...string) {
		t.Helper()
		if len(want) == 0 && got != "" {
			t.Errorf("%s: %q, want none", what, got)
		}
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", what, got, w)
			}
		}
	}
	refetch := func(dirs ...string) { // as if the last fetch was long ago
		for _, d := range dirs {
			os.Remove(filepath.Join(gitDirOf(ctx, d), "FETCH_HEAD"))
		}
	}

	expect("up to date", line(work, ""))
	expect("no repository", line(dir, ""))

	// Someone else pushes: the start's own fetch finds out.
	commitT(t, seed, "b.txt", "two\n")
	gitT(t, seed, "push", "-q", "origin", "main")
	refetch(work)
	expect("behind", line(work, ""), pullMark, "the branch main here is 1 commit behind origin/main,", "`git pull --ff-only`")

	// A worktree just branched from main has no upstream of its own.
	wt := filepath.Join(dir, "wt")
	gitT(t, work, "worktree", "add", "-q", "-b", "fleet/x", wt, "HEAD")
	expect("worktree", line(wt, work), "fleet/x here is 1 commit behind origin/main", "`git pull --ff-only origin main`")
	expect("sandboxed", m.pullLine(ctx, agentRec{Sandbox: sandboxDocker}, wt, work), "`git merge --ff-only origin/main`")
	// Once it has commits of its own, main is not its to pull.
	commitT(t, wt, "x.txt", "x\n")
	expect("own work", line(wt, work))

	// Branched from a branch that tracks another one than the default.
	gitT(t, seed, "switch", "-qc", "dev")
	commitT(t, seed, "c.txt", "dev\n")
	gitT(t, seed, "push", "-q", "origin", "dev")
	gitT(t, work, "fetch", "-q")
	gitT(t, work, "switch", "-qc", "dev", "--track", "origin/dev")
	commitT(t, seed, "c.txt", "dev 2\n")
	commitT(t, seed, "c.txt", "dev 3\n")
	gitT(t, seed, "push", "-q", "origin", "dev")
	wtDev := filepath.Join(dir, "wt-dev")
	gitT(t, work, "worktree", "add", "-q", "-b", "fleet/y", wtDev, "HEAD")
	refetch(work, wtDev)
	expect("worktree of dev", line(wtDev, work), "2 commits behind origin/dev", "`git pull --ff-only origin dev`")

	// Diverged: git will refuse, and the agent says so.
	commitT(t, work, "d.txt", "mine\n")
	expect("diverged", line(work, ""), "2 commits behind origin/dev (and has 1 commit of its own)", "If git refuses, leave the checkout as it is")

	// Not under another agent's hands.
	m.agents["busy"] = &agentRec{ID: "busy", Name: "busy", State: stateWorking, Cwd: work}
	expect("shared checkout", line(work, ""))
	delete(m.agents, "busy")

	// The remote is gone: what was fetched before has to do.
	os.Rename(filepath.Join(dir, "origin.git"), filepath.Join(dir, "gone.git"))
	refetch(work)
	expect("offline", line(work, ""), "2 commits behind origin/dev")

	gitT(t, work, "switch", "-q", "--detach")
	expect("detached", line(work, ""))
}

func TestWithPull(t *testing.T) {
	const line = pullMark + "run it."
	for name, tt := range map[string]struct {
		line, prompt string
		can          bool
		want, instr  string
	}{
		"nothing to pull":  {"", "fix it", true, "fix it", "sys"},
		"with a prompt":    {line, "fix it", true, "fix it\n\n" + line, "sys"},
		"without one":      {line, "", true, line + " Then wait for my next message.", "sys"},
		"slash command":    {line, "/review 12", true, "/review 12", "sys\n\n" + line},
		"slash, no system": {line, "/review 12", false, "/review 12", "sys"},
	} {
		if p, i := withPull(tt.line, tt.prompt, "sys", tt.can); p != tt.want || i != tt.instr {
			t.Errorf("%s: %q, %q", name, p, i)
		}
	}
	if got := promptTitle(line + " Then wait for my next message."); got != "" {
		t.Errorf("title %q", got)
	}
	if got := promptTitle("Fix the login page\n\n" + line); got != "Fix the login page" {
		t.Errorf("title %q", got)
	}
}

// promptAdapter is testAdapter that takes a first prompt.
type promptAdapter struct{ testAdapter }

func (promptAdapter) ID() string { return "prompt" }
func (promptAdapter) Capabilities() adapter.Capabilities {
	return adapter.Capabilities{ActivityState: true, InitialPrompt: true}
}

func TestPullOnStart(t *testing.T) {
	dir := gitEnvT(t)
	e := newEnv(t)
	e.stop()
	e.adapters = []adapter.Adapter{promptAdapter{}}
	e.start()
	c := e.dialUnix()
	seed := originT(t, dir, filepath.Join(e.root, "app"))
	commitT(t, seed, "b.txt", "two\n")
	gitT(t, seed, "push", "-q", "origin", "main")

	out := t.TempDir()
	prompt := func(name string) string {
		t.Helper()
		file := filepath.Join(out, name)
		c.run(&fleetv1.RunAgentRequest{Adapter: "prompt", Name: name, Root: "code", Path: "app", Prompt: "fix it",
			ExtraArgs: []string{`printf %s "$TEST_PROMPT" >` + file + `.tmp; mv ` + file + `.tmp ` + file + `; sleep 60`}})
		var b []byte
		waitFor(t, "the prompt of "+name, func() bool {
			var err error
			b, err = os.ReadFile(file)
			return err == nil
		})
		return string(b)
	}
	set := func(on *bool) bool {
		t.Helper()
		return c.ok(&fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_Settings{Settings: &fleetv1.SettingsRequest{PullOnStart: on}}}).GetSettings().GetSettings().GetPullOnStart()
	}

	if !set(nil) {
		t.Fatal("off by default")
	}
	if got := prompt("one"); !strings.HasPrefix(got, "fix it\n\n"+pullMark) || !strings.Contains(got, "`git pull --ff-only origin main`") {
		t.Fatalf("prompt %q", got)
	}
	off := false
	if set(&off) || set(nil) {
		t.Fatal("still on")
	}
	if cfg, err := config.Load(); err != nil || cfg.PullOnStartOn() {
		t.Fatalf("config.toml: %v", err)
	}
	if got := prompt("two"); got != "fix it" {
		t.Fatalf("prompt with the setting off %q", got)
	}
}
