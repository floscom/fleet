package main

// fleet headless: keeping a Mac awake for good, lid closed or not, so it
// can serve as a machine nobody sits at. Unlike stay_awake (the daemon's
// caffeinate while agents work), this is macOS's own power setting: it
// needs root, survives reboots and stays until turned off.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"fleet/internal/config"
)

const pmsetPath = "/usr/bin/pmset"

// headlessTimers are the pmset idle timers --timers sets to never.
var headlessTimers = []string{"sleep", "displaysleep", "disksleep"}

// powerSources maps the headings of "pmset -g custom" to the flag that
// sets a value for that power source only.
var powerSources = map[string]string{"Battery Power:": "-b", "AC Power:": "-c", "UPS Power:": "-u"}

// headlessSaved is what --timers replaced, kept for "headless off":
// power source flag, then timer, then minutes.
type headlessSaved map[string]map[string]int

// headless runs pmset. The fields are stubbed in tests.
type headless struct {
	os string
	// state is the file that keeps the replaced timers.
	state string
	// read returns the output of a pmset command that needs no root.
	read func(ctx context.Context, args ...string) ([]byte, error)
	// set runs a pmset command as root.
	set func(ctx context.Context, args ...string) error
}

func newHeadless(cmd *cobra.Command) *headless {
	return &headless{
		os:    runtime.GOOS,
		state: config.Path("headless.json"),
		read: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, pmsetPath, args...).Output()
		},
		set: func(ctx context.Context, args ...string) error {
			return sudoPmset(ctx, cmd, args)
		},
	}
}

// sudoPmset runs pmset as root. Without a terminal to ask for the password
// on, as in an agent's shell, sudo must not wait for one.
func sudoPmset(ctx context.Context, cmd *cobra.Command, args []string) error {
	argv := append([]string{pmsetPath}, args...)
	tty := false
	if f, ok := cmd.InOrStdin().(*os.File); ok {
		tty = term.IsTerminal(int(f.Fd()))
	}
	if os.Geteuid() != 0 {
		pre := []string{"sudo"}
		if !tty {
			pre = append(pre, "-n")
		}
		argv = append(pre, argv...)
	}
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Stdin, c.Stdout, c.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	if err := c.Run(); err != nil {
		if !tty && os.Geteuid() != 0 {
			return fmt.Errorf("sudo needs a password and there is no terminal to ask on: run this command in a terminal on this Mac (%w)", err)
		}
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return nil
}

func newHeadlessCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "headless",
		Short: "Keep a Mac awake for good, lid closed or not (pmset, needs sudo)",
		Long: `headless turns macOS's sleep off altogether, for a Mac that runs agents
around the clock or that nobody sits at. "on" runs
"sudo pmset -a disablesleep 1": the Mac then stays awake with the lid
closed and on battery too, also after a reboot, until "headless off".
On its own, headless shows what is set.

This is more than stay_awake, which only holds the Mac awake while agents
have work and does not keep a closed laptop awake on battery. A closed
Mac that stays awake gets warm and drains its battery: keep it on power
and where it can cool.

The daemon of "fleet service install" starts at login, so after a reboot
log in once, or turn on automatic login.

macOS only, and for this machine: sudo asks for the password here.`,
		Example: `  fleet headless              # what is set
  fleet headless on           # never sleep
  fleet headless on --timers  # and never turn the display or disks off
  fleet headless off          # sleep again`,
		Args: cobra.NoArgs,
		RunE: headlessRun(func(ctx context.Context, h *headless, w io.Writer) error { return h.status(ctx, w) }),
	}
	var timers bool
	on := &cobra.Command{
		Use:   "on",
		Short: "Turn sleep off (sudo pmset -a disablesleep 1)",
		Long: `on runs "sudo pmset -a disablesleep 1". With --timers it also runs
"sudo pmset -a sleep 0 displaysleep 0 disksleep 0", after noting the
values it replaces in ~/.fleet/headless.json, which "headless off" puts
back for each power source.`,
		Args: cobra.NoArgs,
		RunE: headlessRun(func(ctx context.Context, h *headless, w io.Writer) error { return h.on(ctx, w, timers) }),
	}
	on.Flags().BoolVar(&timers, "timers", false, "also set the system, display and disk sleep timers to never")
	off := &cobra.Command{
		Use:   "off",
		Short: "Let the Mac sleep again (sudo pmset -a disablesleep 0)",
		Args:  cobra.NoArgs,
		RunE:  headlessRun(func(ctx context.Context, h *headless, w io.Writer) error { return h.off(ctx, w) }),
	}
	cmd.AddCommand(on, off, &cobra.Command{
		Use:   "status",
		Short: "Show whether the Mac may sleep",
		Args:  cobra.NoArgs,
		RunE:  cmd.RunE,
	})
	return cmd
}

func headlessRun(fn func(ctx context.Context, h *headless, w io.Writer) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		if err := requireLocal("headless"); err != nil {
			return err
		}
		h := newHeadless(cmd)
		if h.os != "darwin" {
			return errors.New("headless is for Macs: it sets macOS's power settings with pmset")
		}
		return fn(cmd.Context(), h, cmd.OutOrStdout())
	}
}

func (h *headless) on(ctx context.Context, w io.Writer, timers bool) error {
	if timers {
		if err := h.saveTimers(ctx); err != nil {
			return err
		}
	}
	if err := h.set(ctx, "-a", "disablesleep", "1"); err != nil {
		return err
	}
	if timers {
		args := []string{"-a"}
		for _, t := range headlessTimers {
			args = append(args, t, "0")
		}
		if err := h.set(ctx, args...); err != nil {
			return err
		}
	}
	if err := h.status(ctx, w); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w, `A closed Mac stays awake too: keep it on power and where it can cool. "fleet headless off" reverts this.`)
	return err
}

func (h *headless) off(ctx context.Context, w io.Writer) error {
	saved, err := h.savedTimers()
	if err != nil {
		return err
	}
	if err := h.set(ctx, "-a", "disablesleep", "0"); err != nil {
		return err
	}
	for _, src := range []string{"-b", "-c", "-u"} {
		args := []string{src}
		for _, t := range headlessTimers {
			if v, ok := saved[src][t]; ok {
				args = append(args, t, strconv.Itoa(v))
			}
		}
		if len(args) == 1 {
			continue
		}
		if err := h.set(ctx, args...); err != nil {
			return err
		}
	}
	if saved != nil {
		if err := os.Remove(h.state); err != nil {
			return err
		}
	}
	return h.status(ctx, w)
}

func (h *headless) status(ctx context.Context, w io.Writer) error {
	out, err := h.read(ctx, "-g")
	if err != nil {
		return fmt.Errorf("pmset -g: %w", err)
	}
	vals := pmsetValues(string(out))
	// pmset leaves SleepDisabled out on a Mac that never had it set.
	if vals["SleepDisabled"] == 1 {
		fmt.Fprintln(w, "headless: on (sleep is disabled)")
	} else {
		fmt.Fprintln(w, "headless: off (the Mac may sleep)")
	}
	var timers []string
	for _, t := range headlessTimers {
		v, ok := vals[t]
		if !ok {
			continue
		}
		if v == 0 {
			timers = append(timers, t+" never")
		} else {
			timers = append(timers, fmt.Sprintf("%s %d min", t, v))
		}
	}
	if len(timers) > 0 {
		fmt.Fprintln(w, "timers:  ", strings.Join(timers, ", "))
	}
	return nil
}

// saveTimers notes the idle timers of each power source, unless an earlier
// "on --timers" did: by now those would read as never.
func (h *headless) saveTimers(ctx context.Context) error {
	if saved, err := h.savedTimers(); err != nil || saved != nil {
		return err
	}
	out, err := h.read(ctx, "-g", "custom")
	if err != nil {
		return fmt.Errorf("pmset -g custom: %w", err)
	}
	saved := pmsetSources(string(out))
	if len(saved) == 0 {
		return errors.New(`cannot read the current sleep timers ("pmset -g custom"), so they could not be put back: use "fleet headless on" without --timers`)
	}
	b, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(config.Path(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(h.state, append(b, '\n'), 0o644)
}

// savedTimers reads what "on --timers" noted, nil if it did not.
func (h *headless) savedTimers() (headlessSaved, error) {
	b, err := os.ReadFile(h.state)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s headlessSaved
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", h.state, err)
	}
	return s, nil
}

// pmsetValues reads the "name value" lines of pmset's output. What follows
// the value, as in "sleep 1 (sleep prevented by powerd)", is left out.
func pmsetValues(out string) map[string]int {
	vals := map[string]int{}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if v, err := strconv.Atoi(f[1]); err == nil {
			vals[f[0]] = v
		}
	}
	return vals
}

// pmsetSources reads the idle timers of each power source from
// "pmset -g custom".
func pmsetSources(out string) headlessSaved {
	saved := headlessSaved{}
	src := ""
	for line := range strings.Lines(out) {
		if flag, ok := powerSources[strings.TrimSpace(line)]; ok {
			src = flag
			continue
		}
		for name, v := range pmsetValues(line) {
			if src == "" || !slices.Contains(headlessTimers, name) {
				continue
			}
			if saved[src] == nil {
				saved[src] = map[string]int{}
			}
			saved[src][name] = v
		}
	}
	return saved
}
