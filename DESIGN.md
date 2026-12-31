# Design direction

The web dashboard is a chat app for coding agents, no longer a
terminal-styled overview page. It lives in `internal/web/static/`:
`index.html` (the shell and the icon sprite), `app.css` (tokens and every
component), `theme.js` (applies the theme before the first paint) and
`app.js` (the app).

## Context

- Product and audience: fleet's web app, used by a developer who runs Claude
  Code, Codex and shells on several machines and follows them from a desktop
  browser and from a phone (home-screen app, push notifications).
- Main task: see which sessions need you, talk to them, and start new ones.
  Machines, folders and paired apps are background facts.
- Character: calm, polished chat; native-app feel; fast. It must not feel like
  a terminal toy (no ASCII art, no monospace everywhere, no neon on black).
- Foundation: the fleet brand kit (`../fleet-brand`, BRANDBOOK §8.2): the
  mark "the rig" (a sail of four lines of terminal output over a hull) and
  its lockup with the word, black and white with one colour, Flag amber,
  that means only "an agent needs you"; vanilla JS and plain CSS, no
  framework, no build step; CSP `script-src 'self'; style-src 'self'` (no
  inline scripts, no `style=""` attributes).
- References (behavior, not looks): desktop coding-agent chat apps put
  sessions in a left sidebar, the conversation on the right and the prompt
  box at the bottom, with agent, model and effort inside the prompt box.
- Fidelity: the working app (a click dummy with sample data came first).
- Dials: ENERGY 2 / RHYTHM 1 / MOTION 2.
- Design read: developer following many coding agents on desktop and phone;
  see who needs you and answer; calm, polished chat; 2 / 1 / 2.

## Composition

- Opening: desktop shows the session list and, with nothing open, the new
  session composer (prompt first). Phones open on the session list.
- Reading flow: sessions that need you (amber card on top of the list) →
  the open conversation → its workflow, files, media and terminal on demand.
- Organizing idea: a session is a chat with an agent. Its avatar is the agent
  CLI's logo; its state is a badge on the avatar, like presence in a
  messenger. Notes are sticky notes on the row and pinned in the chat.
- Views: Sessions (sidebar) · Chat · New session · Pull requests ·
  Board · Progress · Permissions · Tokens · Devices · Settings. Pull requests sorts what the sessions
  opened by what each needs (ready to merge, needs a look, waiting) so
  merging is a scan and a tap; a link under New session (an icon with the
  count on phones) leads there. Permissions lists the tool calls sessions
  wait to be allowed to make, oldest first, each answered in place
  (Allow, Always allow, Deny with a note); a link in the amber "Needs
  you" card leads there while something waits, on desktop also one in the
  sidebar's foot. The same card sits above the message box of the session
  that asks.
  Board is the fleet's tasks and threads as plain lists by what each needs
  (needs an answer, in work, ready, waiting, threads; finished folded), no
  columns to drag: agents move the tasks, people answer and assign. Three
  selects narrow them to a project, a machine (where a task is worked
  on, else where it is kept for; or Unassigned) and who made them, each
  choice with its open tasks; a row names the agent its task is from unless
  that one does it itself; a question the filter hides is still named above the lists. A row
  is one link to its own page: the question with a field for the answer or
  the result on top, then the text, the thread and a comment field. Its
  link (under Pull requests; on phones a line above the search, once a
  board is kept) counts the open tasks, amber while one needs an answer.
  Progress is a grid of cards, one per piece of work, newest first so none
  moves while its numbers do. A card holds what its agent chose: bars,
  segmented steps, states and texts take a line, rings and figures sit three
  in a line. Blue is under way, green complete; a state has its word beside
  the dot, and blocked is orange, not Flag. The bin asks in place ("Remove?")
  and forgets after 4 s; "Remove complete" shows once a card is. Its link is
  under Board's; phones have it while there is a card.
  Tokens is what the sessions used in a period: one large number (new
  tokens: input, cache writes, output) with its parts, bars per day (per
  week past 62 days), shares by model and machine, then the sessions, the
  most first. Cache reads are 10 to 50 times as many, so they stand beside
  as text and are never drawn on the same scale. One measure, one neutral
  colour: colours mean states here. The bar under the pointer is read out
  in the line above the chart, no tooltip. Its link is in the sidebar's
  foot, without a count; phones get there from Devices, the chat's "…" and
  Search. What the tokens are
  worth at API list prices stands first: a second large number, a column in
  the parts and in the sessions, and a figure beside each share and in the
  read-out. It is text only: bars stay tokens, and a note says what the
  prices are.
  Search (Ctrl/Cmd+K) is a dialog over any view: sessions, folders and
  views in one list, best match first; it answers within a frame, so it
  works on a text made once per session, not on the rows.
  Devices holds a network map, machines (health and the last speed test of
  their internet connection, plan usage, folders) and
  paired apps. The map is a Mermaid chart of this machine, the machines it
  sees (each line names the network in use: LAN before Tailscale; paired or
  not) and the paired apps; a hidden
  frame with its own policy draws it and the page shows it as an image.
  The sidebar's foot lists the machines, one a line: dot, name, a small
  load bar (orange past one task per CPU, red past 1.5), or why it is out
  of reach; past four machines the last line counts the rest with their
  dots. Under them Permissions (amber count while something waits) and
  Tokens share one line: they are opened now and then, so they don't take
  room from the sessions. The "Machines" header folds all of it away like
  the folder groups (kept per browser). It starts folded; the header then
  keeps a dot for each machine.
  Everywhere else a machine is a dot with its name.

## Visual system

| Role | Project choice |
| --- | --- |
| Color | Tokens defined once with `light-dark()`; `<html data-theme="system\|light\|dark">` sets `color-scheme`. Neutrals without tint, from the brand kit. Light: canvas Sail `#ffffff`, sidebar Haze `#f4f4f4`, surface `#f0f0f0`, text Hull `#161616`, secondary `#4b4b4b`, muted Fog `#636363`, decorative line Rope `#e6e6e6`, control border Edge `#868686`. Dark: canvas Night `#171717`, sidebar `#121212`, surface Deck `#232323`, raised `#2b2b2b`, text Foam `#ededed`, secondary `#c6c6c6`, muted Mist `#a3a3a3`, line Rigging `#2e2e2e`, control border Slack `#737373`. No action colour: the primary action is the text colour (Hull with white text, Foam with Night text); links are the text colour, underlined; focus ring = text colour. Flag amber `#feb41f` only for "needs you" (badge dot, count; as text Flag Deep `#975800` on light, on the tint `#fff3d6`), never alone on light without words. Status: working `#2557d6` / `#8aa8ff`, done and online `#1f7a45` / `#5cc98a`, failed `#c0261b` / `#ff7468`; warnings that need no answer (connection, paused queue, usage meter, git dirty and behind) orange `--warn`, as the usage limit; workflow violet, note yellow. |
| Typography | System UI stack (no web font: the binary stays small and it looks native on macOS and iOS); system mono for code, paths and branches only. Scale: page title 24/30 semibold, chat title 15/20 semibold, message 15/1.65 (16 on phones), UI 13.5–14/20, meta 12/16, code 13/20. Labels in sentence case. |
| Layout | Sidebar 288 px; conversation column max 760 px; inspector 440 px beside the chat from 1200 px, as an overlay below. Below 1024 px the sidebar is a drawer; below 640 px screens stack (list → chat → detail). |
| Spacing | 4 px steps; 8 inside a group, 16–24 between groups, 32+ between page sections. |
| Surfaces | Radius by role: 6 kbd and small chips, 10 buttons, inputs, rows and tool calls, 14 cards and menus, 22 the prompt box, round for status pills and composer pickers. Elevation only for the prompt box, menus, sheets and dialogs. |
| Media | One line-icon family (1.75 stroke, 16/18/20 px) in an inline sprite; provider logos as avatars. |
| Shell | The lockup (mark and word, the kit's `fleet-lockup.svg`) top left of the sidebar in the text colour, the mark 21 px tall (1.5 px a unit: on whole device pixels on 2x screens; the kit's 28 px was too big). Favicon, app icons and iOS launch screens are drawn from the same mark by `internal/web/gen_icons.go`; while a session needs you the tab shows the flag favicon (the mark on a Hull tile, its top line amber) and push notifications about it the flag icon. Device dots and settings at the sidebar's foot. |
| Themes | System (default), Light, Dark; chosen in Settings (the gear at the foot of the sidebar, top right on phones), kept in localStorage and applied before the first paint. |

## Components and states

- Session row: two lines, the left side for what the session is called.
  First: title, time. Second: machine, the session's name on it (without
  the "claude-" its logo says; cut before its number), then the model and
  the agent's logo, small, with the state badge. A state that needs words
  (needs input, usage limit, failed, compacting, a workflow) takes the
  name's place; working does not, its badge spins. Below, if there are any:
  the note, ticket and pull request chips. Unread (a turn ended while you
  were elsewhere) = bold title + dot before the time. The hover actions
  cover the first line only. A group's header sticks to the top while its
  sessions scroll, in a folder group the folder's below the group's.
  Grouped by folder by default; status,
  machine or none from the list's group menu. Groups keep their places
  as sessions come and go: folder groups first in their order, then
  folders A–Z (by machine: starred, this one, then A–Z); only the
  sessions inside a group go newest first.
- Coordinator: a running session that made tasks on the board which others
  do, while one is open and for a day after the last was finished. Its row
  is a card in the list with the number of open ones before the title; the
  chip in its chat says so in words and leads to those tasks. No color and
  no bold name: it is a role, colors mean states and bold means unread.
- Quick filter: All and Attention always, then Coordinators and the states
  in use.
  Attention takes in what goes no further without a person: needs input, a
  finished turn not read, a limit that won't resume, a paused queue. Its
  count is amber above zero. The session opened from it stays listed while
  it shows.
- Model: near the end of each row's second line, before the logo, short
  ("Opus 5.6") and in the muted text colour, the full name on hover;
  searching finds it.
- Pinned: a group of its own above all others, whatever the grouping,
  the last pinned first. Its rows are the same two lines. They leave their
  group, so after the name a small folder in the group's color stands for
  the header, with the folder's name where the session's does not say it
  and there is room. So do all rows no folder header names (snoozed,
  archived, grouped by status or machine). No mark for the pin itself: the
  header says it.
- Snoozed: a group of its own under the live ones, folded, with the time
  the next one is back. Out of the amber card, the counts, the title and
  the badge. No color: nothing is wrong and nobody has to act.
- Split view: two chats side by side from 900 px, the second this page in
  a frame, so both have all a chat has. The list marks the right one with
  a split icon and a fainter highlight. The panel lies over its own half.
  Down to 360 px each: a half keeps the desktop's sizes, its header moves
  note and snooze under "…", its message box takes the phones' "+".
- Folder groups: folders of any machine under one name and a color
  (daemon's `groups.json`, `PUT /api/groups`, the "groups" message).
  Their sessions show under one header with a square swatch (state badges
  are round) and a rail in the group's color along the rows; inside it,
  each folder keeps a header of its own (one step in, folder icon in the
  group's color, its machine if not this one, foldable); grouped
  otherwise, rows carry a tag with the color. Made and edited from a
  group header's "…" menu, the group menu, or a folder's layers button
  in Devices.
- Composer: one component for chat and new session. New session adds a
  context row (machine, folder, checkout, options). Pickers are menus on
  desktop and bottom sheets on phones. `@name` in its prompt lists roots
  in a popup under the prompt (on phones too: the prompt keeps the focus).
  On phones attach, secret and terminal keys sit under one "+", and queue
  shows only once there is something to queue. A toolbar too narrow for
  the pickers' names (any width) shows the effort as bars only; the
  model's name is cut last.
- Plan usage in the chat's message box, after model and effort: a small
  bar, the name of the fullest window that counts the model in use, and
  its percentage (green, amber from 70 %, red from 90 %, as on Devices).
  A narrow toolbar drops the window's name first, then the percentage;
  the bar stays. The popover lists every window, other models' apart.
- A session in a git worktree: "worktree" with a fork icon beside the
  folder in the chat header; on its row the fork icon takes the place of
  the branch sign (or follows the machine when the row names no branch).
- Agent activity: tool calls between two replies fold into one line
  ("Read 4 files, searched twice, ran 2 commands · 38s"), open while the
  agent works.
- Workflow: a live run card in the chat; the full run (phases, agents,
  their read-only chats, result) in the inspector.
- States: loading, empty, read-only (locked), ended session, usage limit,
  needs input (question form, permission card or terminal keys), working,
  interrupted.

## Responsive and accessible behavior

- Phones: list → chat → inspector as stacked screens with a back button and
  swipe back; swipe a row left to archive, right to snooze (or wake);
  bottom sheets for pickers; prompt box above the safe area, and on the
  keyboard while it shows (the screens fill the visual viewport); 16 px
  inputs (no iOS zoom); toasts at the top, like system banners; no page
  bounce, no text selection or link callouts on the app's chrome, hover
  styles only where there is hover.
- iPads: no pinch zoom of the page (switching apps with four or five fingers
  left it zoomed); an image open full size still zooms.
- Opens like an app: the last lists and conversations show at once from
  the cache and catch up as the daemon answers; "Connecting…" only shows
  after 1.5 s without it.
- Access: muted text ≥ 4.5:1 and control borders ≥ 3:1 in both themes
  (checked with antislop's contrast-check); focus ring 2 px in the text
  colour; native `<dialog>`; menus with arrow keys and Esc; live region for
  toasts; touch targets ≥ 40 px.

## Motion

- 120–160 ms fades for hovers and menus; 240 ms slides for phone screens and
  sheets, on the kit's `cubic-bezier(.2, 0, 0, 1)`; spinner only for
  working states. `prefers-reduced-motion` turns
  slides into cuts and spinners into still rings.

## Data the design relies on

- Session titles: the daemon reads the title Claude Code writes into its
  transcript (`"type":"ai-title"`) and falls back to the start of the first
  message, for Codex too (`Agent.title`).
- Unread: the page keeps a last-seen time per session in localStorage
  (`fleet.seen`); a turn that ended after it marks the row. Windows of one
  browser share it, and what a split shows on the right counts as seen.
- Snooze: `Agent.snoozed_until_ms`, kept by the session's own daemon.
- Pin: `Agent.pinned_at_ms`, kept by the session's own daemon.

## Open items

- Not verified on a real iPhone (safe areas, keyboard, haptics, swipes).
- Brand kit leftovers (BRANDBOOK §10): radii stay 6–22 px with round
  pickers (the kit has 4 / 8 / 12); the kit has no warning colour (orange
  stands in), no dark tints for Flag and the status colours, no hover tone
  for the primary button. The type stays the system UI stack.
