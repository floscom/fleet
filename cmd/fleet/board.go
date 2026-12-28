package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/board"
	"fleet/internal/client"
)

// exitNothing is the exit status when nothing came, or nothing was ready.
const exitNothing = 1

func newBoardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "board",
		Short: "Projects and tasks the whole fleet shares",
		Long: `The fleet's board: projects with threads of messages, some of them tasks,
that every agent and person on every machine of the fleet sees and works
on. One machine keeps it (fleet board host --here, once, on one that is
always on); the others reach it through the fleet.

A task is claimed by whoever works on it and completed with what came of
it. Until then it is ready, waits for the tasks it needs, or is blocked on
a question. Assigned to a root (--for s3:api) fleet starts an agent there
for it as soon as it is ready; assigned to an agent it tells that agent.
What someone writes in the thread of a task goes into the session of the
agent that holds it, and its outcome into the session of the agent that
made it; @name brings in another agent.

Without a command: where the board is, and its projects.`,
		Example: `  fleet board tasks create shop "Add the Pro plan to the pricing page" --for :website
  fleet board tasks --for me
  fleet board tasks claim 12
  fleet board reply 12 "The API answers 404 for /plans, looking into it"
  fleet board tasks complete 12 "Done in branch fleet/pricing, PR #31"
  fleet board read shop`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				if err := boardStatus(ctx, cmd, c); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout())
				return boardProjects(ctx, cmd, c, false, false)
			})
		},
	}
	cmd.AddCommand(
		newBoardWhoamiCmd(), newBoardHostCmd(), newBoardProjectsCmd(), newBoardMachinesCmd(),
		newBoardReadCmd(), newBoardPostCmd(), newBoardReplyCmd(), newBoardEditCmd(),
		newBoardTasksCmd(), newBoardWaitCmd(), newBoardTailCmd(), newBoardFilesCmd(),
	)
	return cmd
}

// ask sends op to the board in the name of the agent this runs in, or of
// the person.
func ask(ctx context.Context, c *client.Client, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
	req.From = senderID()
	return c.Board(ctx, req)
}

func askStatus(ctx context.Context, c *client.Client) (*fleetv1.BoardResponse, error) {
	return ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Status{Status: &fleetv1.BoardStatusRequest{}}})
}

func boardStatus(ctx context.Context, cmd *cobra.Command, c *client.Client) error {
	r, err := askStatus(ctx, c)
	if err != nil {
		return err
	}
	st := r.GetStatus()
	if st.GetError() != "" {
		return errors.New(st.GetError())
	}
	where := st.GetKeeper()
	if st.GetHere() {
		where += " (this machine)"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "board on %s: %s\n", where, taskCounts(st.GetTasks()))
	return nil
}

// taskCounts says how many tasks are open, and in which state.
func taskCounts(n map[string]uint32) string {
	var parts []string
	for _, s := range board.OpenStates {
		if k := n[board.StateName(s)]; k > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", k, board.StateName(s)))
		}
	}
	if len(parts) == 0 {
		return "no open tasks"
	}
	return strings.Join(parts, ", ")
}

func newBoardWhoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show who you are on the board, and where it is kept",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				who, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Projects{Projects: &fleetv1.ListBoardProjectsRequest{}}})
				if err != nil {
					return err
				}
				you := who.GetYou()
				what := "a person"
				if you.GetAgentId() != "" {
					what = "agent " + you.GetAgentId() + ", in " + you.GetFolder()
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s (%s)\n", board.ActorName(you), what)
				return boardStatus(ctx, cmd, c)
			})
		},
	}
}

func newBoardHostCmd() *cobra.Command {
	var here, force bool
	cmd := &cobra.Command{
		Use:   "host",
		Short: "Show which machine keeps the board, or have this one keep it",
		Long: `Show which machine keeps the board, or with --here have this machine keep
it, in ~/.fleet/board.db. Do that once in a fleet, on a machine that is
always on: the others find it by themselves. If another machine keeps one
already, --force starts one here instead, and the fleet follows it; what is
on the old one stays in its file. To move a board, stop fleet on the old
machine, copy its board.db here first, then run --here --force.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				if !here {
					if force {
						return errors.New("--force goes with --here")
					}
					return boardStatus(ctx, cmd, c)
				}
				r, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Keep{Keep: &fleetv1.KeepBoardRequest{Force: force}}})
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s keeps the fleet's board now\n", r.GetStatus().GetKeeper())
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&here, "here", false, "have this machine keep the board")
	cmd.Flags().BoolVar(&force, "force", false, "with --here: although another machine keeps one")
	return cmd
}

// ---------------------------------------------------------------------------
// Projects and machines

func newBoardProjectsCmd() *cobra.Command {
	var all, asJSON bool
	cmd := &cobra.Command{
		Use:     "projects",
		Aliases: []string{"channels", "project"},
		Short:   "List the projects",
		Long: `List the projects. A project comes to be with the first message or task in
it; its name is lowercase, and may have parts: shop, shop/checkout.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				return boardProjects(ctx, cmd, c, all, asJSON)
			})
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "archived ones too")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	edit := func(use, done, short string, args cobra.PositionalArgs, fill func(r *fleetv1.EditBoardProjectRequest, args []string)) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.EditBoardProjectRequest{Name: args[0]}
			fill(r, args[1:])
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				_, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_EditProject{EditProject: r}})
				if err == nil {
					fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", done, r.GetName())
				}
				return err
			})
		}}
	}
	create := edit("create <project> [description...]", "created", "Create a project, or describe one", cobra.MinimumNArgs(1), func(r *fleetv1.EditBoardProjectRequest, args []string) {
		if len(args) > 0 {
			r.About = proto.String(strings.Join(args, " "))
		}
	})
	archive := edit("archive <project>", "archived", "Archive a project: it and its tasks leave the lists", cobra.ExactArgs(1), func(r *fleetv1.EditBoardProjectRequest, _ []string) {
		r.Archived = proto.Bool(true)
	})
	restore := edit("restore <project>", "restored", "Restore an archived project", cobra.ExactArgs(1), func(r *fleetv1.EditBoardProjectRequest, _ []string) {
		r.Archived = proto.Bool(false)
	})
	cmd.AddCommand(create, archive, restore)
	return cmd
}

func boardProjects(ctx context.Context, cmd *cobra.Command, c *client.Client, all, asJSON bool) error {
	r, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Projects{Projects: &fleetv1.ListBoardProjectsRequest{Archived: all}}})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if asJSON {
		return writeProtoJSON(out, r.GetProjects())
	}
	if len(r.GetProjects()) == 0 {
		fmt.Fprintln(out, `no projects yet (start one with: fleet board tasks create <project> "<task>")`)
		return nil
	}
	t := newTable(out, "PROJECT", "OPEN", "THREADS", "ACTIVE", "ABOUT")
	for _, p := range r.GetProjects() {
		name := p.GetName()
		if p.GetArchived() {
			name += " (archived)"
		}
		t.row(name, strconv.Itoa(int(p.GetOpenTasks())), strconv.Itoa(int(p.GetThreads())), age(p.GetUpdatedAtMs()), truncate(orDash(oneLine(p.GetAbout())), 60))
	}
	t.flush()
	return nil
}

func newBoardMachinesCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "machines",
		Aliases: []string{"roots", "places"},
		Short:   "List where tasks can go: the machines with their roots and agents",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				r, err := askStatus(ctx, c)
				if err != nil {
					return err
				}
				if e := r.GetStatus().GetError(); e != "" {
					return errors.New(e)
				}
				out := cmd.OutOrStdout()
				if asJSON {
					return writeProtoJSON(out, r.GetStatus().GetMachines())
				}
				for i, m := range r.GetStatus().GetMachines() {
					if i > 0 {
						fmt.Fprintln(out)
					}
					state := "online"
					if !m.GetOnline() {
						state = "away"
						if m.GetSeenAtMs() > 0 {
							state += ", last seen " + age(m.GetSeenAtMs()) + " ago"
						}
					}
					fmt.Fprintf(out, "%s (%s)\n", m.GetName(), state)
					t := newTable(out, "  --for", "WHAT")
					for _, root := range m.GetRoots() {
						t.row("  "+m.GetName()+":"+root.GetName(), "root "+root.GetPath())
					}
					for _, a := range m.GetAgents() {
						t.row("  "+board.ActorName(a), "agent in "+a.GetFolder())
					}
					t.flush()
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ---------------------------------------------------------------------------
// Messages

// textFlags are the ways to give a text besides as arguments.
type textFlags struct{ file string }

func (f *textFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.file, "file", "", "read the text from this file")
}

// text is args joined, "-" or no args with --file: what is read there.
func (f *textFlags) text(cmd *cobra.Command, args []string) (string, error) {
	switch {
	case f.file != "" && len(args) > 0:
		return "", errors.New("give the text or --file, not both")
	case f.file != "":
		b, err := os.ReadFile(f.file)
		return string(b), err
	case len(args) == 1 && args[0] == "-":
		b, err := io.ReadAll(cmd.InOrStdin())
		return string(b), err
	}
	return strings.Join(args, " "), nil
}

// boardID reads a message's id: 12 or #12.
func boardID(s string) (uint32, bool) {
	n, err := strconv.ParseUint(strings.TrimPrefix(s, "#"), 10, 32)
	return uint32(n), err == nil && n > 0
}

func needID(s string) (uint32, error) {
	id, ok := boardID(s)
	if !ok {
		return 0, fmt.Errorf("%q is no id on the board (a number, as fleet board tasks lists them)", s)
	}
	return id, nil
}

func newBoardReadCmd() *cobra.Command {
	var (
		after  uint32
		limit  int
		search string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "read [project|id]",
		Short: "List the threads of a project, or read one with its messages",
		Long: `Without an argument, list the threads of every project, the ones last
written in first; with a project, its threads ("shop/" for all below it);
with an id, that whole thread. Tasks are threads too.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				if len(args) == 1 {
					if id, ok := boardID(args[0]); ok {
						r, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Read{Read: &fleetv1.ReadBoardThreadRequest{Id: id, After: after}}})
						if err != nil {
							return err
						}
						if asJSON {
							return writeProtoJSON(cmd.OutOrStdout(), r.GetThreads())
						}
						for _, th := range r.GetThreads() {
							printThread(cmd.OutOrStdout(), th, after)
						}
						return nil
					}
				}
				req := &fleetv1.ListBoardThreadsRequest{Text: search, Limit: uint32(limit)}
				if len(args) == 1 {
					req.Project = args[0]
				}
				return listThreads(ctx, cmd, c, req, asJSON, "nothing here yet")
			})
		},
	}
	cmd.Flags().Uint32Var(&after, "after", 0, "with an id: only the messages after this one")
	cmd.Flags().IntVarP(&limit, "limit", "n", 0, "at most this many threads (default 50)")
	cmd.Flags().StringVarP(&search, "search", "s", "", "only threads in which this was written")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func listThreads(ctx context.Context, cmd *cobra.Command, c *client.Client, req *fleetv1.ListBoardThreadsRequest, asJSON bool, none string) error {
	r, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_List{List: req}})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if asJSON {
		return writeProtoJSON(out, r.GetThreads())
	}
	if len(r.GetThreads()) == 0 {
		fmt.Fprintln(out, none)
		return nil
	}
	t := newTable(out, "ID", "PROJECT", "STATE", "WHO", "REPLIES", "ACTIVE", "TEXT")
	for _, th := range r.GetThreads() {
		t.row("#"+strconv.Itoa(int(th.GetId())), th.GetProject(), threadState(th), threadWho(th), strconv.Itoa(int(th.GetReplies())), age(th.GetUpdatedAtMs()), threadText(th))
	}
	t.flush()
	if r.GetMore() {
		fmt.Fprintf(cmd.ErrOrStderr(), "there are more: see them with -n %d\n", 2*len(r.GetThreads()))
	}
	return nil
}

func threadState(th *fleetv1.BoardThread) string {
	t := th.GetTask()
	if t == nil {
		return "-"
	}
	s := board.StateName(t.GetState())
	if len(t.GetOpenNeeds()) > 0 && s == "waiting" {
		s += " for " + refs(t.GetOpenNeeds())
	}
	return s
}

func refs(ids []uint32) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = "#" + strconv.Itoa(int(id))
	}
	return strings.Join(out, " ")
}

// threadWho is who has a task, or whom it is kept for, else who wrote the
// thread.
func threadWho(th *fleetv1.BoardThread) string {
	switch t := th.GetTask(); {
	case t.GetHolder() != nil:
		return board.ActorName(t.GetHolder())
	case t.GetAssignee() != nil:
		return "for " + board.TargetName(t.GetAssignee())
	case t != nil:
		return "-"
	}
	return board.ActorName(th.GetAuthor())
}

func threadText(th *fleetv1.BoardThread) string {
	text := board.Title(th.GetText())
	switch t := th.GetTask(); {
	case t.GetState() == fleetv1.BoardTaskState_BOARD_TASK_STATE_BLOCKED:
		return truncate(text, 40) + "  asks: " + truncate(oneLine(t.GetDetail()), 60)
	case t.GetStartDetail() != "":
		return truncate(text, 40) + "  not started: " + truncate(oneLine(t.GetStartDetail()), 60)
	}
	return truncate(text, 80)
}

// printThread writes th with its messages; after > 0 leaves out what came
// before.
func printThread(out io.Writer, th *fleetv1.BoardThread, after uint32) {
	head := fmt.Sprintf("#%d in %s, by %s, %s ago", th.GetId(), th.GetProject(), board.ActorName(th.GetAuthor()), age(th.GetCreatedAtMs()))
	if th.GetEditedAtMs() > 0 {
		head += ", edited"
	}
	fmt.Fprintln(out, head)
	if t := th.GetTask(); t != nil {
		line := "task: " + threadState(th)
		if t.GetHolder() != nil {
			line += " by " + board.ActorName(t.GetHolder())
		}
		if t.GetAssignee() != nil {
			line += ", for " + board.TargetName(t.GetAssignee())
		}
		if len(t.GetNeeds()) > 0 {
			line += ", needs " + refs(t.GetNeeds())
		}
		fmt.Fprintln(out, line)
		if t.GetStartDetail() != "" {
			fmt.Fprintln(out, "not started: "+t.GetStartDetail())
		}
	}
	if after == 0 {
		fmt.Fprintf(out, "\n%s\n", th.GetText())
	}
	if th.GetEarlier() {
		fmt.Fprintln(out, "\n(older messages are left out: the thread is very long)")
	}
	for _, m := range th.GetMessages() {
		fmt.Fprintln(out)
		printMessage(out, m, false)
	}
	// Last: what one can use stays in sight.
	if files := th.GetFiles(); len(files) > 0 && after == 0 {
		fmt.Fprintln(out, "\nfiles (fleet board files get <file>):")
		for _, f := range files {
			fmt.Fprintf(out, "  f%d %s (%s, %s)\n", f.GetId(), f.GetName(), board.FileSize(f.GetSize()), fileFrom(f, th.GetId()))
		}
	}
}

// eventText says what happened to a task, for messages that are no posts.
func eventText(m *fleetv1.BoardMessage) string {
	switch m.GetKind() {
	case "task":
		return "made it a task"
	case "ready":
		return "it is ready: " + m.GetText() + " completed"
	case "assigned":
		return "assigned it to " + m.GetText()
	case "needs":
		return "has it wait for " + m.GetText()
	case "started":
		return "was started for it on " + m.GetText()
	case "start_failed":
		return "could not start an agent for it"
	case "claimed":
		return "claimed it"
	case "released":
		return "gave it back"
	case "blocked":
		return "asks"
	case "unblocked":
		return "answered"
	case "file":
		return "added"
	case "file_removed":
		return "removed"
	}
	return m.GetKind() + " it"
}

func printMessage(out io.Writer, m *fleetv1.BoardMessage, where bool) {
	head := fmt.Sprintf("#%d %s", m.GetId(), board.ActorName(m.GetAuthor()))
	text := m.GetText()
	switch m.GetKind() {
	case "post":
	case "ready":
		head, text = fmt.Sprintf("#%d %s", m.GetId(), eventText(m)), ""
	case "assigned", "needs", "started":
		head, text = head+" "+eventText(m), ""
	default:
		head += " " + eventText(m)
	}
	if where {
		head += fmt.Sprintf(" in %s", m.GetProject())
		if m.GetThread() != m.GetId() {
			head += fmt.Sprintf(" #%d", m.GetThread())
		}
	}
	head += ", " + age(m.GetCreatedAtMs()) + " ago"
	if m.GetEditedAtMs() > 0 {
		head += ", edited"
	}
	if text != "" {
		head += ":"
	}
	fmt.Fprintln(out, head)
	if text != "" {
		fmt.Fprintln(out, "  "+strings.ReplaceAll(text, "\n", "\n  "))
	}
}

func newBoardPostCmd() *cobra.Command {
	var tf textFlags
	var attach []string
	cmd := &cobra.Command{
		Use:   "post <project|id> [text...]",
		Short: "Start a thread in a project, or write in one",
		Long: `Start a thread in a project (a new project if there is none of that name),
or write in the thread an id names. Text "-" reads it from stdin. @name
brings what you write into the session of that agent (@name@machine when
several have the name).`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := tf.text(cmd, args[1:])
			if err != nil {
				return err
			}
			r := &fleetv1.PostBoardRequest{Text: text}
			if id, ok := boardID(args[0]); ok {
				r.Thread = id
			} else {
				r.Project = args[0]
			}
			return postBoard(cmd, r, attach)
		},
	}
	tf.add(cmd)
	cmd.Flags().StringArrayVar(&attach, "attach", nil, attachHelp)
	return cmd
}

func newBoardReplyCmd() *cobra.Command {
	var tf textFlags
	var attach []string
	cmd := &cobra.Command{
		Use:   "reply <id> [text...]",
		Short: "Write in a thread",
		Long: `Write in the thread of a message or task. Who holds the task (or started
the thread) gets it in their session, and every agent the text names with
@name. Text "-" reads it from stdin.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := needID(args[0])
			if err != nil {
				return err
			}
			text, err := tf.text(cmd, args[1:])
			if err != nil {
				return err
			}
			return postBoard(cmd, &fleetv1.PostBoardRequest{Thread: id, Text: text}, attach)
		},
	}
	tf.add(cmd)
	cmd.Flags().StringArrayVar(&attach, "attach", nil, attachHelp)
	return cmd
}

func postBoard(cmd *cobra.Command, r *fleetv1.PostBoardRequest, attach []string) error {
	list, err := openUploads(cmd, attach, "")
	if err != nil {
		return err
	}
	defer closeUploads(list)
	return withClient(cmd, func(ctx context.Context, c *client.Client) error {
		if r.Files, err = attachments(ctx, c, list); err != nil {
			return err
		}
		resp, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: r}})
		if err != nil {
			return err
		}
		for _, th := range resp.GetThreads() {
			if n := len(th.GetMessages()); n > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "posted #%d in #%d (%s)\n", th.GetMessages()[n-1].GetId(), th.GetId(), th.GetProject())
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "posted #%d in %s\n", th.GetId(), th.GetProject())
			}
		}
		return nil
	})
}

func newBoardEditCmd() *cobra.Command {
	var tf textFlags
	cmd := &cobra.Command{
		Use:   "edit <id> [text...]",
		Short: "Change the text of a message or task you wrote",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := needID(args[0])
			if err != nil {
				return err
			}
			text, err := tf.text(cmd, args[1:])
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				if _, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Edit{Edit: &fleetv1.EditBoardMessageRequest{Id: id, Text: text}}}); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "edited #%d\n", id)
				return nil
			})
		},
	}
	tf.add(cmd)
	return cmd
}

// waitTarget reads the optional project or id to wait on.
func waitTarget(args []string, r *fleetv1.WaitBoardRequest) {
	if len(args) == 0 {
		return
	}
	if id, ok := boardID(args[0]); ok {
		r.Thread = id
	} else {
		r.Project = args[0]
	}
}

func newBoardWaitCmd() *cobra.Command {
	var (
		after   uint32
		timeout time.Duration
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "wait [project|id]",
		Short: "Wait until something new is written, or happens to a task",
		Long: `Wait for the next message in a project, in a thread (an id), or anywhere,
and print it. What you wrote yourself does not count, inside an agent.
What happens to a task (claimed, blocked, completed) is a message too.
--after starts from a message you have seen, so nothing in between is
missed. The exit status is 1 when --timeout passed first.

An agent rarely needs this: news of the tasks it holds or made comes into
its session by itself once it ends its turn.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.WaitBoardRequest{After: after, TimeoutMs: waitMs(timeout)}
			waitTarget(args, r)
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				resp, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Wait{Wait: r}})
				if ctx.Err() != nil {
					return exitCode(130)
				}
				if err != nil {
					return err
				}
				if len(resp.GetMessages()) == 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "nothing new after %s\n", timeout)
					return exitCode(exitNothing)
				}
				if asJSON {
					return writeProtoJSON(cmd.OutOrStdout(), resp.GetMessages())
				}
				for _, m := range resp.GetMessages() {
					printMessage(cmd.OutOrStdout(), m, true)
				}
				return nil
			})
		},
	}
	cmd.Flags().Uint32Var(&after, "after", 0, "wait for messages after this one (default: from now)")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "stop waiting after this long")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// waitMs is d for a request.
func waitMs(d time.Duration) uint32 {
	return uint32(max(0, min(d.Milliseconds(), 1<<32-1)))
}

func newBoardTailCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tail [project|id]",
		Short: "Print what is written and what happens, as it comes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.WaitBoardRequest{Own: true, TimeoutMs: waitMs(time.Hour)}
			waitTarget(args, r)
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				for {
					resp, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Wait{Wait: r}})
					if ctx.Err() != nil {
						return nil
					}
					if err != nil {
						return err
					}
					if n := resp.GetMessages(); len(n) > 0 {
						r.After = n[len(n)-1].GetId()
					} else {
						r.After = resp.GetStatus().GetLast()
					}
					for _, m := range resp.GetMessages() {
						printMessage(cmd.OutOrStdout(), m, true)
					}
				}
			})
		},
	}
}

// ---------------------------------------------------------------------------
// Tasks

func newBoardTasksCmd() *cobra.Command {
	var (
		states               []string
		project, for_, query string
		limit                int
		asJSON               bool
	)
	cmd := &cobra.Command{
		Use:     "tasks",
		Aliases: []string{"task"},
		Short:   "List tasks, and work on them",
		Long: `List the open tasks, the oldest first. A task is in one of these states:

  waiting    it needs other tasks that are not completed yet
  ready      anyone it is not kept from may claim it
  claimed    someone works on it
  blocked    whoever works on it needs an answer to go on
  completed, failed, canceled

An agent's claim ends with its session: a task it did not finish is ready
again then.`,
		Example: `  fleet board tasks --for me
  fleet board tasks --project shop --state all
  fleet board tasks claim --ready shop --wait 10m
  fleet board tasks create shop "Test the checkout" --needs 12 --for s3:shop`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.ListBoardThreadsRequest{Project: project, Kind: fleetv1.ListBoardThreadsRequest_KIND_TASKS, Text: query, Limit: uint32(limit)}
			var err error
			if r.States, err = taskStates(states); err != nil {
				return err
			}
			if r.For, err = boardTarget(for_); err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				return listThreads(ctx, cmd, c, r, asJSON, "no such tasks")
			})
		},
	}
	f := cmd.Flags()
	f.StringSliceVar(&states, "state", []string{"open"}, "states to list, or open, all")
	f.StringVarP(&project, "project", "p", "", "only this project (shop/ for all below it)")
	f.StringVar(&for_, "for", "", "only what this agent holds or is kept for it, or for this root (me: you)")
	f.StringVarP(&query, "search", "s", "", "only tasks in whose thread this was written")
	f.IntVarP(&limit, "limit", "n", 0, "at most this many (default 50)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(newTaskCreateCmd(), newTaskClaimCmd(), newTaskAssignCmd(), newTaskNeedsCmd())
	for _, a := range taskActions {
		cmd.AddCommand(a.command())
	}
	return cmd
}

func taskStates(names []string) ([]fleetv1.BoardTaskState, error) {
	var out []fleetv1.BoardTaskState
	for _, n := range names {
		switch s, ok := board.StateByName(n); {
		case n == "all":
			return nil, nil
		case n == "open":
			out = append(out, board.OpenStates...)
		case !ok:
			return nil, fmt.Errorf("unknown state %q: use waiting, ready, claimed, blocked, completed, failed, canceled, open or all", n)
		default:
			out = append(out, s)
		}
	}
	return out, nil
}

// boardTarget makes a folder on this machine absolute, for the board: it
// goes there as ":/path". Everything else goes as it is.
func boardTarget(ref string) (string, error) {
	switch {
	case ref == ".", ref == "..", ref == "~", strings.HasPrefix(ref, "./"), strings.HasPrefix(ref, "../"), strings.HasPrefix(ref, "~/"):
		if !client.IsLocal(host) {
			return "", fmt.Errorf("%q: use an absolute path on %s (or root:path)", ref, host)
		}
		if ref == "~" || strings.HasPrefix(ref, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			return ":" + filepath.ToSlash(filepath.Join(home, strings.TrimPrefix(ref, "~"))), nil
		}
		abs, err := filepath.Abs(ref)
		return ":" + filepath.ToSlash(abs), err
	case path.IsAbs(ref):
		return ":" + ref, nil
	}
	return ref, nil
}

// startFlags say how fleet starts the agent of a task assigned to a root.
type startFlags struct {
	noStart              bool
	agent, model, effort string
}

func (s *startFlags) add(cmd *cobra.Command) {
	f := cmd.Flags()
	f.BoolVar(&s.noStart, "no-start", false, "for a root: start no agent, an agent working there claims it")
	f.StringVar(&s.agent, "agent", "", "for a root: the agent CLI to start (default: yours, else claude)")
	f.StringVar(&s.model, "model", "", "for a root: the agent's model")
	f.StringVar(&s.effort, "effort", "", "for a root: its reasoning effort")
}

func (s *startFlags) proto() *fleetv1.BoardStart {
	return &fleetv1.BoardStart{Hold: s.noStart, Adapter: s.agent, Model: s.model, Effort: s.effort}
}

const forHelp = "keep it for a root (machine:root, root, a folder here) or an agent (name, name@machine)"

func newTaskCreateCmd() *cobra.Command {
	var (
		file, for_ string
		needs      []string
		claim      bool
		start      startFlags
		asJSON     bool
		attach     []string
	)
	cmd := &cobra.Command{
		Use:   "create <project|id> [text...]",
		Short: "Create a task, several from a plan, or make a thread one",
		Long: `Create a task in a project, or make the thread an id names one. The first
line of the text is its title in lists. Text "-" reads it from stdin.

--for keeps it for a root or an agent ("fleet board machines" lists them).
For a root, on any machine, fleet starts an agent there once the task is
ready, on a worktree of its own, and the task is that agent's; with
--no-start an agent that works there claims it. An agent named with --for
is told.

--file takes the text from a file, or several tasks from a plan: a JSON
list whose tasks may need each other by "key", or tasks there are by id:

  [{"key": "api",  "text": "Add the endpoint", "for": "zerox:api"},
   {"key": "site", "text": "Use it on the site", "needs": ["api", "12"],
    "for": "s3:website", "agent": "codex", "model": "...", "effort": "high"}]`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.PostBoardRequest{}
			if id, ok := boardID(args[0]); ok {
				r.Thread = id
			} else {
				r.Project = args[0]
			}
			tf := textFlags{file: file}
			text, err := tf.text(cmd, args[1:])
			if err != nil {
				return err
			}
			if file != "" && strings.HasPrefix(strings.TrimSpace(text), "[") {
				if for_ != "" || len(needs) > 0 || claim || r.Thread != 0 || start != (startFlags{}) {
					return errors.New("a plan says for each task what it needs and whom it is for: --file goes with a project alone")
				}
				if r.Plan, err = readPlan([]byte(text)); err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
			} else {
				r.Text = text
				r.Task = &fleetv1.BoardTaskSpec{Needs: needs, Claim: claim, Start: start.proto()}
				if r.Task.Assign, err = boardTarget(for_); err != nil {
					return err
				}
			}
			list, err := openUploads(cmd, attach, "")
			if err != nil {
				return err
			}
			defer closeUploads(list)
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				// Sent first: the agent started for the task finds them.
				if r.Files, err = attachments(ctx, c, list); err != nil {
					return err
				}
				resp, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: r}})
				if err != nil {
					return err
				}
				if asJSON {
					return writeProtoJSON(cmd.OutOrStdout(), resp.GetThreads())
				}
				for _, th := range resp.GetThreads() {
					fmt.Fprintln(cmd.OutOrStdout(), taskLine(th))
				}
				return nil
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&file, "file", "", "read the text, or a plan (a JSON list of tasks), from this file")
	f.StringSliceVar(&needs, "needs", nil, "ids of the tasks that must be completed first")
	f.StringVar(&for_, "for", "", forHelp)
	f.BoolVar(&claim, "claim", false, "claim it right away")
	f.StringArrayVar(&attach, "attach", nil, attachHelp)
	f.BoolVar(&asJSON, "json", false, "print JSON")
	start.add(cmd)
	return cmd
}

// planTask is a task of a plan file.
type planTask struct {
	Key     string   `json:"key"`
	Text    string   `json:"text"`
	Needs   planRefs `json:"needs"`
	For     string   `json:"for"`
	NoStart bool     `json:"no_start"`
	Agent   string   `json:"agent"`
	Model   string   `json:"model"`
	Effort  string   `json:"effort"`
}

// planRefs are the tasks one needs: a key of the plan, an id (12, "12"),
// or {"key": ...}, {"id": ...}; one alone or a list.
type planRefs []string

func (p *planRefs) UnmarshalJSON(b []byte) error {
	var list []json.RawMessage
	if json.Unmarshal(b, &list) != nil {
		list = []json.RawMessage{b}
	}
	for _, raw := range list {
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return err
		}
		if m, ok := v.(map[string]any); ok {
			if v = m["key"]; v == nil {
				v = m["id"]
			}
		}
		switch v := v.(type) {
		case string:
			*p = append(*p, v)
		case json.Number:
			*p = append(*p, v.String())
		case nil:
			if string(raw) != "null" {
				return fmt.Errorf("needs: %s names no task", raw)
			}
		default:
			return fmt.Errorf("needs: %s is neither a key nor an id", raw)
		}
	}
	return nil
}

func readPlan(b []byte) ([]*fleetv1.BoardTaskSpec, error) {
	var plan []planTask
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		return nil, fmt.Errorf("the plan is no JSON list of tasks: %w", err)
	}
	if len(plan) == 0 {
		return nil, errors.New("the plan has no tasks")
	}
	out := make([]*fleetv1.BoardTaskSpec, len(plan))
	for i, t := range plan {
		to, err := boardTarget(t.For)
		if err != nil {
			return nil, err
		}
		out[i] = &fleetv1.BoardTaskSpec{Key: t.Key, Text: t.Text, Needs: t.Needs, Assign: to,
			Start: &fleetv1.BoardStart{Hold: t.NoStart, Adapter: t.Agent, Model: t.Model, Effort: t.Effort}}
	}
	return out, nil
}

// taskLine says in a line where a task stands.
func taskLine(th *fleetv1.BoardThread) string {
	s := fmt.Sprintf("#%d %s", th.GetId(), threadState(th))
	t := th.GetTask()
	switch {
	case t.GetHolder() != nil:
		s += " by " + board.ActorName(t.GetHolder())
	case t.GetAssignee() != nil:
		s += " for " + board.TargetName(t.GetAssignee())
		if t.GetStart() != nil && !t.GetStart().GetHold() && t.GetStartDetail() == "" {
			s += ", fleet starts an agent for it"
			if t.GetState() != fleetv1.BoardTaskState_BOARD_TASK_STATE_READY {
				s += " once it is ready"
			}
		}
	}
	return s + ": " + truncate(board.Title(th.GetText()), 80)
}

func askTask(ctx context.Context, c *client.Client, r *fleetv1.BoardTaskRequest) (*fleetv1.BoardThread, error) {
	resp, err := ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Task{Task: r}})
	if err != nil || len(resp.GetThreads()) == 0 {
		return nil, err
	}
	return resp.GetThreads()[0], nil
}

func newTaskClaimCmd() *cobra.Command {
	var (
		ready  bool
		wait   time.Duration
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "claim <id> | --ready [project]",
		Short: "Take a task on, and read its thread",
		Long: `Claim a task to work on it: nobody else can then, and what is written in
its thread comes into your session. With --ready, claim the oldest task
that is ready for you, in a project if you name one; --wait waits for one.
The exit status is 1 when none is.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.BoardTaskRequest{Action: fleetv1.BoardAction_BOARD_ACTION_CLAIM, TimeoutMs: waitMs(wait)}
			switch {
			case ready:
				if len(args) == 1 {
					r.Project = args[0]
				}
			case len(args) == 0:
				return errors.New("name a task, or claim the next one with --ready")
			case wait > 0:
				return errors.New("--wait goes with --ready")
			default:
				id, err := needID(args[0])
				if err != nil {
					return err
				}
				r.Id = id
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				th, err := askTask(ctx, c, r)
				if ctx.Err() != nil {
					return exitCode(130)
				}
				var e *client.Error
				if ready && errors.As(err, &e) && e.Code == fleetv1.ErrorCode_ERROR_CODE_NOT_FOUND {
					fmt.Fprintln(cmd.ErrOrStderr(), e.Message)
					return exitCode(exitNothing)
				}
				if err != nil {
					return err
				}
				if asJSON {
					return writeProtoJSON(cmd.OutOrStdout(), []*fleetv1.BoardThread{th})
				}
				printThread(cmd.OutOrStdout(), th, 0)
				fmt.Fprintf(cmd.ErrOrStderr(), "\nit is yours. When it is done: fleet board tasks complete %d \"<what came of it>\"\n", th.GetId())
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&ready, "ready", false, "claim the oldest task that is ready for you")
	cmd.Flags().DurationVar(&wait, "wait", 0, "with --ready: wait up to this long for one, e.g. 10m")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// taskAction is a change of a task that takes its id and a text.
type taskAction struct {
	action           fleetv1.BoardAction
	use, short, long string
}

var taskActions = []taskAction{
	{fleetv1.BoardAction_BOARD_ACTION_COMPLETE, "complete <id> [result...]", "Finish a task, with what came of it",
		`Finish a task. The result is what others go on from: say what you did and
where it is (branch, commit, pull request, files). It goes to the agent
that made the task, and tasks that need this one become ready. If there is
something in the thread you have not read, you are shown that first.`},
	{fleetv1.BoardAction_BOARD_ACTION_FAIL, "fail <id> <reason...>", "End a task that cannot be done, with why", ""},
	{fleetv1.BoardAction_BOARD_ACTION_BLOCK, "block <id> <question...>", "Say what you need to go on with a task",
		`Say what you need to go on. Whoever made the task gets the question, and it
shows on the dashboard; the answer comes into your session, so end your
turn meanwhile. The task stays yours.`},
	{fleetv1.BoardAction_BOARD_ACTION_UNBLOCK, "unblock <id> [answer...]", "Answer a blocked task's question", ""},
	{fleetv1.BoardAction_BOARD_ACTION_RELEASE, "release <id> [reason...]", "Give a task back without finishing it", ""},
	{fleetv1.BoardAction_BOARD_ACTION_REOPEN, "reopen <id> [reason...]", "Open a finished task again", ""},
	{fleetv1.BoardAction_BOARD_ACTION_CANCEL, "cancel <id> [reason...]", "Call a task off", ""},
}

func (a taskAction) command() *cobra.Command {
	var tf textFlags
	var attach []string
	cmd := &cobra.Command{
		Use: a.use, Short: a.short, Long: a.long, Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := needID(args[0])
			if err != nil {
				return err
			}
			text, err := tf.text(cmd, args[1:])
			if err != nil {
				return err
			}
			r := &fleetv1.BoardTaskRequest{Id: id, Action: a.action, Text: text}
			if len(attach) == 0 {
				return changeTask(cmd, r)
			}
			list, err := openUploads(cmd, attach, "")
			if err != nil {
				return err
			}
			defer closeUploads(list)
			// They are in the thread before the task is done: who waits for
			// it finds them.
			if err := withClient(cmd, func(ctx context.Context, c *client.Client) error {
				for _, u := range list {
					if _, err := u.send(ctx, c, "", id); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			return changeTask(cmd, r)
		},
	}
	tf.add(cmd)
	if a.action == fleetv1.BoardAction_BOARD_ACTION_COMPLETE {
		cmd.Flags().StringArrayVar(&attach, "attach", nil, attachHelp)
	}
	return cmd
}

func changeTask(cmd *cobra.Command, r *fleetv1.BoardTaskRequest) error {
	return withClient(cmd, func(ctx context.Context, c *client.Client) error {
		th, err := askTask(ctx, c, r)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), taskLine(th))
		return nil
	})
}

func newTaskAssignCmd() *cobra.Command {
	var (
		pool  bool
		start startFlags
	)
	cmd := &cobra.Command{
		Use:   "assign <id> <root|agent> | --pool",
		Short: "Keep a task for a root or an agent, or for nobody",
		Long: `Keep a task for a root, on any machine, or an agent, as "fleet board
machines" lists them. For a root fleet starts an agent there once the task
is ready, unless --no-start. A task someone works on is taken from them.
--pool lets anyone claim it again.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := needID(args[0])
			if err != nil {
				return err
			}
			r := &fleetv1.BoardTaskRequest{Id: id, Action: fleetv1.BoardAction_BOARD_ACTION_ASSIGN, Start: start.proto()}
			switch {
			case pool == (len(args) == 2):
				return errors.New("name a root or an agent, or --pool")
			case !pool:
				if r.Assign, err = boardTarget(args[1]); err != nil {
					return err
				}
			}
			return changeTask(cmd, r)
		},
	}
	cmd.Flags().BoolVar(&pool, "pool", false, "let anyone claim it")
	start.add(cmd)
	return cmd
}

func newTaskNeedsCmd() *cobra.Command {
	var none bool
	cmd := &cobra.Command{
		Use:   "needs <id> <ids...> | --none",
		Short: "Set the tasks that must be completed before a task",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := needID(args[0])
			if err != nil {
				return err
			}
			if none == (len(args) > 1) {
				return errors.New("name the tasks it needs, or --none")
			}
			r := &fleetv1.BoardTaskRequest{Id: id, Action: fleetv1.BoardAction_BOARD_ACTION_NEEDS}
			for _, a := range args[1:] {
				n, err := needID(a)
				if err != nil {
					return err
				}
				r.Needs = append(r.Needs, n)
			}
			return changeTask(cmd, r)
		},
	}
	cmd.Flags().BoolVar(&none, "none", false, "let it wait for nothing")
	return cmd
}
