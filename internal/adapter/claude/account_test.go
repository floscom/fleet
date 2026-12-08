package claude

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	c := &claude{}
	if a, err := c.Account(); a != nil || err != nil {
		t.Fatalf("no config: %+v, %v", a, err)
	}
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"projects":{}}`)
	if a, err := c.Account(); a != nil || err != nil {
		t.Fatalf("api key login: %+v, %v", a, err)
	}
	write(`{"oauthAccount":{"emailAddress":"a@example.com","organizationName":"a@example.com's Organization"}}`)
	if a, err := c.Account(); err != nil || a == nil || a.Email != "a@example.com" || a.Org != "" {
		t.Fatalf("personal: %+v, %v", a, err)
	}
	write(`{"oauthAccount":{"emailAddress":"a@example.com","organizationName":"Acme"}}`)
	if a, err := c.Account(); err != nil || a == nil || a.Org != "Acme" {
		t.Fatalf("team: %+v, %v", a, err)
	}
}
