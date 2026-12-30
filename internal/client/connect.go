package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"fleet/internal/config"
	"fleet/internal/discovery"
	"fleet/internal/identity"
)

// Timeouts used by Connect.
const (
	connectDialTimeout = 5 * time.Second
	connectBrowseTime  = 2 * time.Second
	// connectHeadStart is how long an address has to itself before the
	// next one is tried beside it.
	connectHeadStart = 300 * time.Millisecond
)

// IsLocal reports whether target selects the local daemon.
func IsLocal(target string) bool { return target == "" || target == "local" }

// OpenServers opens the known-servers store (config.Path("servers.json")).
func OpenServers() (*identity.ServerStore, error) {
	return identity.OpenServerStore(config.Path("servers.json"))
}

// LoadDevice loads (or creates) this machine's device key under FLEET_HOME.
func LoadDevice() (*identity.Device, error) {
	h, err := config.EnsureHome()
	if err != nil {
		return nil, err
	}
	return identity.LoadOrCreateDevice(h)
}

// FindServer looks up a known server by name, id or id prefix, or by its
// last address.
func FindServer(store *identity.ServerStore, target string) (identity.KnownServer, bool) {
	if k, ok := store.Find(target); ok {
		return k, true
	}
	addr := HostPort(target)
	for _, k := range store.List() {
		if k.Address == addr {
			return k, true
		}
	}
	return identity.KnownServer{}, false
}

// Connect dials the daemon selected by target: "" (or "local") is the local
// socket; anything else names a paired server (name, id prefix or address).
// If this machine is on one of the server's networks it goes over that,
// else to its last known address, else over the tailnet (see routes). If
// all fail, the server is looked up via mDNS and on the tailnet, and the
// stored address is updated on success.
func Connect(ctx context.Context, target string) (*Client, error) {
	if IsLocal(target) {
		return DialLocal(ctx)
	}
	store, err := OpenServers()
	if err != nil {
		return nil, err
	}
	known, ok := FindServer(store, target)
	if !ok {
		return nil, fmt.Errorf("unknown server %q (pair first with: fleet connect <addr> --code XXXX-XXXX; list with: fleet servers)", target)
	}
	dev, err := LoadDevice()
	if err != nil {
		return nil, fmt.Errorf("load device key: %w", err)
	}
	var firstErr error
	if addrs := routes(known, discovery.LocalNets()); len(addrs) > 0 {
		c, err := dialFirst(ctx, addrs, func(ctx context.Context, addr string) (*Client, error) {
			return dialWithTimeout(ctx, addr, known, dev)
		})
		if err == nil {
			remember(store, known, c)
			return c, nil
		}
		if !retryable(ctx, err) {
			return nil, err
		}
		firstErr = err
	}
	_, web, _ := net.SplitHostPort(config.DefaultWeb)
	webPort, _ := strconv.Atoi(web)
	found, err := discovery.BrowseAll(ctx, connectBrowseTime, []int{webPort})
	if err != nil && firstErr == nil {
		firstErr = err
	}
	for _, f := range found {
		if f.ServerID != known.ID {
			continue
		}
		for _, ip := range f.Addrs {
			addr := net.JoinHostPort(ip, strconv.Itoa(f.Port))
			c, err := dialWithTimeout(ctx, addr, known, dev)
			if err != nil {
				if !retryable(ctx, err) {
					return nil, err
				}
				continue
			}
			known.Address = addr
			known.Addrs = c.addrs
			_ = store.Put(known) // best effort; the connection is good either way
			return c, nil
		}
	}
	if firstErr == nil {
		firstErr = errors.New("no address known")
	}
	return nil, fmt.Errorf("cannot reach %s: %w", known.Name, firstErr)
}

// remember stores where the server of c says it takes connections, if that
// changed since the last time.
func remember(store *identity.ServerStore, known identity.KnownServer, c *Client) {
	if !slices.Equal(known.Addrs, c.addrs) {
		known.Addrs = c.addrs
		_ = store.Put(known) // best effort; the connection is good either way
	}
}

// routes lists the addresses to reach known at from a machine on nets, best
// first: those on one of nets, its last known address, its tailnet ones.
// Its addresses on networks this machine is not on are left out: they are
// other machines here, if anything.
func routes(known identity.KnownServer, nets []netip.Prefix) []string {
	var near, tailnet []string
	for _, a := range append([]string{known.Address}, known.Addrs...) {
		ip, _, err := net.SplitHostPort(a)
		switch {
		case err != nil:
		case discovery.OnNets(ip, nets):
			near = append(near, a)
		case discovery.IsTailnet(ip):
			tailnet = append(tailnet, a)
		}
	}
	var out []string
	for _, a := range slices.Concat(near, []string{known.Address}, tailnet) {
		if a != "" && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// dialFirst dials addrs in order, each a little after the one before or as
// soon as that one failed, and returns the first connection made; the
// others are dropped. An answer that no other address would change
// (retryable) ends it. When all fail, the error is the first one's.
func dialFirst(ctx context.Context, addrs []string, dial func(context.Context, string) (*Client, error)) (*Client, error) {
	type result struct {
		i   int
		c   *Client
		err error
	}
	dctx, cancel := context.WithCancel(ctx)
	results := make(chan result, len(addrs))
	next, open := 0, 0
	start := func() {
		i := next
		next++
		open++
		go func() {
			c, err := dial(dctx, addrs[i])
			results <- result{i, c, err}
		}()
	}
	defer func() {
		cancel()
		go func(open int) {
			for range open {
				if r := <-results; r.c != nil {
					r.c.Close()
				}
			}
		}(open)
	}()
	errs := make([]error, len(addrs))
	start()
	timer := time.NewTimer(connectHeadStart)
	defer timer.Stop()
	for open > 0 {
		select {
		case r := <-results:
			open--
			if r.err == nil {
				return r.c, nil
			}
			if !retryable(ctx, r.err) {
				return nil, r.err
			}
			errs[r.i] = r.err
		case <-timer.C:
		}
		if next < len(addrs) {
			start()
			timer.Reset(connectHeadStart)
		}
	}
	return nil, errs[0]
}

func dialWithTimeout(ctx context.Context, addr string, known identity.KnownServer, dev *identity.Device) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, connectDialTimeout)
	defer cancel()
	return DialRemote(ctx, addr, known, dev)
}

// retryable reports whether trying another address might help: network
// failures and certificate mismatches (the address may now belong to another
// host) yes; daemon refusals and cancellation no.
func retryable(ctx context.Context, err error) bool {
	var e *Error
	return ctx.Err() == nil && !errors.As(err, &e)
}
