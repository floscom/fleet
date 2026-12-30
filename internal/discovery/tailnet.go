package discovery

// Finding daemons on the machines of this machine's tailnet. Tailscale
// carries no multicast, so mDNS sees nothing across it: instead the
// tailscale CLI lists the online machines, and each is asked for HelloPath
// on the dashboard ports. Like mDNS TXT records, a hello is unauthenticated.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HelloPath is the open dashboard route that describes a daemon (Hello).
const HelloPath = "/api/hello"

// Hello is the reply to HelloPath.
type Hello struct {
	// V is the protocol version, as the "v" TXT record.
	V    int    `json:"v"`
	ID   string `json:"id"`
	Name string `json:"name"`
	// Port is the TLS listen port, 0 when off.
	Port int `json:"port"`
	// Web is the dashboard's port.
	Web int `json:"web"`
	// Addrs are the machine's addresses (OwnAddrs), told only to askers on
	// the tailnet: one of them may be on a network the asker is on too.
	Addrs []string `json:"addrs,omitempty"`
}

// tailscaleBins are tried in order: the CLI on PATH, then the one inside
// the macOS app (which does not install it on PATH by default).
var tailscaleBins = []string{"tailscale", "/Applications/Tailscale.app/Contents/MacOS/Tailscale"}

// maxProbes caps concurrent hello requests.
const maxProbes = 16

// tailnetPeer is a machine of the tailnet.
type tailnetPeer struct {
	Host  string
	Addrs []string
}

// BrowseTailnet asks every online machine of the tailnet for a daemon
// whose dashboard listens on one of webPorts, within timeout. Without
// tailscale, or when it is not running, it finds nothing and no error.
func BrowseTailnet(ctx context.Context, timeout time.Duration, webPorts []int) ([]Found, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, peers := tailnetStatus(ctx)
	if len(peers) == 0 {
		return nil, nil
	}
	client := helloClient(timeout / 2)
	var (
		mu  sync.Mutex
		out []Found
		wg  sync.WaitGroup
	)
	sem := make(chan struct{}, maxProbes)
	for _, p := range peers {
		for _, port := range webPorts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if f, ok := probe(ctx, client, p, port); ok {
					mu.Lock()
					out = append(out, f)
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return nil, err // caller cancelled
	}
	return Merge(out), nil
}

// helloClient is the HTTP client for hellos: no proxy from the environment,
// no redirects, dials within timeout.
func helloClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       (&net.Dialer{Timeout: timeout}).DialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// probe asks p for a hello on port, at its first address (Tailscale
// routes every one of them alike).
func probe(ctx context.Context, client *http.Client, p tailnetPeer, port int) (Found, bool) {
	h, ok := askHello(ctx, client, p.Addrs[0], port)
	if !ok {
		return Found{}, false
	}
	name := truncate(h.Name, maxTXTValue)
	if name == "" {
		name = p.Host
	}
	return Found{
		Instance: name, ServerID: h.ID, Name: name, Host: p.Host,
		Addrs: p.Addrs, Port: h.Port, WebPort: port, own: h.Addrs[:min(len(h.Addrs), 2*maxOwnAddrs)],
	}, true
}

// askHello gets the hello of the daemon whose dashboard is at addr and port.
func askHello(ctx context.Context, client *http.Client, addr string, port int) (Hello, bool) {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + HelloPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Hello{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return Hello{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Hello{}, false
	}
	var h Hello
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h); err != nil || h.V != 1 || h.ID == "" {
		return Hello{}, false
	}
	return h, true
}

// TailnetAddr returns this machine's address on its tailnet (IPv4 if it has
// one), "" without tailscale or when it is not running.
func TailnetAddr(ctx context.Context) string {
	self, _ := tailnetStatus(ctx)
	if len(self) == 0 {
		return ""
	}
	return self[0]
}

// tailnetStatus returns this machine's addresses on its tailnet (IPv4
// first) and the other online or active machines there.
func tailnetStatus(ctx context.Context) (self []string, peers []tailnetPeer) {
	var out []byte
	for _, bin := range tailscaleBins {
		path, err := exec.LookPath(bin)
		if err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, path, "status", "--json")
		// The macOS app's binary is its GUI too: without a shell's
		// environment (under launchd) it does not act as the CLI unless told.
		cmd.Env = append(cmd.Environ(), "TAILSCALE_BE_CLI=1")
		if out, err = cmd.Output(); err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, nil // timed out: nothing found this time
		}
		out = nil // not logged in, daemon down, ...
	}
	return parseStatus(out)
}

// parseStatus reads `tailscale status --json`: nothing unless it runs.
func parseStatus(b []byte) (self []string, peers []tailnetPeer) {
	var st struct {
		BackendState string
		Self         struct {
			TailscaleIPs []string
		}
		Peer map[string]struct {
			HostName     string
			DNSName      string
			TailscaleIPs []string
			Online       bool
			// Active means traffic flowed lately: a machine whose control
			// connection dropped is shown offline but may still answer.
			Active bool
		}
	}
	if json.Unmarshal(b, &st) != nil || st.BackendState != "Running" {
		return nil, nil
	}
	for _, p := range st.Peer {
		addrs := mergeAddrs(nil, p.TailscaleIPs)
		if !(p.Online || p.Active) || len(addrs) == 0 {
			continue
		}
		host := strings.TrimSuffix(p.DNSName, ".")
		if host == "" {
			host = p.HostName
		}
		peers = append(peers, tailnetPeer{Host: host, Addrs: addrs})
	}
	return mergeAddrs(nil, st.Self.TailscaleIPs), peers
}

// BrowseAll finds daemons via mDNS and on the tailnet at once (see
// BrowseTailnet for webPorts), and then which of them are on a network this
// machine is on too: their addresses there go first (preferLocal). mDNS
// errors are returned only when the tailnet found nothing either.
func BrowseAll(ctx context.Context, timeout time.Duration, webPorts []int) ([]Found, error) {
	var (
		lan, tn []Found
		lanErr  error
		wg      sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		tn, _ = BrowseTailnet(ctx, timeout, webPorts)
	}()
	lan, lanErr = Browse(ctx, timeout)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if lanErr != nil && len(tn) == 0 {
		return nil, lanErr
	}
	found := Merge(lan, tn)
	preferLocal(ctx, found, LocalNets())
	return found, ctx.Err()
}

// Merge unions lists of found daemons by ServerID (entries without one by
// instance name), keeping the first-seen fields and uniting addresses in
// first-seen order.
func Merge(lists ...[]Found) []Found {
	var out []Found
	at := map[string]int{}
	for _, l := range lists {
		for _, f := range l {
			key := f.ServerID
			if key == "" {
				key = "instance:" + f.Instance
			}
			if i, dup := at[key]; dup {
				out[i].Addrs = mergeAddrs(out[i].Addrs, f.Addrs)
				out[i].own = mergeAddrs(out[i].own, f.own)
				if out[i].WebPort == 0 {
					out[i].WebPort = f.WebPort
				}
				continue
			}
			at[key] = len(out)
			f.Addrs = append([]string(nil), f.Addrs...)
			out = append(out, f)
		}
	}
	return out
}
