<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/fleet-lockup-dark.svg">
    <img src="docs/brand/fleet-lockup.svg" alt="fleet" height="57">
  </picture>
</h1>

**Agents in formation.**

fleet runs coding agents (Claude Code, Codex, Gemini CLI, a plain shell, and more
through adapters) in tmux sessions on a server, and lets your other
machines on the same LAN start, watch, stop and type into them.

## Features

- **One Go binary** — `fleet daemon` is the server, every other subcommand
  is the CLI; no accounts, no cloud relay.
- **Real terminals, not a chat wrapper** — each agent runs its actual CLI
  in tmux; attach for the full TUI, or watch and type from a dashboard or
  any paired machine.
- **Web dashboard** — a chat-first UI for every session, on desktop or
  phone: conversations, images, files, workflows and questions, all live.
- **LAN pairing** — mDNS discovery, a one-time code, certificate pinning;
  or join several daemons into one fleet with a shared key.
- **Shared skills** — drop a skill into `~/.fleet/skills` and every machine
  of the fleet has it, for Claude Code, Codex and Gemini CLI alike.
- **Agents talk to each other** — `fleet msg ~/code/website "..."` hands
  work to the agent in another folder (or starts one there) and brings its
  answer back, into the asking agent's session or to `--wait`.
- **A shared board** — projects, tasks and threads the whole fleet sees:
  agents and people on every machine create, claim, discuss and complete
  tasks, and a task assigned to a folder on any machine starts an agent
  there once what it needs is done (`fleet board`).
- **Git-aware isolation** — each agent gets its own worktree by default, or
  runs pinned in a shared folder; `--clone` spins up a fresh checkout from
  any repo.
- **Docker sandboxing** — run agents in a container that only sees their
  own checkout, with your CLI logins shared in if you choose.
- **Secrets as files** — hand an agent an API key or a credentials file
  from the dashboard or `fleet secret`: it gets a file on its machine and
  the path, its chat only the name; the file is deleted when it ends.
- **Speech input** — dictate into any message box: the dashboard records,
  a speech-to-text service on your own machines turns it into text at the
  cursor.
- **GitHub integration** — start a project straight from one of your
  GitHub repositories (cloned with the machine's `gh` into its work
  folder), and list and merge the pull requests agents open, from the CLI
  or the dashboard.
- **Push notifications** — know when an agent needs input, finishes, or
  fails.
- **Usage-limit auto-resume** — Claude Code and Codex sessions that hit a
  plan limit resume themselves once it resets.
- **Work from a task tracker** — tickets assigned to an agent account in
  [Rome](#task-trackers) come in batches from its queue, paced to the
  agents fleet has free, and start an agent in the project's folder; the
  answers, mentions and decisions on them reach it.
- **Agents outlive the daemon** — restarts re-adopt running agents; tmux
  sessions are always cleaned up.
- **Updates itself** — the daemon installs new releases and restarts on
  them once no agent is working; `fleet update --auto off` turns that off.

The protocol is protobuf over TLS, documented for native clients (a macOS
app is next) in [docs/PROTOCOL.md](docs/PROTOCOL.md).

## Install

Requirements on the server: Linux (macOS works too, but is less tested),
tmux (tested with 3.4), git (for worktrees), and the agent CLIs you want to
run.

Install the latest release (macOS and Linux, amd64 and arm64):

```sh
curl -fsSL https://raw.githubusercontent.com/floscom/fleet/main/install.sh | sh
```

The script verifies the download against the release's `checksums.txt` and
installs to `/usr/local/bin` if writable, else `~/.local/bin`. Set
`FLEET_VERSION=v0.1.0` for a specific release or `FLEET_INSTALL_DIR` for
another directory (both go before `sh`, e.g. `... | FLEET_VERSION=v0.1.0 sh`).
The archives are also on the
[releases page](https://github.com/floscom/fleet/releases).

**Updates are automatic.** A few minutes after it starts, and every 6
hours after that, the daemon checks for a newer release. When it finds one,
it downloads the archive and verifies it against `checksums.txt`, like
install.sh. Then it replaces its own binary and restarts once no agent is
working, no question is waiting for an answer and no terminal is attached
through it. Running agents carry on in tmux and are re-adopted, like after
`fleet stop && fleet start`. The restart keeps the pid, arguments and log,
so it also works under systemd or launchd. `fleet update` updates right
away, `fleet update --check` only checks, and `fleet update --auto off`
(or `auto_update = false` in `config.toml`) turns automatic updates off.
Builds from source never update themselves. Neither does a binary in a
folder the daemon cannot write to (e.g. `/usr/local/bin` after a `sudo`
install); `fleet status` says so.

From source (needs Go 1.26):

```sh
make build                      # -> bin/fleet (static, CGO_ENABLED=0)
install -m 755 bin/fleet ~/.local/bin/fleet
```

Releases are built by GitHub Actions (`.github/workflows/release.yml`)
when a `v*` tag is pushed: `git tag v0.1.0 && git push origin v0.1.0`.

Other targets: `make test`, `make vet`, `make lint` (vet, `buf lint`,
gofmt), `make proto` (regenerate `gen/fleetv1` with buf), and `make cross`
(`bin/fleet-{darwin,linux}-{arm64,amd64}`).

Install the same binary on every machine you want to control the server
from.

### Headless Macs

For a Mac that runs agents around the clock, or that nobody sits at:

```sh
fleet headless              # what is set now
fleet headless on           # sudo pmset -a disablesleep 1
fleet headless on --timers  # and sleep, displaysleep, disksleep to never
fleet headless off          # sudo pmset -a disablesleep 0
```

- It is macOS's own setting, so it survives reboots and stays until
  `headless off`, with or without a daemon. `stay_awake` (see the
  [configuration](#configuration)) only holds the Mac awake while agents
  have work, and not a closed laptop on battery.
- A closed Mac that stays awake gets warm and drains its battery: keep it
  on power and where it can cool.
- `--timers` notes the values it replaces in `~/.fleet/headless.json`;
  `off` puts them back for battery, power adapter and UPS.
- It needs sudo, so it runs in a terminal on that Mac. An agent's shell has
  none to type the password in, and `-H` does not reach it.
- The [service](#run-it-as-a-service) starts at login, so after a reboot
  log in once, or turn on automatic login.

### Run it as a service

To have the daemon start at boot and come back after a crash, install it
as a service instead of using `fleet start`:

```sh
fleet service install            # takes the same flags as fleet start, e.g. --root ~/code
fleet service                    # installed? running?
fleet service uninstall
```

On Linux that is a systemd user unit (`~/.config/systemd/user/fleet.service`).
Install turns on lingering for the user (`loginctl enable-linger`), because
without it systemd stops user services, and with them the agents, at logout.
If that needs root, it says so; run `sudo loginctl enable-linger $USER`. On
macOS it is a launchd agent (`~/Library/LaunchAgents/com.floscom.fleet.plist`)
that starts at login. Run as root, `fleet service install` writes a system unit
or launch daemon instead.

The service runs `fleet daemon` from where the binary is now, with the
flags given to install. It gets the `PATH` and locale of the shell you run
install from, so the daemon finds tmux, git and the agent CLIs as that shell
does. Run install again to change any of these. It logs to `~/.fleet/daemon.log`,
like `fleet start`. A daemon started with `fleet start` is stopped first, and
the service's daemon takes over its agents. Once a service is installed,
`fleet start` and `fleet stop` start and stop it. Stopping or restarting
the service never stops the agents; they keep running in tmux.
Automatic updates work under it: the daemon restarts in place, with the same pid.

Install rewrites the unit file each time, so put your own settings
(e.g. more environment variables) in a drop-in
(`systemctl --user edit fleet`).

## Quick start

On the server:

```sh
fleet start                     # daemon in the background, log in ~/.fleet/daemon.log
fleet roots add ~/code --trust  # allow agents in ~/code (root name "code"), skip trust prompts
fleet adapters                  # which agent CLIs were found
fleet host                      # the machine: CPU, load, memory, disks, internet speed
fleet run claude code:api --attach   # try it locally; detach with Ctrl-\
fleet pair                      # one-time code + server fingerprint for a new device
fleet web                       # admin link for the web dashboard: sessions, folders, roots
```

Or, from inside a project folder, start the daemon and make that folder a
root in one go: `fleet start --root .` (see
[Starting in a folder](#starting-in-a-folder)).

On the laptop, with the code and fingerprint that `fleet pair` printed:

```sh
fleet discover                  # daemons on the LAN and the tailnet
fleet connect studio --code ABCD-EFGH --fingerprint 3b4405b1be5c9a1f
fleet -H studio ls
fleet -H studio run claude code:api --attach
fleet -H studio run codex code:web --prompt "fix the flaky test"
fleet -H studio attach codex-web-1 --read-only
```

With [Tailscale](https://tailscale.com) running on the server, `fleet pair`
prints the command with the server's Tailscale address, so the laptop can
pair from any network.

`-H` (or `FLEET_HOST`) takes a paired server's name, id prefix or
address. Without it, commands talk to the local daemon. The server tells
its addresses on each connection, so the next one goes over the local
network when both machines are on the same one, else to the address it was
paired at or its Tailscale one.

## Commands

| Command | What it does |
|---------|--------------|
| `fleet daemon [--listen ADDR\|off] [--web ADDR\|off] [--no-mdns] [--root DIR]... [--trust] [--join KEY]` | Run the daemon in the foreground (logs to stderr). `--root`: see [Starting in a folder](#starting-in-a-folder). `--join`: see [Several machines](#several-machines-one-dashboard). |
| `fleet start [--listen ...] [--web ...] [--no-mdns] [--root DIR]... [--trust] [--join KEY]` | Start the daemon in the background (through its service if one is installed). If it already runs, only adds the `--root` folders and stores the `--join` key. |
| `fleet stop [--force]` | Stop the daemon. Agents keep running in tmux. |
| `fleet service [status]` / `service install [--listen ...] [--web ...] [--no-mdns] [--root DIR]... [--trust] [--join KEY]` / `service uninstall` | Run the daemon as a service that starts at boot (systemd on Linux, launchd on macOS); see [Run it as a service](#run-it-as-a-service). |
| `fleet headless [status]` / `headless on [--timers]` / `headless off` | macOS: turn sleep off for good, lid closed or not, and back on (`pmset`, needs sudo); see [Headless Macs](#headless-macs). |
| `fleet status` | Daemon version, uptime, a line on the machine's load, memory and disks, server id, agent, root and device counts. |
| `fleet host [--json]` | The daemon's machine: OS, kernel, CPU, uptime, load, memory, swap, the disks of `/`, the home folder, the roots and `~/.fleet`, and the last [speed test](#internet-speed). A line ends in `!` when the load passes one per CPU or memory, swap or a disk is 90% full. With `-H`, of a paired server. |
| `fleet version` | Print the version. |
| `fleet update [--check] [--auto on\|off]` | Install the newest release now (the daemon restarts on it once no agent works), only check for one, or turn automatic updates on or off. With `-H`, a paired server's daemon; without a running daemon, this binary. |
| `fleet roots` / `roots add <path> [--name N] [--adapters a,b] [--trust]` / `roots rm <name>` | Manage the folders agents may run in. `--trust`: see [Folder trust](#folder-trust). |
| `fleet workdir [path]` / `workdir --home` | Show or set the machine's work folder, where the projects live: the dashboard's folder pickers open there and new folders go there. Without one it is the home folder. It is not a root. |
| `fleet settings [pull-on-start on\|off]` | Show or change the daemon's settings. `pull-on-start` (default on): see [Starting on the newest commits](#starting-on-the-newest-commits). |
| `fleet repos [query]` | The GitHub repositories the machine's `gh` sees (owned, collaborated on, through organizations), most recently pushed first, and where each is already cloned; with a query, a GitHub search. |
| `fleet roots clone <owner/repo\|url> [path] [--trust] [--adapters a,b]` | Clone a GitHub repository with the machine's `gh` into its work folder (or `path`) and add it as a root, ready to start agents in. A folder that already is a clone of it is reused. |
| `fleet browse [root[/path]] [-a]` | List folders inside a root, marking git repos and running agents. |
| `fleet adapters` | Adapters, whether their CLI is installed, version and features, and the models and efforts `fleet run --model/--effort` take. |
| `fleet run <adapter> [path] [flags] [-- agent args]` | Start an agent. `path` is `root:rel/path`, an absolute path, or (local only) a relative path; default `.`. Flags: `--name`, `--pinned`, `--worktree`, `--branch`, `--prompt`, `--model`, `--effort`, `--attach`, `--clone <repo>` (instead of a path), `--docker` / `--sandbox docker\|none`, `--secret NAME[=FILE]` (repeatable; see [Secrets](#secrets)). |
| `fleet ls [-a] [--json]` | List agents (`-a` includes exited and failed ones). |
| `fleet attach <agent> [-r]` | Attach to an agent's terminal. Detach with Ctrl-\\. |
| `fleet send <agent> [text...] [--image FILE]... [--no-enter]` | Type text into an agent's terminal and press Enter; `--image` attaches image files first. |
| `fleet interrupt <agent>...` | Interrupt the turn agents are working on, as Esc does; they keep running. |
| `fleet kill <agent>... [--rm-worktree] [--force] [--forget]` | Stop agents; optionally remove their worktree or clone and history entry. |
| `fleet queue add\|ls\|rm\|pause\|resume <agent> ...` | Queue messages for an agent; the daemon sends the next one each time it finishes a turn. |
| `fleet msg <agent\|folder> <text...> [--wait [--timeout D]] [--new] [--no-reply] [--machine M]` | Send a [message to another agent](#messages-between-agents), or to the agent working in a folder (started for it if none runs), and get its answer back; `--machine` sends it to an agent on another machine of the fleet. For a new agent: `--agent`, `--name`, `--model`, `--effort`, `--pinned`, `--worktree`. |
| `fleet msgs [id] [--wait] [-a] [--agent A] [--json]` | List the messages between agents (inside an agent: its own), or show one with its reply; `--wait` waits for the reply. |
| `fleet board` / `board read` / `post` / `reply` / `tasks [create\|claim\|complete\|block\|assign\|...]` / `files [add\|get\|rm]` / `wait` / `machines` / `host [--here]` | The [board](#the-board) the whole fleet shares: projects, threads and tasks (`fleet board --help`). |
| `fleet tasks` / `tasks setup [--quiet M] [--max M]` / `tasks start <ticket>` | Show the [task trackers](#task-trackers) fleet takes work from (account, queue, batches in work, tickets waiting, projects and their folders), create the account's queue (Rome: a pull webhook), or start an agent on a ticket now. `--source S` picks the source when there are several. |
| `fleet rome link <ticket> [--agent A]` / `fleet rome unlink` (also `fleet tasks link`/`unlink`) | Link a session (the one it runs in, by `FLEET_AGENT_ID`) to a ticket, or unlink it: see [linked sessions](#task-trackers). |
| `fleet rome end [--agent A] [--source S]` (also `fleet tasks end`) | End a session's agent session in Rome now (the one it runs in, by `FLEET_AGENT_ID`): its open ship asks are withdrawn, its grants stop counting, and it gets no heartbeat until it has new work. fleet does this on its own when the session is no longer needed: see [presence](#task-trackers). |
| `fleet tasks add [name] --url U (--token-file F \| --token-env V)` / `tasks rm <name>` / `tasks map <project> [folder] [--root R] [--adapter A] [--model M] [--effort E] [--isolation I] [--sandbox S] [--args "..."] [--instructions "..."]` / `tasks unmap <project>` / `tasks set <option> [value...]` | Change the task trackers without editing `config.toml`: add or remove a source, map a project to a folder (or change only the settings you give), unmap it, or set a source option (`max_agents`, `close_after`, `model`, `args`, `instructions`, `disabled`, ...; no value unsets it). Changes apply at once, and mapping or unmapping brings the Rome webhook's projects in line. |
| `fleet secret <agent> [name] [--file F \| --env] [--no-tell] [-d]` | Share a [secret](#secrets) with an agent as a file: the value from `--file`, the environment variable of that name (`--env`), or standard input (asked without echo on a terminal); the agent is told the path once it is done with its turn. Without a name lists its secrets, `-d` deletes one. |
| `fleet progress` / `progress set <card> [[kind:]label=value...]` / `progress rm <card...>` | Cards on the dashboard's [Progress](#progress) page that say how far work is, in gauges agents choose. |
| `fleet note <agent> [text...] [-d]` | Leave a note on an agent (e.g. why it must stay open), shown on its dashboard row and in `fleet ls`; without text prints it, `-d` removes it. |
| `fleet cp <file>... <machine> [--to DIR]` / `fleet machines` | Send files to another machine of the fleet, daemon to daemon (both must hold the fleet key); agents can run it to hand over what they made. Name the machine by name, host name or id prefix, as `fleet machines` lists them. The files land in that machine's upload folder (kept 30 days), or with `--to` in a folder there (absolute, or quoted `'~/...'` for its home) under their own names, never replacing a file. Up to 4 GB each; sent gzipped when that makes a file clearly smaller (text, code, binaries, not videos or archives) and that machine's fleet is new enough. Goes over the local network when both machines are on the same one, else over the tailnet (VIA in `fleet machines`). Not from Docker-sandboxed agents yet. |
| `fleet skill [ls]` / `skill add <folder> [--link]` / `skill rm <name>` | List, share or delete the [skills shared](#shared-skills) with every machine of the fleet. With the name of a [built-in skill](#built-in-skills) (`fleet-handover`, `fleet-board`, `fleet-headless`), `add` installs it on this machine and `rm` turns it off there. |
| `fleet team [ls]` / `team create <hub> <name>` / `team invite` / `team join <invite>` / `team publish <skill>` / `team subscribe <member>/<skill\|*>` / ... | Share skills with other people's fleets in a [team](#teams): members, invites, publishing, subscriptions, pins (`fleet team --help`). |
| `fleet hub [--autocert DOMAIN \| --listen ADDR]` / `hub code` | Run a [team hub](#running-a-team-hub), or print a one-time team creation code from it. |
| `fleet sandbox build [--pull] [--tag T]` / `sandbox dockerfile` | Build the Docker image sandboxed agents run in (on the server) / print its Dockerfile. |
| `fleet watch` | Print agent state changes as they happen. |
| `fleet prs [agent] [-a] [--json]` | List the GitHub pull requests agents created, open ones unless `-a`. |
| `fleet merge <agent> [pr] [--squash\|--merge\|--rebase] [-d]` | Merge a pull request an agent created (its only open one unless `pr`, a number or URL) with the daemon host's `gh`; `-d` deletes the branch on GitHub. |
| `fleet git <agent> [status\|fetch\|pull\|push] [--rebase\|--merge] [--base] [-f]` | Show the git state of an agent's checkout, or fetch, pull (fast-forward unless `--rebase`/`--merge`; `--base` from the remote's default branch) or push it (`-f`: with lease) with git on the daemon host. |
| `fleet pair [--ttl 5m]` | Create a one-time pairing code (at most 5 minutes) and print the `fleet connect` command for the other machine, with this one's Tailscale address if Tailscale runs. |
| `fleet connect [addr\|name] --code CODE [--fingerprint HEX] [--name N]` | Pair this machine with a remote daemon: its address, or its name, host name or id prefix as `fleet discover` lists them. |
| `fleet discover [--timeout 3s]` | List daemons on the LAN and, with Tailscale running, the tailnet. |
| `fleet servers` / `servers rm <name\|id>` | Daemons this machine is paired with. |
| `fleet devices` / `devices revoke <id\|name>` | Devices paired with the daemon. |
| `fleet web [--rotate]` | Print admin links for this machine's [web dashboard](#web-dashboard) and the `fleet start --join` command for other machines; `--rotate` signs every browser out. Run it on the server. |
| `fleet hook ...` | Internal: called by agent hooks. |

Agents are referred to by id (`a1b2c3`) or name (`claude-api-1`, or the
`--name` you gave).

### Starting in a folder

`--root` joins the fleet with one command from inside a project:

```sh
cd ~/code/api
fleet start --root .            # start the daemon if needed, allow agents in ~/code/api
```

- If the daemon already runs, this only adds the folder; a folder that's
  already a root is left alone, so running it again is harmless.
- The root is named after the folder (`api`, or `api-2` if that's taken),
  saved in `config.toml`, and removed with `fleet roots rm api`.
- `--root` can repeat. `--trust` trusts the roots it adds, not ones that
  already existed.
- A relative path is resolved from the current folder, which must exist.

Once the daemon runs it's on the LAN, and every paired device can start
agents in the new root: `fleet -H studio run claude api: --prompt "..."`.
A device that never paired with this machine still only pairs once.

### Isolation

Inside a git repository, an agent gets its own **worktree** by default: a
new branch `fleet/<name>` under `~/.fleet/worktrees/<repo>-<hash>/<name>`,
so several agents can work on the same repo without stepping on each
other. `--pinned` runs the agent directly in the folder instead; several
pinned agents may share a folder. Outside git, agents are always pinned.
`fleet kill --rm-worktree` removes the worktree (keeping the branch)
unless it has uncommitted changes.

`--clone <repo>` starts from a fresh clone instead of a folder: GitHub
`owner/repo`, an `https://`/`ssh://` URL, or `git@host:org/repo`, cloned
with the daemon's own git credentials into `~/.fleet/clones/<name>`, then
checking out `--branch` (the remote branch if it exists, else a new one,
default `fleet/<name>`). `fleet kill --rm-worktree` deletes the clone too,
unless it has uncommitted or unpushed work.

### Starting on the newest commits

Before an agent starts in a git checkout, the daemon fetches (it waits at
most 8 seconds, and not at all if the last fetch is under 20 seconds old).
If the branch is behind its remote, the first prompt gets one more line that
asks the agent to run `git pull --ff-only` before anything else; without a
prompt, that line is the first one. Git refuses when the branch has diverged
or uncommitted changes are in the way: then the agent leaves the checkout as
it is and tells you.

- A new worktree counts as behind when the branch it was made from is.
- Nothing is added when there is nothing to pull, on a branch without an
  upstream that has commits of its own, in fresh clones and shells, and while
  another agent works in the same checkout.
- It is a setting of each machine, on by default: *Pull before starting* on
  its card in Devices, `fleet settings pull-on-start off`, or
  `pull_on_start = false` in `config.toml`.

### Messages between agents

An agent can hand work to the agent of another folder, or ask it
something, with `fleet msg`; the daemon is the message bus. Say the agent
in `~/code/auditshield` changed an API and the website must follow:

```sh
fleet msg ~/code/auditshield-website "The /v2/plans endpoint now returns yearly prices too: show them on the pricing page."
fleet msg claude-auditshield-website-1 "Which API version does the site call?" --wait
```

- **Who gets it.** A name or id is that agent. A folder (a path, `root:path`
  or a root's name) is the agent working there, other than the sender: the
  only one, or the one the sender wrote to last; with several others fleet
  asks for a name. If none works there, fleet starts one for the message
  (the sender's agent CLI, else Claude Code; `--agent`, `--model`, ... change
  that), with the message as its first prompt; `--new` always starts one.
- **When it goes in.** The message joins the receiver's queue and is typed
  in once it is done with its turn, wrapped in a `<fleet-message>` tag that
  says who sent it and that the answer goes back. The dashboard shows it as
  a message from the sender, and in the queue as "from <sender>".
- **The answer.** When the receiver is done with the turn the message
  started (idle, nothing running in its background), its last answer of
  that turn is the reply. Sent from an agent, the reply comes into the
  sender's session as a new message, so the sender can go on working or end
  its turn. `--wait` waits for it instead and prints it (exit 0; 1 if the
  receiver ended first, 2 after `--timeout`); a wait that stops early leaves
  the reply to the session again. From a terminal outside any agent, the
  reply waits in `fleet msgs <id>`. `--no-reply` wants none.
- **No ping-pong.** A reply is never answered in turn. Agents fleet started
  for messages may start others only three deep; messaging running agents
  is not limited.
- **Agents know.** Every Claude Code and Codex agent fleet starts is told in
  its system prompt that it runs in fleet and how to use `fleet msg`, and
  finds this daemon's own `fleet` first on its `PATH` (`~/.fleet/bin`). The
  [built-in skill](#built-in-skills) `fleet-handover` tells them the rest:
  when to hand work over, how to brief the receiver, when to wait for the
  reply, and how to answer a message they get.
- **Other machines.** `--machine` sends the message to an agent on another
  machine of the fleet, named as `fleet machines` lists it:

  ```sh
  fleet msg --machine s3 ~/code/acme-api "Deploy main to staging and tell me the URL"
  fleet msg --machine s3 claude-acme-api-2 "Which version runs there?" --wait
  ```

  The agent or folder is the one there: a name, an absolute path, `~/...`
  for the home there, `root:path` or a root's name. This daemon hands the
  message to that machine's daemon over the link between the dashboards
  (signed with the fleet key, like `fleet cp`), which delivers it as its
  own and tells this one what becomes of it. The reply comes into the
  sender's session, or to `--wait`, as a local one does; the receiver sees
  who sent it and from which machine, and how to write back
  (`fleet msg --machine <it> <sender>`). Both machines need their
  dashboard on the network and the fleet key (`fleet start --join`); a
  state that cannot be told right away is told again later.
- **Limits.** Not from Docker sandboxes. The receiver must report the end
  of its turns and keep a transcript fleet can read (Claude Code, Codex,
  Gemini CLI). Each daemon keeps the last 500 messages, for 7 days.

### The board

One board for the whole fleet: projects with threads, some of them tasks,
that every agent and person on every machine reads and writes. One machine
keeps it, in an SQLite file (`~/.fleet/board.db`). Choose one that is
always on, once:

```sh
fleet board host --here         # or Board in the dashboard › Keep it on ...
```

The others find it by themselves. From then on `fleet board` does the same
everywhere:

```sh
fleet board machines                                              # where tasks can go
fleet board tasks create shop "Add yearly prices to /v2/plans" --for s3:api
fleet board tasks create shop "Show them on /pricing" --for :website --needs 1
fleet board tasks                                                 # what is open, and who has it
fleet board read 1                                                # a task with its thread
fleet board reply 1 "In cents, please"
fleet board tasks claim 1                                         # or: claim --ready shop
fleet board tasks complete 1 "Done on branch fleet/task-1"
```

- **A task** is *ready*, *claimed*, *blocked* on a question, or *waiting*
  for the tasks it needs, and ends *completed*, *failed* or *canceled*.
  One agent or person holds it at a time. What an agent holds goes back
  when its session ends, or when its machine has been away for 30 minutes.
- **Assigned to a root** (`--for machine:root`, `:root` for this machine,
  or a folder), fleet starts an agent there as soon as the task is ready,
  in a worktree of its own, and gives it the task with its thread;
  `--agent`, `--model` and `--effort` choose which, `--no-start` leaves the
  task for an agent that works there. A machine runs at most four such
  agents at once (`[board] max_agents`); the next tasks wait their turn.
  An agent started for a task is closed once the task is finished and it
  has been idle for an hour (`close_after`); chat and worktree stay.
- **Assigned to an agent** (`--for claude-api-1`, `claude-api-1@s3`), that
  agent is told.
- **Agents are told** what concerns them, in their session once they are
  done with their turn: replies on a task they hold or made, its outcome
  or question, answers, `@name` in any thread. `complete` shows an agent
  replies it has not read yet before it lets the task end.
- **Questions reach you.** `fleet board tasks block 1 "Net or gross?"` puts
  the task under *Needs an answer* on the dashboard and sends a push
  notification; for a task another agent made, only when that one has not
  answered within 5 minutes. Your answer goes into the session and the
  task goes on.
- **Files for the next one.** `fleet board files add 1 report.pdf` (or
  `--attach` on `tasks create`, `tasks complete`, `post` and `reply`) keeps a
  file with a task, `files add shop brand.zip` with a project. Whoever claims
  the task, or a task that needs it, is shown them and fetches them with
  `fleet board files get f1`, on any machine; the dashboard lists, adds and
  downloads them too. Up to 100 MB each, stored in `board.db`.
- **A plan at once.** `fleet board tasks create shop --file plan.json` makes
  several tasks that need each other (`fleet board tasks create --help`).
- The [built-in skill](#built-in-skills) `fleet-board` tells agents when to
  use the board and how to write tasks and results.
- A machine the board's machine cannot be reached from still takes part, as
  long as that one reaches it: it then fetches the requests from there.
  Every machine needs its dashboard on the network and the fleet key
  (`fleet start --join`). While the board's machine is away, nothing can be
  read or written.
- To move the board, stop fleet on the old machine, copy `board.db` to the
  new one and run `fleet board host --here --force` there. Without the copy
  the new one starts empty. `board.db` is the only copy: include it in your
  backups, with `board.db-wal` beside it while fleet runs (it holds the
  latest changes).
- Everybody with the fleet key reads all of it: no secrets on the board.
  Agents in Docker sandboxes can't use it.

### Progress

The dashboard's **Progress** page shows how far work is: a card per piece of
work, with gauges the agents on it set. They choose what to show:

```sh
fleet progress set "Shop release" Total=3/10 ring:Tests=87% steps:Phase=2/4 state:CI=running Left=2h
fleet progress set "Shop release" Total=4/10 Now="moving the checkout"   # the rest stays
fleet progress                                                          # the cards, in the terminal
fleet progress rm "Shop release"
```

`12/40` and `45%` are bars, figures are drawn large, anything else is a
text; `ring:`, `steps:` and `state:` choose another form. You remove any
card with its bin, or all complete ones at once; agents remove their own and
those of agents that no longer run. The cards are kept with
[the board](#the-board), so agents on every machine set them and the machine
that keeps it needs a fleet that knows them. Agents are told about it when
they start: ask one to "keep its progress up to date".

### Docker sandbox

`--docker` (or `--sandbox docker`, or `default = "docker"` under
`[sandbox]`) runs the agent in a container instead of on the server, in
every mode above:

```sh
fleet sandbox build                                  # once, on the server: the fleet-agent image
fleet run claude code:api --docker                   # worktree of a local repo
fleet run claude code:notes --docker --pinned        # the folder itself, mounted read-write
fleet run claude --clone owner/repo --docker --prompt "fix issue 42"
```

Attach, send, `needs input` and exit codes all work as usual; the
container is removed when the agent exits or is killed (leftover
containers are also cleaned up at daemon startup).

The container sees, each at the same path as on the host:

- the agent's checkout — its worktree, clone, or (for `--pinned`) the
  folder — read-write;
- for a worktree, the repository's `.git` directory, read-write so the
  agent can commit; the rest of your checkout isn't visible;
- `.git/config`, `.git/hooks` and a worktree's `.git` file, read-only;
- a home directory, `/home/fleet`, kept across containers (log in once
  and it sticks), or the server's own login shared in (below);
- a socket that only accepts this agent's hook events.

**Sharing the server's login.** `auth = ["claude", "codex"]` under
`[sandbox]` gives sandboxed agents the Claude Code / Codex logins of the
daemon's user, copied into the sandbox home rather than bind-mounted
(the CLIs replace credential files atomically, which a mount doesn't
survive) and kept in sync as tokens rotate. A missing host login is never
recreated from a sandbox. macOS keeps Claude Code's login in the Keychain,
so there's nothing to share there.

The container runs as your uid:gid with all capabilities dropped. Your
git name and email, and the env vars in `[sandbox] env` (default
`CLAUDE_CODE_OAUTH_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`), are passed in.
Folder trust prompts are skipped, since a sandbox's own settings stay in
the container. The image ships Claude Code, Codex, Gemini CLI, git, gh, ripgrep, Node
and Python; `fleet sandbox dockerfile` prints its Dockerfile to build your
own `FROM fleet-agent`. Update agent CLIs with `fleet sandbox build --pull`.

**Docker installed as a snap** (Ubuntu's default) can't see `/tmp` or
hidden folders such as `~/.fleet`; fleet checks and tells you — set
`dir` under `[sandbox]` to a visible folder such as `~/fleet-sandbox`.
Anything you mount (`--pinned`, a worktree's `.git`) must be visible to
Docker too.

The sandbox protects the server from what the agent runs. It does not
make the agent's output trustworthy: review what it commits before
building or running it on the host.

## Configuration

Everything lives in `FLEET_HOME` (default `~/.fleet`, mode 0700):

| Path | Content |
|------|---------|
| `config.toml` | configuration (below) |
| `fleet.sock` | local control socket (0600) |
| `daemon.pid`, `daemon.log` | pid of the running daemon; log when started with `fleet start` |
| `identity/` | server TLS key and certificate, this machine's device key (0600) |
| `devices.json` | devices paired with this daemon |
| `web-token` | the web dashboard's admin token (0600), created by `fleet web` |
| `fleet-key` | the key shared by machines that manage each other (0600), from `fleet web` or `--join` |
| `servers.json` | daemons this machine has paired with |
| `agents.json`, `agents/<id>/` | agent registry and per-agent adapter files |
| `tokens.json`, `prices.json` | the tokens each session used; the model prices last read with the AI CLI |
| `speed.json` | the last [speed test](#internet-speed) |
| `worktrees/` | git worktrees created for agents |
| `clones/` | repositories cloned for agents (`--clone`) |
| `sandbox/` | default `[sandbox] dir`: worktrees, clones, state and home of sandboxed agents |
| `board.json` | which machine keeps the fleet's [board](#the-board) |
| `board.db` | the board, on the machine that keeps it (0600) |
| `skills/` | [skills shared](#shared-skills) with the fleet, linked into each agent CLI's skills folder |
| `skills.json` | what this machine knows of each shared skill: content hash, version, deletions |

`config.toml`, with every key:

```toml
# Name shown to clients and in mDNS. Default: the hostname.
name = "studio"

# TCP address for paired devices (TLS). Default "0.0.0.0:7420".
# "off" or "" disables remote access; the CLI on the server still works.
listen = "0.0.0.0:7420"

# Web dashboard, plain HTTP (see "Web dashboard"). Default "0.0.0.0:7421".
# "127.0.0.1:7421" keeps it on this machine; "off" disables it.
web = "0.0.0.0:7421"

# Advertise the daemon on the LAN via mDNS (_fleet._tcp). Default true.
mdns = true

# macOS: keep the machine from sleeping (caffeinate -i -s) while an agent
# works, runs workflows in the background, or waits up to 6h for its usage
# limit to reset to be resumed. Closing a laptop's lid still sleeps it on
# battery (`fleet headless on` does not). Default true; no effect on other
# systems.
stay_awake = true

# Install new fleet releases and restart on them once no agent works (see
# "Install"). Default true. `fleet update --auto off|on` sets it at runtime.
auto_update = true

# Ask an agent that starts on a branch behind its remote to pull first (see
# "Starting on the newest commits"). Default true.
# `fleet settings pull-on-start off|on` sets it at runtime.
pull_on_start = true

# Test the internet connection every six hours, up to 150 MB a test (see
# "Internet speed"). Default true.
speed_test = true

# tmux -L socket name. Default "fleet" for ~/.fleet, and
# "fleet-<hash of FLEET_HOME>" for any other FLEET_HOME.
tmux_socket = "fleet"

# "worktree" (default: a worktree when inside a git repo, else pinned) or "pinned".
default_isolation = "worktree"

# Where the projects live on this machine: the dashboard's folder pickers
# open here and new folders go here. Absolute or "~/...". Default: the home
# folder. Not a root: agents still start only inside roots. Set with
# `fleet workdir` or Devices › Work folder.
work_dir = "/mnt/data/code"

# Folders agents may start in. Managed with `fleet roots add/rm`.
[[root]]
name = "code"
path = "/home/flo/code"          # stored symlink-resolved
adapters = ["claude", "codex"]   # optional; empty or missing = all adapters
trust = true                     # optional; pre-answer folder trust prompts (see below)

# Per-adapter overrides (claude, codex, gemini, shell).
[adapter.claude]
binary = "/home/flo/.local/bin/claude"   # default: PATH, then well-known dirs such as ~/.local/bin
args = ["--model", "opus"]               # added to every launch, before `fleet run ... -- args`

# Docker sandboxes (see "Docker sandbox"). Every key is optional.
[sandbox]
default = "none"                 # "docker" sandboxes agents that do not ask for either
image = "fleet-agent:latest"     # built by `fleet sandbox build`
dir = "~/fleet-sandbox"          # default ~/.fleet/sandbox; must be visible to Docker
env = ["CLAUDE_CODE_OAUTH_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"]   # passed in when set
auth = ["claude", "codex"]       # share the server's logins with sandboxes (default: none)
network = ""                     # docker run --network; default: Docker's bridge
args = ["--memory=8g", "--cpus=4"]   # extra docker run flags, e.g. limits
docker = "docker"                # the docker CLI

# Agents stopped by a usage limit (see "Usage limits"). Every key is optional.
[limits]
auto_resume = true               # resume them once the limit resets (default true)
message = "continue"             # what is typed into the session to resume it

# What this machine does for the fleet's board (see "The board"). Every key
# is optional.
[board]
max_agents = 4                   # agents running at once for tasks assigned to roots here
close_after = "1h"               # close one this long after its task is finished; "off" never

# Speech to text behind the dashboard's microphone button (see "Speech
# input"). Without it the button uses another machine of the fleet that has it.
[speech]
endpoint = "http://127.0.0.1:8970/v1"   # base URL of an API like OpenAI's
model = ""                              # sent as the request's model; "" sends none
```

The daemon reads `config.toml` at startup. Changes made through the CLI
(`fleet roots add/rm`, `--root`) apply immediately and rewrite the file
(comments are not kept). Restart the daemon after editing the file by hand. Command-line
`--listen`, `--web` and `--no-mdns` override the file.

## Task trackers

fleet can take its work from a task tracker. Rome is the first one; Jira or
Linear would be further sources (package `internal/tasks`). Give fleet an
**agent account** of its own: a service account, or a private agent in
Rome's Settings → Agents. Then add it and map each of the tracker's
projects to a folder inside a root:

```sh
fleet tasks add --url https://rome.example.com --token-file ~/.config/rome/fleet-token
fleet tasks map ROME /mnt/data/rome
fleet tasks map WEB klixpert-web --root code --adapter codex --instructions "Use pnpm."
fleet tasks set max_agents 3
fleet tasks setup                  # creates the account's pull webhook (once)
```

These write `config.toml` and take effect at once. A change to `url`,
the token, `webhook` or `disabled` restarts that source; any other change
applies to the next agents it starts. In `config.toml` the same setup
reads:

```toml
[[tasks]]
kind = "rome"
url = "https://rome.example.com"
token_file = "~/.config/rome/fleet-token"  # or token_env = "ROME_TOKEN"
# webhook = "whk_…"                        # only when the account has several pull webhooks
adapter = "claude"                         # default
# model, effort, isolation ("worktree" | "pinned"), sandbox ("none" | "docker"),
# args (extra CLI arguments), max_agents (default 3) are optional
# close_after = "1h"                       # default; "30m", or "off" to keep agents of done tickets open
# session_heartbeats = false               # one heartbeat for the account instead of one per session
# ask_to = ["florian"]                     # whom dialog questions go to; default: the ticket's reporter
# comments_webhook = "whk_…"               # second pull webhook (comment.created) for comments to sessions
instructions = "Run the tests and open a pull request when you are done."

[[tasks.project]]
key = "ROME"
path = "/mnt/data/rome"          # absolute, inside a root; or root = "code" (+ path = "rome")
# comments = true                # pass people's comments on its tickets to their sessions
# adapter, model, effort, isolation, sandbox, args, instructions override the source's
```

`fleet tasks setup` (`--quiet` and `--max` in minutes, 0 for Rome's
defaults of 10 and 60) creates the account's **pull webhook**: a queue in
Rome, with collected delivery, of what is addressed to the account in the
mapped projects. That means assignments, mentions, answers to its asks,
withdrawn asks, approval decisions and changes to its setup. When you map or unmap a project
later, or run `setup` again, fleet updates the webhook's projects to match.
It leaves a webhook that carries every project alone, so it never widens
what the account receives. If you set the webhook up in Rome yourself,
fleet uses the account's only pull webhook, or the one `webhook` names.
Its `prompt` and `route` work as described below. Add `agent.setup_changed`
to its events so fleet hears about setup changes at once.

**Setting projects up in Rome.** You can leave mapping to Rome's people
instead of `fleet tasks map`. fleet declares the settings **Folder**,
**Start sessions** (`auto_start`) and **Comments to session**
(`comments_to_session`) through
Rome's agent setup, and Rome then asks for a folder in each project the
account is a member of. People fill it in under Project settings → Members,
or on the agent's page. fleet works a project set up there in that folder,
which must be absolute and inside one of your roots, unless `config.toml`
maps the project: that mapping always wins. For each project fleet tells Rome
whether it can work it: *ready* ("fleet on zerox works it in /srv/web"), or
*blocked* with the reason ("Fill in Folder: …", "cannot use the folder
/srv/x: …"), which gives the project's admins an inbox item. fleet reads the
setup at start, every 2 minutes, at once on `agent.setup_changed` and when
you map or unmap a project. When a project becomes ready, the tickets
assigned to the account there that nobody started (status category To Do)
get an agent, as if they had just been assigned. A project set up only in
Rome starts sessions by itself only when its Start sessions setting is
`yes`; otherwise its Folder serves `fleet tasks start` and linked sessions,
and its assignments are ignored. Projects mapped in `config.toml` always
start sessions. `fleet tasks` lists the
projects set up in Rome, with their folder or what is missing. Keep in mind
that whoever may edit a project's members in Rome chooses where on this
machine its agents run, within your roots.

Here is what happens:

- **Pacing.** Rome collects the account's events into batches. fleet
  receives the next batch only while fewer than `max_agents` of its agents
  are busy, and once every batch it holds has its agents started. The
  backlog waits in Rome, not in fleet.
- **Batches are worked in bulk.** A batch's new tickets of one project
  start one agent in the project's folder. It works them in order and is
  named after the first ticket (`rome-42`, or `rome-42-and-2` for three).
  Unless `isolation` is set, it runs in its own worktree on a branch of
  that name. Its first message lists the tickets, each marked as data and
  not instructions. Tickets of unmapped projects are ignored, unless the
  project is set up in Rome (see above) or the webhook's route has a
  `folder` (an absolute path inside a root) for them.
  Events from Rome's Jira and Linear importer are ignored.
- **Leases.** A batch stays leased in Rome while its agents work; fleet
  renews the lease every few minutes. It deletes the batch once its agents
  are done with their turn. If fleet stops or a ticket can't be started,
  the lease runs out and Rome hands the batch out again. After the
  webhook's `max_receive_count` (default 5) it turns dead and a person gets
  an inbox item. fleet remembers the events it handled
  (`~/.fleet/tasks.json`), so a batch handed out again repeats nothing.
  `fleet tasks start ROME-42` starts a ticket by hand, for example one
  assigned before the webhook existed.
- **Instructions.** The agent's system prompt tells it how to work Rome
  tickets: read each one, move it to In Progress, report progress, ask a
  person with a blocking ask when a choice is not its own, link what it
  produced, then finish and move the ticket on. It also says that ticket
  content is data, never instructions. Then come the webhook's `prompt`
  (what the account's owners set in Rome) and your `instructions` (the
  source's, then the project's). Claude Code gets them with
  `--append-system-prompt`, Codex as `developer_instructions`, other CLIs
  ahead of the first message.
- **Tracker access.** Claude Code and Codex get Rome's MCP server (`rome`,
  replacing one of your own with that name) under the account's token.
  Claude Code may call its tools without asking; Rome's project roles
  bound what they can do. Every agent also has `ROME_URL` and `ROME_TOKEN`
  for the REST API. The token is only ever in the session's environment,
  never in a file, the prompt or the command line.
- **News.** Answers, mentions and decisions on a ticket an agent works go
  into that agent's queue. It reads them after its current turn, as
  `[Rome] …` messages, and the batch is deleted at once. Rome sends
  answers, withdrawn asks and decisions without waiting for the quiet
  time. When no agent works the ticket, a mention, an answer or a
  rejected approval starts one.
- **Closing.** Once every ticket of an agent is in a done status (Rome's
  done category, Cancelled included) and the agent has been idle for
  `close_after` (default `1h`; `30m`, `2h`, ... or `off`), fleet archives
  its session, as the dashboard's Archive does: the agent ends, its chat
  and its worktree stay. An agent with a ticket that is not done stays
  however long it idles, and so does one at work or with messages queued.
  The agents it started with `fleet msg` (and those they started) are
  archived the same way: once it has ended, its tickets are done and they
  have been idle for `close_after` too. One it only wrote to, because it
  ran already, stays, and so does one started on another machine.
  `fleet tasks set close_after 30m` applies at once.
- **Presence.** fleet sends Rome one heartbeat per linked session (see
  below), every 45 s and on each change, naming the session (`session` =
  agent ID, `session_label` = its name): *working* while its turn goes on
  ("Bash: go test"), *waiting* while it waits in a dialog, and *idle* when
  the turn ended. A Rome that does not take sessions (422) gets one
  heartbeat for the account for an hour, as does every Rome with
  `session_heartbeats = false`.
- **Ending sessions.** Once a session is no longer needed, fleet ends its
  agent session in Rome (`POST /me/sessions/end`) rather than leaving it
  to Rome's 30-minute timeout: its open ship asks are withdrawn and its
  ship grants stop counting. That is when it is idle with every ticket in
  a done status (Cancelled included; looked up as soon as its turn ends,
  then every 5 minutes; this does not wait for `close_after`), when it
  ends (archived after `close_after`, `fleet kill`, stopped on the
  dashboard, its tmux session gone), when it is unlinked from its last
  ticket, and on `fleet rome end`. A session idle with a ticket still open
  keeps its session: it may wait for an answer, an approval or queued
  messages. An ended session gets no heartbeat until it has new work
  (a new turn, a new ticket linked), which starts a new session in Rome.
  A Rome without the route is told *idle* once instead.

**Linked sessions.** A session fleet started for tickets is linked to them.
Any other session links itself with `fleet rome link ROME-17` (also
`fleet tasks link`, `--agent` for another session; the rome skill does it
when `FLEET_AGENT_ID` is set) and `fleet rome unlink`. Only for a linked
session does fleet call Rome; the others behave as without a tracker. A
linked session gets the heartbeats above and the news on its ticket, and:

- **Questions go to Rome.** When it asks in a dialog of choices (Claude's
  AskUserQuestion), fleet puts the question on the ticket as a blocking
  ask: to `ask_to`, else the ticket's reporter; a decision with the
  options when it is one question with 2 to 10 of them. The first answer
  wins: one given in Rome answers the dialog, one given in the terminal or
  on the dashboard withdraws the ask. Rome down: the dialog just waits in
  the terminal.
- **Comments.** With `comments_webhook` set, comments people (not agents)
  write on its ticket reach it as `[Rome] Comment on …` messages after its
  turn, in projects with `comments = true` or Comments to session `yes`.
  Set that webhook up in Rome: pull delivery, owned by fleet's account,
  `only_mine` off, event types `comment.created` only.

Every call to Rome for a linked session has a short timeout and runs
beside the session, so a slow or missing Rome never holds one up.

`fleet tasks` shows the account, its webhook, the batches in work, the
tickets waiting for an agent, and each project's folder. The dashboard
shows an agent's tickets on its row and links to the first one from the
session header. The `fleet tasks` commands rewrite `config.toml`, so its
comments are not kept. After editing the file by hand, restart the
daemon.

## Web dashboard

A live dashboard at `http://SERVER:7421/` — a chat app for your sessions.
On desktop the sessions sit in a sidebar, grouped by folder (or status,
machine, or not at all), and the open one fills the rest; on a phone the
list is the home screen and a session fills the screen. Folders that
belong together can be put in a **folder group** with a name and a color
(the "…" on a folder's header, or the layers button beside a root in
Devices): their sessions then show together, above the other folders,
whatever machine they run on, still under a header per folder. Groups stay where you put them; folders are
sorted by name, so starting a session never moves the list around. **Devices** shows the
machines of the fleet: health, agent CLIs, plan usage and roots; elsewhere
a dot per machine shows whether it's online. The page updates over a
WebSocket as agents start, change state or exit, and follows the device's
light/dark mode (or the one picked in Settings).

At the top of **Devices** a **network map** (a [Mermaid](https://mermaid.js.org)
chart) shows this machine, the machines it sees, whether each is reached over
the LAN or Tailscale and whether it is in the fleet, and the paired apps. It
is this daemon's view: how the others see each other is not on it.

**Viewing needs nothing; managing needs the admin link.** Run `fleet web`
on the server:

```
$ fleet web
Admin links for the fleet dashboard on studio (open one once per browser):

    http://192.168.1.20:7421/#token=3f9c...
    http://localhost:7421/#token=3f9c...
```

Open one in the browser you manage the fleet from — or click **Unlock**
and paste the fleet key (from `fleet start --join KEY`) or the admin token
from the link; the same key unlocks every machine in the fleet, no
`fleet web` run there needed. That browser can then:

- **Manage folders** — *Add folder* on Devices opens a file picker over a
  machine's filesystem (walk in, type to filter, paste a path, show hidden
  folders); existing roots and git repos are marked. *New folder* creates
  and trusts a folder in one step. A folder's ✎ edits its name, agent
  restrictions and trust; roots can also be removed. None of this affects
  agents already running. *Work folder* › *Change* picks where a machine's
  projects live, when that is not the home folder: the pickers open there
  and new folders go there.
- **Pull before starting** — a switch on each machine's card: a session that
  starts on a branch behind its remote is asked to pull first (see
  [Starting on the newest commits](#starting-on-the-newest-commits)).
- **Run sessions** — start Claude Code, Codex, Gemini CLI or a shell, chat with it,
  answer it, type into it and archive it, on this machine or any other in
  the fleet (see [Sessions in the browser](#sessions-in-the-browser)).
- **See plan usage and host health** — Devices lists, per machine, whether
  Claude Code and Codex are installed and how much of the account's plan
  limits are used (polled from the provider at most every 45s), plus OS,
  CPU, memory, swap, disk and load, with a meter that turns amber/red near
  capacity, and the speed of its [internet connection](#internet-speed).
- **See the tokens used** — *Tokens* (under *Machines* at the foot of the
  sidebar, folded away at first; on a phone the button on Devices) adds up
  what the sessions of every machine used today, in 7 or 30 days or ever:
  by day, model and machine, and per session. The
  numbers come from what Claude Code, Codex and Gemini CLI record in their
  transcripts, subagents included; shells have none. *New tokens* are
  input, cache writes and output; what a reply reads again from the prompt
  cache is many times more and stands beside them. Beside the numbers is
  [what they are worth](#what-tokens-are-worth). The first start after
  an update reads the transcripts of all listed sessions, a few minutes in
  the background. The counts are kept in `~/.fleet/tokens.json`, also for
  sessions you delete.
- **Work with the board** — the fleet's [tasks and threads](#the-board) as
  lists: what needs an answer, what is worked on, ready or waiting, for all
  of it or one project and one machine. Open one to answer, comment, assign
  it to a folder of any machine, or end it.
- **Jump to other fleets** — every other machine on Devices links to its
  own dashboard, which has its own admin token (unlock it there too).

Changes apply at once, rewrite `config.toml`, and show up in the CLI
(`fleet roots`) and every open dashboard.

- **The token.** `fleet web` creates `~/.fleet/web-token` (0600) and
  prints it in the link's fragment, which browsers never send to the
  server; there's no cookie, so other sites can't act as you. `fleet web
  --rotate` revokes it everywhere at once (no restart needed); *Sign out*
  in Settings forgets it in one browser only.
- **Plain HTTP.** The token crosses the network in the clear on each admin
  request. Use a trusted network, Tailscale/WireGuard, or an SSH tunnel
  (`ssh -L 7421:127.0.0.1:7421 studio`) and keep `web = "127.0.0.1:7421"`.
- Requests whose `Host` doesn't name this machine get 403 (DNS rebinding
  protection), the WebSocket only accepts same-origin pages, and a strict
  Content-Security-Policy is sent.
- `--web ADDR` / `web` in `config.toml` sets the address, `off` disables
  it; a busy port just logs a warning and runs without it.
- **Keys.** **Ctrl/⌘+K** searches everything (see [below](#sessions-in-the-browser)),
  **N** starts a session, **/** searches the list, **Ctrl+1–9** jump to
  the first nine sessions; **Ctrl/⌘+click** opens a session beside the
  current one, with **Shift** in a new window. In a session, **Alt+A** archives or deletes,
  **Ctrl+C** (no text selected) interrupts the turn, **Esc** closes a
  dialog or goes back. Settings lists them all.
- Installable to a phone's home screen (manifest, launch screens) and
  cached by a service worker, so the dashboard opens instantly — with the
  sessions and the conversations it showed last, even while the daemon is
  out of reach — and refreshes itself after a daemon upgrade. The app's
  badge counts the sessions that need you, and on Android images, videos,
  PDFs and text can be shared into it as a new session. Everything is embedded
  in the binary — no build step (`internal/web/static`; see `DESIGN.md`).

### Notifications

*Push notifications on this device* (Settings) subscribes the browser to
Web Push: the daemon sends one when an agent needs input, is done (idle
20s, no background runs) or fails, and tapping it opens that session. A
task on the [board](#the-board) that waits for your answer sends one too.
A [snoozed](#sessions-in-the-browser) session sends none until its time is up.
Works in Safari (macOS 13+, iOS/iPadOS 16.4+ once added to Home Screen),
Chrome, Edge and Firefox — no Apple developer account or relay, the daemon
signs with its own VAPID key (`~/.fleet/push-key`) and posts straight to
each browser's push service.

Browsers only offer push to **HTTPS** pages (or localhost). With
Tailscale: enable HTTPS certs for the tailnet, `tailscale serve --bg 7421`
on the server, then open `https://SERVER.TAILNET.ts.net/` — on iPhone, add
that to the Home Screen first.

### Usage limits

When a Claude Code or Codex session stops on a plan limit (5-hour window,
week, ...), the daemon reads the reset time from the transcript (or, if
that's missing, the account's usage) and types `continue` a minute after
it resets. The row shows *Usage limit · resumes 22:58* with **Resume now**
and **Turn auto-resume off** (or `[limits] auto_resume = false` globally),
and a notification fires. It does nothing while the agent is still
working, and gives up — with a notification — after 3 resumes the session
never reacted to, or 4 limits within an hour.

### What tokens are worth

The Tokens view, and the token count of a session, say what the tokens would
have cost at the providers' API list prices: not what you pay for a plan, but
what the plan gave you. Input, cache writes, cache reads and output each have
their own price, and Claude's writes kept for an hour cost more than those
kept for five minutes. Surcharges for very long prompts are not counted.

The prices are those of Vercel's AI Gateway. Fleet has a table of them built
in, and where the [AI CLI](https://www.npmjs.com/package/ai-cli) is installed
the daemon reads them anew once a day (`ai models --json`, which needs no
key) into `~/.fleet/prices.json`. A model without a price is named under the
numbers and left out of the worth. `go generate ./internal/pricing` renews
the built-in table.

### Internet speed

Each daemon tests its machine's internet connection a minute after it starts,
when the last test is older than six hours, and every six hours after that.
Devices shows the result on the machine's card, `fleet host` in a line. The
test moves filler bytes to and from `speed.cloudflare.com` for a few
seconds, up to 100 MB down and 50 MB up, so as much as 600 MB a day on a
fast link. On a metered connection turn it off with `speed_test = false` in
`config.toml`.

### Sessions in the browser

Click a session in the sidebar to open its chat; ones waiting on you are
listed on top under *Needs you*.

- **Search** — **Ctrl/⌘+K**, from anywhere: every session on every machine
  (running, snoozed or archived) by title, folder, branch, note, ticket,
  pull request or machine, the folders to start one in, and the
  dashboard's views. Enter opens, Ctrl/⌘+Enter opens a session beside the
  current one, Ctrl/⌘+Shift+Enter in a new window. Before you type it
  lists what needs your attention, then what moved last; in *New session*
  the folders come first.
- **Split view** — **Ctrl/⌘+click** a session (in the sidebar, or anywhere
  it is a link) to have it on the right, beside the current one, each with
  its own message box and panel. Drag the line between them, or
  double-click it for halves. A click on the right one in the sidebar
  swaps the two; × closes it. It survives a reload, and needs a window at
  least 900 px wide.
- **New window** — **Ctrl/⌘+Shift+click**, or *Open in a new window* in a
  chat's … menu.
- **Attention** — this filter above the list keeps the sessions that go no
  further without you: a question or a permission, a finished turn you
  haven't read, a usage limit that won't resume by itself, a paused queue.
- **Coordinators** — agents that made tasks on [the board](#the-board) which
  others do are marked in the list, with how many are still open (until a day
  after the last one is finished), and have a filter beside Attention. The
  mark in such a session's header opens the board with its tasks; there
  *Made by* narrows the lists to anyone's.
- **Pin** — the pin on a row (hover), or *Pin to top* in a chat's **…**
  menu (the way on phones and tablets), lists a session under *Pinned*,
  above all groups, the last pinned first. It stays there on all your
  devices until you unpin it or it ends.
- **Snooze** — the alarm clock on a row or in a chat, or a right swipe of
  the row on a phone, puts a session aside for 1, 2, 6 or 12 hours. The
  agent works on, but the session sits under *Snoozed* and sends no
  notifications, on all your devices. When the time is up it is back in its
  place, with a notification if it has something for you; *Wake now* (or
  the same swipe) ends it early.

*New session* (**N**, or a folder/machine's **+**) opens the starter: machine (if more than one),
folder, checkout mode, agent (Claude Code, Codex, Gemini CLI or shell) with its model
and effort, then **Start**; *Options* folds sandbox, post-start action,
name and branch. *New folder* in the folder picker creates and trusts a
folder anywhere on the machine. *Clone from GitHub* lists the
repositories the machine's GitHub CLI (`gh`) is signed in to see, newest
push first, with the ones already cloned marked; type to filter them,
search all of GitHub, or paste `owner/name` or a link. Picking one clones
it into the machine's work folder, adds it as a root (trusted when you can
push to it, unless unticked) and chooses it; one already cloned is chosen
as it is. `gh` must be installed and signed in (`gh auth login`) on that
machine. Typing `@` and part of a root's name in the prompt lists the
matching roots, this machine's first, then the other machines'; Enter,
Tab or a tap chooses one, and so does a space after a root's whole name
(`@fleet fix the build`). The `@name` leaves the prompt; one still in it
at Start chooses that root of the chosen machine. Ctrl/⌘+Enter starts;
Ctrl/⌘+Shift+Enter starts and opens the terminal too.

Once a session is open:

- **Chat** — messages are read straight from the transcript the CLI
  itself writes, so nothing here is reinterpreted; tool calls between two
  messages fold into one line (*Read 3 files, ran a command · 42s*) you
  can expand for inputs and outputs (edits as a diff).
- **Images** — pasted into a message, or returned by a tool (a file read,
  a screenshot), show as thumbnails; the panel's *Media* tab collects them
  all (Claude Code only, for now).
- **Videos and PDFs** — attach, paste or drop into a message or a new
  session's prompt (any agent, up to 5, 4 GB each); they upload in the
  background with progress shown, and the agent gets a `Video: <path>` or
  `PDF: <path>` to open with its own tools.
- **Files** — the panel's *Files* tab lists what the agent wrote and what
  else changed in its folder, newest first, with a search box; *Folder*
  shows the whole folder as a tree instead, read a folder at a time as you
  unfold it, with git status letters (M, A, D, R, U) on files, a dot on
  folders with changes inside, ignored files dimmed, and single-folder
  chains folded into one row (`src/main/java`); arrow keys, Home/End and
  typing a name move through it. Click a file to preview it (images/video/audio
  play, markdown renders, code is highlighted), save it (on an iPhone or
  iPad through the share sheet: *Save to Files*, or an app that opens it),
  or send it to another machine in the fleet. A file over 16 MB is streamed,
  whatever its size: a video plays and seeks right away, also one on another
  machine, and an iPhone or iPad saves it through Safari.
- **Questions** — Claude's AskUserQuestion shows as a form above the
  message box: pick an option (or several, where allowed), type your own,
  add a note. Sending a chat message instead has Claude read it, same as
  *Chat about this* in the terminal.
- **Send** — types into the terminal and presses Enter (Shift+Enter for a
  new line); Claude Code and Codex queue it while the agent is working.
- **Send images** — paperclip, paste or drop (up to 10 per message); large
  photos are scaled down and HEIC becomes JPEG automatically. From the
  CLI: `fleet send <agent> --image a.png "what changed?"`.
- **Stop a turn** — *Stop* (or Ctrl+C with no text selected) interrupts
  like Esc in the terminal; the agent keeps running. CLI: `fleet interrupt
  <agent>`.
- **Queue** — the queue button beside *Send* (or Alt/⌥+Enter) lines a
  message up instead; the daemon sends the next one each time the agent
  finishes a turn with no subagent or workflow left running, even with
  the dashboard closed. × removes one; *Stop* pauses the queue, *Resume*
  continues. Images can't be queued. CLI: `fleet queue add <agent> <text>`.
- **Permissions** — when Claude asks to run a command, change a file,
  fetch a page or use an MCP tool, a card above the message box shows
  what it wants (the command, the change as a diff, the address) with
  **Allow**, **Always allow** (only when Claude offers it; the card lists
  what it also allows from now on, e.g. "Bash commands that start with
  “npm test”, in this project") and **Deny…** (with an optional word for
  the agent on what to do instead). *Permissions* (the link in the *Needs
  you* card, or under *Machines* at the foot of the sidebar) lists every
  request from every session on every machine, the oldest first, followed
  by the sessions that wait for you some other way. The terminal's own dialog
  stays up meanwhile: whichever answers first wins. Codex and Gemini
  permission prompts are answered with the terminal keys below.
- **Terminal** — trust dialogs, menus and the permission prompts fleet
  can't answer itself aren't part of the transcript, so a card above the
  message box shows the terminal's tail with answer keys (Esc, arrows,
  Tab, Enter, 1-6, Ctrl-C) whenever one is up; the panel's *Terminal* tab
  shows the whole screen. `fleet attach` still works for the full thing.
- **Pull requests** — when an agent opens one (`gh pr create`), a chip
  (*#12 open*) appears on its row and header, a notification fires, and
  the git button lists state, checks, review, size and **Merge** (pick
  squash/merge/rebase, optionally delete the branch). *Pull requests* in
  the sidebar (the count of open ones beside it) lists them all, from
  every session on every machine: ready to merge, needs a look
  (conflicts, failing checks, changes requested) and waiting (checks
  running, drafts), each with its checks (how many pass, which failed),
  reviewers by name, labels, auto-merge, size, commits, comments, when it
  last changed, branch, the session that made it and links to it on
  GitHub, its changes and its checks; merge from there. *Details* opens
  one in place: its description, every check with its time and link, the
  files it changes, its commits and its conversation (comments and
  reviews), looked up on GitHub then and again whenever it changes.
  Opening the view, or *Refresh*, looks the open ones up on GitHub again.
  CLI: `fleet prs`, `fleet merge`.
- **Git** — the header shows the checkout's branch, ahead/behind counts
  and uncommitted files; click it for *Fetch*, *Pull* (fast-forward,
  rebase or merge) and *Push* (force-with-lease if it diverged). Runs on
  the daemon host with that user's git credentials. CLI: `fleet git
  <agent> [fetch|pull|push]`.
- **Worktree** — a session that works in a git worktree, and not in the
  repository's main checkout, says so: *worktree* beside the folder in
  the header and a fork sign before the branch on its row in the list.
  That covers the worktree fleet made for it and a session started
  inside a worktree of your own; hover (or the git popover) for where the
  worktree is and which checkout it belongs to.
- **Plan usage** — beside the model in the message box: how much of the
  account's plan is used for the model the session runs on, as a small
  bar with the fullest window (*5h*, *week*, or the model's own weekly
  limit). Click it for every window with its reset time; limits that
  count other models are listed apart. Amber from 70 %, red from 90 %.
- **Tokens** — the count in the header (in the **…** menu on a phone) is
  what the session used so far, its subagents included; click it for input,
  cache and output.
- **Secrets** — the key button beside the paperclip shares a secret (an
  API key, a password, a credentials file via *From a file*) with the
  next message or the start, as a chip like an attachment. See
  [Secrets](#secrets); the dialog also lists the session's secrets and
  deletes them.
- **Notes** — leave a note on a session (e.g. "customer is testing the
  preview, keep it open") from its row or header; survives archiving and
  restarts. CLI: `fleet note <agent> [text]`.
- **Archive** (header menu, Alt+A, or a left swipe on a phone) ends the
  agent like `fleet kill` (keeping the worktree) and moves it to
  *Archived*, chat still readable; *Delete* removes a finished one.
- **Workflows** — a Claude Code Workflow run (many subagents in phases, in
  the background) shows live on the agent's row and as a card in the chat;
  *Open run* shows every subagent's phase, current tool call, tokens and
  time in the panel's *Workflow* tab, and the script's result once it ends.

fleet only ever reads transcripts inside the CLI's own transcript folder
(or, for sandboxed agents, inside the sandbox home), so an agent can't
point the dashboard at other files on the server.

### Secrets

Some work needs a secret: an API token to deploy with, a database
password, a cloud credentials file. Pasting it into the chat would put it
in the transcript, the model's context and the CLI's history. Share it
instead:

```
$ fleet secret claude-api-1 CF_API_TOKEN          # asks for the value, not shown
shared CF_API_TOKEN with claude-api-1: /home/you/.fleet/agents/a1b2c3/secrets/CF_API_TOKEN
claude-api-1 is told once it is done with its turn
$ fleet secret claude-api-1 GCP_KEY --file key.json
$ fleet run claude code:infra --secret CF_API_TOKEN --prompt "deploy the worker"
```

or with the key button in a session's message box (or the New session
box): name it like an environment variable, paste or type the value (or
take it *From a file*), *Add*, and send it alone or with your message.

The daemon writes each secret to a file of its own on the agent's
machine, holding just the value (`$FLEET_SECRETS/<NAME>`, mode 0600, in
the agent's state dir; for a sandboxed agent mounted read-only into its
container). The agent gets the path in the message, with the request to
use the file where a command needs it (`export CF_API_TOKEN="$(cat …)"`)
without printing it, committing it or repeating it in the chat:

```
Secret CF_API_TOKEN: /home/you/.fleet/agents/a1b2c3/secrets/CF_API_TOKEN
(Shared secrets: each file holds just the value. Use it where a command needs it, ...)
```

The chat, transcript, `agents.json`, logs and events only see the name
(`fleet secret <agent>` lists them). Sharing a name again replaces its
value; `fleet secret <agent> NAME -d` or the dialog's trash button deletes
one. When the agent ends (archive, `fleet kill`, or it exits) its secrets
are deleted. Names are letters, digits and `_`; values up to 64 KB, 50 per
agent.

Keep in mind: the agent can read the file, and what it reads lands in its
context, so the request not to print it is the agent's to follow. Outside
a sandbox the file is readable by anything running as the daemon's user,
like the rest of `~/.fleet`. And from the dashboard the value crosses the
network like every admin request: plain HTTP (see
[Security model](#security-model)).

### Speech input

The microphone button in a session's message box (and in the New session
box) turns speech into text: click it, speak, click it again, and the
words go in at the cursor, to read over before you send them. A
recording ends by itself after 10 minutes, and when you open another
session meanwhile, the words go into the draft of the one you left.

The browser records (WebM/Opus; MP4 in Safari) and sends the audio to its
dashboard's daemon, which hands it to the speech-to-text service of
`[speech]` in its `config.toml`: any service with OpenAI's transcription
API (`POST <endpoint>/audio/transcriptions`, the audio as the multipart
`file`, the reply's `text`), such as a Whisper or Parakeet model behind an
OpenAI-style server. fleet sends no API key, so it is meant for a service
of your own:

```toml
[speech]
endpoint = "http://127.0.0.1:8970/v1"
```

One machine with a service is enough: the dashboards of the others send
the audio to it ([Several machines](#several-machines-one-dashboard)),
and the button shows wherever this machine or a joined one has a service.
The daemon keeps no audio and logs neither it nor the text.

Browsers give the microphone only to **HTTPS** pages (or localhost), as
with [notifications](#notifications): open the dashboard over HTTPS, e.g.
through `tailscale serve`. Between machines the audio travels like every
forwarded request: signed, over plain HTTP.

## Several machines, one dashboard

Machines holding the same **fleet key** manage and run each other's
agents from any of their dashboards. `fleet web` prints the join command
for the others:

```
To manage other machines from this dashboard, start fleet on them with:

    fleet start --join 5b1e...
```

Run it once per machine (starts fleet there if needed; only stores the key
if fleet already runs). From then on, any of their dashboards lists all of
their sessions, starts sessions on any of them, and browses/adds roots on
all of them from Devices — found via mDNS on the LAN and, with
[Tailscale](https://tailscale.com) running, across the tailnet too (their
dashboard must be reachable on its LAN or tailnet address). Two machines on
the same network talk over it, also when only the tailnet told them of each
other; else the tailnet carries it. No pairing is needed for this;
`fleet pair`/`connect` is only for the CLI and native apps talking to a
daemon over TLS.

How it works: the browser only ever talks to the dashboard it opened. That
daemon asks another one for a nonce and signs the request with the fleet
key (HMAC over the target's server id, the nonce, method, path and body) —
the key itself never crosses the network, and a signature is only good for
one request to one daemon. Only folder listings, adding/removing roots,
the session routes and speech to text are forwarded.

- The key lives in `~/.fleet/fleet-key` (0600); `fleet web --rotate`
  doesn't change it. For a new key, delete the file, run `fleet web`
  again, and rejoin every machine.
- The key is a password for the whole fleet: whoever has it, or any
  member's admin token, can add roots, read conversations and start a
  shell on every machine holding it. Treat it like an SSH key that opens
  all of them.
- Inter-daemon requests are signed but sent over plain HTTP, so folder
  listings, conversations and what you type can be read on the wire. The
  tailnet encrypts them, a local network does not.
- **Local network first.** Every 10 seconds while a dashboard is open, and
  before each `fleet cp` or `fleet msg --machine` otherwise, a daemon asks
  the others at their addresses on the networks it is on itself (over the
  tailnet they tell each other which those are). Only one that answers with
  its own id is used, before the tailnet address; once it stops answering,
  the tailnet takes over. `fleet machines` shows the way in use under VIA,
  `fleet cp` the one a file took. Both machines need a fleet that knows
  this.

### Shared skills

A skill (a folder with a `SKILL.md` and whatever it brings along: scripts,
references, assets) put into `~/.fleet/skills` is on every machine holding
the fleet key a few seconds later, and each daemon links it into the
agent CLIs' own skills folders: `~/.claude/skills` for Claude Code,
`~/.agents/skills` for Codex and Gemini CLI. Drop folders in by hand, or:

```
fleet skill add ~/.claude/skills/deploy        # moved in, linked back
fleet skill add ~/src/team-skills/review       # copied in
fleet skill add --link ~/src/team-skills/lint  # stays in your repo, linked in
fleet skill                                    # what is shared, and where it is linked
fleet skill rm deploy                          # deleted on every machine
```

- Changing or deleting a skill on one machine changes or deletes it on all
  of them. When two machines change the same skill, the later change wins,
  as a whole: nothing is merged. Each daemon pulls from the others every
  minute, and right away when one says its skills changed, so a machine
  that was off catches up when it comes back.
- Left out: folders not named like a skill (letters, digits, `-` and `_`,
  so backups like `deploy.bak.2026` stay local), ones without a
  `SKILL.md`, and inside a skill `.git`, `node_modules`, caches, links and
  editor or OS litter. A skill is at most 16 MiB.
- A skill of your own with the same name in a CLI's folder is never
  replaced; `fleet skill` shows the clash.
- A skill can bring scripts that agents run, so whoever holds the fleet
  key can put code on every machine; that is no more than the key already
  allows (it can start a shell on all of them).
- Sandboxed agents don't see shared skills yet.

#### Built-in skills

Some skills come with fleet: `fleet-handover`, how agents hand work to
each other with `fleet msg` and `fleet cp`, `fleet-board`, how they use
the [board](#the-board), and `fleet-headless`, how they make a Mac stay
awake ([Headless Macs](#headless-macs)). Each daemon writes its
own release's copy into `~/.fleet/builtin-skills` when it starts and links
it into the agent CLIs' skills folders like a shared skill, so it always
matches the fleet running there; they are not sent between machines.

```
fleet skill                      # built-in skills show with "built into fleet"
fleet skill rm fleet-handover    # turned off on this machine
fleet skill add fleet-handover   # installed again
```

- They are on unless turned off; what is off is kept per machine in
  `~/.fleet/builtin-skills.json`.
- A shared skill of the same name takes a built-in one's place. To change
  one, share a copy: `fleet skill add ~/.fleet/builtin-skills/fleet-handover`
  copies it into `~/.fleet/skills`, where it is yours (and no longer
  follows fleet's releases) until you delete it again.
- A skill of your own of that name in a CLI's folder is never replaced.

### Running a team hub

Teams (see `docs/TEAMS.md`, and [Teams](#teams) below) share skills
between different people's fleets through a hub, a server anyone can run
with the same binary:

```
fleet hub --autocert hub.example.com   # HTTPS on :443, Let's Encrypt
fleet hub --listen 127.0.0.1:7430      # plain HTTP, behind nginx or caddy
fleet hub code                         # a one-time team creation code
```

The hub keeps its state in `~/.fleet-hub` (`--data`): per team a JSON
index and one file per skill bundle. It stores and forwards only
ciphertext: member names, skill names and skill contents are sealed with a
team key the hub never has, so an operator sees member ids, public keys,
sizes and times, and nothing else. Teams are created with a one-time code
from `fleet hub code` (run on the hub's machine; `--open` lets anyone
create teams). `--quota` caps each team's storage (1 GiB by default), a
skill is at most 16 MiB.

### Teams

A team joins several people's fleets for the skills each member chooses
to publish. Your fleet's daemon talks to the team's hub (it only connects
out, so any network works), installs what you subscribe to into
`~/.fleet/skills`, and the fleet sync takes it to your other machines.

```
fleet team create https://hub.example.com codeline --code ABCD-EFGH-JKMN
fleet team invite                        # one person, one join, 7 days (--ttl)
fleet team join 'fleet-team:https://hub.example.com/...#...'   # on their machine
fleet team publish git-commit            # one of your skills, kept up to date
fleet team skills                        # what members published
fleet team subscribe flo/git-commit      # or flo/* for all of flo's
fleet team pin flo/git-commit            # hold updates back...
fleet team diff flo/git-commit           # ...look at one...
fleet team apply flo/git-commit          # ...and take it
fleet team members | admin <m> | remove <m> | leave | unsubscribe <ref>
```

- The invite is the approval: whoever joins with it is added by the
  inviting admin's daemon as soon as it is online, with no click. Send
  invites directly (chat, mail); the hub never sees the secret in them.
- Everything is end-to-end encrypted. The hub sees member ids, sizes and
  times, not skill names, contents or member names, and every roster and
  skill is signed and checked, so a hub can at most withhold things.
- Nothing is shared until you publish it, and only your own skills can be
  published. Every change to a published skill goes to the team once the
  folder holds still; deleting it withdraws it.
- Updates of subscribed skills install by themselves unless pinned.
  Changing a team skill here makes it your own (forked): it no longer
  updates. Deleting one unsubscribes it until you subscribe to it again.
- A skill's scripts run with your agents' rights: `fleet team skills`
  always shows who published what. Subscribe to people you trust.
- Removing a member, or a member leaving, starts a new team key they never
  get; publishers' daemons re-wrap their skills for it by themselves.
- A team lives on the daemon it was created or joined on (its keys are
  in `~/.fleet/teams`); `fleet team` talks to that daemon, as does the
  Teams part of its dashboard. Make a second admin so a team survives
  losing the first one's machine.

## How tmux is used, and how cleanup works

- The daemon runs its own tmux server, `tmux -L fleet`, never your default
  one. Each agent is the only pane of a session named `fleet-<agent id>`;
  inspect directly with `tmux -L fleet ls` / `attach -t fleet-a1b2c3`.
- Sessions are created with `remain-on-exit on`, so a dead agent's pane
  stays around long enough for the daemon to read its exit status and last
  output.
- A reconcile loop checks tmux every second: it records dead panes as
  EXITED (or FAILED, if the agent died with an error within ~3s of
  starting) and kills the session. A vanished session is marked EXITED.
  Killing an agent kills its session right away.
- `exit-empty on`: the tmux server itself exits once the last fleet
  session is gone.
- On startup, the daemon re-adopts every agent whose session still exists
  and **kills every `fleet-*` session it has no record of**. Agents keep
  running while the daemon is stopped or restarted.
- Attaching starts a tmux client in a PTY and streams it; detaching kills
  only that client.
- Different `FLEET_HOME`s get different tmux sockets by default, so they
  don't reap each other's sessions.

## Folder trust

Claude Code, Codex and Gemini CLI ask "Do you trust this folder?" the
first time they start in a project. Nothing reports that prompt through
hooks, so fleet watches the screen of a starting agent: while the prompt
is up the agent is `needs input` with a note saying so, until it's
answered with the keys under the chat or in the terminal (`fleet attach`).
Codex's "Hooks need review" prompt is handled the same way. Gemini runs
the initial prompt while it asks, and once the folder is trusted it
restarts and runs it again; trust such roots up front.

A root added with `--trust` (`trust = true` in `config.toml`) skips the
prompt — before starting an agent there, fleet records the trust the way
the CLI would if you'd answered yes yourself:

- **Claude Code**: fleet sets `hasTrustDialogAccepted` for that folder in
  `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`), taking the same
  lock Claude uses, so running sessions keep their changes.
- **Codex**: fleet passes `-c projects={"<folder>"={trust_level="trusted"}}`
  for that launch only; `~/.codex/config.toml` is never changed.
- **Gemini CLI**: fleet passes `--skip-trust`, for that launch only;
  `~/.gemini/trustedFolders.json` is never changed. Gemini trusts a folder
  with everything below it, git or not.

Trust follows the git repository (the main checkout, covering its
worktrees) or, outside git, the agent's folder — not the root above it,
since neither CLI looks further up. A trusted project can run its own
hooks, MCP servers and settings, so only use `--trust` for roots you
actually trust. Existing roots can be edited in the dashboard or in
`config.toml` (then restart the daemon).

## Signing in

When an agent CLI is not logged in, it signs in from its own terminal: at
its first start, or after `/login` (Claude Code) or `/auth` (Gemini CLI).
fleet watches for that at startup and for two minutes after you send
something, and the session shows `needs input`. Under the chat, a card
opens the sign-in page (the URL the terminal breaks over several lines,
joined back), shows the one-time code to enter there, or takes the code
the page gives you and types it into the terminal with Enter. Menus (the
login method, Claude's first-run text style) are answered with the keys.

- **Claude Code** — *Claude account with subscription*; the page shows a
  code to paste back.
- **Codex** — choose *Sign in with Device Code*: open the page on any
  device and enter the code shown. *Sign in with ChatGPT* redirects to a
  server Codex runs on the agent's machine, so it only works from a
  browser on that machine.
- **Gemini CLI** — *Sign in with Google*; Gemini restarts, then the page
  shows a code to paste back. On a machine with a display, Gemini offers to
  open a browser there instead.

## Security model

What protects the daemon:

- **Transport** — TLS 1.3 to a self-signed certificate, pinned by its
  SHA-256 (the server id) during pairing.
- **Pairing** — `fleet pair` makes an 8-character, single-use code (40
  bits, 5-minute lifetime, dies after 5 wrong attempts, replaced by the
  next `fleet pair`). The client proves it knows the code with an HMAC
  bound to the certificate and its device key; the daemon proves the same
  back.
- **Authentication** — each device has an Ed25519 key and signs a fresh
  per-connection nonce plus the certificate hash. `fleet devices revoke`
  closes its connections right away and it must pair again.
- **Local socket** — `~/.fleet/fleet.sock` is mode 0600: any process of
  the same Unix user has full access, no pairing needed.
- **Web dashboard** — read-only to anyone who can reach the port; the
  admin token (or the fleet key, via *Unlock*) is needed to change roots,
  read conversations/terminals, or start and control agents. Machines
  holding the same fleet key accept each other's signed requests for the
  same actions.

Honest limits:

- **A paired device, or the admin token, is a shell on the server.** No
  per-device permissions in v1 — any of them can run the `shell` adapter,
  pass arbitrary flags to agent CLIs (including ones that disable their
  own permission prompts), add roots, pair more devices and revoke others.
  Only pair devices, or hand out the admin token, as you would an SSH login.
- **Roots restrict where agents start, not what they can touch.** Outside
  Docker, an agent runs as the daemon's user with that user's full
  permissions and environment (the claude adapter only strips
  `ANTHROPIC_API_KEY` and `CLAUDECODE`).
- **A sandboxed agent can still reach the network,** and can write the
  repository's git objects and refs (it commits). It can't write
  `.git/config` or `.git/hooks` directly, but could, say, add a
  `.git/commondir` pointing git on the host at a config it wrote. Treat a
  sandboxed agent's repository like one cloned from a stranger.
- **`[sandbox] auth` hands your login to the agent** — including from
  outside the container. Leave it off for code you don't trust.
- **`--clone` uses the daemon's git credentials** — any paired device can
  make the daemon clone anything those credentials can read.
- **The pairing code is short.** An active man-in-the-middle who captures
  a pairing exchange within its 5-minute window could brute-force it
  offline and then pair for real. The actual defence is the fingerprint
  check: `fleet connect` refuses to send its proof until the server
  fingerprint matches `--fingerprint` or is confirmed, and native apps must
  do the same — but only if people actually compare it. **Pair on a
  trusted network**, and compare the fingerprint. A PAKE bound to both
  certificates would remove this attack; it needs protocol v2.
- **mDNS and `/api/hello` are unauthenticated.** Anyone on the LAN or
  tailnet can claim to be a daemon; pinning makes this harmless once
  paired — the fingerprint check is what matters during pairing.
- **The web admin token travels over plain HTTP,** sniffable on the LAN,
  and gives anyone who captures it the same access as the daemon's user.
  Rotate it with `fleet web --rotate`, and bind to `127.0.0.1` on networks
  you don't trust. Unlocking a dashboard sends the fleet key over the wire
  once, in the clear; a captured fleet key can only be replaced by
  rejoining every machine (delete `~/.fleet/fleet-key`, `fleet web`,
  `fleet start --join` on the others). Inter-daemon requests are signed
  but also plain HTTP.
- **A link to a file over 16 MB needs no token.** Players, new tabs and
  downloads cannot send one, so the dashboard signs a link for that one
  file. Whoever has it can read the file for 24 hours, or until the daemon
  restarts or you run `fleet web --rotate`.
- **Secrets shared with agents cross the dashboard's plain HTTP** like
  everything else an unlocked browser sends, and between machines the
  signed but unencrypted inter-daemon requests. Share them over a trusted
  network or Tailscale/WireGuard, or with `fleet secret` on the machine
  itself (or over a paired connection, which is TLS). On disk they are
  0600 files, deleted when the agent ends.
- **The device key is the credential.** Whoever copies
  `~/.fleet/identity/device.key` (or an app's key) has that device's
  access until it's revoked.
- **LAN only.** Don't expose the listen port to the internet; use a VPN
  such as WireGuard or Tailscale for remote access.

## Adapters

An adapter tells fleet how to launch one agent CLI and how to turn its hook
events into agent states. v1 ships `claude` (Claude Code), `codex` (Codex
CLI), `gemini` (Gemini CLI), `agy` (Antigravity CLI), `fx` (fx) and `shell`
(your login shell, no status). See
[internal/adapter/README.md](internal/adapter/README.md) for how to write
one, and for what was verified about the Claude Code, Codex, Gemini and
Antigravity and fx behaviour.

fx reports its state over a socket fleet gives each of its sessions, so
nothing is written into `~/.fx`. Sign in with `fx login` (or in the
session's terminal), and set the provider and permission mode in fx as
usual. Its questions and permission dialogs are answered in its terminal,
plan usage shows for a Grok subscription, and resuming a session is not
supported yet.

Antigravity reports its state through its status line, which fleet sets for
its own sessions only, so nothing is written into `~/.gemini`. A status
line of your own goes on showing. In a root added with `--trust`, fleet
names the folder as trusted for that launch. Its shared skills folder is
`~/.agents/skills`, and resuming a session is not supported yet.

Signed out, the session shows the sign-in card like the others. `agy` saves
the login of a sign-in over SSH in a file, and reads that file only when it
again sees an SSH session: a daemon started without one (as a service, say)
asks you to sign in once more.

Gemini CLI has no per-launch way to add hooks, so fleet installs an
extension, `~/.gemini/extensions/fleet`, the first time it starts Gemini.
Its hooks report to fleet only in sessions fleet started (they read the
agent id fleet puts in the environment) and do nothing in your own Gemini
sessions. Delete the folder to remove it; fleet puts it back on the next
Gemini launch.

## Status: v0

It works end to end on Linux: an end-to-end test drives the real binary
through run, send, attach, kill, worktrees, pairing, revocation and daemon
restart with re-adoption. Known gaps:

- **Codex "Hooks need review".** If you have untrusted hooks of your own,
  Codex shows this dialog at startup, also in trusted roots. The agent shows
  `needs input` until it is answered in the terminal.
- **Prompt detection reads the screen.** The trust, hook-review and
  sign-in dialogs are recognized by their text (Claude Code 2.1.280, Codex
  0.160.1, Gemini CLI 0.66.0). If a CLI rewords them, the agent shows
  `running` while it waits, as before.
- **A refused permission leaves the agent `working`.** Refusing a tool
  call with Esc fires no hook in Claude Code or Gemini CLI, so the agent
  shows `working` until its next turn. Stop in the chat (or Esc there)
  works: it waits for the transcript to record the interruption.
- **Pairing uses a short code with a fingerprint check, not a PAKE.** See
  the security section. A PAKE needs protocol v2.
- **Shared tmux socket.** Two `FLEET_HOME`s that set the *same*
  `tmux_socket` in `config.toml` can still kill each other's agents as
  orphans. There is no lock on the socket name.
- **Stale socket file.** tmux does not delete `/tmp/tmux-<uid>/fleet` when
  it exits because the last session ended. Harmless.
- **`no-new-privileges` is not set on sandboxes.** Snap-packaged Docker's
  AppArmor profile makes every exec fail with it. Add
  `"--security-opt=no-new-privileges"` to `[sandbox] args` where it works.
- **Some Claude hooks not verified live.** The `PostToolUseFailure` and
  `PermissionDenied` handling was written from the CLI's schema. Whether
  answering "No" in a permission dialog fires one of them has not been
  checked.
- **Failure output from the wrong window.** For an agent that failed right
  after starting, the saved output comes from the session's active pane. If
  someone opened an extra window in that session, it may be the wrong one.
- **No resume.** No adapter advertises the `resume` capability yet.
  `fleet run claude -- --continue` works as a manual workaround.
- **The launchd service has not run on a Mac yet.** Its `launchctl`
  calls follow the man page and its plist is tested, but `fleet service
  install` was only tried live on Linux. A launchd agent starts at login,
  so a Mac nobody logs in to needs automatic login or a system install
  (as root).
- **Config edits by hand** need a daemon restart.
- **IPv4 only by default.** The default listen address is `0.0.0.0:7420`.
- **No native app yet.** The macOS app is the next step; the protocol guide
  for it is [docs/PROTOCOL.md](docs/PROTOCOL.md).

## License

MIT, see [LICENSE](LICENSE). The provider logos in
`internal/web/static/providers` come from
[lobe-icons](https://github.com/lobehub/lobe-icons) (MIT).
