package codex

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"fleet/internal/adapter"
)

var _ adapter.Accounter = (*codex)(nil)

// Account implements adapter.Accounter: Codex keeps the ChatGPT login's ID
// token in auth.json, whose claims name the account. The token is only
// decoded, not verified: it is the CLI's own file.
func (c *codex) Account() (*adapter.Account, error) {
	raw, err := os.ReadFile(c.AuthFile(""))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseAccount(raw)
}

func parseAccount(raw []byte) (*adapter.Account, error) {
	var auth struct {
		Tokens *struct {
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &auth); err != nil {
		return nil, fmt.Errorf("reading the login: %w", err)
	}
	if auth.Tokens == nil || auth.Tokens.IDToken == "" {
		return nil, nil
	}
	parts := strings.Split(auth.Tokens.IDToken, ".")
	if len(parts) != 3 {
		return nil, errors.New("reading the login: the ID token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, fmt.Errorf("reading the login: %w", err)
	}
	var claims struct {
		Email string `json:"email"`
		Auth  struct {
			Orgs []struct {
				Title     string `json:"title"`
				IsDefault bool   `json:"is_default"`
			} `json:"organizations"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("reading the login: %w", err)
	}
	if claims.Email == "" {
		return nil, nil
	}
	a := &adapter.Account{Email: claims.Email}
	for _, o := range claims.Auth.Orgs {
		if o.IsDefault && o.Title != "Personal" {
			a.Org = o.Title
		}
	}
	return a, nil
}
