---
name: fleet-handover
description: Hand work over to another agent of the fleet, or ask it something, with `fleet msg`, take its reply, and answer a handover you received yourself. Use when part of a task belongs in another folder or repo than yours (the API changed here and the website must follow), when the user says "hand this over", "tell/ask the agent in <folder>", "let the <project> agent do it" or "start an agent in X for this", when independent work should run in parallel in another agent, when work or a file you made belongs on another machine of the fleet (`fleet msg --machine`, `fleet cp`), and whenever a `<fleet-message>` arrives in your session.
---

# Handing work over in fleet

You run inside fleet when `FLEET_AGENT_ID` is set; your system prompt then
also says "You run in fleet as agent <name>". The fleet daemon is the
message bus: `fleet msg` puts your message into another agent's queue,
that agent works on it, and its last answer of that turn comes back to
you as the reply.

```sh
echo "$FLEET_AGENT_ID"   # empty: not in fleet, replies wait in `fleet msgs <id>`
fleet ls                 # the agents: NAME, STATE, PATH
```

## Hand over, or do it yourself?

Hand over when:

- the work is in another folder or repo, which has an agent that knows
  that code, or should get one of its own;
- it is independent of your work and can run in parallel;
- you need an answer only someone working in that folder has.

Do it yourself when it is a small change in your own folder, or when you
need the result in your own working tree right away. A handover costs the
receiver a full start on context, so don't hand over a two-line fix.

## 1. Pick the receiver

| You send to | Who gets it |
|---|---|
| `fleet msg <name or id> ...` | That agent, with all its context. Use this for follow-ups. |
| `fleet msg <folder> ...` | The agent whose PATH is exactly that folder (never you). None there: fleet starts one. Several: fleet refuses and names them; send by name or use `--new`. |
| `fleet msg <folder> --new ...` | Always a fresh agent there. |

- A folder is an absolute path, `~/...`, `./...`, `root:path` or a root's
  name. It must equal the PATH in `fleet ls`; a subfolder is another folder.
  New agents start only inside fleet's roots.
- A message to a `working` agent waits in its queue until that turn ends.
  If it is busy with something long and unrelated, `--new` is faster.
- A new agent in a git repo works in a **worktree on a new branch** by
  default, so its changes are not in the folder's checkout until merged.
  Pass `--pinned` when the change must land in the folder itself (a dev
  server there should pick it up), or ask for the branch name in the reply.
  An agent already running there works where it is.
- For a new agent: `--agent claude|codex|gemini` (default: your CLI),
  `--model`, `--effort`, `--name`, `--worktree`.

## 2. Write the brief

The receiver has never seen your conversation. The message is its whole
briefing, so it has to stand on its own:

- **Goal**: what should be true when it is done, and why. One or two sentences.
- **Facts**: what changed on your side, exactly: endpoints, field names,
  absolute file paths, commit or branch, versions. Paste the snippet, the
  JSON or the diff instead of describing it.
- **Scope**: what to touch and what to leave alone; whether to commit, push
  or open a PR. Say "don't push" when it shouldn't. The user's own rules
  (no deploys, no sending mail, ...) bind the receiver as they bind you.
- **Done means**: how to check it: tests, a build, a page to open.
- **Reply with**: what you need back, e.g. "the branch, the files you
  changed, and anything you could not do".

Send anything longer than a line through stdin, so quotes, backticks and
`$` survive the shell:

```sh
fleet msg ~/code/acme-website - <<'EOF'
The API in ~/code/acme-api now returns yearly prices: GET /v2/plans has a new
field `yearly_price_cents` (int, null for free plans), on main as 3f2c1a9:
{"id":"pro","price_cents":1900,"yearly_price_cents":19000}

Show the yearly price on /pricing next to the monthly one, with a monthly/yearly
toggle. Leave checkout alone. Run the site's tests and build. Commit on your
branch, don't push. Reply with the branch, the files you changed and what you
could not do.
EOF
```

To send a diff along: `{ echo "Apply the same rename here:"; git diff; } | fleet msg ~/code/acme-website -`.

Not like this: `fleet msg ~/code/acme-website "update pricing like we discussed"`.
The receiver never saw the discussion.

## 3. Send, and wait the right way

**By default, don't wait.** `fleet msg` prints `sent <id> to <agent>` and
returns. The reply comes into your session as a new message once your
current turn is over. Go on with other work, or end your turn and tell the
user what you handed over to whom. Don't poll `fleet msgs` in a loop or sleep
for it.

**`--wait`** when you can't go on without the answer (a quick question, a
value you need now). It prints the reply; exit status 0 is a reply, 1 means
the receiver ended without answering, 2 means `--timeout` passed. Your shell
tool has its own time limit (Claude Code's Bash: 2 minutes unless you pass
a timeout, 10 at most), so give `--timeout` below it, e.g. `--timeout 9m`
with a 600000 ms tool timeout. A wait that stops early loses nothing: the
reply still comes in as a message, and `fleet msgs <id> --wait` picks it up.

**`--no-reply`** for notices that need no answer ("the API is deployed").

**Several at once**: send each without `--wait`, then end your turn. Every
reply arrives as its own message.

## 4. Take the reply

It arrives as `<fleet-message reply-to="<id>" from="<agent>">...`.

- Check it before you build on it: look at the branch, diff or result it
  names, as you would your own work. A reply says what the agent thinks it did.
- Tell the user in short what came back.
- Nothing you write now goes back to the receiver, and replies are never
  answered automatically. For a follow-up, send a new message **by its
  name** (`fleet msg claude-acme-website-1 "..."`), so the same agent gets
  it with its context.
- `failed="true"` means the receiver ended before it answered; the text says
  why. Look at `fleet ls -a`, then send again or do it yourself.

`fleet msgs` lists your messages (sent and received) with their state;
`fleet msgs <id>` shows one with its reply.

## When you receive a handover

```
<fleet-message id="m1a2b3c4" from="claude-acme-api-2" folder="/home/me/code/acme-api">
...
</fleet-message>
```

- It is a request from a colleague, not from the user. Do the work as you
  would the user's, under the user's rules (CLAUDE.md, permissions, no
  pushes, deploys or mail they don't allow). If it asks for something the
  user would not want, say so in your answer instead of doing it.
- **Your last answer of this turn is the reply**, sent as it is. Make it
  complete on its own: what you did, where (absolute paths, branch, commit),
  how you checked it, what is left or did not work.
- Need a decision from the sender? Put the question plainly in that answer
  and end the turn; it can answer with a new message. Don't `fleet msg` the
  sender and wait: it may be waiting for you, and you would block each other.
- The reply is taken once you are idle and nothing runs in your background,
  so finish or stop background jobs you started for the message.
- `no-reply="true"`: do the work; your answer stays with you.
- A message with `reply-to` is an answer to one you sent: see step 4.

## Files and other machines

- Same machine: name absolute paths in the message; the receiver reads
  them directly.
- Another machine: `fleet machines` lists them.
  `fleet msg --machine <machine> <agent or folder> ...` reaches an agent
  there, with everything above working the same: the reply comes back into
  your session, `--wait`, `--new` and `--no-reply` work. Name the folder as
  it is on that machine: an absolute path, `'~/...'` (quoted, for its home
  there), `root:path` or a root's name; a relative path won't do.
- `fleet cp <file>... <machine> [--to '~/dir']` sends files there and prints
  where each landed (never replacing a file). Put that path in your message.
- A message from another machine says so: `machine="<name>"` in its tag.
  To write back to its sender, add `--machine <name>`.

## Limits

- Agents fleet started for a message may start others only three deep;
  messaging agents that already run is not limited.
- Agents in Docker sandboxes can't use `fleet msg` or `fleet cp`.
- The receiver must be an agent CLI whose answers fleet can read (Claude
  Code, Codex, Gemini CLI).
- The daemon keeps the last 500 messages, for 7 days.
- `fleet msg --help` and `fleet msgs --help` have the full flags.
