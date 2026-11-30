package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestSecretValue(t *testing.T) {
	read := func(in, file string, env bool) (string, error) {
		cmd := &cobra.Command{}
		cmd.SetIn(strings.NewReader(in))
		v, err := secretValue(cmd, "FLEET_TEST_SECRET", file, env)
		return string(v), err
	}
	if v, err := read("tok-1\n", "", false); err != nil || v != "tok-1" {
		t.Fatalf("stdin: %q %v", v, err)
	}
	if v, err := read("a\nb\r\n", "", false); err != nil || v != "a\nb" {
		t.Fatalf("stdin, two lines: %q %v", v, err)
	}
	if _, err := read("\n", "", false); err == nil {
		t.Fatal("an empty value was taken")
	}
	p := filepath.Join(t.TempDir(), "key.json")
	os.WriteFile(p, []byte("{\"k\":1}\n"), 0o600)
	if v, err := read("", p, false); err != nil || v != "{\"k\":1}\n" {
		t.Fatalf("file: %q %v", v, err)
	}
	t.Setenv("FLEET_TEST_SECRET", "from-env")
	if v, err := read("", "", true); err != nil || v != "from-env" {
		t.Fatalf("env: %q %v", v, err)
	}
	if _, err := read("", p, true); err == nil {
		t.Fatal("--file and --env together")
	}

	if s, err := parseRunSecret("FLEET_TEST_SECRET"); err != nil || s.Name != "FLEET_TEST_SECRET" || string(s.Value) != "from-env" {
		t.Fatalf("run, env: %v %v", s, err)
	}
	if s, err := parseRunSecret("GCP=" + p); err != nil || s.Name != "GCP" || string(s.Value) != "{\"k\":1}\n" {
		t.Fatalf("run, file: %v %v", s, err)
	}
	if _, err := parseRunSecret("FLEET_TEST_UNSET_SECRET"); err == nil {
		t.Fatal("run, unset env taken")
	}
}
