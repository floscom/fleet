package web

// The images of a session, for its Media tab:
//
//	GET /api/agents/{id}/media   the images of its conversation (see serveMedia)

import (
	"errors"
	"io/fs"
	"net/http"
	"strconv"

	"fleet/internal/transcript"
)

// mediaScan bounds the transcript bytes one media request reads; a longer
// transcript is read over several requests (mediaReply.More).
const mediaScan = 64 << 20

// Media is an image of a conversation: read it with GET .../image
// (file, line, n).
type Media struct {
	transcript.Image
	// TimeMs is when it was sent or returned, ms since the epoch; 0 if unknown.
	TimeMs int64 `json:"ts,omitempty"`
	// From is who brought it in: "user" (sent with a message) or "tool"
	// (returned by a tool call: a file read, a screenshot).
	From string `json:"from"`
	// Tool and Text are the call that returned it, its name and one-line
	// summary (e.g. the path read); empty if unknown.
	Tool string `json:"tool,omitempty"`
	Text string `json:"text,omitempty"`
}

// mediaReply is the answer of GET /api/agents/{id}/media.
type mediaReply struct {
	// File names the transcript the offsets are in, "" while there is none.
	File  string  `json:"file"`
	Media []Media `json:"media"`
	// End is the offset after what was read: pass it as "after" for newer
	// images.
	End int64 `json:"end"`
	// Reset means Media replace what the page holds: the first read, or
	// the transcript changed.
	Reset bool `json:"reset"`
	// More means the transcript was not read to its end: ask again right away.
	More bool `json:"more"`
}

// apiMedia serves the images of an agent's conversation.
func (s *Server) apiMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.serveMedia(w, r, func() (Chat, error) { return s.opts.Source.Chat(id) })
}

// serveMedia lists the images in the transcript find returns, oldest
// first: from its start, or with file=F&after=N those after offset N of
// file F. A file that is not the agent's transcript (anymore) is read
// from its start, with Reset.
func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request, find func() (Chat, error)) {
	q := r.URL.Query()
	c, err := find()
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	reply := mediaReply{File: fileKey(c.Path), Media: []Media{}}
	if c.Path == "" || c.Image == nil {
		reply.Reset = q.Get("file") != ""
		writeJSON(w, http.StatusOK, reply)
		return
	}
	from, err := strconv.ParseInt(q.Get("after"), 10, 64)
	if err != nil || from < 0 || q.Get("file") != reply.File {
		from, reply.Reset = 0, true
	}
	ix := s.index.of(c.Path)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	err = ix.read(c, mediaScan)
	if errors.Is(err, fs.ErrNotExist) {
		replyValue(w, r, mediaReply{Media: []Media{}, Reset: q.Get("file") != ""})
		return
	}
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	reply.End, reply.More = ix.end, ix.more
	switch {
	case from > ix.end && ix.more:
		// The page knows more than this daemon has read since it started.
		reply.End = from
	case from > ix.end: // the transcript shrank
		from, reply.Reset = 0, true
		fallthrough
	default:
		reply.Media = ix.mediaFrom(from)
	}
	replyValue(w, r, reply)
}
