package web

// Managing other fleets from one dashboard.
//
// Daemons that hold the same fleet key (Options.KeyPath, set on a machine
// with `fleet start --join KEY`) trust each other's dashboards: the browser
// asks its own daemon for /api/hosts/{id}/..., and that daemon signs the
// request with the key and sends it to daemon {id}, found on the LAN via
// mDNS or on the tailnet (discovery.BrowseAll). Between machines on one
// network it goes over that network, else over the tailnet. The key itself
// never crosses the network.
//
// A signed request is a normal admin request with
//
//	Authorization: Fleet-Key <nonce>.<hex mac>
//
// where the nonce comes from GET /api/nonce on the target (single use,
// nonceTTL) and mac = HMAC-SHA256(key, peerMACLabel "\n" target server id
// "\n" nonce "\n" method "\n" request URI "\n" hex(SHA-256(body))). The
// target checks it against its own server id, so a signature made for one
// daemon is useless on another, and a machine that merely advertises itself
// as a fleet learns nothing it can replay.
//
// Only the browser's admin token reaches /api/hosts/ and /api/join: a
// signed request cannot be forwarded again.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	peerScheme   = "Fleet-Key "
	peerMACLabel = "fleet-web-peer-v1"
	// nonceTTL is how long a nonce from /api/nonce stays usable.
	nonceTTL = 30 * time.Second
	// maxNonces caps outstanding nonces (the endpoint needs no auth).
	maxNonces = 256
	// peerTimeout bounds one request to another daemon (adapter detection
	// alone may take adaptersTimeout); see forwardTimeout.
	peerTimeout     = 15 * time.Second
	peerDialTimeout = 2 * time.Second
	// localNonceTimeout replaces it for a daemon on this machine's own
	// network: it answers at once there, or has left, and the tailnet is
	// next.
	localNonceTimeout = time.Second
	// maxPeerReply caps a reply relayed from another daemon.
	maxPeerReply = 24 << 20 // a file of a session is up to maxFile, in base64
)

// errNotJoined means the other daemon does not hold our fleet key.
var errNotJoined = errors.New("not in this fleet")

// errUnreachable means no address of the other daemon answered: it did not
// get the request.
var errUnreachable = errors.New("unreachable")

// ValidKey reports whether key looks like a fleet key (or admin token):
// 64 lowercase hex digits.
func ValidKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// SetToken stores key at path (mode 0600), replacing what was there.
func SetToken(path, key string) error {
	if !ValidKey(key) {
		return errors.New("a fleet key is 64 hex digits, as printed by `fleet web`")
	}
	if err := writeFileAtomic(path, []byte(key+"\n")); err != nil {
		return fmt.Errorf("write fleet key: %w", err)
	}
	return nil
}

// peerMAC is the signature of one request to daemon targetID.
func peerMAC(key, targetID, nonce, method, uri string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return peerMACSum(key, targetID, nonce, method, uri, sum[:])
}

// peerMACSum is peerMAC of a body with SHA-256 sum.
func peerMACSum(key, targetID, nonce, method, uri string, sum []byte) []byte {
	m := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(m, "%s\n%s\n%s\n%s\n%s\n%s", peerMACLabel, targetID, nonce, method, uri, hex.EncodeToString(sum))
	return m.Sum(nil)
}

// nonces are the outstanding single-use nonces of /api/nonce.
type nonces struct {
	mu sync.Mutex
	m  map[string]time.Time // nonce -> expiry
}

// issue returns a new nonce, or false when too many are outstanding.
func (n *nonces) issue() (string, bool) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", false
	}
	now := time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.m == nil {
		n.m = map[string]time.Time{}
	}
	if len(n.m) >= maxNonces {
		for k, exp := range n.m {
			if now.After(exp) {
				delete(n.m, k)
			}
		}
		if len(n.m) >= maxNonces {
			return "", false
		}
	}
	nonce := hex.EncodeToString(b[:])
	n.m[nonce] = now.Add(nonceTTL)
	return nonce, true
}

// take consumes nonce and reports whether it was issued and is unexpired.
func (n *nonces) take(nonce string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	exp, ok := n.m[nonce]
	delete(n.m, nonce)
	return ok && time.Now().Before(exp)
}

func (s *Server) apiNonce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.opts.KeyPath == "" {
		writeError(w, http.StatusNotFound, "this fleet does not accept a fleet key")
		return
	}
	nonce, ok := s.nonces.issue()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "too many requests")
		return
	}
	// id: who answers, since an address may have gone to another machine.
	// accept: uploads may come gzipped (compress.go).
	writeJSON(w, http.StatusOK, map[string]string{"nonce": nonce, "id": s.opts.Source.Info().ID, "accept": "gzip"})
}

// isPeerRequest reports whether r claims to be signed with the fleet key.
func isPeerRequest(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), peerScheme)
}

// peerAuthed reports whether r is correctly signed with the fleet key for
// this daemon. r's body is buffered (read and replaced), except an
// upload's: that is checked against bodyHashHeader as it is read (see
// checkedBody). The nonce is spent either way: one guess per nonce.
func (s *Server) peerAuthed(r *http.Request) bool {
	v, _ := strings.CutPrefix(r.Header.Get("Authorization"), peerScheme)
	nonce, macHex, ok := strings.Cut(v, ".")
	if !ok || s.opts.KeyPath == "" || !s.nonces.take(nonce) {
		return false
	}
	key, err := readToken(s.opts.KeyPath)
	if err != nil || key == "" {
		return false
	}
	mac, err := hex.DecodeString(macHex)
	if err != nil {
		return false
	}
	var sum []byte
	if uploadPath(r.URL.Path) {
		sum, err = hex.DecodeString(r.Header.Get(bodyHashHeader))
		if err != nil || len(sum) != sha256.Size {
			return false
		}
		if r.Header.Get("Content-Encoding") == "gzip" {
			r.Body = &gunzipBody{ReadCloser: r.Body} // sum is the file's own
		}
		r.Body = newCheckedBody(r.Body, sum)
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return false
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h := sha256.Sum256(body)
		sum = h[:]
	}
	return hmac.Equal(mac, peerMACSum(key, s.opts.Source.Info().ID, nonce, r.Method, r.RequestURI, sum))
}

// apiJoin tells an admin browser the command that joins another machine to
// this fleet, creating the fleet key if needed.
func (s *Server) apiJoin(w http.ResponseWriter, r *http.Request) {
	if s.opts.KeyPath == "" {
		writeError(w, http.StatusNotFound, "this fleet does not accept a fleet key")
		return
	}
	key, err := LoadOrCreateToken(s.opts.KeyPath)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"command": JoinCommand(key)})
}

// JoinCommand is what to run on another machine to join the fleet of key.
func JoinCommand(key string) string { return "fleet start --join " + key }

// forwardable reports whether method on /api/<rest> may be sent to another
// daemon.
func forwardable(method, rest string) bool {
	switch method {
	case http.MethodGet:
		switch rest {
		case "session", "fs", "adapters", "usage", "tokens", "host", "update", "settings", "roots", "repos", "agents", "workflows":
			return true
		}
		return agentRoute(rest, "chat", "screen", "permissions", "workflows", "image", "media", "files", "file", "raw", "dir", "pull") || workflowChatRoute(rest, "chat", "image")
	case http.MethodPost:
		return rest == "fs" || rest == "roots" || rest == "repos/clone" || rest == "agents" || rest == "uploads" || rest == "update" || rest == "pulls/refresh" || rest == "transcribe" || agentRoute(rest, "input", "interrupt", "answer", "permit", "model", "note", "snooze", "pin", "queue", "secrets", "stop", "merge", "git", "send", "resume")
	case http.MethodPut, http.MethodDelete:
		if method == http.MethodPut && (rest == "workdir" || rest == "settings") {
			return true
		}
		return oneSegment(strings.CutPrefix(rest, "roots/"))
	}
	return false
}

// agentRoute reports whether rest is agents/<id>/<one of actions>.
func agentRoute(rest string, actions ...string) bool {
	id, action, ok := strings.Cut(strings.TrimPrefix(rest, "agents/"), "/")
	if !ok || !strings.HasPrefix(rest, "agents/") || !oneSegment(id, true) {
		return false
	}
	for _, a := range actions {
		if action == a {
			return true
		}
	}
	return false
}

// workflowChatRoute reports whether rest is
// agents/<id>/workflows/<run>/agents/<sub>/<one of actions>.
func workflowChatRoute(rest string, actions ...string) bool {
	p := strings.Split(rest, "/")
	return len(p) == 7 && p[0] == "agents" && p[1] != "" && p[2] == "workflows" && p[3] != "" &&
		p[4] == "agents" && p[5] != "" && slices.Contains(actions, p[6])
}

// oneSegment reports whether s is a non-empty path segment (and ok).
func oneSegment(s string, ok bool) bool {
	return ok && s != "" && !strings.Contains(s, "/")
}

// forwardTimeout bounds a forwarded request: starting an agent may take
// long (a worktree, a container), and so may switching its model; a chat
// request waits up to chatWait.
func forwardTimeout(method, rest string) time.Duration {
	if method == http.MethodPost && rest == "agents" {
		return runTimeout
	}
	if method == http.MethodPost && agentRoute(rest, "model") {
		return modelTimeout
	}
	if method == http.MethodPost && agentRoute(rest, "merge") {
		return mergeTimeout
	}
	if method == http.MethodPost && rest == "pulls/refresh" {
		return refreshTimeout
	}
	if method == http.MethodGet && agentRoute(rest, "pull") {
		return pullTimeout
	}
	if method == http.MethodPost && rest == "update" {
		return updateTimeout
	}
	if method == http.MethodGet && rest == "repos" {
		return reposTimeout
	}
	if method == http.MethodPost && rest == "repos/clone" {
		return cloneTimeout
	}
	if method == http.MethodPost && agentRoute(rest, "git") {
		return gitTimeout
	}
	if method == http.MethodPost && (rest == "uploads" || agentRoute(rest, "send")) {
		return uploadTimeout
	}
	if method == http.MethodPost && rest == "transcribe" {
		return transcribeTimeout
	}
	return peerTimeout
}

// apiHost serves /api/hosts/{id}/{rest...}: the same request signed with
// the fleet key and sent to the fleet daemon {id} on the LAN. A daemon
// without our key answers 403 with "notJoined".
func (s *Server) apiHost(w http.ResponseWriter, r *http.Request) {
	id, rest := r.PathValue("id"), r.PathValue("rest")
	if !forwardable(r.Method, rest) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if s.opts.KeyPath == "" {
		writeError(w, http.StatusNotFound, "this fleet does not use a fleet key")
		return
	}
	p, ok := s.hub.peer(id)
	if !ok {
		writeError(w, http.StatusNotFound, "that machine is not on the network (anymore)")
		return
	}
	name := p.Name
	if name == "" {
		name = p.Host
	}
	if p.WebPort == 0 || len(p.Addrs) == 0 {
		writeError(w, http.StatusConflict, name+" has no dashboard on the network (web is off or loopback-only there)")
		return
	}
	var out outBody
	if r.Method == http.MethodPost && rest == "uploads" {
		// Spooled: an upload may be far bigger than memory should hold.
		f, n, sum, err := spool(w, r, s.opts.Source.UploadDir(), maxUpload)
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeError(w, http.StatusRequestEntityTooLarge, "file too large (at most "+strconv.Itoa(maxUpload>>30)+" GiB)")
			} else {
				writeError(w, http.StatusBadRequest, "upload failed: "+err.Error())
			}
			return
		}
		defer os.Remove(f.Name())
		defer f.Close()
		out = fileBody(f, n, sum)
	} else {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit(r.URL.Path)))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		out = bufferedBody(body)
	}
	key, err := LoadOrCreateToken(s.opts.KeyPath)
	if err != nil {
		s.writeSourceError(w, err)
		return
	}
	// The escaped rest, so a root name like "my%20root" stays one segment.
	uri := "/api/" + rest
	if parts := strings.SplitN(r.URL.EscapedPath(), "/", 5); len(parts) == 5 {
		uri = "/api/" + parts[4]
	}
	if r.URL.RawQuery != "" {
		uri += "?" + r.URL.RawQuery
	}
	ctx, cancel := context.WithTimeout(r.Context(), forwardTimeout(r.Method, rest))
	defer cancel()
	var (
		status int
		reply  []byte
	)
	if r.Method == http.MethodGet && agentRoute(rest, "raw") {
		path, _, _ := strings.Cut(uri, "?")
		var done bool
		if done, status, reply, err = s.relayRaw(w, r, p, key, rawURI(path, r.URL.Query())); done {
			return
		}
	} else {
		status, reply, err = s.forwardBody(ctx, p, key, r.Method, uri, out)
	}
	switch {
	case errors.Is(err, errNotJoined) || status == http.StatusUnauthorized:
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":     name + " is not in this fleet yet: run `fleet start --join <key>` there",
			"notJoined": true,
		})
	case err != nil:
		s.opts.Log.Debug("web ui: peer request failed", "peer", name, "err", err)
		writeError(w, http.StatusBadGateway, "cannot reach "+name)
	case r.Method == http.MethodGet && status == http.StatusOK:
		replyJSON(w, r, reply)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(reply)
	}
}

// outBody is the body of a request to another daemon.
type outBody struct {
	r    io.Reader
	size int64
	sum  []byte // SHA-256 of the body
	// stream sends sum ahead in bodyHashHeader (an upload, which the
	// target does not buffer) and lifts peerHTTP's overall time limit.
	stream bool
	// squeeze gzips the body on its way, if the target takes that; size
	// and sum stay those of the plain body.
	squeeze bool
}

// fileBody streams f, of size bytes with SHA-256 sum.
func fileBody(f *os.File, size int64, sum []byte) outBody {
	return outBody{r: f, size: size, sum: sum, stream: true, squeeze: gzipPays(f, size)}
}

func bufferedBody(body []byte) outBody {
	sum := sha256.Sum256(body)
	return outBody{r: bytes.NewReader(body), size: int64(len(body)), sum: sum[:]}
}

// forward sends a signed request to peer p, trying its addresses in order
// until one hands out a nonce. It returns the reply's status and body.
func (s *Server) forward(ctx context.Context, p Peer, key, method, uri string, body []byte) (int, []byte, error) {
	return s.forwardBody(ctx, p, key, method, uri, bufferedBody(body))
}

// forwardBody is forward with a body that may be streamed.
func (s *Server) forwardBody(ctx context.Context, p Peer, key, method, uri string, body outBody) (int, []byte, error) {
	resp, err := s.forwardOpen(ctx, p, key, method, uri, body, nil)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	return readReply(resp)
}

// readReply reads the JSON reply of another daemon.
func readReply(resp *http.Response) (int, []byte, error) {
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxPeerReply+1))
	if err != nil {
		return 0, nil, err
	}
	if len(reply) > maxPeerReply {
		return 0, nil, errors.New("reply too large")
	}
	if !json.Valid(reply) && resp.StatusCode == http.StatusNotFound {
		// A daemon older than the route: its mux's plain-text 404.
		return http.StatusNotFound, []byte(`{"error":"not supported by the fleet version there"}`), nil
	}
	if !json.Valid(reply) && resp.StatusCode != http.StatusNoContent {
		return 0, nil, fmt.Errorf("status %d without a JSON reply", resp.StatusCode)
	}
	return resp.StatusCode, reply, nil
}

// forwardOpen is forwardBody with extra request headers, returning the
// reply unread: the caller closes its body. p's addresses are in the order
// to try them, one on this machine's own network first.
func (s *Server) forwardOpen(ctx context.Context, p Peer, key, method, uri string, body outBody, extra http.Header) (*http.Response, error) {
	var lastErr error
	for i, a := range p.Addrs {
		base := "http://" + net.JoinHostPort(a, strconv.Itoa(p.WebPort))
		nctx, cancel := ctx, context.CancelFunc(func() {})
		if i == 0 && p.Via == viaLocal && len(p.Addrs) > 1 {
			nctx, cancel = context.WithTimeout(ctx, localNonceTimeout)
		}
		nonce, takesGzip, err := s.peerNonce(nctx, base, p.ID)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// Not reachable from here, or someone else's by now: try the
			// next one. That p has another key is what to tell, if so.
			if !errors.Is(lastErr, errNotJoined) {
				lastErr = err
			}
			if i == 0 && p.Via == viaLocal {
				s.hub.leftNetwork(p.ID, a)
			}
			continue
		}
		req, err := http.NewRequestWithContext(ctx, method, base+uri, body.r)
		if err != nil {
			return nil, err
		}
		req.ContentLength = body.size
		if body.size == 0 {
			req.Body = http.NoBody
		}
		if body.squeeze && takesGzip {
			// Up to size: a log may have grown since it was hashed.
			req.Body = gzipped(io.LimitReader(body.r, body.size))
			req.ContentLength = -1
			req.Header.Set("Content-Encoding", "gzip")
		}
		for k, v := range extra {
			req.Header[k] = v
		}
		mac := peerMACSum(key, p.ID, nonce, method, req.URL.RequestURI(), body.sum)
		req.Header.Set("Authorization", peerScheme+nonce+"."+hex.EncodeToString(mac))
		client := s.peerHTTP
		if _, ok := ctx.Deadline(); ok || body.stream {
			// Bound by ctx alone: a git push, a clone or a big file may
			// take longer than peerHTTP's backstop.
			client = &http.Client{Transport: s.peerHTTP.Transport, CheckRedirect: s.peerHTTP.CheckRedirect}
		}
		switch {
		case body.stream:
			req.Header.Set(bodyHashHeader, hex.EncodeToString(body.sum))
			req.Header.Set("Content-Type", "application/octet-stream")
		case body.size > 0:
			req.Header.Set("Content-Type", "application/json")
		}
		// Not retried on another address: the request may have been applied.
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no address")
	}
	if errors.Is(lastErr, errNotJoined) {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: %w", errUnreachable, lastErr)
}

// peerNonce gets a nonce from the dashboard of daemon id at base, and
// whether it takes uploads gzipped. A daemon without a fleet key, or older
// than fleet keys, gives errNotJoined.
func (s *Server) peerNonce(ctx context.Context, base, id string) (nonce string, takesGzip bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/nonce", nil)
	if err != nil {
		return "", false, err
	}
	resp, err := s.peerHTTP.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusUnauthorized:
		return "", false, errNotJoined
	default:
		return "", false, fmt.Errorf("nonce: status %d", resp.StatusCode)
	}
	var v struct{ Nonce, ID, Accept string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&v); err != nil || v.Nonce == "" {
		return "", false, errors.New("nonce: bad reply")
	}
	if v.ID != "" && v.ID != id { // "" from an older daemon
		return "", false, errors.New("another machine answers there")
	}
	return v.Nonce, v.Accept == "gzip", nil
}

// newPeerClient is the HTTP client for other daemons' dashboards: no
// proxy from the environment, no redirects, short dials.
func newPeerClient() *http.Client {
	return &http.Client{
		Timeout: runTimeout, // a backstop: requests carry their own deadline

		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: peerDialTimeout}).DialContext,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
