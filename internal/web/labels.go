package web

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

// The dashboard's own names and stars for the fleet's machines: a machine
// can be called something other than what it advertises, and starred ones
// come first in every list of machines. They are this daemon's, kept in
// machines.json, so every browser using this dashboard sees the same; the
// browsers get them as the "labels" message, viewers too.

// maxLabelName is the longest name a machine can be given, in runes.
const maxLabelName = 64

// maxLabels bounds the file: machines come and go on a network.
const maxLabels = 256

// MachineLabel is what the dashboard calls a machine and whether it is
// starred.
type MachineLabel struct {
	Name string `json:"name,omitempty"`
	Star bool   `json:"star,omitempty"`
}

// labelStore keeps the labels by server id in a JSON file.
type labelStore struct {
	path string
	mu   sync.Mutex
	m    map[string]MachineLabel
}

func openLabels(path string) (*labelStore, error) {
	st := &labelStore{path: path, m: map[string]MachineLabel{}}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &st.m); err != nil {
			return nil, err
		}
		if st.m == nil {
			st.m = map[string]MachineLabel{}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return st, nil
}

// all is a copy of the labels.
func (st *labelStore) all() map[string]MachineLabel {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make(map[string]MachineLabel, len(st.m))
	for k, v := range st.m {
		out[k] = v
	}
	return out
}

// set gives machine id label l; the zero label removes it.
func (st *labelStore) set(id string, l MachineLabel) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	old, had := st.m[id]
	if l == (MachineLabel{}) {
		delete(st.m, id)
	} else {
		if !had && len(st.m) >= maxLabels {
			return &Error{Status: http.StatusConflict, Msg: "too many machines have names or stars"}
		}
		st.m[id] = l
	}
	b, err := json.MarshalIndent(st.m, "", "  ")
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(st.path), 0o700); err == nil {
			err = writeFileAtomic(st.path, append(b, '\n'))
		}
	}
	if err != nil { // keep memory as the file is
		if had {
			st.m[id] = old
		} else {
			delete(st.m, id)
		}
	}
	return err
}

func labelsMsg(m map[string]MachineLabel) []byte { return encode("labels", "labels", m) }

// apiSetLabel (PUT /api/machines/{id}, {"name", "star"}) names or stars
// machine id (a server id); an empty name goes back to the machine's own.
func (s *Server) apiSetLabel(w http.ResponseWriter, r *http.Request) {
	if s.labels == nil {
		writeError(w, http.StatusNotFound, "machine names are off on this dashboard")
		return
	}
	id := r.PathValue("id")
	if id == "" || len(id) > 128 || strings.ContainsAny(id, "/\x00") {
		writeError(w, http.StatusBadRequest, "bad machine id")
		return
	}
	var req MachineLabel
	if !decode(w, r, &req) {
		return
	}
	req.Name = strings.Join(strings.Fields(req.Name), " ")
	if utf8.RuneCountInString(req.Name) > maxLabelName {
		writeError(w, http.StatusBadRequest, "the name is too long")
		return
	}
	if err := s.labels.set(id, req); err != nil {
		s.writeSourceError(w, err)
		return
	}
	all := s.labels.all()
	s.hub.setLabels(labelsMsg(all))
	writeJSON(w, http.StatusOK, map[string]any{"labels": all})
}

// setLabels keeps msg for new clients and sends it to the connected ones.
func (h *hub) setLabels(msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.labels = msg
	h.broadcastLocked(msg)
}
