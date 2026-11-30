package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/client"
)

// maxSecretInput caps what is read for one secret; the daemon takes at
// most 64 KiB and says so.
const maxSecretInput = 1 << 20

// secretName is what the daemon takes as a secret's name, checked before
// the value is asked for.
var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

func newSecretCmd() *cobra.Command {
	var (
		file          string
		fromEnv, del  bool
		noTell, quiet bool
	)
	cmd := &cobra.Command{
		Use:   "secret <agent> [name]",
		Short: "Share a secret (an API key, a password) with an agent, as a file",
		Long: `Share a secret with a running agent without putting it into its chat.
The daemon writes the value to a file of its own on the agent's machine
(mode 0600, in the agent's state dir; FLEET_SECRETS in its session, and
visible in its sandbox) and the agent is told the file's path and to use
it without printing it: once it is done with its turn, as a queued
message (--no-tell leaves that out). Its chat, the transcript and the
daemon's records only ever see the name. A secret of the same name is
replaced. The secrets are deleted when the agent ends.

The value comes from --file, from the environment variable of the same
name with --env, or from standard input: typed without echo on a
terminal, else read to the end with one final line break dropped. It is
never taken from the command line, where other users and the shell's
history would see it.

The name is like an environment variable's (letters, digits, _), at most
64 characters; the value at most 64 KiB, 50 secrets per agent. Without a
name, lists the names of the agent's secrets.`,
		Example: `  fleet secret claude-api-1 STRIPE_KEY            (asks for the value)
  fleet secret claude-api-1 GCP_CREDENTIALS --file key.json
  fleet secret claude-api-1 GITHUB_TOKEN --env
  pass show cloudflare | fleet secret claude-api-1 CF_TOKEN
  fleet secret claude-api-1
  fleet secret claude-api-1 STRIPE_KEY --delete`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(args) == 1 {
				if del || file != "" || fromEnv || noTell {
					return errors.New("name the secret")
				}
				return withClient(cmd, func(ctx context.Context, c *client.Client) error {
					a, err := findAgent(ctx, c, args[0])
					if err != nil {
						return err
					}
					if len(a.Secrets) == 0 {
						fmt.Fprintf(out, "%s has no secrets\n", a.Name)
					}
					for _, n := range a.Secrets {
						fmt.Fprintln(out, n)
					}
					return nil
				})
			}
			name := args[1]
			if !secretName.MatchString(name) {
				return fmt.Errorf("secret name %q: use letters, digits and _, not starting with a digit, at most 64 characters", name)
			}
			if del {
				if file != "" || fromEnv || noTell {
					return errors.New("--delete takes no value")
				}
				return withClient(cmd, func(ctx context.Context, c *client.Client) error {
					r, err := c.EditSecrets(ctx, &fleetv1.EditSecretsRequest{Agent: args[0], Remove: []string{name}})
					if err != nil {
						return err
					}
					if !quiet {
						fmt.Fprintf(out, "deleted %s of %s\n", name, r.GetAgent().GetName())
					}
					return nil
				})
			}
			value, err := secretValue(cmd, name, file, fromEnv)
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				r, err := c.EditSecrets(ctx, &fleetv1.EditSecretsRequest{Agent: args[0], Add: []*fleetv1.Secret{{Name: name, Value: value}}})
				if err != nil {
					return err
				}
				a := r.GetAgent()
				path := strings.Join(r.GetPaths(), "")
				if noTell {
					if !quiet {
						fmt.Fprintf(out, "shared %s with %s: %s\n", name, a.GetName(), path)
					}
					return nil
				}
				if _, err := c.EditQueue(ctx, &fleetv1.EditQueueRequest{Agent: a.GetId(), Op: &fleetv1.EditQueueRequest_Add{Add: r.GetText()}}); err != nil {
					return fmt.Errorf("shared %s as %s, but could not tell %s: %w", name, path, a.GetName(), err)
				}
				if !quiet {
					fmt.Fprintf(out, "shared %s with %s: %s\n%s is told once it is done with its turn\n", name, a.GetName(), path, a.GetName())
				}
				return nil
			})
		},
	}
	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "read the value from this file, exactly as it is")
	f.BoolVar(&fromEnv, "env", false, "take the value from the environment variable of the same name")
	f.BoolVar(&noTell, "no-tell", false, "only write the file; do not tell the agent")
	f.BoolVarP(&del, "delete", "d", false, "delete the secret")
	f.BoolVarP(&quiet, "quiet", "q", false, "print nothing on success")
	return cmd
}

// secretValue reads the value of secret name from file, the environment
// or standard input.
func secretValue(cmd *cobra.Command, name, file string, fromEnv bool) ([]byte, error) {
	switch {
	case file != "" && fromEnv:
		return nil, errors.New("--file and --env contradict each other")
	case file != "":
		return readSecretFile(file)
	case fromEnv:
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			return nil, fmt.Errorf("$%s is not set", name)
		}
		return []byte(v), nil
	}
	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprintf(cmd.ErrOrStderr(), "Value of %s (not shown): ", name)
		v, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return nil, err
		}
		if len(v) == 0 {
			return nil, errors.New("no value given")
		}
		return v, nil
	}
	v, err := io.ReadAll(io.LimitReader(in, maxSecretInput+1))
	if err != nil {
		return nil, err
	}
	if len(v) > maxSecretInput {
		return nil, errors.New("the value is too large")
	}
	v = bytes.TrimSuffix(v, []byte("\n"))
	v = bytes.TrimSuffix(v, []byte("\r"))
	if len(v) == 0 {
		return nil, errors.New("no value on standard input")
	}
	return v, nil
}

// readSecretFile reads the value of a secret from path.
func readSecretFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	v, err := io.ReadAll(io.LimitReader(f, maxSecretInput+1))
	if err != nil {
		return nil, err
	}
	if len(v) > maxSecretInput {
		return nil, fmt.Errorf("%s is too large for a secret", path)
	}
	return v, nil
}

// parseRunSecret parses a --secret of fleet run: NAME takes the value of
// the environment variable NAME, NAME=PATH the content of the file PATH.
func parseRunSecret(s string) (*fleetv1.Secret, error) {
	name, path, isFile := strings.Cut(s, "=")
	if !secretName.MatchString(name) {
		return nil, fmt.Errorf("--secret %s: use letters, digits and _ in the name, not starting with a digit", name)
	}
	if !isFile {
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			return nil, fmt.Errorf("--secret %s: $%s is not set (or give NAME=FILE)", name, name)
		}
		return &fleetv1.Secret{Name: name, Value: []byte(v)}, nil
	}
	v, err := readSecretFile(path)
	if err != nil {
		return nil, fmt.Errorf("--secret %s: %w", name, err)
	}
	return &fleetv1.Secret{Name: name, Value: v}, nil
}
