package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/config"
)

func secretsReq(r *fleetv1.EditSecretsRequest) *fleetv1.ClientMessage {
	return &fleetv1.ClientMessage{Msg: &fleetv1.ClientMessage_EditSecrets{EditSecrets: r}}
}

func sec(name, value string) *fleetv1.Secret {
	return &fleetv1.Secret{Name: name, Value: []byte(value)}
}

func TestSecrets(t *testing.T) {
	e := newEnv(t)
	c := e.dialUnix()
	out := t.TempDir()
	a := c.run(&fleetv1.RunAgentRequest{
		Root: "code", Prompt: "deploy the worker", Secrets: []*fleetv1.Secret{sec("CF_TOKEN", "cf-1\n")},
		ExtraArgs: []string{`printf %s "$TEST_PROMPT" >` + filepath.Join(out, "prompt") + `; printf %s "$FLEET_SECRETS" >` + filepath.Join(out, "dir") + `; sleep 60`},
	})
	dir := config.Path("agents", a.GetId(), secretsDir)
	var prompt, envDir []byte
	waitFor(t, "the agent's prompt", func() bool {
		prompt, _ = os.ReadFile(filepath.Join(out, "prompt"))
		envDir, _ = os.ReadFile(filepath.Join(out, "dir"))
		return len(prompt) > 0 && len(envDir) > 0
	})
	tok := filepath.Join(dir, "CF_TOKEN")
	if want := "deploy the worker\n\nSecret CF_TOKEN: " + tok + "\n" + secretHint; string(prompt) != want {
		t.Fatalf("prompt %q, want %q", prompt, want)
	}
	if string(envDir) != dir {
		t.Fatalf("FLEET_SECRETS %q, want %q", envDir, dir)
	}
	checkSecret := func(name, want string) {
		t.Helper()
		p := filepath.Join(dir, name)
		got, err := os.ReadFile(p)
		fi, _ := os.Stat(p)
		if err != nil || string(got) != want || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %q %v %v", name, got, err, fi)
		}
	}
	checkSecret("CF_TOKEN", "cf-1\n")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("secrets dir: %v %v", fi, err)
	}
	if !slices.Equal(a.GetSecrets(), []string{"CF_TOKEN"}) {
		t.Fatalf("names at start: %v", a.GetSecrets())
	}

	// Shared later: replaced, added, named in the text, sorted.
	r := c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetName(), Add: []*fleetv1.Secret{sec("DB_URL", "postgres://x"), sec("CF_TOKEN", "cf-2")}})).GetEditSecrets()
	if want := "Secret DB_URL: " + filepath.Join(dir, "DB_URL") + "\nSecret CF_TOKEN: " + tok + "\n" + secretHint; r.GetText() != want {
		t.Fatalf("text %q, want %q", r.GetText(), want)
	}
	if !slices.Equal(r.GetPaths(), []string{filepath.Join(dir, "DB_URL"), tok}) {
		t.Fatalf("paths: %v", r.GetPaths())
	}
	if !slices.Equal(r.GetAgent().GetSecrets(), []string{"CF_TOKEN", "DB_URL"}) {
		t.Fatalf("names: %v", r.GetAgent().GetSecrets())
	}
	checkSecret("CF_TOKEN", "cf-2")
	checkSecret("DB_URL", "postgres://x")
	// Another one leaves those alone.
	r = c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Add: []*fleetv1.Secret{sec("API_KEY", "k")}})).GetEditSecrets()
	if !slices.Equal(r.GetAgent().GetSecrets(), []string{"API_KEY", "CF_TOKEN", "DB_URL"}) {
		t.Fatalf("names after one more: %v", r.GetAgent().GetSecrets())
	}
	checkSecret("CF_TOKEN", "cf-2")
	checkSecret("DB_URL", "postgres://x")
	checkSecret("API_KEY", "k")

	// Nothing of the values is kept but in their files.
	b, _ := os.ReadFile(config.Path("agents.json"))
	if strings.Contains(string(b), "cf-2") || strings.Contains(string(b), "postgres://x") || !strings.Contains(string(b), "DB_URL") {
		t.Fatalf("agents.json: %s", b)
	}

	for _, bad := range [][]*fleetv1.Secret{
		{sec("1X", "v")}, {sec("A-B", "v")}, {sec("../x", "v")}, {sec("", "v")}, {sec(strings.Repeat("A", 65), "v")},
		{sec("EMPTY", "")}, {sec("BIG", strings.Repeat("x", maxSecret+1))}, {sec("TWICE", "a"), sec("TWICE", "b")},
	} {
		c.fails(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Add: bad}), codeInvalid)
	}
	c.fails(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId()}), codeInvalid)
	c.fails(secretsReq(&fleetv1.EditSecretsRequest{Agent: "nope", Remove: []string{"X"}}), codeNotFound)
	if _, err := os.Stat(filepath.Join(out, "x")); !os.IsNotExist(err) {
		t.Fatal("a secret was written outside its dir")
	}

	r = c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Remove: []string{"CF_TOKEN", "API_KEY", "UNKNOWN", "../agents.json"}})).GetEditSecrets()
	if r.GetText() != "" || !slices.Equal(r.GetAgent().GetSecrets(), []string{"DB_URL"}) {
		t.Fatalf("after remove: %v", r)
	}
	if _, err := os.Stat(tok); !os.IsNotExist(err) {
		t.Fatalf("removed secret still there: %v", err)
	}

	// An agent that ends loses its secrets.
	c.ok(killReq(&fleetv1.KillAgentRequest{Agent: a.GetId()}))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("secrets dir after the end: %v", err)
	}
	if got := c.agent(a.GetId()); len(got.GetSecrets()) != 0 {
		t.Fatalf("names after the end: %v", got.GetSecrets())
	}
	c.fails(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Add: []*fleetv1.Secret{sec("K", "v")}}), codeInvalid)
	c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Remove: []string{"DB_URL"}}))

	// Without a prompt the text goes to the system prompt, here (no
	// Instructions) before the prompt.
	b2 := c.run(&fleetv1.RunAgentRequest{
		Root: "code", Secrets: []*fleetv1.Secret{sec("K", "v")},
		ExtraArgs: []string{`printf %s "$TEST_PROMPT" >` + filepath.Join(out, "prompt2") + `; sleep 60`},
	})
	waitFor(t, "the second agent's prompt", func() bool {
		prompt, _ = os.ReadFile(filepath.Join(out, "prompt2"))
		return len(prompt) > 0
	})
	if want := "Secret K: " + config.Path("agents", b2.GetId(), secretsDir, "K") + "\n" + secretHint; string(prompt) != want {
		t.Fatalf("prompt without one %q, want %q", prompt, want)
	}
	c.fails(runReq(&fleetv1.RunAgentRequest{Root: "code", Secrets: []*fleetv1.Secret{sec("no good", "v")}}), codeInvalid)
}

func TestSecretsCap(t *testing.T) {
	e := newEnv(t)
	c := e.dialUnix()
	a := c.run(&fleetv1.RunAgentRequest{Root: "code"})
	var add []*fleetv1.Secret
	for i := range maxSecrets {
		add = append(add, sec("S"+strings.Repeat("_", i), "v"))
	}
	c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Add: add}))
	c.fails(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Add: []*fleetv1.Secret{sec("ONE_MORE", "v")}}), codeInvalid)
	// Replacing one, or one out for one in, still fits.
	c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Add: []*fleetv1.Secret{sec("S", "w")}}))
	r := c.ok(secretsReq(&fleetv1.EditSecretsRequest{Agent: a.GetId(), Remove: []string{"S"}, Add: []*fleetv1.Secret{sec("ONE_MORE", "v")}})).GetEditSecrets()
	if n := len(r.GetAgent().GetSecrets()); n != maxSecrets || slices.Contains(r.GetAgent().GetSecrets(), "S") {
		t.Fatalf("%d secrets: %v", n, r.GetAgent().GetSecrets())
	}
}
