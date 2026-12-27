package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"fleet/internal/client"
	"fleet/internal/config"
	"fleet/internal/discovery"
	"fleet/internal/identity"
	"fleet/internal/web"
)

const (
	connectTimeout = 30 * time.Second
	// lookupTime is how long connect and discover look for daemons on the
	// network: long enough for a lost packet on the way to a tailnet
	// machine to be sent again.
	lookupTime = 3 * time.Second
	// tailscaleTimeout bounds asking tailscale for this machine's address.
	tailscaleTimeout = 2 * time.Second
	// minIDPrefix is the fewest digits of a server id that name a daemon.
	minIDPrefix = 6
)

func newPairCmd() *cobra.Command {
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Create a one-time code to pair a new device with this daemon",
		Long: `Run this on the machine running the daemon. On the new device run
"fleet connect <this host> --code <code>" (or enter the code in the app).

With Tailscale running here, the command it prints names this machine by
its Tailscale address, which other devices of the tailnet reach from any
network.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				r, err := c.CreatePairingCode(ctx, ttl)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				expires := time.UnixMilli(r.ExpiresAtMs)
				fmt.Fprintf(out, "Pairing code for %s (single use, expires %s, in %s):\n\n", c.ServerName(),
					expires.Format("15:04:05"), compactDuration(time.Until(expires).Round(time.Second)))
				fmt.Fprintf(out, "        %s\n\n", spaced(r.Code))
				fmt.Fprintf(out, "Server fingerprint: %s\n", fingerprint(r.ServerId))
				fmt.Fprintln(out, "(the new device must confirm this fingerprint before it sends the code)")
				fmt.Fprintln(out)
				target, note, warn := pairHint(ctx)
				if warn != "" {
					fmt.Fprintln(out, "Warning:", warn)
				}
				fmt.Fprintf(out, "On the other machine run:\n\n    fleet connect %s --code %s --fingerprint %s\n",
					target, r.Code, r.ServerId[:min(len(r.ServerId), client.MinFingerprintLen)])
				if note != "" {
					fmt.Fprintf(out, "\n%s\n", note)
				}
				return nil
			})
		},
	}
	cmd.Flags().DurationVar(&ttl, "ttl", 5*time.Minute, "how long the code stays valid (at most 5m)")
	return cmd
}

// spaced renders "ABCD-EFGH" as "A B C D - E F G H" for legibility.
func spaced(code string) string {
	return strings.Join(strings.Split(code, ""), " ")
}

// pairHint returns the address other machines should use and a note on it
// ("" if it needs none), plus a warning when the local daemon does not
// accept remote connections.
func pairHint(ctx context.Context) (target, note, warn string) {
	if !client.IsLocal(host) {
		return host, "", ""
	}
	name, _ := os.Hostname()
	if name == "" {
		name = "<this-host>"
	}
	cfg, err := config.Load()
	if err != nil {
		return name, "", ""
	}
	if cfg.Listen == "" || cfg.Listen == "off" {
		return name, "", `remote connections are disabled (listen in config.toml); start the daemon with --listen`
	}
	ctx, cancel := context.WithTimeout(ctx, tailscaleTimeout)
	defer cancel()
	target, note = pairTarget(cfg.Listen, name, discovery.TailnetAddr(ctx))
	return target, note, ""
}

// pairTarget picks the address that reaches a daemon listening on listen
// from the most places: the machine's tailnet address ("" without
// Tailscale), since its host name often resolves only on its own network
// ("mac.fritz.box", "mac.local"), else that name. A daemon bound to one
// address answers only there.
func pairTarget(listen, name, tailnet string) (target, note string) {
	bind, port, err := net.SplitHostPort(listen)
	if err != nil {
		return name, ""
	}
	at := func(h string) string {
		if port == strconv.Itoa(client.DefaultPort) {
			return h
		}
		return net.JoinHostPort(h, port)
	}
	ip := net.ParseIP(bind)
	switch {
	case bind == "" || ip != nil && ip.IsUnspecified():
		if tailnet != "" {
			return at(tailnet), "This is the machine's Tailscale address. A device without Tailscale on the same network uses " + at(name) + " instead."
		}
	case ip != nil && !ip.IsLoopback():
		return at(bind), ""
	}
	return at(name), ""
}

func newConnectCmd() *cobra.Command {
	var code, name, fp string
	cmd := &cobra.Command{
		Use:   "connect [addr|name] --code XXXX-XXXX [--fingerprint HEX]",
		Short: "Pair this machine with a remote fleet daemon",
		Long: `Pairs with a daemon using a code from "fleet pair" on that machine.
The target is host:port, a host (port 7420), the daemon's name, host name or
id as seen by "fleet discover" (on the LAN and, with Tailscale running, the
tailnet), or omitted to use the only daemon found on the LAN.

The server fingerprint shown by "fleet pair" is checked before the code is
sent: pass it with --fingerprint, or confirm it when asked.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if identity.NormalizeCode(code) == "" {
				return client.ErrInvalidCode
			}
			verify, err := fingerprintCheck(cmd, fp)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), connectTimeout)
			defer cancel()
			var target string
			if len(args) == 1 {
				target = args[0]
			}
			addrs, err := resolveConnectTarget(ctx, target)
			if err != nil {
				return err
			}
			if name == "" {
				name, _ = os.Hostname()
			}
			dev, err := client.LoadDevice()
			if err != nil {
				return err
			}
			known, err := pairAny(ctx, addrs, code, name, dev, verify)
			var noHost *net.DNSError
			if errors.As(err, &noHost) {
				return fmt.Errorf("%w\nno daemon of that name on the LAN or the tailnet either: see `fleet discover`, or pass its address", err)
			}
			if err != nil {
				return err
			}
			store, err := client.OpenServers()
			if err != nil {
				return err
			}
			if err := store.Put(known); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Paired with %s at %s\n", known.Name, known.Address)
			fmt.Fprintf(out, "Server fingerprint: %s\n\n", fingerprint(known.ID))
			fmt.Fprintf(out, "Try: fleet -H %s ls\n", known.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&code, "code", "", "pairing code shown by `fleet pair` (required)")
	cmd.Flags().StringVar(&name, "name", "", "name for this device (default: hostname)")
	cmd.Flags().StringVar(&fp, "fingerprint", "", fmt.Sprintf("server fingerprint shown by `fleet pair` (at least %d hex digits)", client.MinFingerprintLen))
	_ = cmd.MarkFlagRequired("code")
	return cmd
}

// resolveConnectTarget turns a connect argument into addresses to try.
func resolveConnectTarget(ctx context.Context, target string) ([]string, error) {
	if strings.Contains(target, ":") || net.ParseIP(target) != nil {
		return []string{client.HostPort(target)}, nil
	}
	if target == "" {
		found, err := discovery.Browse(ctx, lookupTime)
		if err != nil {
			return nil, fmt.Errorf("LAN discovery failed (%v); pass an address", err)
		}
		switch len(found) {
		case 0:
			return nil, errors.New("no fleet daemons found on the LAN; pass an address (host or host:port)")
		case 1:
			return foundAddrs(found[0]), nil
		default:
			names := make([]string, len(found))
			for i, f := range found {
				names[i] = f.Name
			}
			return nil, fmt.Errorf("several daemons found (%s); pass a name or address", strings.Join(names, ", "))
		}
	}
	// Nothing found, or no network to look on: the name may still resolve.
	found, _ := discovery.BrowseAll(ctx, lookupTime, webPorts())
	f, ok, err := matchFound(found, target)
	switch {
	case err != nil:
		return nil, err
	case !ok:
		return []string{client.HostPort(target)}, nil
	case f.Port == 0:
		return nil, fmt.Errorf("%s does not accept paired devices: its daemon runs with listen off", f.Name)
	}
	return foundAddrs(f), nil
}

// webPorts are the dashboard ports daemons on the tailnet are looked for on.
func webPorts() []int {
	own := ""
	if cfg, err := config.Load(); err == nil {
		_, own, _ = net.SplitHostPort(cfg.Web)
	}
	return web.Ports(own)
}

// matchFound picks the daemon target names: by its name, else its host name
// (whole or its first label), else the start of its server id, in any case.
func matchFound(found []discovery.Found, target string) (f discovery.Found, ok bool, err error) {
	target = strings.TrimSuffix(target, ".")
	for _, match := range []func(discovery.Found) bool{
		func(f discovery.Found) bool {
			return strings.EqualFold(f.Name, target) || strings.EqualFold(f.Instance, target)
		},
		func(f discovery.Found) bool {
			short, _, _ := strings.Cut(f.Host, ".")
			return strings.EqualFold(f.Host, target) || strings.EqualFold(short, target)
		},
		func(f discovery.Found) bool {
			return len(target) >= minIDPrefix && strings.HasPrefix(f.ServerID, strings.ToLower(target))
		},
	} {
		var hits []discovery.Found
		for _, f := range found {
			if match(f) {
				hits = append(hits, f)
			}
		}
		switch len(hits) {
		case 0:
			continue
		case 1:
			return hits[0], true, nil
		}
		names := make([]string, len(hits))
		for i, f := range hits {
			names[i] = f.Name + " " + shortID(f.ServerID)
		}
		return discovery.Found{}, false, fmt.Errorf("%q names several daemons (%s); pass the id or an address", target, strings.Join(names, ", "))
	}
	return discovery.Found{}, false, nil
}

// foundAddrs lists the addresses to reach f at, none when it takes no
// paired devices.
func foundAddrs(f discovery.Found) []string {
	if f.Port == 0 {
		return nil
	}
	out := make([]string, len(f.Addrs))
	for i, ip := range f.Addrs {
		out[i] = net.JoinHostPort(ip, strconv.Itoa(f.Port))
	}
	return out
}

// fingerprintCheck returns the server check for `fleet connect`: the
// --fingerprint value if given, else an interactive confirmation.
func fingerprintCheck(cmd *cobra.Command, want string) (func(string) error, error) {
	if want != "" {
		return client.MatchFingerprint(want)
	}
	in, ok := cmd.InOrStdin().(*os.File)
	if !ok || !term.IsTerminal(int(in.Fd())) {
		return nil, errors.New("pass --fingerprint with the server fingerprint shown by `fleet pair` (it is checked before the code is sent)")
	}
	return func(serverID string) error {
		fmt.Fprintf(cmd.ErrOrStderr(), "Server fingerprint: %s\nDoes it match the fingerprint shown by `fleet pair`? [y/N] ", fingerprint(serverID))
		line, _ := bufio.NewReader(in).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			return client.ErrFingerprintRejected
		}
		return nil
	}, nil
}

// pairAny tries each address until one is reachable. Rejections by the
// daemon, failed server proofs and rejected fingerprints are final.
func pairAny(ctx context.Context, addrs []string, code, name string, dev *identity.Device, verify func(string) error) (identity.KnownServer, error) {
	var lastErr error = errors.New("no address to try")
	for _, addr := range addrs {
		known, err := client.PairVerify(ctx, addr, code, name, dev, verify)
		if err == nil {
			return known, nil
		}
		var e *client.Error
		if errors.As(err, &e) || errors.Is(err, client.ErrServerProof) || errors.Is(err, client.ErrFingerprintRejected) || ctx.Err() != nil {
			return identity.KnownServer{}, err
		}
		lastErr = err
	}
	return identity.KnownServer{}, lastErr
}

func newDiscoverCmd() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "discover",
		Short: "List fleet daemons on the LAN and the tailnet",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			found, err := discovery.BrowseAll(cmd.Context(), timeout, webPorts())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(found) == 0 {
				fmt.Fprintln(out, "no fleet daemons found")
				return nil
			}
			slices.SortFunc(found, func(a, b discovery.Found) int {
				return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ServerID, b.ServerID))
			})
			store, err := client.OpenServers()
			if err != nil {
				return err
			}
			t := newTable(out, "NAME", "ID", "ADDRESS", "PAIRED")
			for _, f := range found {
				addr := "-"
				if as := foundAddrs(f); len(as) > 0 {
					addr = as[0]
				}
				_, paired := store.Find(f.ServerID)
				t.row(orDash(f.Name), orDash(shortID(f.ServerID)), addr, yesNo(paired && f.ServerID != ""))
			}
			t.flush()
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", lookupTime, "how long to listen for answers")
	return cmd
}

func newServersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "servers",
		Short: "List remote daemons this machine is paired with",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := client.OpenServers()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			list := store.List()
			if len(list) == 0 {
				fmt.Fprintln(out, "no paired servers (pair with: fleet connect <addr> --code XXXX-XXXX)")
				return nil
			}
			t := newTable(out, "NAME", "ID", "ADDRESS", "PAIRED")
			for _, k := range list {
				t.row(orDash(k.Name), shortID(k.ID), orDash(k.Address), age(k.PairedAt.UnixMilli())+" ago")
			}
			t.flush()
			return nil
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:     "rm <name|id>",
		Aliases: []string{"remove"},
		Short:   "Forget a paired server (revoke this device on the server with `fleet devices revoke`)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := client.OpenServers()
			if err != nil {
				return err
			}
			k, ok := client.FindServer(store, args[0])
			if !ok {
				return fmt.Errorf("unknown server %q", args[0])
			}
			if err := store.Remove(k.ID); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "forgot %s (%s)\n", k.Name, shortID(k.ID))
			return nil
		},
	})
	return cmd
}

func newDevicesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "devices",
		Short: "List devices paired with the daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				devs, err := c.ListDevices(ctx)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if len(devs) == 0 {
					fmt.Fprintln(out, "no paired devices (pair one with: fleet pair)")
					return nil
				}
				t := newTable(out, "ID", "NAME", "PLATFORM", "PAIRED", "LAST SEEN", "CONNECTED")
				for _, d := range devs {
					seen := "-"
					if d.LastSeenAtMs > 0 {
						seen = age(d.LastSeenAtMs) + " ago"
					}
					t.row(shortID(d.Id), orDash(d.Name), orDash(d.Platform), age(d.PairedAtMs)+" ago", seen, yesNo(d.Connected))
				}
				t.flush()
				return nil
			})
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "revoke <id|name>",
		Short: "Unpair a device; it must pair again to reconnect",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				if err := c.RevokeDevice(ctx, args[0]); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "revoked %s\n", args[0])
				return nil
			})
		},
	})
	return cmd
}
