package skills

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// Skills built into fleet (builtin/<name>/, e.g. fleet-handover: how agents
// hand work to each other with fleet msg). They describe this release of
// fleet, so they are not shared between machines like the skills in the
// shared folder: each daemon puts its own release's copy into
// Options.BuiltinDir when it opens the store, and links it into the agent
// CLIs' skills folders like a shared skill.
//
// They are on unless turned off on this machine (fleet skill rm <name>,
// kept in Options.BuiltinState; fleet skill add <name> turns one on
// again). A skill in the shared folder of the same name takes the
// built-in one's place: that is how a user changes one, by copying it into
// the shared folder.

//go:embed builtin
var builtinFS embed.FS

// Builtins lists the names of the skills built into fleet.
func Builtins() []string {
	des, err := builtinFS.ReadDir("builtin")
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && ValidName(de.Name()) {
			out = append(out, de.Name())
		}
	}
	return out
}

// IsBuiltin reports whether a skill called name is built into fleet.
func IsBuiltin(name string) bool { return slices.Contains(Builtins(), name) }

// builtinFiles returns the files of built-in skill name, by
// slash-separated path within it.
func builtinFiles(name string) (map[string][]byte, error) {
	root := path.Join("builtin", name)
	out := map[string][]byte{}
	err := fs.WalkDir(builtinFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := builtinFS.ReadFile(p)
		if err == nil {
			out[p[len(root)+1:]] = data
		}
		return err
	})
	return out, err
}

// putBuiltin makes dir/name hold the files of built-in skill name, unless
// it holds them already.
func putBuiltin(dir, name string) error {
	want, err := builtinFiles(name)
	if err != nil {
		return err
	}
	p := filepath.Join(dir, name)
	if sameFiles(p, want) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return install(p, func(tmp string) error {
		for rel, data := range want {
			f := filepath.Join(tmp, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(f, data, 0o644); err != nil {
				return err
			}
		}
		return nil
	})
}

// sameFiles reports whether the skill folder root holds exactly the files
// want.
func sameFiles(root string, want map[string][]byte) bool {
	files, err := walk(root)
	if err != nil || len(files) != len(want) {
		return false
	}
	for _, f := range files {
		data, ok := want[f.rel]
		if !ok || f.size != int64(len(data)) {
			return false
		}
		got, err := os.ReadFile(f.abs)
		if err != nil || !bytes.Equal(got, data) {
			return false
		}
	}
	return true
}

// putBuiltins writes this release's built-in skills into dir and deletes
// the folders of ones it no longer has.
func (s *Store) putBuiltins() {
	dir := s.opts.BuiltinDir
	names := Builtins()
	for _, name := range names {
		if err := putBuiltin(dir, name); err != nil {
			s.opts.Log.Warn("skills: writing a built-in skill failed", "skill", name, "dir", dir, "err", err)
		}
	}
	des, _ := os.ReadDir(dir)
	for _, de := range des {
		if ValidName(de.Name()) && !slices.Contains(names, de.Name()) {
			remove(filepath.Join(dir, de.Name()))
		}
	}
}

// builtinsLocked lists the built-in skills to link: those on here, but
// not those a skill in the shared folder (shared) takes the place of. One
// whose folder went missing is written again.
func (s *Store) builtinsLocked(shared []string) []string {
	if s.opts.BuiltinDir == "" {
		return nil
	}
	off := builtinOff(s.opts.BuiltinState)
	var out []string
	for _, name := range Builtins() {
		if off[name] || slices.Contains(shared, name) {
			continue
		}
		if _, err := os.Stat(filepath.Join(s.opts.BuiltinDir, name, skillFile)); err != nil {
			if err := putBuiltin(s.opts.BuiltinDir, name); err != nil {
				s.opts.Log.Warn("skills: writing a built-in skill failed", "skill", name, "err", err)
				continue
			}
		}
		out = append(out, name)
	}
	return out
}

// builtinState is the file that says which built-in skills are off here.
type builtinState struct {
	Off []string `json:"off,omitempty"`
}

// builtinOff reads the built-in skills turned off here from the state
// file path.
func builtinOff(path string) map[string]bool {
	off := map[string]bool{}
	b, err := os.ReadFile(path)
	if err != nil {
		return off
	}
	var st builtinState
	if json.Unmarshal(b, &st) == nil {
		for _, n := range st.Off {
			off[n] = true
		}
	}
	return off
}

// BuiltinOn reports whether built-in skill name is on here, by the state
// file path.
func BuiltinOn(path, name string) bool { return IsBuiltin(name) && !builtinOff(path)[name] }

// SetBuiltin turns built-in skill name on or off on this machine, in the
// state file path, and reports whether that changed anything. The daemon
// links or unlinks it at its next scan.
func SetBuiltin(path, name string, on bool) (changed bool, err error) {
	if !IsBuiltin(name) {
		return false, errors.New("no skill called " + name + " is built into fleet")
	}
	off := builtinOff(path)
	if off[name] == !on {
		return false, nil
	}
	if on {
		delete(off, name)
	} else {
		off[name] = true
	}
	var st builtinState
	for n := range off {
		st.Off = append(st.Off, n)
	}
	slices.Sort(st.Off)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	return true, writeFileAtomic(path, append(b, '\n'))
}

// BuiltinInfo is how a built-in skill stands on this machine, for fleet
// skill ls.
type BuiltinInfo struct {
	Name string
	// Off: turned off here. Replaced: a skill in the shared folder of the
	// same name is linked in its place.
	Off, Replaced bool
	// Links and Conflicts are as in Info, for an active one only.
	Links, Conflicts []string
}

// BuiltinStatus reports the built-in skills: dir is the folder the
// daemon writes them to, state the file of those turned off, shared the
// shared folder and dirs the agent CLIs' skills folders.
func BuiltinStatus(dir, state, shared string, dirs []string) []BuiltinInfo {
	off := builtinOff(state)
	var out []BuiltinInfo
	for _, name := range Builtins() {
		in := BuiltinInfo{Name: name, Off: off[name]}
		if _, err := os.Lstat(filepath.Join(shared, name)); err == nil {
			in.Replaced = true
		}
		if !in.Off && !in.Replaced {
			for _, d := range dirs {
				if ok, fixable := linkState(dir, d, name); ok {
					in.Links = append(in.Links, d)
				} else if !fixable {
					in.Conflicts = append(in.Conflicts, d)
				}
			}
		}
		out = append(out, in)
	}
	return out
}
