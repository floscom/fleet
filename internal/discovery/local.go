package discovery

// Which way to a machine is the short one. A daemon is often known by
// several addresses: on its own networks, on the tailnet, on bridges only
// it can see. One on a network this machine is on too beats the tailnet,
// whose way may go through a relay far away, so those go first. An address
// says little by itself (every other home uses 192.168.1.0/24), so a daemon
// has to answer there with its own id before it counts.

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// localCheck bounds asking daemons at their local addresses. On one
	// network they answer within milliseconds; a sleepy Wi-Fi takes longer.
	localCheck = time.Second
	// maxOwnAddrs caps how many addresses a machine tells of itself.
	maxOwnAddrs = 8
)

var (
	tailnet4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnet6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// IsTailnet reports whether ip is an address Tailscale gives out.
func IsTailnet(ip string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	return tailnet4.Contains(a) || tailnet6.Contains(a)
}

// containerNets start the names of interfaces whose networks end inside a
// machine: every Docker host has the same 172.17.0.1.
var containerNets = []string{"docker", "br-", "veth", "virbr", "cni", "flannel", "cali", "podman", "lxc", "lxd"}

// ifaceAddr is an address of this machine with its network.
type ifaceAddr struct {
	name   string // the interface's
	tunnel bool   // point to point: a VPN, not a network others are on
	prefix netip.Prefix
}

// interfaces lists this machine's addresses. Tests replace it.
var interfaces = func() []ifaceAddr {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []ifaceAddr
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				out = append(out, ifaceAddr{name: i.Name, tunnel: i.Flags&net.FlagPointToPoint != 0, prefix: p})
			}
		}
	}
	return out
}

// local reports whether a is on a network other machines can be on.
func (a ifaceAddr) local() bool {
	ip := a.prefix.Addr()
	return !a.tunnel && !IsTailnet(ip.String()) && !(ip.Is6() && ip.IsLinkLocalUnicast()) &&
		!slices.ContainsFunc(containerNets, func(p string) bool { return strings.HasPrefix(a.name, p) })
}

// LocalNets lists the networks this machine is on, without tunnels (the
// tailnet, VPNs) and the bridges of its containers.
func LocalNets() []netip.Prefix {
	var out []netip.Prefix
	for _, a := range interfaces() {
		if p := a.prefix.Masked(); a.local() && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// OnNets reports whether ip is on one of nets.
func OnNets(ip string, nets []netip.Prefix) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && slices.ContainsFunc(nets, func(p netip.Prefix) bool { return p.Contains(a.Unmap()) })
}

// OwnAddrs lists the addresses other machines may reach this one at: those
// on its local networks, then those on its tailnet, IPv4 first in each.
func OwnAddrs() []string {
	var local, tailnet []string
	for _, a := range interfaces() {
		switch ip := a.prefix.Addr().String(); {
		case a.local():
			local = append(local, ip)
		case IsTailnet(ip):
			tailnet = append(tailnet, ip)
		}
	}
	local, tailnet = mergeAddrs(nil, local), mergeAddrs(nil, tailnet)
	// The tailnet's stay however many the machine has of its own.
	return append(local[:min(len(local), maxOwnAddrs)], tailnet...)
}

// preferLocal sorts the addresses of each daemon found: first those on one
// of nets where it answered, then its tailnet ones, then the rest. It sets
// Local for daemons that have one of the first kind, and drops addresses
// another daemon answers at.
func preferLocal(ctx context.Context, found []Found, nets []netip.Prefix) {
	ctx, cancel := context.WithTimeout(ctx, localCheck)
	defer cancel()
	client := helloClient(localCheck)
	defer client.CloseIdleConnections()
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxProbes)
	for i := range found {
		f := &found[i]
		all := mergeAddrs(f.Addrs, f.own)
		// What answered at each address on a shared network, "" if nothing.
		ids := make([]string, len(all))
		asked := f.ServerID != "" && f.WebPort != 0
		var asks sync.WaitGroup
		for j, a := range all {
			if !asked || !OnNets(a, nets) {
				continue
			}
			asks.Add(1)
			go func() {
				defer asks.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if h, ok := askHello(ctx, client, a, f.WebPort); ok {
					ids[j] = h.ID
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			asks.Wait()
			var near, tailnet, rest []string
			for j, a := range all {
				switch {
				case ids[j] != "" && ids[j] == f.ServerID:
					near = append(near, a)
				case ids[j] != "":
				case IsTailnet(a):
					tailnet = append(tailnet, a)
				case slices.Contains(f.Addrs, a):
					rest = append(rest, a) // it said so on the LAN: a last try
				}
			}
			f.Addrs = slices.Concat(near, tailnet, rest)
			f.Local = len(near) > 0
		}()
	}
	wg.Wait()
}
