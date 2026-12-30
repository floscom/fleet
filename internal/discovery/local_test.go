package discovery

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

func TestIsTailnet(t *testing.T) {
	for ip, want := range map[string]bool{
		"100.64.0.1": true, "100.127.255.254": true, "100.63.0.1": false, "100.128.0.1": false,
		"fd7a:115c:a1e0::9": true, "fd7a:115c:a1e1::9": false, "::ffff:100.79.1.2": true,
		"192.168.1.5": false, "studio.local": false, "": false,
	} {
		if got := IsTailnet(ip); got != want {
			t.Errorf("IsTailnet(%q) = %v", ip, got)
		}
	}
}

// fakeInterfaces gives this machine the addresses of list (name, prefix).
func fakeInterfaces(t *testing.T, list ...[2]string) {
	old := interfaces
	t.Cleanup(func() { interfaces = old })
	interfaces = func() []ifaceAddr {
		var out []ifaceAddr
		for _, a := range list {
			out = append(out, ifaceAddr{name: a[0], tunnel: a[0] == "tailscale0" || a[0] == "wg0", prefix: netip.MustParsePrefix(a[1])})
		}
		return out
	}
}

func TestOwnAddrs(t *testing.T) {
	fakeInterfaces(t,
		[2]string{"tailscale0", "100.79.212.36/32"}, [2]string{"tailscale0", "fd7a:115c:a1e0::1/128"},
		[2]string{"wg0", "10.9.0.2/24"}, [2]string{"docker0", "172.17.0.1/16"}, [2]string{"br-07c2", "172.24.0.1/16"},
		[2]string{"en0", "fe80::1/64"}, [2]string{"en0", "2a02:1::5/64"}, [2]string{"en0", "192.168.0.156/24"}, [2]string{"en1", "192.168.0.157/24"},
	)
	if got, want := OwnAddrs(), []string{"192.168.0.156", "192.168.0.157", "2a02:1::5", "100.79.212.36", "fd7a:115c:a1e0::1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("OwnAddrs = %v, want %v", got, want)
	}
	nets := LocalNets()
	if want := []netip.Prefix{netip.MustParsePrefix("2a02:1::/64"), netip.MustParsePrefix("192.168.0.0/24")}; !reflect.DeepEqual(nets, want) {
		t.Errorf("LocalNets = %v, want %v", nets, want)
	}
	for ip, want := range map[string]bool{"192.168.0.9": true, "192.168.1.9": false, "172.17.0.1": false, "100.79.212.36": false, "2a02:1::9": true, "x": false} {
		if got := OnNets(ip, nets); got != want {
			t.Errorf("OnNets(%s) = %v", ip, got)
		}
	}
}

// helloAt serves the hello of daemon id at ip and port (0 picks one).
func helloAt(t *testing.T, ip string, port int, id string) int {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		t.Skipf("no loopback address %s here: %v", ip, err)
	}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Hello{V: 1, ID: id})
	}))
	ts.Listener.Close()
	ts.Listener = ln
	ts.Start()
	t.Cleanup(ts.Close)
	return ln.Addr().(*net.TCPAddr).Port
}

func TestPreferLocal(t *testing.T) {
	// a answers at .2, another daemon at .3, nothing at .4.
	port := helloAt(t, "127.0.0.2", 0, "a")
	helloAt(t, "127.0.0.3", port, "other")
	nets := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	tail := []string{"100.79.0.1", "fd7a:115c:a1e0::1"}
	for name, tt := range map[string]struct {
		in    Found
		want  []string
		local bool
	}{
		"told over the tailnet": {
			Found{ServerID: "a", WebPort: port, Addrs: tail, own: []string{"127.0.0.4", "127.0.0.3", "127.0.0.2", "192.168.7.1", "100.79.0.1"}},
			append([]string{"127.0.0.2"}, tail...), true,
		},
		"on another network": {
			Found{ServerID: "a", WebPort: port, Addrs: tail, own: []string{"192.168.7.1"}}, tail, false,
		},
		"heard on the LAN": {
			// What did not answer stays as a last try, someone else's goes.
			Found{ServerID: "a", WebPort: port, Addrs: []string{"127.0.0.4", "127.0.0.3", "100.79.0.1", "127.0.0.2"}},
			[]string{"127.0.0.2", "100.79.0.1", "127.0.0.4"}, true,
		},
		"without a dashboard": {
			Found{ServerID: "a", Addrs: []string{"100.79.0.1", "127.0.0.2"}}, []string{"100.79.0.1", "127.0.0.2"}, false,
		},
		"without an id": {
			Found{WebPort: port, Addrs: []string{"127.0.0.2"}}, []string{"127.0.0.2"}, false,
		},
	} {
		found := []Found{tt.in}
		before := slices.Clone(tt.in.Addrs)
		preferLocal(context.Background(), found, nets)
		if !reflect.DeepEqual(found[0].Addrs, tt.want) || found[0].Local != tt.local {
			t.Errorf("%s: %v local=%v, want %v %v", name, found[0].Addrs, found[0].Local, tt.want, tt.local)
		}
		if !reflect.DeepEqual(tt.in.Addrs, before) {
			t.Errorf("%s: input changed: %v", name, tt.in.Addrs)
		}
	}
}
