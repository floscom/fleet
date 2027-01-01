package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const pmsetG = `System-wide power settings:
 SleepDisabled		1
Currently in use:
 standby              1
 disksleep            10
 sleep                1 (sleep prevented by powerd)
 displaysleep         0
`

const pmsetCustom = `Battery Power:
 Sleep On Power Button 1
 displaysleep         2
 disksleep            10
 sleep                1
AC Power:
 displaysleep         10
 disksleep            10
 sleep                0
`

// fakeHeadless records the pmset commands a headless would run as root.
func fakeHeadless(t *testing.T, custom string) (*headless, *[]string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FLEET_HOME", dir)
	var ran []string
	return &headless{
		os:    "darwin",
		state: filepath.Join(dir, "headless.json"),
		read: func(_ context.Context, args ...string) ([]byte, error) {
			if slices.Equal(args, []string{"-g", "custom"}) {
				return []byte(custom), nil
			}
			return []byte(pmsetG), nil
		},
		set: func(_ context.Context, args ...string) error {
			ran = append(ran, strings.Join(args, " "))
			return nil
		},
	}, &ran
}

func TestHeadlessOnOff(t *testing.T) {
	h, ran := fakeHeadless(t, pmsetCustom)
	var out strings.Builder
	if err := h.on(t.Context(), &out, false); err != nil {
		t.Fatal(err)
	}
	if err := h.off(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if want := []string{"-a disablesleep 1", "-a disablesleep 0"}; !slices.Equal(*ran, want) {
		t.Fatalf("ran %q", *ran)
	}
	for _, want := range []string{"headless: on", "sleep 1 min, displaysleep never, disksleep 10 min"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
}

func TestHeadlessTimersArePutBack(t *testing.T) {
	h, ran := fakeHeadless(t, pmsetCustom)
	var out strings.Builder
	if err := h.on(t.Context(), &out, true); err != nil {
		t.Fatal(err)
	}
	// A second "on --timers" must not note the values the first one set.
	h.read = func(context.Context, ...string) ([]byte, error) {
		return []byte("AC Power:\n sleep 0\n"), nil
	}
	if err := h.on(t.Context(), &out, true); err != nil {
		t.Fatal(err)
	}
	*ran = nil
	if err := h.off(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-a disablesleep 0",
		"-b sleep 1 displaysleep 2 disksleep 10",
		"-c sleep 0 displaysleep 10 disksleep 10",
	}
	if !slices.Equal(*ran, want) {
		t.Fatalf("ran %q", *ran)
	}
	if _, err := os.Stat(h.state); !os.IsNotExist(err) {
		t.Fatalf("saved timers stayed: %v", err)
	}
}

func TestHeadlessKeepsTimersWhenRestoreFails(t *testing.T) {
	h, _ := fakeHeadless(t, pmsetCustom)
	var out strings.Builder
	if err := h.on(t.Context(), &out, true); err != nil {
		t.Fatal(err)
	}
	h.set = func(context.Context, ...string) error { return errors.New("no password") }
	if err := h.off(t.Context(), &out); err == nil {
		t.Fatal("off did not fail")
	}
	if _, err := os.Stat(h.state); err != nil {
		t.Fatal(err)
	}
}

func TestHeadlessTimersUnreadable(t *testing.T) {
	h, ran := fakeHeadless(t, "something else\n")
	var out strings.Builder
	if err := h.on(t.Context(), &out, true); err == nil {
		t.Fatal("set timers it cannot put back")
	}
	if len(*ran) != 0 {
		t.Fatalf("ran %q", *ran)
	}
}
