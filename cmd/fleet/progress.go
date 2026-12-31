package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/board"
	"fleet/internal/client"
)

func askProgress(ctx context.Context, c *client.Client, r *fleetv1.BoardProgressRequest) (*fleetv1.BoardResponse, error) {
	return ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Progress{Progress: r}})
}

func newProgressCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "progress",
		Short: "Show how far work is, in gauges on the dashboard",
		Long: `Cards on the dashboard's Progress page that say how far some work is, for
the people who follow it. A card has a name and any gauges you like, each a
label with a value. The value decides how it is drawn:

  Total=12/40        a bar (also 45%; words may follow: "12/40 pages")
  Left=2h            a number, drawn large
  Now="writing docs" a text

or say it in front of the label:

  ring:Tests=87%     a ring
  steps:Phase=2/4    a segment per step ("2/4 testing"), at most 20
  state:CI=failed    a state, colored by its first word: ok, done, running,
                     warn, blocked, failed, ... ("failed: 2 tests")
  bar: number: text: the others

Setting a card again changes only the gauges named and keeps how they are
drawn. Every machine of the fleet sees the same cards: they are kept with
its board (fleet board). Without a command: the cards.`,
		Example: `  fleet progress set "Shop release" Total=3/10 ring:Tests=87% state:CI=running
  fleet progress set "Shop release" Total=4/10 Now="moving the checkout"
  fleet progress set "Shop release" Now=          # drops that gauge
  fleet progress rm "Shop release"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return listProgress(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the cards with their gauges",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return listProgress(cmd, asJSON)
		},
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	var (
		note    string
		replace bool
	)
	set := &cobra.Command{
		Use:   "set <card> [[kind:]label=value...]",
		Short: "Make a card, or change its gauges",
		Long: `Make a card, or change the gauges named of the one there is: the others
stay. A gauge without a value (Now=) is dropped. fleet progress --help lists
the kinds of gauges.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.Contains(args[0], "=") {
				return fmt.Errorf("name the card first: fleet progress set \"<card>\" %q", args[0])
			}
			r := &fleetv1.BoardProgressRequest{Action: fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_SET, Names: args[:1], Replace: replace}
			for _, s := range args[1:] {
				g, err := board.ParseGauge(s)
				if err != nil {
					return err
				}
				r.Gauges = append(r.Gauges, g)
			}
			if cmd.Flags().Changed("note") {
				r.Note = proto.String(note)
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				resp, err := askProgress(ctx, c, r)
				if err != nil {
					return err
				}
				for _, p := range resp.GetProgress() {
					printCard(cmd.OutOrStdout(), p)
				}
				return nil
			})
		},
	}
	set.Flags().StringVar(&note, "note", "", `a line under the card's name ("" removes it)`)
	set.Flags().BoolVar(&replace, "replace", false, "drop the gauges not named")

	rm := &cobra.Command{
		Use:     "rm <card...>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove cards",
		Long: `Remove cards. Agents remove those they made, and those of agents that no
longer run; people remove any.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				resp, err := askProgress(ctx, c, &fleetv1.BoardProgressRequest{Action: fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_REMOVE, Names: args})
				if err != nil {
					return err
				}
				for _, p := range resp.GetProgress() {
					fmt.Fprintf(cmd.OutOrStdout(), "removed %s\n", p.GetName())
				}
				return nil
			})
		},
	}
	cmd.AddCommand(ls, set, rm)
	return cmd
}

func listProgress(cmd *cobra.Command, asJSON bool) error {
	return withClient(cmd, func(ctx context.Context, c *client.Client) error {
		resp, err := askProgress(ctx, c, &fleetv1.BoardProgressRequest{Action: fleetv1.BoardProgressAction_BOARD_PROGRESS_ACTION_LIST})
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if asJSON {
			return writeProtoJSON(out, resp.GetProgress())
		}
		if len(resp.GetProgress()) == 0 {
			fmt.Fprintln(out, `no progress cards (make one with: fleet progress set "<work>" Total=3/10)`)
		}
		for _, p := range resp.GetProgress() {
			printCard(out, p)
		}
		return nil
	})
}

// printCard writes a card: a line with its name, then one per gauge.
func printCard(out io.Writer, p *fleetv1.BoardProgress) {
	fmt.Fprintf(out, "%s (%s, %s ago)\n", p.GetName(), board.ActorName(p.GetUpdatedBy()), age(p.GetUpdatedAtMs()))
	if p.GetNote() != "" {
		fmt.Fprintf(out, "  %s\n", p.GetNote())
	}
	for _, g := range p.GetGauges() {
		fmt.Fprintf(out, "  %s:%s=%s\n", board.GaugeName(g.GetKind()), g.GetLabel(), g.GetValue())
	}
}
