package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// The dashboard's folder groups: folders of any machine of the fleet put
// under one name and a color, so the sidebar shows the sessions working in
// them together, the groups first and in the order given here. They are
// this daemon's, kept in groups.json, so every browser using this
// dashboard sees the same; the browsers get them as the "groups" message,
// viewers too (as the machine names of labels.go).

const (
	// maxGroups, maxGroupFolders and maxGroupPath bound the file.
	maxGroups       = 64
	maxGroupFolders = 64
	maxGroupPath    = 4096
	// maxGroupName is the longest name a group can have, in runes.
	maxGroupName = 48
	// maxGroupsBody bounds a PUT /api/groups body.
	maxGroupsBody = 1 << 20
)

// groupColors are the colors a group can have; "" is none. The
// dashboard's stylesheet draws them.
var groupColors = []string{"red", "orange", "yellow", "green", "cyan", "blue", "purple", "pink"}

// groupID is what an id a browser gives a group may look like.
var groupID = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// FolderGroup is a named, colored set of folders.
type FolderGroup struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Color   string        `json:"color,omitempty"`
	Folders []GroupFolder `json:"folders"`
}

// GroupFolder is a folder, and the folders in it, on machine Machine (a
// server id).
type GroupFolder struct {
	Machine string `json:"machine"`
	Path    string `json:"path"`
}

// groupStore keeps the groups, in their order, in a JSON file.
type groupStore struct {
	path string
	mu   sync.Mutex
	list []FolderGroup
}

func openGroups(path string) (*groupStore, error) {
	st := &groupStore{path: path, list: []FolderGroup{}}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &st.list); err != nil {
			return nil, err
		}
		if st.list == nil {
			st.list = []FolderGroup{}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return st, nil
}

// all is a copy of the groups.
func (st *groupStore) all() []FolderGroup {
	st.mu.Lock()
	defer st.mu.Unlock()
	return copyGroups(st.list)
}

func copyGroups(in []FolderGroup) []FolderGroup {
	out := make([]FolderGroup, len(in))
	for i, g := range in {
		g.Folders = slices.Clone(g.Folders)
		out[i] = g
	}
	return out
}

// set replaces the groups with list, which cleanGroups made.
func (st *groupStore) set(list []FolderGroup) error {
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(st.path, append(b, '\n')); err != nil {
		return err
	}
	st.list = copyGroups(list)
	return nil
}

// cleanGroups checks the groups a browser sent and tidies them: names
// with single spaces, ids for new groups, and each folder in one group
// only (the first that has it).
func cleanGroups(in []FolderGroup) ([]FolderGroup, error) {
	bad := func(msg string) error { return &Error{Status: http.StatusBadRequest, Msg: msg} }
	if len(in) > maxGroups {
		return nil, bad("too many groups")
	}
	out := make([]FolderGroup, 0, len(in))
	ids := map[string]bool{}
	type key struct{ machine, path string }
	placed := map[key]bool{}
	for _, g := range in {
		g.Name = strings.Join(strings.Fields(g.Name), " ")
		switch {
		case g.Name == "":
			return nil, bad("a group needs a name")
		case utf8.RuneCountInString(g.Name) > maxGroupName:
			return nil, bad("the name of a group is too long")
		case g.Color != "" && !slices.Contains(groupColors, g.Color):
			return nil, bad("unknown color " + g.Color)
		case len(g.Folders) > maxGroupFolders:
			return nil, bad("too many folders in " + g.Name)
		}
		if g.ID == "" {
			g.ID = newGroupID()
		} else if !groupID.MatchString(g.ID) {
			return nil, bad("bad group id")
		}
		if ids[g.ID] {
			return nil, bad("two groups have the same id")
		}
		ids[g.ID] = true
		folders := make([]GroupFolder, 0, len(g.Folders))
		for _, f := range g.Folders {
			f.Path = strings.TrimSpace(f.Path)
			if len(f.Path) > 1 {
				f.Path = strings.TrimRight(f.Path, "/")
			}
			switch {
			case f.Machine == "" || len(f.Machine) > 128 || strings.ContainsAny(f.Machine, "/\x00"):
				return nil, bad("bad machine id")
			case !strings.HasPrefix(f.Path, "/") || len(f.Path) > maxGroupPath || strings.ContainsRune(f.Path, 0):
				return nil, bad("bad folder " + f.Path)
			}
			k := key{f.Machine, f.Path}
			if placed[k] {
				continue
			}
			placed[k] = true
			folders = append(folders, f)
		}
		g.Folders = folders
		out = append(out, g)
	}
	return out, nil
}

func newGroupID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func groupsMsg(list []FolderGroup) []byte { return encode("groups", "groups", list) }

// apiSetGroups (PUT /api/groups, {"groups": [...]}) replaces the folder
// groups with the ones sent, in their order.
func (s *Server) apiSetGroups(w http.ResponseWriter, r *http.Request) {
	if s.groups == nil {
		writeError(w, http.StatusNotFound, "folder groups are off on this dashboard")
		return
	}
	var req struct {
		Groups []FolderGroup `json:"groups"`
	}
	if !decodeMax(w, r, &req, maxGroupsBody) {
		return
	}
	list, err := cleanGroups(req.Groups)
	if err == nil {
		err = s.groups.set(list)
	}
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	s.hub.setGroups(groupsMsg(list))
	writeJSON(w, http.StatusOK, map[string]any{"groups": list})
}

// setGroups keeps msg for new clients and sends it to the connected ones.
func (h *hub) setGroups(msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.groups = msg
	h.broadcastLocked(msg)
}
