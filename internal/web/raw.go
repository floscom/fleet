package web

// A session's file as it is, for one too big to travel in the reply of
// GET .../file (a video, an archive):
//
//	GET  /api/agents/{id}/raw?path=P   its bytes, or the range asked for
//	                                   (&download=1: to save, not to show)
//	POST /api/links   {"host": "<peer id, or empty>", "agent", "path"}
//	  -> {"url", "download"}: links to the above, to show and to save it
//
// A <video>, a new tab and a download send no Authorization header, so a
// link carries a signature instead: good for that one file until it
// expires, the daemon restarts or the admin token changes. A file on
// another fleet machine goes through this daemon as it comes, like the
// rest of /api/hosts/ (see peers.go).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	linkMACLabel = "fleet-web-link-v1"
	// linkTTL is how long a link works, and bounds one read of a file
	// on another machine: a video left open all day still plays.
	linkTTL  = 24 * time.Hour
	sigParam = "&sig="
)

// shownType are the types a browser may show from a link. Others could run
// script in the dashboard's origin, and with it use the admin token.
var shownType = regexp.MustCompile(`^(?:application/pdf|image/(?:png|jpe?g|gif|webp|avif|bmp)|(?:video|audio)/[a-z0-9.+-]+)$`)

const (
	plainText = "text/plain; charset=utf-8"
	anyBytes  = "application/octet-stream"
)

// rawType is what a file of type typ is served as: itself if a browser may
// show it, else plain text or bytes to save.
func rawType(typ string, text bool) string {
	typ, _, _ = mime.ParseMediaType(typ)
	switch {
	case typ == "application/pdf": // may be plain ASCII
		return typ
	case text: // also TypeScript, whose .ts is a video's by name
		return plainText
	case shownType.MatchString(typ):
		return typ
	}
	return anyBytes
}

// apiRaw serves a file of an agent (path=P, see openFile) as it is.
func (s *Server) apiRaw(w http.ResponseWriter, r *http.Request) {
	f, fi, _, err := s.openFile(r)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	defer f.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		s.writeSourceError(w, err)
		return
	}
	head = head[:n]
	disposition := "inline"
	if r.URL.Query().Get("download") != "" {
		disposition = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", rawType(typeOf(f.Name(), head), isText(head, fi.Size() > int64(n))))
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filepath.Base(f.Name())}))
	h.Set("Cache-Control", "private, no-cache")
	// Gzipped only on its way to another daemon, which unpacks it again. A
	// part of the file (a video) goes as it is.
	if isPeerRequest(r) && r.Header.Get("Range") == "" && acceptsGzip(r) && gzipPays(f, fi.Size()) {
		h.Set("Content-Encoding", "gzip")
		h.Set(rawSizeHeader, strconv.FormatInt(fi.Size(), 10))
		zw := &gzipResponse{ResponseWriter: w}
		defer zw.Close()
		w = zw
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// relayRaw streams the raw route uri of peer p. Unless it did, it returns
// the refusal p answered (or err) for the caller to pass on.
func (s *Server) relayRaw(w http.ResponseWriter, r *http.Request, p Peer, key, uri string) (done bool, status int, reply []byte, err error) {
	ctx, cancel := context.WithTimeout(r.Context(), linkTTL)
	defer cancel()
	// The file may take its time, but p has to answer soon.
	slow := time.AfterFunc(peerTimeout, cancel)
	ask := http.Header{}
	for _, k := range []string{"Range", "If-Range", "If-Modified-Since"} {
		// Several ranges come as multipart: the whole file instead.
		if v := r.Header.Get(k); v != "" && !(k == "Range" && strings.Contains(v, ",")) {
			ask.Set(k, v)
		}
	}
	resp, err := s.forwardOpen(ctx, p, key, http.MethodGet, uri, bufferedBody(nil), ask)
	slow.Stop()
	if err != nil {
		return false, 0, nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified, http.StatusRequestedRangeNotSatisfiable:
	default:
		status, reply, err = readReply(resp)
		return false, status, reply, err
	}
	h := w.Header()
	for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Content-Disposition", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	if size := resp.Header.Get(rawSizeHeader); resp.Uncompressed && size != "" {
		h.Set("Content-Length", size) // came gzipped, unpacked by the client
	}
	if typ := resp.Header.Get("Content-Type"); typ != "" {
		h.Set("Content-Type", rawType(typ, strings.HasPrefix(typ, "text/plain")))
	}
	w.WriteHeader(resp.StatusCode)
	// Cut short, it falls behind its Content-Length: the browser can tell.
	_, _ = io.Copy(w, resp.Body)
	return true, 0, nil, nil
}

// apiLink signs links to a file of an agent, here or on a peer. Whether
// the file is there shows when a link is used.
func (s *Server) apiLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Host  string `json:"host"`
		Agent string `json:"agent"`
		Path  string `json:"path"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Agent == "" || !filepath.IsAbs(req.Path) {
		writeError(w, http.StatusBadRequest, "name the agent and the absolute path of its file")
		return
	}
	token, err := readToken(s.opts.TokenPath)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	base := "/api/"
	if req.Host != "" && req.Host != s.opts.Source.Info().ID {
		base += "hosts/" + url.PathEscape(req.Host) + "/"
	}
	base += "agents/" + url.PathEscape(req.Agent) + "/raw?"
	q := url.Values{"path": {req.Path}, "exp": {strconv.FormatInt(time.Now().Add(linkTTL).Unix(), 10)}}
	show := base + q.Encode()
	q.Set("download", "1")
	save := base + q.Encode()
	writeJSON(w, http.StatusOK, map[string]string{
		"url":      show + sigParam + hex.EncodeToString(s.linkMAC(token, show)),
		"download": save + sigParam + hex.EncodeToString(s.linkMAC(token, save)),
	})
}

// linkMAC signs a link. Its key is random, not the token alone: a link
// passed on must not help to guess a short one.
func (s *Server) linkMAC(token, uri string) []byte {
	m := hmac.New(sha256.New, s.linkKey[:])
	fmt.Fprintf(m, "%s\n%s\n%s", linkMACLabel, token, uri)
	return m.Sum(nil)
}

// linked reports whether r is for a link of apiLink that still works. The
// signature covers all of the URL before it, so it opens nothing else.
func (s *Server) linked(r *http.Request) bool {
	if r.Method != http.MethodGet || s.opts.TokenPath == "" {
		return false
	}
	uri, sig, ok := strings.Cut(r.RequestURI, sigParam)
	if !ok {
		return false
	}
	mac, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	token, err := readToken(s.opts.TokenPath)
	if err != nil || token == "" || !hmac.Equal(mac, s.linkMAC(token, uri)) {
		return false
	}
	exp, err := strconv.ParseInt(r.URL.Query().Get("exp"), 10, 64)
	return err == nil && time.Now().Unix() < exp
}

// rawURI is the raw route of a link's query as sent to a peer: signed with
// the fleet key there, it needs nothing of the link.
func rawURI(path string, q url.Values) string {
	out := url.Values{"path": q["path"]}
	if q.Get("download") != "" {
		out.Set("download", "1")
	}
	return path + "?" + out.Encode()
}
