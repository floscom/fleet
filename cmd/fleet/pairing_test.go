package main

import (
	"slices"
	"strings"
	"testing"

	"fleet/internal/discovery"
)

func TestPairTarget(t *testing.T) {
	const name, ts = "mac.fritz.box", "100.0.0.1"
	for _, tt := range []struct {
		listen, tailnet string
		target          string
		note            string // the address the note names, "" for no note
	}{
		{"0.0.0.0:7420", ts, ts, name},
		{":7420", ts, ts, name},
		{"[::]:7420", ts, ts, name},
		{"0.0.0.0:7500", ts, ts + ":7500", name + ":7500"},
		{"0.0.0.0:7500", "fd7a::1", "[fd7a::1]:7500", name + ":7500"},
		{"0.0.0.0:7420", "", name, ""},
		{"0.0.0.0:7500", "", name + ":7500", ""},
		// Bound to one address: the tailnet one does not reach it.
		{"192.168.1.20:7420", ts, "192.168.1.20", ""},
		{ts + ":7500", ts, ts + ":7500", ""},
		{"127.0.0.1:7420", ts, name, ""},
		{"mac.lan:7420", ts, name, ""},
		{"bad", ts, name, ""},
	} {
		target, note := pairTarget(tt.listen, name, tt.tailnet)
		if target != tt.target || (note == "") != (tt.note == "") || !strings.Contains(note, tt.note) {
			t.Errorf("pairTarget(%q, %q) = %q, %q; want %q, note on %q", tt.listen, tt.tailnet, target, note, tt.target, tt.note)
		}
	}
}

func TestMatchFound(t *testing.T) {
	found := []discovery.Found{
		{Name: "Flos-MacBook-Pro.fritz.box", ServerID: "13592f780551", Host: "macbook-m5.tail.ts.net", Addrs: []string{"100.0.0.5"}, Port: 7420},
		{Name: "studio", ServerID: "8b908a3b7028", Host: "studio.local", Addrs: []string{"192.168.1.5", "fd7a::5"}, Port: 7500},
		{Name: "macbook-m5", ServerID: "35b48a1b4ef3", Host: "other.tail.ts.net", Addrs: []string{"100.0.0.6"}},
		{Name: "twin", ServerID: "aaaaaa111111", Host: "a.tail.ts.net"},
		{Name: "twin", ServerID: "aaaaaa222222", Host: "b.tail.ts.net"},
	}
	for target, want := range map[string]string{
		"Flos-MacBook-Pro.fritz.box": "13592f780551",
		"flos-macbook-pro.fritz.box": "13592f780551",
		"macbook-m5.tail.ts.net.":    "13592f780551",
		"macbook-m5":                 "35b48a1b4ef3", // a name wins over a host name
		"studio":                     "8b908a3b7028",
		"13592F":                     "13592f780551",
		"aaaaaa2":                    "aaaaaa222222",
		"13592":                      "", // too short for an id
		"nobody":                     "",
	} {
		f, ok, err := matchFound(found, target)
		if err != nil || ok != (want != "") || f.ServerID != want {
			t.Errorf("matchFound(%q) = %q %v %v, want %q", target, f.ServerID, ok, err, want)
		}
	}
	for _, target := range []string{"twin", "aaaaaa"} {
		if _, ok, err := matchFound(found, target); ok || err == nil || !strings.Contains(err.Error(), "several") {
			t.Errorf("matchFound(%q) = %v %v, want an error naming both", target, ok, err)
		}
	}
	if got, want := foundAddrs(found[1]), []string{"192.168.1.5:7500", "[fd7a::5]:7500"}; !slices.Equal(got, want) {
		t.Errorf("foundAddrs = %v, want %v", got, want)
	}
	if got := foundAddrs(found[2]); got != nil {
		t.Errorf("foundAddrs with listen off = %v, want none", got)
	}
}
