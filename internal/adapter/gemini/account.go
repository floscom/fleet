package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"fleet/internal/adapter"
)

var _ adapter.Accounter = (*gemini)(nil)

// Account implements adapter.Accounter: Gemini CLI keeps the Google
// account it is logged in with as "active" in google_accounts.json.
// Logged in with an API key or Vertex AI, there is none.
func (g *gemini) Account() (*adapter.Account, error) {
	dir := geminiDir("")
	if dir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "google_accounts.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		Active string `json:"active"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("reading the accounts: %w", err)
	}
	if f.Active == "" {
		return nil, nil
	}
	return &adapter.Account{Email: f.Active}, nil
}
