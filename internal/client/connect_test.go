package client

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/identity"
)

func TestRoutes(t *testing.T) {
	home := []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
	addrs := []string{"192.168.1.5:7420", "10.0.0.5:7420", "100.79.0.1:7420"}
	for name, tt := range map[string]struct {
		address string
		addrs   []string
		nets    []netip.Prefix
		want    []string
	}{
		"same network":        {"studio:7420", addrs, home, []string{"192.168.1.5:7420", "studio:7420", "100.79.0.1:7420"}},
		"elsewhere":           {"studio:7420", addrs, nil, []string{"studio:7420", "100.79.0.1:7420"}},
		"paired on the LAN":   {"192.168.1.5:7420", addrs, home, []string{"192.168.1.5:7420", "100.79.0.1:7420"}},
		"has a new address":   {"192.168.1.9:7420", addrs, home, []string{"192.168.1.9:7420", "192.168.1.5:7420", "100.79.0.1:7420"}},
		"an older fleet":      {"100.79.0.1:7420", nil, home, []string{"100.79.0.1:7420"}},
		"no address was kept": {"", nil, home, nil},
	} {
		if got := routes(identity.KnownServer{Address: tt.address, Addrs: tt.addrs}, tt.nets); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}

func TestDialFirst(t *testing.T) {
	ctx := ctxT(t)
	up := &Client{}
	down := errors.New("no route to host")
	refused := &Error{Code: fleetv1.ErrorCode_ERROR_CODE_UNAUTHENTICATED}
	var tried []string
	dial := func(_ context.Context, addr string) (*Client, error) {
		tried = append(tried, addr) // one at a time: each fails or answers at once
		switch addr {
		case "up":
			return up, nil
		case "refuses":
			return nil, refused
		}
		return nil, down
	}
	start := time.Now()
	if c, err := dialFirst(ctx, []string{"down", "up", "never"}, dial); c != up || err != nil || !reflect.DeepEqual(tried, []string{"down", "up"}) {
		t.Fatalf("got %v %v after %v", c, err, tried)
	}
	if d := time.Since(start); d >= connectHeadStart {
		t.Errorf("waited %v after an address that failed at once", d)
	}
	if _, err := dialFirst(ctx, []string{"refuses", "up"}, dial); err != error(refused) {
		t.Errorf("refusal: %v", err)
	}
	if _, err := dialFirst(ctx, []string{"down", "down"}, dial); err != down {
		t.Errorf("all down: %v", err)
	}

	// An address that swallows the dial does not hold up the next one.
	stopped := make(chan struct{})
	start = time.Now()
	c, err := dialFirst(ctx, []string{"silent", "up"}, func(ctx context.Context, addr string) (*Client, error) {
		if addr == "silent" {
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		}
		return up, nil
	})
	if c != up || err != nil || time.Since(start) > 10*connectHeadStart {
		t.Fatalf("silent first: %v %v after %v", c, err, time.Since(start))
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("the dial that lost goes on")
	}
}

// Connect keeps where the server says it takes connections, and gets there
// when the address it paired with is gone.
func TestConnectLearnsAddrs(t *testing.T) {
	const code = "ABCD-EFGH"
	addr, _, _ := remoteFake(t, code, false)
	home := t.TempDir()
	t.Setenv("FLEET_HOME", home)
	dev, err := LoadDevice()
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t)
	known, err := Pair(ctx, addr, code, "laptop", dev)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "servers.json")
	store, err := identity.OpenServerStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(known); err != nil {
		t.Fatal(err)
	}
	c, err := Connect(ctx, "fake")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if store, err = identity.OpenServerStore(path); err != nil {
		t.Fatal(err)
	}
	if k, _ := store.Find("fake"); !reflect.DeepEqual(k.Addrs, []string{"100.79.0.1:7420"}) || k.Address != addr {
		t.Fatalf("kept %+v", k)
	}
}
