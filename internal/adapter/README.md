# Adapters

An adapter tells fleet how to launch one agent CLI and how to read its hook
events. The agent always runs its own interactive TUI in a tmux session. The
daemon streams that terminal to paired apps. The adapter never starts a
process itself.

| package  | agent       | activity state source                              |
|----------|-------------|----------------------------------------------------|
| `claude` | Claude Code | hooks in a generated `--settings` file             |
| `codex`  | Codex CLI   | hooks passed as `-c hooks.<Event>=...` overrides   |
| `gemini` | Gemini CLI  | hooks of an extension fleet installs in `~/.gemini` |
| `agy`    | Antigravity CLI | a status line set by `--settings` |
| `fx`     | fx | reports on a socket (`adapter.Reporter`) |
| `shell`  | `$SHELL -l` | none (the simplest example)                        |

Shared helpers:

- `detect`: finds the binary (override, then `PATH`, then well-known dirs
  such as `~/.local/bin`, which is often missing from a service's `PATH`).
  It runs `<bin> --version` with a 3s timeout and caches the result.
- `hookcmd`: builds the `fleet hook` command line and summarizes tool calls
  for `StateUpdate.Detail`.

## Writing an adapter

1. Create `internal/adapter/<id>/` with `New(...) adapter.Adapter`.
2. `ID`, `DisplayName`, `Capabilities`: `ID` is the stable protocol id. Only
   advertise capabilities you implement.
3. `Detect`: embed a `*detect.Binary{Name: "<exe>", Override: override}`
   and forward to it.
4. `Launch`: return the argv, with an absolute `Argv[0]` from
   `Binary.Find()`. Guidelines:
   - Put config `extraArgs` first, then `req.ExtraArgs`, then `--` and the
     prompt. The `--` keeps a prompt that starts with `-` from being read
     as a flag.
   - Write generated files only into `req.StateDir`. The one exception is
     `req.TrustDir`, set in roots the user marked as trusted: record that
     folder as trusted wherever the CLI keeps trust, preferably per launch
     (Codex: a `-c` override), else in its own config under its own lock
     (Claude: `~/.claude.json`).
   - When `req.Sandbox` is set, the command runs in a container whose image
     provides the CLI: use the bare command name as `Argv[0]` and do not
     require the host binary. All paths in the request are the same inside
     the container. Per-user config the adapter writes (trust) goes into
     `req.Home`, the container's home directory, not the daemon user's.
   - If the CLI keeps its login in a file, implement `adapter.AuthProvider`
     (`AuthFile`, and `LockAuth` if the CLI locks it while writing) so
     `[sandbox] auth` can share the host login with sandboxes.
   - Use `UnsetEnv` for variables that change the agent's behaviour behind
     the user's back, such as `ANTHROPIC_API_KEY`, which switches Claude
     Code to metered billing.
   - Set `SessionID` if you can choose it up front, as `claude --session-id`
     does.
5. Hooks (optional): configure the agent to run
   `hookcmd.Command(req.FleetBinary, req.AgentID, "<id>", "<Event>")`.
   `fleet hook` is expected to pass the agent's JSON payload through as
   `HookEvent.Payload`. The payload normally arrives on stdin. Codex's
   legacy `notify` sends it as an extra trailing argument instead.
   The hook must print nothing and exit 0. Claude Code and Codex add a
   `UserPromptSubmit`/`SessionStart` hook's stdout to the model context, and
   exit code 2 blocks the prompt.
6. `HandleHook`: map events to `WORKING` / `IDLE` / `NEEDS_INPUT`. Put
   something short in `Detail`. Copy the agent's session id into
   `SessionID`. Return `ok=false` for anything you don't recognize.
7. Startup dialogs (optional): if the CLI can block on a prompt before any
   hook runs, implement `adapter.PromptDetector`. `DetectPrompt` gets the
   visible screen of a starting agent and returns a short detail while the
   prompt is up. Match text that only the dialog shows.
8. Signing in (optional): if the CLI signs in from its own terminal,
   implement `adapter.Loginer`. `DetectLogin` reads the step off the
   bottom of the screen: the sign-in page's URL (`adapter.ScreenURL` joins
   the lines the TUI wrapped it over), a one-time code to enter there, or
   whether the CLI waits for a code pasted back. The daemon looks for it at
   startup and for two minutes after input from the dashboard (`/login`),
   and makes the agent NEEDS_INPUT while it shows. Match lines that start
   with the CLI's own text (`adapter.LineStarting`), so code or chat that
   mentions it does not count.
9. Chat view (optional): if the CLI writes its conversation to a JSONL
   transcript, implement `adapter.Transcripter`: `TranscriptDir` (where
   the CLI keeps transcripts for a home directory; fleet reads nothing
   outside it), `FindTranscript` (by session id, for agents whose hooks
   never said where it is) and `ParseTranscript` (one line to
   `transcript.Entry` values: user, assistant, tool, result, note). Set
   `StateUpdate.Transcript` from the hook payload's `transcript_path`.
   Give a tool entry an `ID` only when its output follows in a separate
   result entry.
10. Dialogs (optional): implement `adapter.DialogDetector`. `DialogOpen`
   gets the visible screen and reports whether the CLI shows a dialog,
   where Enter picks the highlighted option. The daemon then does not
   press Enter after text typed from the dashboard, and drops dialogs
   hooks reported once the screen no longer shows one. Set
   `StateUpdate.Subagent` and `Call` so dialogs close on the right hooks.
11. Work that ends without a hook (optional): if a hook reports work with
   a `Detail` that can be cancelled silently, implement
   `adapter.WorkDetector`. `WorkGone` gets the detail and the visible
   screen, and reports when the screen no longer shows that work; three
   such screens in a row make the agent idle.
12. Tokens (optional): if the CLI records the tokens it uses in its
    transcript, implement `adapter.TokenCounter`. `TokenFiles` lists the
    transcript and those of the session's subagents; `TokenLine` gets every
    line of them in order and returns what one reply used. Give each reply
    its `ID` when the CLI repeats it on several lines or files: a session
    counts an ID once. No token may be in two fields, so take cached tokens
    out of an input count that includes them.
13. Own reports (optional): a CLI that runs no hooks but reports its state
    over a unix socket implements `adapter.Reporter`, and `Launch` names
    the variable the socket's path goes into (`LaunchSpec.ReportEnv`). One
    that Esc alone does not stop implements `adapter.Interrupter`.
14. Register it in `cmd/fleet`. Test argv construction, generated files
    (parse them back), and `HandleHook` with payloads captured from the
    real CLI.

## Verified agent behaviour (claude 2.1.280, codex 0.154.0, gemini 0.66.0, agy 1.6.6, fx 0.0.21)

### Claude Code

- `--settings <file>` merges with the user's settings. Hook lists from
  every source run; this was checked with a project hook and a `--settings`
  hook on the same event, and both fired.
- `SessionStart` fires at startup with `session_id` equal to our
  `--session-id`.
- `Notification` has `notification_type`. `idle_prompt` means "Claude is
  waiting for your input" and arrives about 60s after a turn.
  `permission_prompt` means Claude is asking for permission. It follows
  the `PermissionRequest` for the same dialog and does not say who asks,
  so fleet ignores it.
- `AskUserQuestion` (Claude's multiple-choice questions) is a permission
  dialog: `PermissionRequest` fires with the questions in `tool_input`.
  Enter in it picks the highlighted option; typed text is dropped.
- Hooks fired inside a subagent carry `agent_id`. Background subagents keep
  calling tools while a dialog waits for the user, so their `PostToolUse`
  says nothing about the dialog. Their own permission dialogs show in the
  main terminal. Refusing a permission, or dismissing a question with
  Esc, fires no hook at all (no `PostToolUseFailure`, no `Stop`, and no
  `idle_prompt` later), so the daemon checks the screen for the dialog
  (`DialogDetector`). `SubagentStop` tells when a subagent is gone (it
  also fires for Claude's internal helper agents).
- `/compact` fires `PreCompact` and then `PostCompact` (`trigger`
  `manual`; `auto` when Claude compacts mid-turn), and no
  `UserPromptSubmit` or `Stop`. Esc while it compacts cancels it and fires
  no hook either; the spinner line "Compacting conversation…" goes away
  (`WorkDetector`). The transcript's `compact_boundary` line comes before
  the `/compact` command line.
- `PermissionRequest` has no `tool_use_id`; its `tool_name` and
  `tool_input` match the call's `PreToolUse` / `PostToolUse`.
- On first launch in an untrusted directory, Claude shows a trust dialog
  whose default is "No, exit". No hook fires until someone answers it in
  the terminal. Trust lives in the global config file (`~/.claude.json`,
  or `$CLAUDE_CONFIG_DIR/.claude.json`) as
  `projects["<dir>"].hasTrustDialogAccepted`. Answering yes records the
  git root, or the directory outside git. A trusted directory covers the
  directories below it only down to the enclosing git root, so a trusted
  `~/code` does not cover the repository `~/code/api`. A trusted main
  checkout covers its linked worktrees.
- Claude rewrites that file with a locked read-modify-write; the lock is
  the directory `<file>.lock` (proper-lockfile, stale after 10 s).
- The internal variable `CLAUDE_CODE_SANDBOXED` also skips the dialog, but
  it trusts every folder and changes other behaviour; fleet does not use it.

### Codex

- Hooks set with `-c` belong to the "session flags" layer. Codex runs
  only trusted hooks. The adapter adds matching
  `hooks.state.<key>.trusted_hash` entries, so only fleet's hooks are
  trusted and `~/.codex` is never written.
- If the user has untrusted hooks of their own, Codex still shows its
  "Hooks need review" dialog.
- `SessionStart` fires lazily, together with the first turn.
- In new directories Codex asks whether to trust the directory. The default
  answer is yes. Trust is keyed on the git root (a trusted main checkout
  covers its worktrees) or the directory outside git; parent directories
  do not count.
- `-c 'projects={"<dir>"={trust_level="trusted"}}'` trusts a project for
  one launch, merged with the user's own `[projects]`. The dotted form
  `-c 'projects."<dir>".trust_level="trusted"'` has no effect.
- `check_for_update_on_startup=false` suppresses the blocking update
  prompt.

### Gemini CLI

- Hooks from settings files run only in trusted folders, and a system
  settings file (`GEMINI_CLI_SYSTEM_SETTINGS_PATH`) is skipped unless root
  owns it. Hooks of an extension (`~/.gemini/extensions/<name>/`, a
  `gemini-extension.json` and `hooks/hooks.json`) load without an install
  step and run in every folder. Hook lists from all sources run.
- A hook's stdout, else its stderr, is shown in the terminal; it must
  print nothing and exit 0. Timeouts are in milliseconds.
- Every payload has `session_id`, `transcript_path` and `cwd`.
  `BeforeAgent` starts a turn, `AfterAgent` ends it. `Notification` with
  `notification_type` `ToolPermission` comes before an approval dialog;
  it names no tool call (`details` has a title and the command or file).
  Refusing it with Esc fires no hook.
- On `--resume`, `SessionStart`'s `transcript_path` names a file that is
  never written; later hooks name the right one.
- Gemini restarts itself with the same arguments after the folder is
  trusted and after signing in with Google. The restarted process refuses
  a `--session-id` the first one already created, so fleet sets none.
- With `--prompt-interactive`, the prompt runs while the trust dialog is
  up; hooks report the turn before anyone answers it.
- Transcripts are JSONL in `~/.gemini/tmp/<project>/chats/`. A record
  whose `id` was written before replaces it: an answer is written once
  with its text, then again as each tool call finishes.

### Antigravity CLI

- Hooks (`hooks.json` in `~/.gemini/config/`, a workspace's `.agents/` or a
  plugin) report `PreInvocation`, `PreToolUse`, `PostToolUse` and `Stop`,
  but a refused permission or an interrupted turn fires no `Stop`, and no
  hook marks a permission dialog. `SessionStart` does not fire on a resume,
  and subagents fire their own (`conversationId` differs from
  `rootConversationId`). fleet uses no hooks.
- The status line command (`statusLine.command`) gets JSON on stdin on
  every change: `agent_state`, `tool_confirmation_pending`,
  `conversation_id`, `transcript_path`, `subagents`. It covers the cases the
  hooks miss. A question (`ask_question`) shows only as `tool_use`; the
  pending call is already in the transcript.
- `--settings <json>` sets `statusLine` and `trustedWorkspaces` for one
  launch and saves neither. A trusted folder does not cover its subfolders.
- `--no-server` keeps the CLI from attaching to a shared server, so the
  status line command and the agent's shell get the session's environment.
- `transcript_full.jsonl` (beside the reported `transcript.jsonl`) has one
  step a line with `step_index`; the results of the tool calls of the reply
  at step N are steps N+1, N+2, ... Replies carry `model` and token counts.
  A step the user stopped has status `CANCELED`.
- With `toolPermission` at its default, a `PreToolUse` hook printing `{}`
  did not skip the permission prompt, though the docs say a missing
  `decision` means `allow`.
- The login is a file under `~/.gemini/antigravity-cli/` when signed in over
  SSH; without `SSH_CONNECTION` the CLI does not read it (Linux).
- `reviewing` is a documented `agent_state` not seen here; fleet treats it
  as `needs input`.

### fx

- Stable fx runs no hooks ("Stable fx cannot apply hooks"). With
  `HERDR_SOCKET_PATH` and `HERDR_PANE_ID` set it sends JSON lines of
  Herdr's protocol: `pane.report_agent_session` once at startup (also on
  `-r`), then `pane.report_agent` with `idle`, `working` or `blocked`
  (`custom_status` `permission` or `question`). An answer, a refusal and an
  interrupt are all followed by a report.
- `/clear` reports no new session. It writes `closed` to the old log and
  the new one appears with its first turn (`CurrentSession`).
- Sessions are `~/.fx/sessions/v2/<id>/log.jsonl`; `FX_HOME` replaces
  `~/.fx`. `tool_running` is written while a dialog waits, `tool_call` with
  the reply once the call ran. Subagents are sessions of their own, named by
  `child_spawned`. `set`/`usage` holds the session's running token totals,
  cached tokens counted in the input.
- While it works one Esc only arms the interrupt, the second stops the
  turn. In a dialog one Esc cancels the turn.
- A new directory asks for no trust. Signed out, fx shows its sign-in
  choice first. The permission mode is `auto` unless set otherwise.
- An image path in the prompt is attached as an image. A prompt goes after
  `--`.
