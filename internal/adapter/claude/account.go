package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"fleet/internal/adapter"
)

var _ adapter.Accounter = (*claude)(nil)

// Account implements adapter.Accounter: Claude Code keeps the account it is
// logged in with as oauthAccount in its global config (~/.claude.json), on
// macOS too. Logged in with an API key, there is none.
func (c *claude) Account() (*adapter.Account, error) {
	file, err := globalConfigFile()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseAccount(raw)
}

func parseAccount(raw []byte) (*adapter.Account, error) {
	var cfg struct {
		OAuth *struct {
			Email   string `json:"emailAddress"`
			Org     string `json:"organizationName"`
			OrgType string `json:"organizationType"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("reading the config: %w", err)
	}
	o := cfg.OAuth
	if o == nil || o.Email == "" {
		return nil, nil
	}
	a := &adapter.Account{Email: o.Email, Org: o.Org}
	// A personal account's organization is "<email>'s Organization".
	if strings.HasSuffix(a.Org, "'s Organization") {
		a.Org = ""
	}
	return a, nil
}
