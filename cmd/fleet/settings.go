package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/client"
)

func newSettingsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "settings [<name> on|off]",
		Short: "Show or change the daemon's settings",
		Long: `settings shows the settings of the daemon that can be changed while it
runs, or changes one (it is kept in config.toml):

  pull-on-start  Before an agent starts in a git checkout the daemon
                 fetches. If the branch is behind its remote, the first
                 prompt asks the agent to pull before anything else.
                 Default on.`,
		Example: `  fleet settings
  fleet settings pull-on-start off
  fleet -H studio settings pull-on-start on`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return errors.New("want no arguments, or a setting and on or off")
			}
			return nil
		},
		ValidArgs: []string{"pull-on-start"},
		RunE: func(cmd *cobra.Command, args []string) error {
			req := &fleetv1.SettingsRequest{}
			if len(args) == 2 {
				var on bool
				switch args[1] {
				case "on", "true":
					on = true
				case "off", "false":
				default:
					return fmt.Errorf("%s: want on or off, not %q", args[0], args[1])
				}
				if args[0] != "pull-on-start" && args[0] != "pull_on_start" {
					return fmt.Errorf("no setting %q: see fleet settings --help", args[0])
				}
				req.PullOnStart = &on
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				s, err := c.Settings(ctx, req)
				if client.Code(err) == fleetv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT {
					return errors.New("this daemon is too old for settings: update it with fleet update")
				}
				if err != nil {
					return err
				}
				state := "off"
				if s.GetPullOnStart() {
					state = "on"
				}
				t := newTable(cmd.OutOrStdout(), "SETTING", "VALUE")
				t.row("pull-on-start", state)
				t.flush()
				return nil
			})
		},
	}
}
