package skills

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// newBuiltinMachine is newMachine with the built-in skills on.
func newBuiltinMachine(t *testing.T) *machine {
	t.Helper()
	root := t.TempDir()
	m := &machine{root: root, cli: []string{filepath.Join(root, "claude", "skills"), filepath.Join(root, "agents", "skills")}}
	s, err := Open(Options{
		Dir: filepath.Join(root, "fleet", "skills"), State: filepath.Join(root, "fleet", "skills.json"),
		ID: "a", Name: "host-a", LinkDirs: func(context.Context) []string { return m.cli },
		BuiltinDir: filepath.Join(root, "fleet", "builtin-skills"), BuiltinState: filepath.Join(root, "fleet", "builtin-skills.json"),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Store = s
	return m
}

// handoverStatus is fleet-handover's line of BuiltinStatus for m.
func handoverStatus(t *testing.T, m *machine) BuiltinInfo {
	t.Helper()
	for _, b := range BuiltinStatus(m.opts.BuiltinDir, m.opts.BuiltinState, m.Dir(), m.cli) {
		if b.Name == "fleet-handover" {
			return b
		}
	}
	t.Fatal("fleet-handover not in BuiltinStatus")
	return BuiltinInfo{}
}

// linkedTo says where dir/name leads, "" if nowhere.
func linkedTo(dir, name string) string {
	to, err := os.Readlink(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return to
}

func TestBuiltinHandoverSkill(t *testing.T) {
	if !IsBuiltin("fleet-handover") {
		t.Fatalf("fleet-handover is not built in: %v", Builtins())
	}
	files, err := builtinFiles("fleet-handover")
	if err != nil {
		t.Fatal(err)
	}
	md := string(files["SKILL.md"])
	if !strings.HasPrefix(md, "---\nname: fleet-handover\ndescription: ") {
		t.Fatalf("SKILL.md front matter: %.80q", md)
	}
}

func TestBuiltinsAreWrittenAndLinked(t *testing.T) {
	m := newBuiltinMachine(t)
	bdir := m.opts.BuiltinDir
	want, _ := builtinFiles("fleet-handover")
	if !sameFiles(filepath.Join(bdir, "fleet-handover"), want) {
		t.Fatal("not written on open")
	}
	m.Scan(context.Background())
	for _, d := range m.cli {
		if to := linkedTo(d, "fleet-handover"); to != filepath.Join(bdir, "fleet-handover") {
			t.Fatalf("%s: linked to %q", d, to)
		}
	}
	// Not part of what is shared with other machines.
	if len(m.Manifest()) != 0 {
		t.Fatalf("in the manifest: %+v", m.Manifest())
	}

	// A copy changed by hand is put back at the next open; a release's
	// leftover that is no longer built in goes, and its links with it.
	writeFile(t, filepath.Join(bdir, "fleet-handover", "SKILL.md"), "# changed", 0o644)
	writeFile(t, filepath.Join(bdir, "old-builtin", "SKILL.md"), "# old", 0o644)
	os.Symlink(filepath.Join(bdir, "old-builtin"), filepath.Join(m.cli[0], "old-builtin"))
	m2 := newMachineOn(t, m)
	if !sameFiles(filepath.Join(bdir, "fleet-handover"), want) {
		t.Fatal("the changed copy stayed")
	}
	if _, err := os.Stat(filepath.Join(bdir, "old-builtin")); !os.IsNotExist(err) {
		t.Fatal("the old built-in stayed")
	}
	m2.Scan(context.Background())
	if _, err := os.Lstat(filepath.Join(m.cli[0], "old-builtin")); !os.IsNotExist(err) {
		t.Fatal("the old built-in's link stayed")
	}

	// A folder deleted meanwhile comes back at the next scan.
	os.RemoveAll(filepath.Join(bdir, "fleet-handover"))
	m2.Scan(context.Background())
	if !sameFiles(filepath.Join(bdir, "fleet-handover"), want) {
		t.Fatal("not written again")
	}
}

// newMachineOn opens m's folders again, as a daemon restart does.
func newMachineOn(t *testing.T, m *machine) *machine {
	t.Helper()
	s, err := Open(m.opts)
	if err != nil {
		t.Fatal(err)
	}
	return &machine{Store: s, root: m.root, cli: m.cli}
}

func TestBuiltinOffAndOn(t *testing.T) {
	m := newBuiltinMachine(t)
	state := m.opts.BuiltinState
	m.Scan(context.Background())

	if changed, err := SetBuiltin(state, "fleet-handover", false); err != nil || !changed {
		t.Fatalf("off: %v %v", changed, err)
	}
	if changed, _ := SetBuiltin(state, "fleet-handover", false); changed {
		t.Fatal("off twice changed something")
	}
	if BuiltinOn(state, "fleet-handover") {
		t.Fatal("still on")
	}
	m.Scan(context.Background())
	for _, d := range m.cli {
		if _, err := os.Lstat(filepath.Join(d, "fleet-handover")); !os.IsNotExist(err) {
			t.Fatalf("%s: still linked", d)
		}
	}
	if st := handoverStatus(t, m); !st.Off || len(st.Links) != 0 {
		t.Fatalf("status: %+v", st)
	}

	if changed, err := SetBuiltin(state, "fleet-handover", true); err != nil || !changed {
		t.Fatalf("on: %v %v", changed, err)
	}
	m.Scan(context.Background())
	if st := handoverStatus(t, m); st.Off || len(st.Links) != 2 {
		t.Fatalf("status: %+v", st)
	}

	if _, err := SetBuiltin(state, "nope", false); err == nil {
		t.Fatal("turned off a skill that is not built in")
	}
}

func TestSharedSkillTakesTheBuiltinsPlace(t *testing.T) {
	m := newBuiltinMachine(t)
	m.Scan(context.Background())

	shared := filepath.Join(m.Dir(), "fleet-handover")
	writeFile(t, filepath.Join(shared, "SKILL.md"), "# mine", 0o644)
	m.settle(t)
	for _, d := range m.cli {
		if to := linkedTo(d, "fleet-handover"); to != shared {
			t.Fatalf("%s: linked to %q", d, to)
		}
	}
	if st := handoverStatus(t, m); !st.Replaced || len(st.Conflicts) != 0 {
		t.Fatalf("status: %+v", st)
	}

	// Deleted: the built-in one is back.
	if err := Remove(m.Dir(), "fleet-handover"); err != nil {
		t.Fatal(err)
	}
	m.Scan(context.Background())
	for _, d := range m.cli {
		if to := linkedTo(d, "fleet-handover"); to != filepath.Join(m.opts.BuiltinDir, "fleet-handover") {
			t.Fatalf("%s: linked to %q", d, to)
		}
	}

	// Shared as a copy of the built-in one, to change it: the copy is
	// linked in its place.
	name, how, err := Add(m.Dir(), filepath.Join(m.opts.BuiltinDir, "fleet-handover"), m.cli, false)
	if err != nil || name != "fleet-handover" || how != Copied {
		t.Fatalf("add = %s %s %v", name, how, err)
	}
	m.Scan(context.Background())
	for _, d := range m.cli {
		if to := linkedTo(d, "fleet-handover"); to != shared {
			t.Fatalf("%s: linked to %q", d, to)
		}
	}
}

func TestBuiltinLeavesTheUsersOwnSkill(t *testing.T) {
	m := newBuiltinMachine(t)
	own := filepath.Join(m.cli[0], "fleet-handover")
	writeFile(t, filepath.Join(own, "SKILL.md"), "# my own", 0o644)
	m.Scan(context.Background())
	if b, _ := os.ReadFile(filepath.Join(own, "SKILL.md")); string(b) != "# my own" {
		t.Fatal("the user's own skill was replaced")
	}
	if to := linkedTo(m.cli[1], "fleet-handover"); to == "" {
		t.Fatal("not linked where nothing was in the way")
	}
	if st := handoverStatus(t, m); !slices.Equal(st.Conflicts, m.cli[:1]) || !slices.Equal(st.Links, m.cli[1:]) {
		t.Fatalf("status: %+v", st)
	}
}
