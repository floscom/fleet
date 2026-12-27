package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/client"
	"fleet/internal/config"
)

// Exit statuses of a wait for a reply.
const (
	exitMsgFailed  = 1
	exitMsgPending = 2
)

func newMsgCmd() *cobra.Command {
	var (
		wait, newAgent, noReply, pinned, worktree bool
		timeout                                   time.Duration
		adapterID, name, model, effort, machine   string
	)
	cmd := &cobra.Command{
		Use:   "msg <agent|folder> <text...>",
		Short: "Send a message to another agent and get its answer back",
		Long: `Send a message to another agent, by its name or id, or to the agent working
in a folder. For a folder, fleet picks the agent running there (if several,
the one you wrote to last) or starts a new one there for the message; --new
always starts one. The receiver gets the message once it is done with its
turn, and its last answer of the turn it works on the message is the reply.

Sent from an agent (FLEET_AGENT_ID is set in its session), the reply comes
into your session as a new message once it is ready: go on with your work
or end your turn. --wait waits for it here instead and prints it; if you
stop waiting (Ctrl-C, --timeout, a tool's time limit) it comes as a message
after all. "fleet msgs" lists the messages, "fleet msgs <id> --wait" waits
for one's reply later.

A folder is a path (absolute, ~/..., ./..., or containing a /), "root:path",
or a root's name. Text "-" reads the message from stdin.

--machine sends it to an agent on another machine of the fleet ("fleet
machines" lists them): the agent or folder is the one there (a folder as an
absolute path, ~/... in its home there, root:path or a root's name), and
the reply comes back here as from an agent on this machine. Both machines
need their dashboard on the network.

With --wait the exit status is 0 for a reply, 1 when the message failed (the
receiver ended before it answered) and 2 when --timeout passed first.`,
		Example: `  fleet msg ~/code/acme-website "Add the Pro plan to the pricing page"
  fleet msg claude-acme-website-1 "Which API version does the site call?" --wait
  fleet msg code:api --new --agent codex --wait --timeout 9m "Run the tests and tell me what fails"
  fleet msg --machine s3 ~/code/acme-api "Deploy main to staging and tell me the URL"
  git diff | fleet msg ~/code/acme-website -`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args[1:], " ")
			if text == "-" {
				b, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				text = string(b)
			}
			if strings.TrimSpace(text) == "" {
				return errors.New("the message is empty")
			}
			if pinned && worktree {
				return errors.New("--pinned and --worktree are mutually exclusive")
			}
			req := &fleetv1.SendMessageRequest{From: senderID(), Text: text, NewAgent: newAgent, NoReply: noReply, Machine: machine}
			to, start, err := msgTarget(args[0], machine)
			if err != nil {
				return err
			}
			if to != "" && newAgent {
				return fmt.Errorf("--new starts an agent in a folder; %q is no folder (a path, root:path or ./name)", args[0])
			}
			req.To, req.Start = to, start
			req.Start.Adapter, req.Start.Name, req.Start.Model, req.Start.Effort = adapterID, name, model, effort
			switch {
			case pinned:
				req.Start.Isolation = fleetv1.Isolation_ISOLATION_PINNED
			case worktree:
				req.Start.Isolation = fleetv1.Isolation_ISOLATION_WORKTREE
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				r, err := c.SendMessage(ctx, req)
				if err != nil {
					return err
				}
				m, a := r.GetMessage(), r.GetAgent()
				errOut := cmd.ErrOrStderr()
				fmt.Fprintf(errOut, "sent %s to %s%s\n", m.GetId(), onMachine(a.GetName(), m.GetToMachine()), receiverNote(m, a))
				if !wait || noReply {
					switch {
					case noReply:
					case req.From != "":
						fmt.Fprintf(errOut, "its answer comes into your session as a message once it is done (or wait for it: fleet msgs %s --wait)\n", m.GetId())
					default:
						fmt.Fprintf(errOut, "wait for its answer with: %s %s --wait\n", msgsCmd(), m.GetId())
					}
					return nil
				}
				return waitReply(ctx, cmd, c, m, timeout, req.From != "")
			})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&wait, "wait", "w", false, "wait for the reply and print it")
	f.DurationVar(&timeout, "timeout", 0, "with --wait: stop waiting after this long, e.g. 9m (default: no limit)")
	f.BoolVar(&noReply, "no-reply", false, "want no reply: the receiver's answer stays with it")
	f.BoolVar(&newAgent, "new", false, "start a new agent in the folder even if one works there")
	f.StringVar(&adapterID, "agent", "", "for a new agent: the agent CLI (default: yours, else claude)")
	f.StringVar(&name, "name", "", "for a new agent: its name (default: generated)")
	f.StringVar(&model, "model", "", "for a new agent: its model")
	f.StringVar(&effort, "effort", "", "for a new agent: its reasoning effort")
	f.BoolVar(&pinned, "pinned", false, "for a new agent: run in the folder itself, no worktree")
	f.BoolVar(&worktree, "worktree", false, "for a new agent: require a git worktree on a new branch")
	f.StringVar(&machine, "machine", "", "send it to an agent on this other machine of the fleet (see fleet machines)")
	return cmd
}

// msgTarget splits a message's receiver into an agent name or id, or a
// folder (root+path or absolute path) in start. On another machine (a
// message with --machine) a folder is absolute, root:path or ~/... in the
// home there.
func msgTarget(arg, machine string) (to string, start *fleetv1.RunAgentRequest, err error) {
	start = &fleetv1.RunAgentRequest{}
	folder := arg == "." || arg == ".." || strings.ContainsAny(arg, "/:") || strings.HasPrefix(arg, "~")
	if !folder {
		return arg, start, nil
	}
	if machine != "" {
		root, rest, ok := strings.Cut(arg, ":")
		switch {
		case ok && root != "" && !strings.ContainsRune(root, '/'):
			if rest == "" {
				rest = "."
			}
			start.Root, start.Path = root, rest
		case arg == "~" || strings.HasPrefix(arg, "~/"), path.IsAbs(filepath.ToSlash(arg)):
			start.AbsolutePath = arg // "~" is the home on that machine
		default:
			return "", nil, fmt.Errorf("%q: on %s, name the folder by an absolute path, ~/..., root:path or a root's name", arg, machine)
		}
		return "", start, nil
	}
	if arg == "~" || strings.HasPrefix(arg, "~/") {
		if !client.IsLocal(host) {
			return "", nil, fmt.Errorf("%q: use an absolute path on %s (or root:path)", arg, host)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil, err
		}
		arg = filepath.Join(home, strings.TrimPrefix(arg, "~"))
	}
	start.Root, start.Path, start.AbsolutePath, err = parseRunPath(arg)
	return "", start, err
}

// receiverNote says what became of the receiver.
func receiverNote(m *fleetv1.BusMessage, a *fleetv1.Agent) string {
	if m.GetStarted() {
		where := a.GetCwd()
		if a.GetBranch() != "" {
			where += " on branch " + a.GetBranch()
		}
		return ", started for it in " + where
	}
	switch a.GetState() {
	case fleetv1.AgentState_AGENT_STATE_WORKING, fleetv1.AgentState_AGENT_STATE_NEEDS_INPUT:
		return " (" + stateName(a.GetState()) + ": it gets the message when its turn ends)"
	}
	return " (" + stateName(a.GetState()) + ")"
}

// waitReply waits for m's reply and prints it.
func waitReply(ctx context.Context, cmd *cobra.Command, c *client.Client, m *fleetv1.BusMessage, timeout time.Duration, fromAgent bool) error {
	errOut := cmd.ErrOrStderr()
	if !msgDone(m) {
		fmt.Fprintf(errOut, "waiting for %s's answer...\n", onMachine(m.GetToName(), m.GetToMachine()))
	}
	got, err := c.WaitMessage(ctx, m.GetId(), timeout)
	later := "wait again with: " + msgsCmd() + " " + m.GetId() + " --wait"
	if fromAgent {
		later = "it comes into your session as a message once it is ready (or " + later + ")"
	}
	if ctx.Err() != nil {
		fmt.Fprintf(errOut, "stopped waiting; %s\n", later)
		return exitCode(130)
	}
	if err != nil {
		return err
	}
	switch got.GetState() {
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_ANSWERED:
		reply := got.GetReply()
		if reply == "" {
			reply = "(" + onMachine(got.GetToName(), got.GetToMachine()) + " ended its turn without an answer)"
		}
		fmt.Fprintln(cmd.OutOrStdout(), reply)
		return nil
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_FAILED:
		fmt.Fprintf(errOut, "fleet: message %s failed: %s\n", got.GetId(), got.GetStateDetail())
		return exitCode(exitMsgFailed)
	}
	fmt.Fprintf(errOut, "no answer from %s after %s; %s\n", onMachine(got.GetToName(), got.GetToMachine()), timeout, later)
	return exitCode(exitMsgPending)
}

// senderID is the agent this CLI runs in, if it talks to the daemon that
// started that agent: messages it sends are from the agent, and the reply
// can go into its session. Elsewhere (another daemon, another machine)
// they are from a person.
func senderID() string {
	id := os.Getenv("FLEET_AGENT_ID")
	if id == "" || !client.IsLocal(host) {
		return ""
	}
	if s := os.Getenv("FLEET_SOCKET"); s != "" && s != config.SocketPath() {
		return ""
	}
	return id
}

// msgsCmd is the command that reaches this daemon's messages.
func msgsCmd() string {
	if client.IsLocal(host) {
		return "fleet msgs"
	}
	return "fleet -H " + host + " msgs"
}

func msgDone(m *fleetv1.BusMessage) bool {
	return m.GetState() == fleetv1.BusMessageState_BUS_MESSAGE_STATE_ANSWERED || m.GetState() == fleetv1.BusMessageState_BUS_MESSAGE_STATE_FAILED
}

func newMsgsCmd() *cobra.Command {
	var (
		all, wait, asJSON bool
		agent             string
		timeout           time.Duration
		limit             int
	)
	cmd := &cobra.Command{
		Use:   "msgs [id]",
		Short: "List the messages between agents, or show one and wait for its reply",
		Long: `List the messages agents sent each other with "fleet msg", newest first:
inside an agent its own (sent or received), elsewhere all of them. With an
id, show that message and its reply; --wait waits for the reply first.`,
		Example: `  fleet msgs
  fleet msgs --agent claude-acme-website-1
  fleet msgs m1a2b3c4 --wait --timeout 5m`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				if len(args) == 1 {
					return showMessage(ctx, cmd, c, args[0], wait, timeout, asJSON)
				}
				if wait {
					return errors.New("--wait needs a message id")
				}
				if agent == "" && !all {
					agent = senderID()
				}
				list, err := c.ListMessages(ctx, agent, limit)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if asJSON {
					return writeProtoJSON(out, list)
				}
				if len(list) == 0 {
					fmt.Fprintln(out, "no messages (send one with: fleet msg <agent|folder> <text>)")
					return nil
				}
				t := newTable(out, "ID", "FROM", "TO", "STATE", "AGE", "TEXT")
				for _, m := range list {
					t.row(m.GetId(), msgFrom(m), onMachine(m.GetToName(), m.GetToMachine()),
						msgState(m), age(m.GetCreatedAtMs()), truncate(oneLine(m.GetText()), 60))
				}
				t.flush()
				return nil
			})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&all, "all", "a", false, "all messages, also inside an agent")
	f.StringVar(&agent, "agent", "", "only the messages from or to this agent")
	f.IntVarP(&limit, "limit", "n", 50, "at most this many (0: all)")
	f.BoolVarP(&wait, "wait", "w", false, "with an id: wait for the reply first")
	f.DurationVar(&timeout, "timeout", 0, "with --wait: stop waiting after this long (default: no limit)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// showMessage prints message id with its reply, after waiting for it.
func showMessage(ctx context.Context, cmd *cobra.Command, c *client.Client, id string, wait bool, timeout time.Duration, asJSON bool) error {
	list, err := c.ListMessages(ctx, "", 0)
	if err != nil {
		return err
	}
	var m *fleetv1.BusMessage
	for _, x := range list {
		if x.GetId() == id {
			m = x
		}
	}
	if m == nil {
		return fmt.Errorf("no message %q", id)
	}
	if wait && !msgDone(m) {
		if asJSON {
			if m, err = c.WaitMessage(ctx, id, timeout); err != nil {
				return err
			}
		} else {
			return waitReply(ctx, cmd, c, m, timeout, m.GetFrom() != "" && senderID() == m.GetFrom())
		}
	}
	out := cmd.OutOrStdout()
	if asJSON {
		return writeProtoJSON(out, []*fleetv1.BusMessage{m})
	}
	to := onMachine(m.GetToName(), m.GetToMachine())
	fmt.Fprintf(out, "%s from %s to %s, %s, %s ago\n\n%s\n", m.GetId(), msgFrom(m), to, msgState(m), age(m.GetCreatedAtMs()), m.GetText())
	switch m.GetState() {
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_ANSWERED:
		if !m.GetNoReply() {
			fmt.Fprintf(out, "\n--- reply from %s:\n\n%s\n", to, orDash(m.GetReply()))
		}
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_FAILED:
		fmt.Fprintf(out, "\n--- failed: %s\n", m.GetStateDetail())
	}
	return nil
}

// msgFrom names who sent m: "-" for a person here.
func msgFrom(m *fleetv1.BusMessage) string {
	if m.GetFromName() == "" && m.GetFromMachine() != "" {
		return "a person on " + m.GetFromMachine()
	}
	return orDash(onMachine(m.GetFromName(), m.GetFromMachine()))
}

// onMachine names an agent with the other machine it works on, if any.
func onMachine(name, machine string) string {
	if name == "" || machine == "" {
		return name
	}
	return name + " on " + machine
}

// msgState names a message's state for a table.
func msgState(m *fleetv1.BusMessage) string {
	switch m.GetState() {
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_QUEUED:
		return "queued"
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_DELIVERED:
		return "working"
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_ANSWERED:
		if m.GetNoReply() {
			return "delivered"
		}
		return "answered"
	case fleetv1.BusMessageState_BUS_MESSAGE_STATE_FAILED:
		return "failed"
	}
	return "unknown"
}

// writeProtoJSON prints messages as a JSON list.
func writeProtoJSON[M proto.Message](out io.Writer, list []M) error {
	opts := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true, Multiline: true}
	fmt.Fprint(out, "[")
	for i, m := range list {
		b, err := opts.Marshal(m)
		if err != nil {
			return err
		}
		if i > 0 {
			fmt.Fprint(out, ",")
		}
		fmt.Fprintf(out, "\n%s", b)
	}
	fmt.Fprintln(out, "\n]")
	return nil
}
