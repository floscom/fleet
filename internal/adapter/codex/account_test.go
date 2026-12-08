package codex

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	c := New("", nil).(*codex)
	if a, err := c.Account(); a != nil || err != nil {
		t.Fatalf("no login: %+v, %v", a, err)
	}
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"OPENAI_API_KEY":"sk-x","tokens":null}`)
	if a, err := c.Account(); a != nil || err != nil {
		t.Fatalf("api key: %+v, %v", a, err)
	}
	jwt := func(claims string) string {
		return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
	}
	write(`{"tokens":{"id_token":"` + jwt(`{"email":"a@example.com","https://api.openai.com/auth":{"organizations":[{"title":"Personal","is_default":true}]}}`) + `"}}`)
	if a, err := c.Account(); err != nil || a == nil || a.Email != "a@example.com" || a.Org != "" {
		t.Fatalf("personal: %+v, %v", a, err)
	}
	write(`{"tokens":{"id_token":"` + jwt(`{"email":"a@example.com","https://api.openai.com/auth":{"organizations":[{"title":"Other"},{"title":"Acme","is_default":true}]}}`) + `"}}`)
	if a, err := c.Account(); err != nil || a == nil || a.Org != "Acme" {
		t.Fatalf("workspace: %+v, %v", a, err)
	}
	write(`{"tokens":{"id_token":"nope"}}`)
	if _, err := c.Account(); err == nil {
		t.Fatal("bad token: no error")
	}
}
