package daemon

// Secrets the user shares with an agent, such as an API key it needs: each
// goes into a file of its own in the agent's state dir, holding just the
// value, and the agent is told the file's path instead of the value. The
// values stay out of its conversation (and so out of the transcript and
// the model's context, unless the agent reads them in), out of agents.json
// and out of the logs; only their names are kept. They are deleted when the
// agent ends.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	// secretsDir is the subdirectory of an agent's state dir for secrets
	// (FLEET_SECRETS in its session).
	secretsDir = "secrets"
	// maxSecret caps one secret's value.
	maxSecret = 64 << 10
	// maxSecrets caps the secrets of one agent.
	maxSecrets = 50
	// secretHint follows the lines naming the files of shared secrets.
	secretHint = `(Shared secrets: each file holds just the value. Use it where a command needs it, e.g. "$(cat <file>)", but never print it, commit it or repeat it in the chat.)`
)

// secretName is what a secret may be called: an environment variable's
// name, which is a safe file name too.
var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// secretLine matches a line of secretText naming a secret's file.
var secretLine = regexp.MustCompile(`^Secret [A-Za-z_][A-Za-z0-9_]*: /`)

// checkSecrets validates secrets to share, before anything is written.
func checkSecrets(secrets []*fleetv1.Secret) error {
	seen := map[string]bool{}
	for _, s := range secrets {
		name := s.GetName()
		switch {
		case !secretName.MatchString(name):
			return errf(codeInvalid, "secret name %q: use letters, digits and _, not starting with a digit, at most 64 characters", name)
		case seen[name]:
			return errf(codeInvalid, "secret %s is given twice", name)
		case len(s.GetValue()) == 0:
			return errf(codeInvalid, "secret %s is empty", name)
		case len(s.GetValue()) > maxSecret:
			return errf(codeInvalid, "secret %s is too large (at most %d KiB)", name, maxSecret>>10)
		}
		seen[name] = true
	}
	return nil
}

// writeSecrets writes secrets (checked) into the secrets dir of stateDir,
// replacing files of the same name, and returns the paths, in order.
func writeSecrets(stateDir string, secrets []*fleetv1.Secret) ([]string, error) {
	if len(secrets) == 0 {
		return nil, nil
	}
	dir := filepath.Join(stateDir, secretsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(secrets))
	for _, s := range secrets {
		p := filepath.Join(dir, s.GetName())
		if err := writeFileAtomic(p, s.GetValue()); err != nil {
			return paths, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// secretText tells an agent about secrets shared with it: a line naming
// each one's file, then secretHint. "" for none.
func secretText(secrets []*fleetv1.Secret, paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	for i, p := range paths {
		b.WriteString("Secret " + secrets[i].GetName() + ": " + p + "\n")
	}
	return b.String() + secretHint
}

// isSecretLine reports whether a line of a message is one of secretText's.
func isSecretLine(line string) bool {
	return secretLine.MatchString(line) || line == secretHint
}

// addSecretNames adds names to the sorted set have.
func addSecretNames(have []string, secrets []*fleetv1.Secret) []string {
	for _, s := range secrets {
		if !slices.Contains(have, s.GetName()) {
			have = append(have, s.GetName())
		}
	}
	slices.Sort(have)
	return have
}

// clearSecrets deletes all the secrets of a. The caller holds m.mu.
func (a *agentRec) clearSecrets() error {
	a.Secrets = nil
	return os.RemoveAll(filepath.Join(a.stateDir(), secretsDir))
}

// dropSecrets deletes the secrets of a named in names and reports whether
// any of them was there. The caller holds m.mu.
func (a *agentRec) dropSecrets(names []string) (bool, error) {
	dir := filepath.Join(a.stateDir(), secretsDir)
	dropped := false
	var errs []error
	for _, n := range names {
		if !secretName.MatchString(n) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		if i := slices.Index(a.Secrets, n); i >= 0 {
			a.Secrets = slices.Delete(a.Secrets, i, i+1)
			dropped = true
		}
	}
	return dropped, errors.Join(errs...)
}

// editSecrets serves EditSecretsRequest: deletes the secrets named in
// remove, then shares those in add with a live agent.
func (m *manager) editSecrets(req *fleetv1.EditSecretsRequest) (*fleetv1.EditSecretsResponse, error) {
	add := req.GetAdd()
	if len(add) == 0 && len(req.GetRemove()) == 0 {
		return nil, errf(codeInvalid, "add or remove is required")
	}
	if err := checkSecrets(add); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.find(req.GetAgent())
	if err != nil {
		return nil, err
	}
	if len(add) > 0 && !a.live() {
		return nil, errf(codeInvalid, "agent %s is not running", a.ID)
	}
	kept := slices.DeleteFunc(slices.Clone(a.Secrets), func(n string) bool { return slices.Contains(req.GetRemove(), n) })
	if len(addSecretNames(kept, add)) > maxSecrets {
		return nil, errf(codeInvalid, "at most %d secrets per agent", maxSecrets)
	}
	changed, err := a.dropSecrets(req.GetRemove())
	var paths []string
	if err == nil && len(add) > 0 {
		paths, err = writeSecrets(a.stateDir(), add)
		a.Secrets = addSecretNames(a.Secrets, add[:len(paths)])
		changed = changed || len(paths) > 0
	}
	if changed {
		m.saveLocked()
		m.broadcastLocked(&fleetv1.Event{Kind: &fleetv1.Event_AgentUpserted{AgentUpserted: a.proto()}})
	}
	if err != nil {
		m.d.log.Warn("writing an agent's secrets failed", "agent", a.ID, "err", err)
		return nil, errf(codeInternal, "secrets: %v", err)
	}
	return &fleetv1.EditSecretsResponse{Agent: a.proto(), Text: secretText(add, paths), Paths: paths}, nil
}
