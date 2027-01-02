// fleet web app: sessions with coding agents on every machine of the fleet,
// as chats. The daemon's /ws endpoint feeds it live (agents, machines,
// roots, paired devices); the admin API (/api/, with the token `fleet web`
// prints, or the one the unlock dialog trades the fleet key for) starts,
// follows, answers and ends sessions, here and on the fleet's other
// machines (/api/hosts/<id>/...).
//
// Vanilla ES2020, no framework, no build step. The server sends
// on the socket; all we write to it is "ping", to hear whether it is still
// there (probe). The DOM is built with createElement
// and textContent only (never innerHTML with server data). Look and layout:
// app.css and DESIGN.md.
'use strict';

(() => {
  // PANE is set in the right half of a split view: the page in its frame
  // (?pane) shows one session and nothing else, on the data, the socket and
  // the polls of the page around it (see split view). null in a page of its
  // own.
  const PANE = (() => {
    try {
      return (new URLSearchParams(location.search).has('pane') && window.parent !== window && window.parent.fleetPane) || null;
    } catch {
      return null;
    }
  })();
  // SOLO: a session's own window (openWindow), the sidebar away at first.
  const SOLO = !PANE && new URLSearchParams(location.search).has('solo');

  // ---------------------------------------------------------------- state

  const S = PANE ? PANE.S : {
    server: null,
    devices: [],
    peers: [],
    roots: [],
    workDir: '', // this machine's work folder: where pickers open and new folders go ('' = not known)
    agents: new Map(), // id -> agent
    remote: new Map(), // server id of another fleet -> {agents: Map(id -> agent), fails, tag}: tag is the list's ETag, none once an agent was put in here
    workflows: new Map(), // agentKey -> workflow runs going on (see pollWorkflows)
    usage: new Map(), // server id -> agent CLIs and their plan usage (see pollUsage)
    host: new Map(), // server id -> how its machine is doing (see pollUsage)
    update: new Map(), // server id -> where its daemon stands with updates (see pollUsage)
    settings: new Map(), // server id -> its daemon's settings, for Devices ({pullOnStart}; null: older than settings)
    peerRoots: new Map(), // server id of another fleet -> its roots, for Devices
    peerWork: new Map(), // server id of another fleet -> its work folder
    labels: {}, // server id -> {name, star}: what this dashboard calls a machine, and whether it is starred
    board: null, // the fleet's board in short (BoardView in web/board.go), null until the daemon said
    groups: [], // the folder groups, in their order: [{id, name, color, folders: [{machine, path}]}] (see groupOf)
    snapshotDone: false,
    unseen: null, // ids of the agents shown that the coming snapshot has not named yet (see resetState)
    peersSeen: false, // first complete (post-browse) peers list of this connection received
    online: false, // the socket is up
    connShown: false, // the banner says it is not
  };

  // What the page shows, and choices kept in this browser.
  const U = {
    view: 'home', // 'home' (phones: the list), 'new', 'chat', 'devices', 'teams', 'prs', 'permissions', 'tokens', 'board', 'progress'
    key: '', // agent key of the session shown
    thread: 0, // the task or thread of the board shown, 0 for its lists
    groupBy: load('fleet.groupBy', 'folder'),
    collapsed: new Set(load('fleet.collapsed', [])),
    q: '', // the session search
    qf: 'all', // the quick filter above the sessions: 'all' or a QF key
    qh: null, // the machine filter beside it: null for all, else a host id ('' is this one)
    archivedOpen: false,
    footOpen: load('fleet.footOpen', false), // the sidebar foot: the machines, Permissions and Tokens
    snoozedOpen: load('fleet.snoozedOpen', false),
    sideOff: SOLO, // desktops: the sidebar is hidden
    drawer: false, // tablets: the sidebar drawer is open
  };

  // --------------------------------------------------------------- helpers

  const $ = (id) => document.getElementById(id);
  const SVGNS = 'http://www.w3.org/2000/svg';
  const DAY = 86400000;

  // h('div', 'classes' | {attributes}, ...children). Children are nodes or
  // text; arrays are flattened, null, false and '' skipped. Attributes
  // named on... are listeners.
  function h(tag, a, ...kids) {
    const el = document.createElement(tag);
    if (typeof a === 'string') el.className = a;
    else if (a) {
      for (const [k, v] of Object.entries(a)) {
        if (v == null || v === false) continue;
        if (k === 'class') el.className = v;
        else if (k === 'value') el.value = v;
        else if (k === 'checked') el.checked = !!v;
        else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
        else el.setAttribute(k, v === true ? '' : String(v));
      }
    }
    return add(el, kids);
  }

  function add(el, kids) {
    for (const c of kids.flat(Infinity)) {
      if (c == null || c === false || c === '') continue;
      el.append(c instanceof Node ? c : String(c));
    }
    return el;
  }

  // fill replaces el's children like h() adds them.
  function fill(el, ...kids) {
    el.replaceChildren();
    return add(el, kids);
  }

  function svgUse(href, cls) {
    const s = document.createElementNS(SVGNS, 'svg');
    s.setAttribute('class', cls);
    s.setAttribute('aria-hidden', 'true');
    const u = document.createElementNS(SVGNS, 'use');
    u.setAttribute('href', href);
    s.append(u);
    return s;
  }
  const icon = (name, cls) => svgUse('#i-' + name, 'i' + (cls ? ' ' + cls : ''));
  const LOGOS = { claude: 'claude', codex: 'codex', gemini: 'gemini', agy: 'agy', fx: 'fx', shell: 'shell' };
  // AGENT_NAMES are the agent CLIs' short names, for sentences.
  const AGENT_NAMES = { claude: 'Claude', codex: 'Codex', gemini: 'Gemini', agy: 'Antigravity', fx: 'fx' };
  const logo = (adapter, cls) => svgUse('#logo-' + (LOGOS[adapter] || 'shell'), 'logo logo-' + (LOGOS[adapter] || 'shell') + (cls ? ' ' + cls : ''));

  function iconBtn(name, label, onclick, o = {}) {
    return h('button', { type: 'button', class: 'icon-btn ' + (o.cls || ''), 'aria-label': label, title: o.title || label, onclick, ...o.attrs }, icon(name));
  }

  // The lockup: the fleet mark, a sail of four lines of terminal output
  // over a hull, and the word as tall as the mark (Archivo, outlined), as
  // the brand kit's logo/fleet-lockup.svg. The sidebar shows it at 1.5 px
  // a unit (app.css .brand).
  const MARK_PATH = 'M2 0h3v2h-3ZM2 3h6v2h-6ZM2 6h9v2h-9ZM2 9h12v2h-12ZM0 12L14 12L12 14L2 14Z';
  const WORD_PATH = 'M8.98 0V-43.99H1.28V-52.6H8.98V-60.2Q8.98 -63.47 10.02 -66.4Q11.06 -69.34 13.74 -71.22Q16.42 -73.1 21.25 -73.1Q22.68 -73.1 24.14 -72.93Q25.59 -72.76 26.9 -72.47Q28.22 -72.17 29.19 -71.79V-64.49H24.07Q21.72 -64.49 20.55 -63.29Q19.38 -62.09 19.38 -59.79V-52.6H29.19V-43.99H19.38V0ZM34.79 0V-72.3H45.19V0ZM79.17 1.2Q71.08 1.2 65.62 -1.75Q60.15 -4.7 57.39 -10.8Q54.62 -16.9 54.62 -26.3Q54.62 -35.8 57.39 -41.85Q60.15 -47.9 65.65 -50.85Q71.16 -53.8 79.36 -53.8Q86.86 -53.8 91.94 -50.94Q97.02 -48.08 99.59 -42.31Q102.17 -36.54 102.17 -27.65V-23.71H65.32Q65.48 -18.06 66.98 -14.34Q68.49 -10.63 71.53 -8.87Q74.57 -7.11 79.32 -7.11Q82.18 -7.11 84.47 -7.86Q86.76 -8.6 88.39 -10.04Q90.03 -11.47 90.93 -13.54Q91.82 -15.61 91.85 -18.16H102.05Q102.02 -13.55 100.4 -9.94Q98.77 -6.34 95.75 -3.87Q92.74 -1.39 88.54 -0.1Q84.34 1.2 79.17 1.2ZM65.48 -31.27H91.34Q91.34 -35.15 90.46 -37.83Q89.58 -40.51 87.98 -42.21Q86.39 -43.92 84.19 -44.67Q81.98 -45.41 79.24 -45.41Q74.95 -45.41 72.01 -43.91Q69.07 -42.4 67.5 -39.27Q65.93 -36.15 65.48 -31.27ZM133.37 1.2Q125.28 1.2 119.82 -1.75Q114.35 -4.7 111.59 -10.8Q108.82 -16.9 108.82 -26.3Q108.82 -35.8 111.59 -41.85Q114.35 -47.9 119.85 -50.85Q125.36 -53.8 133.56 -53.8Q141.06 -53.8 146.14 -50.94Q151.22 -48.08 153.79 -42.31Q156.37 -36.54 156.37 -27.65V-23.71H119.52Q119.68 -18.06 121.18 -14.34Q122.69 -10.63 125.73 -8.87Q128.77 -7.11 133.52 -7.11Q136.38 -7.11 138.67 -7.86Q140.96 -8.6 142.59 -10.04Q144.23 -11.47 145.13 -13.54Q146.02 -15.61 146.05 -18.16H156.25Q156.22 -13.55 154.6 -9.94Q152.97 -6.34 149.95 -3.87Q146.94 -1.39 142.74 -0.1Q138.54 1.2 133.37 1.2ZM119.68 -31.27H145.54Q145.54 -35.15 144.66 -37.83Q143.78 -40.51 142.18 -42.21Q140.59 -43.92 138.39 -44.67Q136.18 -45.41 133.44 -45.41Q129.15 -45.41 126.21 -43.91Q123.27 -42.4 121.7 -39.27Q120.13 -36.15 119.68 -31.27ZM178.87 1.18Q174.41 1.18 171.85 -0.54Q169.29 -2.26 168.24 -5.04Q167.19 -7.83 167.19 -10.88V-43.99H160.62V-52.6H167.41L169.32 -67.28H177.59V-52.6H187.08V-43.99H177.59V-12.13Q177.59 -9.81 178.58 -8.61Q179.57 -7.41 181.91 -7.41H187.08V-0.38Q186.08 0.05 184.66 0.39Q183.25 0.72 181.72 0.95Q180.19 1.18 178.87 1.18Z';
  function lockup() {
    const s = document.createElementNS(SVGNS, 'svg');
    s.setAttribute('viewBox', '0 0 52.5822 14.2298');
    s.setAttribute('aria-hidden', 'true');
    const mark = document.createElementNS(SVGNS, 'path');
    mark.setAttribute('d', MARK_PATH);
    const word = document.createElementNS(SVGNS, 'path');
    word.setAttribute('transform', 'translate(16.7552 14) scale(0.1915)');
    word.setAttribute('d', WORD_PATH);
    s.append(mark, word);
    return s;
  }

  function load(key, dflt) {
    try {
      const v = JSON.parse(localStorage.getItem(key));
      return v == null ? dflt : v;
    } catch {
      return dflt;
    }
  }

  function save(key, v) {
    try {
      if (v == null) localStorage.removeItem(key);
      else localStorage.setItem(key, JSON.stringify(v));
    } catch {
      // storage full or blocked: the choice lasts this page
    }
  }

  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;

  // Phones and tablets: no keyboard to keep focus for, and focusing a text
  // field opens the on-screen keyboard.
  const touch = () => matchMedia('(pointer: coarse)').matches;
  // The layouts: phones stack the screens, tablets have a drawer.
  // Half a window is no phone, however narrow (see wideRules).
  const small = () => !PANE && matchMedia('(max-width: 639px)').matches;
  const narrow = () => matchMedia('(max-width: 1023px)').matches;
  // Keyboard hints only where there is a keyboard.
  const keyboard = () => !touch() && !small();
  const MAC = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
  const MOD = MAC ? '⌘' : 'Ctrl';
  // viewHeight is the height the on-screen keyboard leaves.
  const viewHeight = () => (window.visualViewport ? visualViewport.height : innerHeight);
  const IOS = /iPad|iPhone|iPod/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  const IPAD = IOS && !/iPhone|iPod/.test(navigator.userAgent);

  // The date formats of the lists, made once: toLocaleDateString makes its
  // own at every call, which takes longer than drawing the row around it.
  const fmt = (o) => {
    const f = new Intl.DateTimeFormat([], o);
    return (d) => f.format(d);
  };
  const WEEKDAY = fmt({ weekday: 'short' });
  const MONTH_DAY = fmt({ month: 'short', day: 'numeric' });
  const HOUR_MIN = fmt({ hour: '2-digit', minute: '2-digit' });

  // rel is how long ago ms was, short: now, 4m, 3h, Tue, Oct 12.
  function rel(ms) {
    if (!ms) return '';
    const s = Math.round((Date.now() - ms) / 1000);
    if (s < 45) return 'now';
    const m = Math.round(s / 60);
    if (m < 60) return m + 'm';
    const hr = Math.round(m / 60);
    if (hr < 24) return hr + 'h';
    const d = new Date(ms);
    return Date.now() - ms < 6 * DAY ? WEEKDAY(d) : MONTH_DAY(d);
  }

  // ago is rel in words: just now, 4 min ago, 3 h ago, Tue, Oct 12.
  function ago(ms) {
    const r = rel(ms);
    if (r === 'now') return 'just now';
    if (/^\d+m$/.test(r)) return r.slice(0, -1) + ' min ago';
    if (/^\d+h$/.test(r)) return r.slice(0, -1) + ' h ago';
    return r;
  }

  // relTime is an element whose text (rel or ago) the ticker keeps fresh.
  function relTime(ms, cls, long) {
    const el = h('time', cls || '');
    el.dataset.ts = String(ms || 0);
    if (long) el.dataset.long = '1';
    if (ms) {
      el.dateTime = new Date(ms).toISOString();
      el.title = new Date(ms).toLocaleString();
    }
    el.textContent = long ? ago(ms) : rel(ms);
    return el;
  }

  // dur is a duration: 42s, 3m 12s, 2h 5m.
  function dur(ms) {
    let s = Math.max(0, Math.floor(ms / 1000));
    const d = Math.floor(s / 86400);
    s -= d * 86400;
    const hr = Math.floor(s / 3600);
    s -= hr * 3600;
    const m = Math.floor(s / 60);
    s -= m * 60;
    if (d) return `${d}d ${hr}h`;
    if (hr) return `${hr}h ${m}m`;
    if (m) return `${m}m ${s}s`;
    return `${s}s`;
  }

  // elapsed shows how long from start to end; without end it keeps
  // counting (the ticker updates [data-since]).
  function elapsed(start, end, cls) {
    const el = h('span', cls || '', start ? dur((end || Date.now()) - start) : '–');
    if (start && !end) el.dataset.since = String(start);
    return el;
  }

  // clock is ms as a time of day, with the weekday when it is not today.
  function clock(ms) {
    const d = new Date(ms);
    const t = HOUR_MIN(d);
    return d.toDateString() === new Date().toDateString() ? t : WEEKDAY(d) + ' ' + t;
  }

  // upFor is a long time, roughly: 17d, 5h, 12m.
  function upFor(ms) {
    const m = Math.max(0, Math.floor(ms / 60000));
    if (m >= 2880) return Math.floor(m / 1440) + 'd';
    if (m >= 60) return Math.floor(m / 60) + 'h';
    return m + 'm';
  }

  // fmtIEC is a size in binary units: 512 B, 3.4 KiB, 31 GiB.
  function fmtIEC(n) {
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
    let i = 0;
    while (n >= 1024 && i < units.length - 1) {
      n /= 1024;
      i++;
    }
    return i ? `${n.toFixed(n < 10 ? 1 : 0)} ${units[i]}` : `${n} B`;
  }

  const fmtSize = (n) => (n < 1024 ? `${n} B`
    : n < 1 << 20 ? `${(n / 1024).toFixed(n < 10 << 10 ? 1 : 0)} KB`
      : `${(n / (1 << 20)).toFixed(n < 10 << 20 ? 1 : 0)} MB`);
  const fmtBytes = (n) => (n < 1024 ? `${n} bytes` : `${(n / 1024).toFixed(n < 10240 ? 1 : 0)} KB`);

  // fmtTokens shortens a token count: 812, 9.4k, 748k, 1.2M, 3.9B.
  function fmtTokens(n) {
    n = n || 0;
    if (n < 1000) return String(n);
    if (n < 999500) return (n / 1000).toFixed(n < 1e4 ? 1 : 0) + 'k';
    if (n < 999.95e6) return (n / 1e6).toFixed(1) + 'M';
    return (n / 1e9).toFixed(1) + 'B';
  }

  function shortPath(p) {
    if (!p) return '';
    return p.replace(/^\/(home|Users)\/[^/]+/, '~');
  }

  const joinPath = (dir, name) => (dir.endsWith('/') ? dir : dir + '/') + name;
  const baseName = (p) => p.split('/').filter(Boolean).pop() || '';

  function hostPort(addr, port) {
    const a = addr.includes(':') ? `[${addr}]` : addr;
    return port ? `${a}:${port}` : a;
  }

  // ---------------------------------------------------------- agent states

  const STATES = {
    needs_input: { label: 'Needs input', rank: 0 },
    working: { label: 'Working', rank: 1 },
    running: { label: 'Running', rank: 2 },
    starting: { label: 'Starting', rank: 2 },
    idle: { label: 'Idle', rank: 3 },
    unspecified: { label: 'Unknown', rank: 4 },
    failed: { label: 'Failed', rank: 9 },
    exited: { label: 'Ended', rank: 9 },
  };
  const isFinished = (a) => a.state === 'exited' || a.state === 'failed';
  // stateKey is a's state for its badge and pill, a usage limit counting
  // as one.
  const stateKey = (a) => (a.usageLimit && !isFinished(a) ? 'limit' : STATES[a.state] ? a.state : 'unspecified');
  const KEY_LABEL = { ...Object.fromEntries(Object.entries(STATES).map(([k, v]) => [k, v.label])), limit: 'Usage limit' };

  // label is what a session is called: the conversation's title, else the
  // agent's name.
  const label = (a) => a.title || a.name || a.id;

  // isSnoozed: the user put session a aside for a while (see snooze).
  const isSnoozed = (a) => (a.snoozedUntilMs || 0) > Date.now();
  // onTop: session a stands under Pinned: pinned by the user, running and
  // not snoozed.
  const onTop = (a) => !!a.pinnedAtMs && !isFinished(a) && !isSnoozed(a);

  // agentKey identifies an agent across machines.
  const agentKey = (host, id) => (host ? host + '/' + id : id);
  const splitKey = (key) => {
    const i = key.lastIndexOf('/');
    return i < 0 ? { host: '', id: key } : { host: key.slice(0, i), id: key.slice(i + 1) };
  };

  // allAgents lists this daemon's agents and those of other fleets.
  function allAgents() {
    const out = [...S.agents.values()].map((a) => ({ a, host: '' }));
    for (const [host, r] of S.remote) for (const a of r.agents.values()) out.push({ a, host });
    return out;
  }

  const agentsOf = (host) => (host ? (S.remote.get(host) || { agents: new Map() }).agents : S.agents);
  const findAgent = (host, id) => agentsOf(host).get(id) || null;

  // putAgent stores an agent the API returned, here or on another fleet.
  function putAgent(host, a) {
    if (!a || !a.id) return;
    if (host) {
      const rem = S.remote.get(host) || { agents: new Map(), fails: 0 };
      rem.agents.set(a.id, a);
      rem.tag = ''; // no longer the list the daemon sent
      S.remote.set(host, rem);
    } else S.agents.set(a.id, a);
    invalidate('agents');
    chatAgent(host, a);
  }

  // limitNext says what happens next to an agent a usage limit l stopped.
  function limitNext(l) {
    if (l.detail) return l.detail;
    if (l.resumeAtMs) return 'resumes ' + clock(l.resumeAtMs);
    if (l.resetsAtMs) return 'resets ' + clock(l.resetsAtMs) + ', auto-resume off';
    return 'auto-resume off';
  }

  // Pull requests agents created (Agent.pullRequests).
  const prOpen = (p) => p.state !== 'merged' && p.state !== 'closed';

  // prStatus is a pull request's state in a word, and its chip's class.
  function prStatus(p) {
    if (p.state === 'merged') return ['merged', 'merged'];
    if (p.state === 'closed') return ['closed', 'bad'];
    if (p.state !== 'open') return [p.detail ? 'PR' : 'checking', ''];
    if (p.draft) return ['draft', ''];
    if (p.mergeState === 'dirty') return ['conflicts', 'bad'];
    if (p.checks === 'failing') return ['checks fail', 'bad'];
    if (p.checks === 'pending') return ['checks running', 'warn'];
    if (p.mergeState === 'blocked') return ['blocked', 'warn'];
    if (p.mergeState === 'behind') return ['behind', 'warn'];
    return ['ready', 'ok'];
  }

  function prTitle(p) {
    const parts = [`${p.repo}#${p.number}`];
    if (p.title) parts.push(p.title);
    if (p.headBranch) parts.push(`${p.headBranch} → ${p.baseBranch}`);
    if (p.changedFiles || p.additions || p.deletions) parts.push(`+${p.additions} −${p.deletions} · ${plural(p.changedFiles, 'file')}`);
    if (p.checks && p.checks !== 'unspecified') {
      const n = [p.checksFailed ? `${p.checksFailed} failed` : '', p.checksPending ? `${p.checksPending} running` : '', p.checksPassed ? `${p.checksPassed} passed` : ''].filter(Boolean);
      parts.push('checks ' + p.checks + (n.length ? ` (${n.join(', ')})` : '') + ((p.failedChecks || []).length ? ': ' + p.failedChecks.join(', ') : ''));
    }
    if (p.reviewDecision) parts.push(p.reviewDecision.replace('_', ' '));
    for (const r of p.reviews || []) parts.push(`${r.login}: ${r.state.replace('_', ' ')}`);
    if (p.commits || p.comments) parts.push([p.commits ? plural(p.commits, 'commit') : '', p.comments ? plural(p.comments, 'comment') : ''].filter(Boolean).join(' · '));
    if ((p.labels || []).length) parts.push('labels: ' + p.labels.join(', '));
    if (p.autoMerge) parts.push(`auto-merge (${p.autoMerge})`);
    if (p.detail) parts.push(p.detail);
    return parts.join('\n');
  }

  function prChip(p) {
    const [word, cls] = prStatus(p);
    return h('span', { class: 'chip ' + cls, title: prTitle(p) }, icon(p.state === 'merged' ? 'merge' : 'pr'), `#${p.number} ${word}`);
  }

  // gitUnpushed counts the commits the remote lacks: ahead of the upstream,
  // or of the base for a branch never pushed.
  const gitUnpushed = (g) => (g.upstream ? g.ahead : g.baseAhead);

  function gitTitle(g) {
    const parts = [(g.branch || 'detached HEAD') + (g.upstream ? ' → ' + g.upstream : ' (not pushed)')];
    if (g.upstream && (g.ahead || g.behind)) parts.push(`${g.ahead} to push, ${g.behind} to pull`);
    if (g.base && (g.baseAhead || g.baseBehind)) parts.push(`${g.base}: ${g.baseAhead} ahead, ${g.baseBehind} behind`);
    if (g.changed) parts.push(`${g.changed} uncommitted`);
    if (g.operation) parts.push(g.operation + ' in progress');
    if (g.detail) parts.push(g.detail);
    return parts.join('\n');
  }

  // -------------------------------------------------------------- unread
  //
  // A session whose turn ended while it was not shown here is unread until
  // it is opened. The page keeps the update time it last showed of each
  // session (fleet.seen); sessions it never met count as seen, unless they
  // started after the page loaded.

  const LOADED = Date.now();
  let seen = load('fleet.seen', null);
  let seenTimer = 0;

  function saveSeen() {
    if (PANE) return;
    clearTimeout(seenTimer);
    seenTimer = setTimeout(() => {
      // Not over what another window has shown meanwhile.
      try {
        takeSeen(localStorage.getItem('fleet.seen'));
      } catch {}
      save('fleet.seen', seen);
    }, 500);
  }

  function markSeen(host, a) {
    if (PANE) return PANE.markSeen(host, a);
    if (!seen || !a) return;
    const k = agentKey(host, a.id);
    if (seen[k] !== a.updatedAtMs) {
      seen[k] = a.updatedAtMs || Date.now();
      saveSeen();
    }
  }

  // takeSeen takes over what another window of this browser has shown (text:
  // its fleet.seen).
  function takeSeen(text) {
    let theirs = null;
    try {
      theirs = JSON.parse(text);
    } catch {}
    if (!theirs || !seen) return;
    let news = false;
    for (const [k, v] of Object.entries(theirs)) {
      if (!(v > seen[k])) continue; // or one this page does not know
      seen[k] = v;
      news = true;
    }
    if (news) invalidate('agents');
  }

  // meet records the agents the page has not met yet, and drops the ones
  // gone (keeping the latest 500).
  function meet() {
    const all = allAgents();
    let news = !seen;
    if (!seen) seen = {};
    const known = new Set();
    for (const { a, host } of all) {
      const k = agentKey(host, a.id);
      known.add(k);
      if (k in seen) continue;
      seen[k] = (a.createdAtMs || 0) > LOADED - 5000 ? a.createdAtMs : a.updatedAtMs || 0;
      news = true;
    }
    const keys = Object.keys(seen);
    if (keys.length > 500) {
      for (const k of keys) {
        if (known.has(k)) continue;
        delete seen[k];
        news = true;
      }
    }
    if (news) saveSeen();
  }

  function isUnread(host, a) {
    if (!seen || isFinished(a) || a.state !== 'idle') return false;
    const k = agentKey(host, a.id);
    if ((U.view === 'chat' && U.key === k) || splitShows(k)) return false;
    const s = seen[k];
    return s !== undefined && (a.updatedAtMs || 0) > s + 1500;
  }

  // ----------------------------------------------------------- attention
  //
  // The sessions that go no further without a person: the sidebar's
  // Attention filter, and first in the search (Ctrl/Cmd+K).

  // attention says why session a of host needs a person: 'input' (a
  // question, a permission, a dialog), 'limit' (a usage limit it will not
  // resume from by itself), 'queue' (its queue is paused) or 'reply' (its
  // turn ended and nobody read the answer); '' if it does not. A snoozed
  // one does not until its time is up.
  function attention({ a, host }) {
    if (isFinished(a) || isSnoozed(a)) return '';
    if (a.state === 'needs_input') return 'input';
    if (a.usageLimit) return a.usageLimit.resumeAtMs ? '' : 'limit';
    if (a.queuePaused && (a.queue || []).length && a.state === 'idle') return 'queue';
    // One with a workflow in the background goes on by itself.
    if (isUnread(host, a) && !(S.workflows.get(agentKey(host, a.id)) || []).some((r) => r.status === 'running')) return 'reply';
    return '';
  }
  const ATTENTION = { input: 'Needs input', limit: 'Usage limit', queue: 'Queue paused', reply: 'New reply' };

  // attnKeep is the session opened out of the Attention filter: it stays in
  // the list while it shows, though it is read now.
  let attnKeep = '';

  // -------------------------------------------------------- coordinators

  // coordinates says what session a of host has others do: how many tasks
  // it made on the board are open, and how many were finished in the last
  // day. null for one that has no task done by others, and an ended one.
  function coordinates({ a, host }) {
    if (isFinished(a)) return null;
    return ((S.board && S.board.coordinators) || []).find((c) => c.agentId === a.id && boardHost(c.machineId) === host) || null;
  }
  const coordSig = (x) => {
    const c = coordinates(x);
    return c ? c.open + '/' + c.finished : '';
  };
  const coordTitle = (c) => 'Made tasks on the board that others do: ' + [c.open ? `${c.open} open` : '', c.finished ? `${c.finished} finished in the last day` : ''].filter(Boolean).join(', ');
  // coordMark is that on the session's row, before its name: the number of
  // open tasks alone.
  const coordMark = (c) => h('span', { class: 'co-mark', title: coordTitle(c), role: 'img', 'aria-label': `Coordinator, ${plural(c.open, 'open task')}` }, icon('coordinator'), String(c.open));
  const coordKids = (c) => [icon('coordinator'), 'Coordinator ', h('span', 'co-n', c.open ? `${c.open} open` : 'all done')];

  // ---------------------------------------------------------------- theme

  const THEME_COLORS = { light: '#f4f4f4', dark: '#121212' }; // --bg-side
  const SCREEN_COLORS = { light: '#ffffff', dark: '#171717' }; // --bg
  const theme = () => document.documentElement.dataset.theme || 'system';

  function setTheme(t) {
    document.documentElement.dataset.theme = t; // other windows follow (the storage event)
    try {
      localStorage.setItem('fleet.theme', t);
    } catch {}
    paintThemeColor();
    if (U.view === 'devices') renderDevices(); // the network map is drawn in the theme's colours
  }

  // paintThemeColor colours the browser's bars as the page under them: the
  // sidebar, or on phones the screen over it.
  function paintThemeColor() {
    const t = theme();
    const c = small() && $('app').dataset.screen === 'main' ? SCREEN_COLORS : THEME_COLORS;
    document.querySelectorAll('meta[name="theme-color"]').forEach((m, i) => {
      const want = t === 'system' ? (i === 0 ? c.light : c.dark) : c[t];
      if (m.content !== want) m.content = want;
    });
  }

  function themeSeg() {
    const seg = h('div', { class: 'seg', role: 'group', 'aria-label': 'Theme' });
    const opts = [['system', 'System', 'monitor'], ['light', 'Light', 'sun'], ['dark', 'Dark', 'moon']];
    for (const [v, text, ic] of opts) {
      seg.append(h('button', {
        type: 'button', 'aria-pressed': String(theme() === v),
        onclick: () => {
          setTheme(v);
          seg.querySelectorAll('button').forEach((b, i) => b.setAttribute('aria-pressed', String(opts[i][0] === v)));
        },
      }, icon(ic), text));
    }
    return seg;
  }

  // --------------------------------------------------------------- routes
  //
  // The address names the view: #/ (phones: the session list; desktops: a
  // new session), #/new, #/devices, #/teams, #/prs, #/permissions, #/tokens, #/board,
  // #/board/<task or thread>, #/progress and #/s/<agent key>. A `fleet web`
  // link's #token=... is taken before (takeLinkToken).

  function parseRoute() {
    const m = /^#\/(s|new|devices|teams|prs|permissions|tokens|board|progress)(?:\/(.+))?$/.exec(location.hash);
    if (!m) return { view: 'home', key: '' };
    if (m[1] === 'board') return { view: 'board', key: '', thread: parseInt(m[2], 10) || 0 };
    if (m[1] === 's') {
      let key = '';
      try {
        key = decodeURIComponent(m[2] || '');
      } catch {}
      return key ? { view: 'chat', key } : { view: 'home', key: '' };
    }
    return { view: m[1], key: '' };
  }

  function go(hash) {
    if (PANE) {
      if (!hash.startsWith('#/s/')) return PANE.go(hash);
      // No entry in the page's history: back is for the page.
      history.replaceState(null, '', location.pathname + location.search + hash);
      return route();
    }
    if (location.hash === hash) route();
    else location.hash = hash;
  }

  const keyHash = (key) => '#/s/' + encodeURIComponent(key);
  const chatHash = (host, id) => keyHash(agentKey(host, id));

  function route() {
    const r = parseRoute();
    if (PANE && r.view !== 'chat') {
      // A link to another view: that is for the page around this one.
      const hash = location.hash;
      history.replaceState(null, '', location.pathname + location.search + keyHash(U.key));
      return PANE.go(hash);
    }
    const changed = r.view !== U.view || r.key !== U.key || (r.thread || 0) !== U.thread;
    const wasChat = U.view === 'chat';
    // The session on the right opened on the left: the two swap.
    if (r.key && r.key === split.key) setSplit(wasChat && U.key !== r.key ? U.key : '');
    if (changed) {
      const { host, id } = splitKey(r.key);
      const a = r.key && U.qf === 'attn' && findAgent(host, id);
      attnKeep = a && attention({ a, host }) ? r.key : '';
    }
    U.view = r.view;
    U.key = r.key;
    U.thread = r.thread || 0;
    if (changed) {
      closeMenu(false);
      closeAt();
      U.drawer = false;
      if (wasChat && r.view !== 'chat') leaveChat();
      if (PANE) PANE.shows(r.key);
    }
    $('app').dataset.screen = U.view === 'home' ? 'list' : 'main';
    paintThemeColor();
    applyShell();
    renderSideList();
    renderSideFoot();
    renderPRNav();
    renderBoardNav();
    renderProgressNav();
    renderMain();
    updateTitle();
    if (changed && U.view === 'teams') loadTeams();
    if (changed && U.view === 'board') loadBoard();
    if (changed && U.view === 'progress') loadProgress();
    if (U.view === 'prs') autoRefreshPulls();
    if (changed && U.view !== 'home' && small()) $('main').focus({ preventScroll: true });
  }

  // The title counts the sessions that wait for an answer. It is set
  // outside requestAnimationFrame, which browsers pause in background tabs:
  // exactly when the count matters.
  function updateTitle() {
    if (PANE) return;
    let n = 0;
    for (const { a } of allAgents()) if (a.state === 'needs_input' && !isSnoozed(a)) n++;
    // A window of its own is named after its session.
    const base = SOLO && U.view === 'chat' && chat.agent ? label(chat.agent) : S.server && S.server.name ? `fleet · ${S.server.name}` : 'fleet';
    const t = n ? `(${n}) ${base}` : base;
    if (document.title !== t) document.title = t;
    setFlagIcon(n > 0);
    setBadge(n);
  }

  // While a session needs you the tab's icon is the flag: the mark on a
  // dark tile with its top line amber, the brand's one sign for "needs
  // you". The count stays in the title.
  let flagIcon = false;
  function setFlagIcon(on) {
    if (on === flagIcon) return;
    flagIcon = on;
    document.querySelectorAll('link[rel="icon"]').forEach((l) => {
      l.setAttribute('href', l.getAttribute('href').replace(/favicon(-flag)?\./, on ? 'favicon-flag.' : 'favicon.'));
    });
  }

  function renderMain() {
    const main = $('main');
    if (U.view === 'chat') {
      if (!admin) return lockedView(main);
      const { host, id } = splitKey(U.key);
      return showChat(host, id);
    }
    if (U.view === 'devices') return renderDevices();
    if (U.view === 'teams') return renderTeams();
    if (U.view === 'prs') return renderPulls();
    if (U.view === 'permissions') return renderPerms();
    if (U.view === 'tokens') return admin ? showTokens() : lockedView(main);
    if (U.view === 'board') return renderBoard();
    if (U.view === 'progress') return renderProgress();
    // Phones: the list is the screen; whatever main showed slides away.
    if (U.view === 'home' && small()) return;
    if (!admin) return lockedView(main);
    renderNew();
  }

  // applyShell sets the sidebar's state: hidden (desktops) or a drawer
  // (tablets).
  function applyShell() {
    const app = $('app');
    app.classList.toggle('side-off', U.sideOff && !narrow());
    app.classList.toggle('drawer', U.drawer && narrow() && !small());
    app.classList.toggle('offline', !S.online && !!S.connShown);
    $('side-scrim').hidden = !(U.drawer && narrow() && !small());
  }

  function toggleSide(open) {
    if (narrow()) U.drawer = open;
    else U.sideOff = !open;
    applyShell();
    // The views put a button to bring it back in their bars.
    if (U.view === 'chat') renderChatHead();
    else if (U.view !== 'home' || !small()) renderMain();
    if (open && narrow() && !touch()) setTimeout(() => $('side-q')?.focus(), 60);
  }

  // leadBtn brings the sessions back: a back button on phones, the drawer
  // on tablets, the hidden sidebar on desktops; null when it shows.
  function leadBtn() {
    if (PANE) return null;
    if (small()) return iconBtn('chevron-left', 'Back to the sessions', () => go('#/'), { cls: 'back-btn' });
    if (narrow()) return iconBtn('panel-left', 'Show the sessions', () => toggleSide(true));
    if (U.sideOff) return iconBtn('panel-left', 'Show the sessions', () => toggleSide(true));
    return null;
  }

  function lockedView(main) {
    const lead = leadBtn();
    const where = (S.server && (S.server.hostname || S.server.name)) || 'the server';
    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'fleet')) : null,
      h('div', 'no-chat',
        h('span', 'big-ic', icon('lock', 'i-lg')),
        h('h2', null, 'This browser can only look'),
        h('p', null, 'Unlock it with the fleet key to open chats, answer agents and start sessions, or open the link ', h('code', 'mono', 'fleet web'), ` prints on ${where}.`),
        h('button', { type: 'button', class: 'btn primary', onclick: openUnlock }, icon('key'), 'Unlock'))));
  }

  // ------------------------------------------------------------- machines
  //
  // The fleet's machines: this daemon, then the others on the network.
  // Those with a dashboard are reached through /api/hosts/<id>/, signed
  // with the fleet key; a machine without it is "not joined".

  const hostStates = PANE ? PANE.hostStates : new Map(); // server id -> 'checking' | 'joined' | 'not_joined' | 'unreachable'
  const hostState = (id) => (id ? hostStates.get(id) || 'checking' : 'self');
  const hostUp = (st) => st === 'self' || st === 'joined';

  // labelOf is the name and star this dashboard gives machine id ('' is
  // this one), from the daemon's machines.json: {} when it has none.
  const labelOf = (id) => S.labels[id || (S.server && S.server.id) || ''] || {};
  const starred = (id) => !!labelOf(id).star;
  // byStar puts the starred machines first, keeping the order otherwise.
  const byStar = (x, y) => (starred(y.id) ? 1 : 0) - (starred(x.id) ? 1 : 0);

  // pickerHosts: this daemon, then the starred fleets on the network with
  // a dashboard, then the others. Every row and every search asks for them,
  // so the list is kept until the machines or their names change; callers
  // must not change it.
  let hostsMemo = {};
  function pickerHosts() {
    const m = hostsMemo;
    if (m.list && m.server === S.server && m.peers === S.peers && m.labels === S.labels) return m.list;
    const self = S.server || {};
    const own = self.name || self.hostname || 'this machine';
    const out = [];
    for (const p of S.peers) {
      if (!p.self && p.id && p.webPort && (p.addrs || []).length) {
        const own = p.name || p.host || p.id.slice(0, 8);
        out.push({ id: p.id, name: labelOf(p.id).name || own, own });
      }
    }
    const list = [{ id: '', name: labelOf('').name || own, own }, ...out.sort(byStar)];
    hostsMemo = { list, names: new Map(list.map((x) => [x.id, x.name])), server: S.server, peers: S.peers, labels: S.labels };
    return list;
  }

  const hostName = (id) => {
    pickerHosts();
    return hostsMemo.names.get(id) || 'that machine';
  };

  // machines lists every machine with its state: self, joined,
  // not_joined, unreachable, checking, or nodash (seen, but without a
  // dashboard to manage it through).
  // The starred ones come first, then this one, then the rest by name.
  // name is what the dashboard calls it, own what it calls itself.
  function machines() {
    const out = [];
    for (const p of S.peers) {
      const reach = p.id && p.webPort && (p.addrs || []).length;
      const own = p.name || p.host || (p.id || '').slice(0, 8);
      const id = p.self ? '' : p.id || '';
      out.push({ id, peer: p, name: (id || p.self ? labelOf(id).name : '') || own, own, state: p.self ? 'self' : reach ? hostState(p.id) : 'nodash' });
    }
    if (!out.some((m) => m.state === 'self')) {
      const s = S.server || {};
      const own = s.name || s.hostname || 'this machine';
      out.push({ id: '', peer: null, name: labelOf('').name || own, own, state: 'self' });
    }
    return out.sort((x, y) => byStar(x, y) || (y.state === 'self' ? 1 : 0) - (x.state === 'self' ? 1 : 0) || x.name.localeCompare(y.name));
  }

  // setLabel names (name: '' for its own name again) or stars machine m.
  async function setLabel(m, change) {
    const id = m.id || (S.server && S.server.id);
    if (!id) return false;
    const next = { ...labelOf(m.id), ...change };
    try {
      const r = await api('PUT', '/api/machines/' + encodeURIComponent(id), { name: next.name || '', star: !!next.star });
      S.labels = (r && r.labels) || {};
      invalidate('labels');
      return true;
    } catch (e) {
      toast(e.status === 404 ? 'This fleet cannot name machines yet: update it first' : `Could not change ${m.name}: ${e.message}`, 'error');
      return false;
    }
  }

  const MACHINE_STATE = {
    self: ['dot', 'online, this machine'],
    joined: ['dot', 'online'],
    checking: ['dot off', 'checking…'],
    not_joined: ['dot warn', 'not in this fleet yet'],
    unreachable: ['dot bad', 'unreachable'],
    nodash: ['dot off', 'on the network, without a dashboard'],
  };

  function setHostState(id, state) {
    if (!id) return;
    const changed = hostStates.get(id) !== state;
    hostStates.set(id, state);
    if (!changed) return;
    renderSideFoot();
    if (U.view === 'devices') renderDevices();
    if (U.view === 'new' || U.view === 'home') renderLaunch();
  }

  // checkHosts asks every other fleet whether it holds this fleet's key and
  // what it can do, unless that is known or it is being asked already.
  const hostChecks = new Set();
  // The machines that know a start asked for again (see startAgent).
  const startsOnce = new Set();

  function checkHosts() {
    for (const x of pickerHosts()) {
      if (!x.id || hostStates.get(x.id) === 'joined' && startsOnce.has(x.id) || hostChecks.has(x.id)) continue;
      if (!hostStates.has(x.id)) hostStates.set(x.id, 'checking');
      hostChecks.add(x.id);
      checkHost(x.id).finally(() => hostChecks.delete(x.id));
    }
  }

  async function checkHost(id) {
    let state;
    let speaks = false;
    try {
      const r = await background(id, `/api/hosts/${encodeURIComponent(id)}/session`);
      state = r && r.admin ? 'joined' : 'not_joined';
      speaks = !!(r && r.speech);
      if (r && r.startOnce) startsOnce.add(id);
      else startsOnce.delete(id);
    } catch (e) {
      state = e.notJoined ? 'not_joined' : 'unreachable';
    }
    setHostState(id, state);
    setSpeech(id, speaks);
    return state;
  }

  // peerURL is the dashboard of peer p, at the address that looks most
  // reachable from here (longest shared IPv4 prefix with this page's host).
  function peerURL(p) {
    const addrs = p.addrs || [];
    if (!p.webPort || !addrs.length) return '';
    const here = location.hostname.split('.');
    const shared = (a) => {
      const parts = a.split('.');
      let n = 0;
      while (n < 4 && parts[n] === here[n]) n++;
      return n;
    };
    let best = addrs[0];
    for (const a of addrs) if (shared(a) > shared(best)) best = a;
    return `http://${hostPort(best, p.webPort)}/`;
  }

  // -------------------------------------------------------------- sidebar

  let sideBuilt = false;

  function buildSide() {
    if (sideBuilt) return;
    sideBuilt = true;
    $('side').append(sideHead(), sideTools(),
      h('div', { class: 'qf', id: 'side-qf', role: 'group', 'aria-label': 'Filter the sessions', hidden: true },
        qfHostBtn(), h('span', { class: 'qf-states', id: 'side-qf-states' })),
      h('div', { class: 'side-scroll', id: 'side-list' }),
      h('div', { class: 'side-foot not-phone', id: 'side-foot' }),
      newBar());
  }

  function sideHead() {
    return h('div', 'side-head',
      h('a', { class: 'brand', href: '#/', 'aria-label': 'fleet, home' }, lockup()),
      h('span', 'spacer'),
      h('span', { class: 'on-phone', id: 'side-dots' }),
      h('a', { class: 'icon-btn on-phone nav-ic', id: 'pr-nav-phone', href: '#/prs', 'aria-label': 'Pull requests', title: 'Pull requests' }, icon('pr'), h('span', { class: 'nav-n', 'aria-hidden': 'true' })),
      h('a', { class: 'icon-btn on-phone', href: '#/teams', 'aria-label': 'Teams', title: 'Teams' }, icon('users')),
      iconBtn('settings', 'Settings', openSettings, { cls: 'on-phone' }),
      iconBtn('panel-left', 'Hide the sessions', () => toggleSide(false), { cls: 'not-phone' }));
  }

  function sideTools() {
    const setQ = (v) => {
      if (q.value !== v) q.value = v;
      U.q = v;
      clear.hidden = !v;
      // Once a frame: typing goes first.
      if (!frame) frame = requestAnimationFrame(() => {
        frame = 0;
        renderSideList();
      });
    };
    let frame = 0;
    const q = h('input', {
      id: 'side-q', type: 'search', placeholder: 'Search sessions', 'aria-label': 'Search sessions', autocomplete: 'off', spellcheck: 'false',
      oninput: (ev) => setQ(ev.target.value),
      onkeydown: (ev) => {
        if (ev.key === 'Escape' && U.q) {
          ev.stopPropagation();
          setQ('');
        }
      },
    });
    const clear = h('button', { type: 'button', class: 'icon-btn q-clear', 'aria-label': 'Clear the search', title: 'Clear the search', hidden: true, onclick: () => {
      setQ('');
      q.focus();
    } }, icon('x', 'i-sm'));
    return h('div', 'side-tools',
      h('a', { id: 'new-btn', class: 'new-btn not-phone', href: '#/new', title: 'Start a session (N)' }, icon('plus'), 'New session', h('kbd', null, 'N')),
      h('a', { id: 'pr-nav', class: 'nav-link not-phone', href: '#/prs', title: 'Pull requests' }, icon('pr'), h('span', 'grow', 'Pull requests'), h('span', { class: 'nav-n', 'aria-hidden': 'true' })),
      h('a', { id: 'board-nav', class: 'nav-link not-phone', href: '#/board', title: 'Board' }, icon('checklist'), h('span', 'grow', 'Board'), h('span', { class: 'nav-n', 'aria-hidden': 'true' })),
      h('a', { id: 'board-nav-phone', class: 'nav-link on-phone', href: '#/board', hidden: true }, icon('checklist'), h('span', 'grow', 'Board'), h('span', { class: 'nav-n', 'aria-hidden': 'true' }), icon('chevron-right', 'i-sm')),
      h('a', { id: 'progress-nav', class: 'nav-link not-phone', href: '#/progress', hidden: true }, icon('gauge'), h('span', 'grow', 'Progress'), h('span', { class: 'nav-n', 'aria-hidden': 'true' })),
      h('a', { id: 'progress-nav-phone', class: 'nav-link on-phone', href: '#/progress', hidden: true }, icon('gauge'), h('span', 'grow', 'Progress'), h('span', { class: 'nav-n', 'aria-hidden': 'true' }), icon('chevron-right', 'i-sm')),
      h('div', 'search', icon('search', 'i-sm'), q, clear,
        h('kbd', { class: 'not-phone', 'aria-hidden': 'true' }, '/'),
        h('button', { type: 'button', class: 'icon-btn', 'aria-label': 'Group sessions', title: 'Group sessions', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => groupMenu(ev.currentTarget) }, icon('sliders', 'i-sm'))));
  }

  function groupMenu(anchor) {
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Group sessions by'));
      for (const [v, text, ic] of [['folder', 'Folder and folder group', 'folder'], ['status', 'Status', 'alert'], ['machine', 'Machine', 'server'], ['none', 'Nothing, newest first', 'clock']]) {
        el.append(mi({ icon: ic, label: text, checked: U.groupBy === v, onSelect: () => {
          U.groupBy = v;
          save('fleet.groupBy', v);
          close();
          renderSideList();
        } }));
      }
      if (!admin) return;
      el.append(h('div', 'menu-sep'), h('div', 'menu-l', 'Folder groups'));
      for (const fg of S.groups) {
        el.append(mi({ custom: groupSwatch(fg), label: fg.name, sub: groupWhat(fg), onSelect: () => {
          close();
          groupDialog(fg);
        } }));
      }
      el.append(mi({ icon: 'plus', label: 'New folder group…', sub: S.groups.length ? '' : 'Folders of any machine together, in a color', onSelect: () => {
        close();
        groupDialog(null);
      } }));
    }, { label: 'Group sessions' });
  }

  function newBar() {
    return h('div', 'newbar on-phone',
      h('button', { type: 'button', onclick: () => go('#/new') }, icon('plus'), 'New session', h('span', { class: 'send', 'aria-hidden': 'true' }, icon('arrow-up'))));
  }

  const folderOf = (a) => a.path || a.cwd || '';

  // modelName is the model a session runs at, short enough for a row:
  // "claude-opus-5-5[1m]" and "Opus 5.5 (1M context)" are "Opus 5.5", the
  // launch's "opus" is "Opus"; other CLIs' names stay as they are.
  function modelName(model) {
    const m = (model || '').replace(/\s*[[(].*$/, '');
    const c = /claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?!\d)/.exec(m);
    const s = c ? `${c[1]} ${c[2]}${c[3] ? '.' + c[3] : ''}` : m;
    return /^(opus|sonnet|haiku|fable)\b/.test(s) ? s[0].toUpperCase() + s.slice(1) : s;
  }

  // searchText is what a search looks through of session a of host, in
  // lower case: its title, its names, and all there is (hay). It is made
  // once for each state of the session (a change brings a new object) and
  // again when the machines' names or the folder groups change, so a key
  // press only compares strings.
  const TEXTS = new WeakMap(); // agent -> its searchText
  function searchText({ a, host }) {
    const had = TEXTS.get(a);
    if (had && had.server === S.server && had.peers === S.peers && had.labels === S.labels && had.groups === S.groups) return had;
    const folder = folderOf(a);
    const hay = [a.title, a.name, a.id, folder, a.root, a.note, a.branch, a.git && a.git.branch, a.adapter, a.model, modelName(a.model), hostName(host), (groupOf(host, a) || {}).name,
      a.task && [a.task.key, ...(a.task.keys || []), a.task.title], (a.pullRequests || []).map((p) => `#${p.number} ${p.title}`)];
    const t = {
      title: (a.title || a.name || a.id).toLowerCase(), name: (a.name || '').toLowerCase(), folder: baseName(folder).toLowerCase(),
      hay: hay.flat(2).filter(Boolean).join('\n').toLowerCase(),
      server: S.server, peers: S.peers, labels: S.labels, groups: S.groups,
    };
    TEXTS.set(a, t);
    return t;
  }

  function matches(x, words) {
    if (!words.length) return true;
    const { hay } = searchText(x);
    return words.every((w) => hay.includes(w));
  }

  // groupsOf puts the sessions into the sidebar's groups, their sessions
  // the newest first: by when they were created, not by their last
  // change, else busy sessions would keep swapping places. The groups keep
  // their places as sessions come and go: by folder, the folder groups
  // first in their order, then the folders by name; by machine, the
  // starred ones, this one, then by name; by status, in the order below.
  function groupsOf(list) {
    const newest = (x, y) => (y.a.createdAtMs || 0) - (x.a.createdAtMs || 0) || x.a.id.localeCompare(y.a.id);
    if (U.groupBy === 'none') return [{ key: 'all', label: 'Sessions', items: list.sort(newest) }];
    const map = new Map();
    const put = (key, text, x, extra) => {
      if (!map.has(key)) map.set(key, { key, label: text, items: [], ...extra });
      map.get(key).items.push(x);
    };
    for (const x of list) {
      if (U.groupBy === 'status') {
        const k = stateKey(x.a);
        const g = k === 'needs_input' ? ['1', 'Needs input'] : k === 'working' || k === 'starting' ? ['2', 'Working'] : k === 'limit' ? ['3', 'Usage limit'] : ['4', 'Ready'];
        put('st:' + g[0], g[1], x);
      } else if (U.groupBy === 'machine') {
        put('m:' + x.host, hostName(x.host), x, { machine: x.host });
      } else {
        const fg = groupOf(x.host, x.a);
        const f = folderOf(x.a);
        if (fg) put('g:' + fg.id, fg.name, x, { fg });
        else put('f:' + x.host + ':' + f, baseName(f) || f || 'no folder', x, { folder: f, host: x.host });
      }
    }
    const groups = [...map.values()];
    for (const g of groups) g.items.sort(newest);
    const byName = (x, y) => x.label.localeCompare(y.label, undefined, { sensitivity: 'base', numeric: true });
    const byFolderName = (x, y) => byName(x, y) || hostName(x.host).localeCompare(hostName(y.host)) || (x.folder || '').localeCompare(y.folder || '');
    // A folder group keeps its sessions by folder too (subs), the folders
    // by name, as the folders outside the groups.
    for (const g of groups) {
      if (!g.fg) continue;
      const subs = new Map();
      for (const x of g.items) {
        const f = folderOf(x.a);
        const key = 'f:' + x.host + ':' + f;
        if (!subs.has(key)) subs.set(key, { key, label: baseName(f) || f || 'no folder', folder: f, host: x.host, items: [] });
        subs.get(key).items.push(x);
      }
      g.subs = [...subs.values()].sort(byFolderName);
    }
    if (U.groupBy === 'status') groups.sort((x, y) => x.key.localeCompare(y.key));
    else if (U.groupBy === 'machine') groups.sort((x, y) => byStar({ id: x.machine }, { id: y.machine }) || (x.machine ? 1 : 0) - (y.machine ? 1 : 0) || byName(x, y));
    else {
      const at = (g) => (g.fg ? S.groups.indexOf(g.fg) : S.groups.length);
      groups.sort((x, y) => at(x) - at(y) || byFolderName(x, y));
    }
    return groups;
  }

  // ---------------------------------------------------------- folder groups
  //
  // Folders of any machine put under one name and a color (groups.go, the
  // daemon's groups.json). Grouped by folder, the sidebar shows their
  // sessions together, the groups first and in their order; grouped
  // otherwise, each of their rows carries the group's tag. A folder is in
  // one group at most.

  const GROUP_COLORS = [['red', 'Red'], ['orange', 'Orange'], ['yellow', 'Yellow'], ['green', 'Green'], ['cyan', 'Cyan'], ['blue', 'Blue'], ['purple', 'Purple'], ['pink', 'Pink']];

  // Groups name machines by server id, where the page says '' for this one.
  const machineId = (host) => host || (S.server && S.server.id) || '';
  const hostOfMachine = (id) => (id && id === machineId('') ? '' : id);
  const folderKey = (f) => f.machine + '\n' + f.path;
  const inFolder = (dir, top) => !!dir && (dir === top || dir.startsWith(top.endsWith('/') ? top : top + '/'));

  // groupOf is the folder group session a of host works in: the one whose
  // folder holds the session's folder, or the checkout its worktree
  // belongs to, the deepest such folder winning. null if none.
  function groupOf(host, a) {
    if (!S.groups.length) return null;
    const m = machineId(host);
    const wt = worktreeOf(a);
    const dirs = [folderOf(a), wt ? wt.main : ''];
    let best = null;
    let depth = -1;
    for (const g of S.groups) {
      for (const f of g.folders || []) {
        if (f.machine === m && f.path.length > depth && dirs.some((d) => inFolder(d, f.path))) {
          best = g;
          depth = f.path.length;
        }
      }
    }
    return best;
  }

  // folderGroup is the group folder path of host is in by name, not by a
  // folder above it.
  const folderGroup = (host, path) => S.groups.find((g) => (g.folders || []).some((f) => f.machine === machineId(host) && f.path === path)) || null;

  // machineLabel is what the dashboard calls machine id, short.
  function machineLabel(id) {
    const m = pickerHosts().find((x) => x.id === hostOfMachine(id));
    return m ? m.name.replace(/\.local\.?$/i, '') : 'a machine not around';
  }

  // groupWhat lists a group's folders by name (long: path and machine, a line each).
  function groupWhat(g, long) {
    const fs = g.folders || [];
    if (!fs.length) return 'no folders';
    return long ? fs.map((f) => shortPath(f.path) + ' · ' + machineLabel(f.machine)).join('\n') : fs.map((f) => baseName(f.path) || f.path).join(', ');
  }

  // groupSwatch is a group's color, a small square (state badges are round).
  const groupSwatch = (g) => h('span', { class: 'grp-sw', 'data-gc': g.color || null, 'aria-hidden': 'true' });

  // groupTag names the folder group of a root.
  const groupTag = (g) => h('span', { class: 'grp-tag', 'data-gc': g.color || null, title: 'Folder group ' + g.name }, h('span', null, g.name));

  const groupErr = (e) => (e.status === 404 ? 'this fleet cannot group folders yet: update it first' : e.message);

  // saveGroups sends every group, in their order, to the daemon.
  async function saveGroups(list) {
    const r = await api('PUT', '/api/groups', { groups: list });
    S.groups = (r && r.groups) || [];
    invalidate('groups');
  }

  // regroup is list with folder f in group id only (id '': in none).
  const regroup = (list, id, f) => list.map((g) => ({
    ...g,
    folders: (g.folders || []).filter((x) => folderKey(x) !== folderKey(f)).concat(g.id === id ? [f] : []),
  }));

  async function putInGroup(g, host, path) {
    const name = baseName(path) || path;
    try {
      await saveGroups(regroup(S.groups, g ? g.id : '', { machine: machineId(host), path }));
      toast(g ? `${name} is in ${g.name} now` : `${name} is in no group now`);
    } catch (e) {
      toast(`Could not group ${name}: ${groupErr(e)}`, 'error');
    }
  }

  async function moveGroup(g, by) {
    const list = [...S.groups];
    const i = list.findIndex((x) => x.id === g.id);
    const j = i + by;
    if (i < 0 || j < 0 || j >= list.length) return;
    [list[i], list[j]] = [list[j], list[i]];
    try {
      await saveGroups(list);
    } catch (e) {
      toast(`Could not move ${g.name}: ${groupErr(e)}`, 'error');
    }
  }

  async function ungroup(g) {
    try {
      await saveGroups(S.groups.filter((x) => x.id !== g.id));
      toast(`Ungrouped ${g.name}: its folders show on their own again`);
    } catch (e) {
      toast(`Could not ungroup ${g.name}: ${groupErr(e)}`, 'error');
    }
  }

  // folderGroupMenu puts folder path of host in a group, a new one, or none.
  function folderGroupMenu(anchor, host, path, label) {
    openMenu(anchor, (el, close) => {
      const now = folderGroup(host, path);
      el.append(h('div', 'menu-l', `Put ${label} in a folder group`));
      for (const fg of S.groups) {
        el.append(mi({ custom: groupSwatch(fg), label: fg.name, sub: groupWhat(fg), checked: now === fg, onSelect: () => {
          close();
          if (now !== fg) putInGroup(fg, host, path);
        } }));
      }
      el.append(mi({ icon: 'plus', label: 'New folder group…', onSelect: () => {
        close();
        groupDialog(null, { host, path });
      } }));
      if (now) {
        el.append(h('div', 'menu-sep'), mi({ icon: 'x', label: `Take it out of ${now.name}`, onSelect: () => {
          close();
          putInGroup(null, host, path);
        } }));
      }
    }, { label: `Folder group of ${label}`, alignRight: true });
  }

  // tagGroupMenu edits, moves or ungroups folder group g.
  function tagGroupMenu(anchor, g) {
    openMenu(anchor, (el, close) => {
      const i = S.groups.indexOf(g);
      const run = (fn) => () => {
        close();
        fn();
      };
      el.append(
        mi({ icon: 'pencil', label: 'Edit the group…', sub: 'Name, color, folders', onSelect: run(() => groupDialog(g)) }),
        mi({ icon: 'arrow-up', label: 'Move up', disabled: i <= 0, onSelect: run(() => moveGroup(g, -1)) }),
        mi({ icon: 'arrow-down', label: 'Move down', disabled: i < 0 || i >= S.groups.length - 1, onSelect: run(() => moveGroup(g, 1)) }),
        h('div', 'menu-sep'),
        mi({ icon: 'layers', label: 'Ungroup', sub: 'Its folders show on their own again', onSelect: run(() => ungroup(g)) }));
    }, { label: 'Folder group ' + g.name, alignRight: true });
  }

  // groupNewIn starts a session in a folder of group g: right away when
  // it has one on a machine around, else from a menu of them.
  function groupNewIn(anchor, g) {
    const ids = pickerHosts().map((x) => x.id);
    const fs = (g.folders || []).filter((f) => ids.includes(hostOfMachine(f.machine)));
    if (fs.length === 1) return newIn(hostOfMachine(fs[0].machine), fs[0].path);
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'New session in'));
      if (!fs.length) el.append(h('p', 'menu-note', 'None of its folders is on a machine around.'));
      for (const f of fs) {
        el.append(mi({ icon: 'folder', label: baseName(f.path) || f.path, sub: shortPath(f.path) + ' · ' + machineLabel(f.machine), onSelect: () => {
          close(false);
          newIn(hostOfMachine(f.machine), f.path);
        } }));
      }
    }, { label: 'New session in ' + g.name, alignRight: true });
  }

  // groupCandidates are the folders a group can take: every machine's
  // roots and the folders sessions run in. Each other machine is asked
  // for its roots once (tried), then repaint runs.
  function groupCandidates(tried, repaint) {
    const out = new Map();
    const put = (host, path, name) => {
      const f = { machine: machineId(host), path };
      if (path && !out.has(folderKey(f))) out.set(folderKey(f), { ...f, name: name || baseName(path) || path, where: machineLabel(f.machine) });
    };
    for (const x of pickerHosts()) {
      const roots = x.id ? S.peerRoots.get(x.id) : S.roots;
      if (x.id && roots === undefined && !tried.has(x.id) && hostUp(hostState(x.id))) {
        tried.add(x.id);
        loadPeerRoots(x.id).then(repaint);
      }
      for (const r of roots || []) put(x.id, r.path, r.name);
    }
    for (const { a, host } of allAgents()) if (!isFinished(a)) put(host, folderOf(a));
    return [...out.values()].sort((x, y) => x.name.localeCompare(y.name, undefined, { sensitivity: 'base', numeric: true }) || x.where.localeCompare(y.where));
  }

  // groupDialog makes a folder group (g null; first, {host, path}, a
  // folder to start with) or edits g: its name, color and folders.
  function groupDialog(g, first) {
    if (!admin) return;
    let busy = false;
    const folders = g ? (g.folders || []).map((f) => ({ ...f })) : first ? [{ machine: machineId(first.host), path: first.path }] : [];
    let color = g ? g.color || '' : (GROUP_COLORS.find(([c]) => !S.groups.some((x) => x.color === c)) || GROUP_COLORS[0])[0];
    const tried = new Set();
    const name = h('input', { class: 'input', maxlength: 48, autocomplete: 'off', spellcheck: 'false', autocapitalize: 'words', placeholder: 'e.g. Klixpert', value: g ? g.name : first ? baseName(first.path) : '' });
    const colors = h('div', { class: 'gc-pick', role: 'radiogroup', 'aria-label': 'Color' },
      [['', 'No color'], ...GROUP_COLORS].map(([c, text]) => h('label', { class: 'gc-opt', 'data-gc': c || null, title: text },
        h('input', { type: 'radio', name: 'grp-color', value: c, checked: color === c, 'aria-label': text, onchange: () => {
          color = c;
        } }))));
    const list = h('ul', 'gf-list');
    const q = h('input', { class: 'input', type: 'search', placeholder: 'Find a folder to add', 'aria-label': 'Find a folder to add', autocomplete: 'off', spellcheck: 'false' });
    const found = h('ul', { class: 'gf-list gf-found', 'aria-label': 'Folders to add' });
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const say = (text, err) => {
      status.className = 'dlg-status' + (err ? ' err' : '');
      status.textContent = text;
    };
    const hits = () => {
      const words = q.value.toLowerCase().split(/\s+/).filter(Boolean);
      const have = new Set(folders.map(folderKey));
      return groupCandidates(tried, paintFound).filter((c) => !have.has(folderKey(c)) && words.every((w) => (c.name + ' ' + c.path + ' ' + c.where).toLowerCase().includes(w)));
    };
    const addFolder = (c) => {
      folders.push({ machine: c.machine, path: c.path });
      paintList();
      paintFound();
    };
    function paintList() {
      fill(list, folders.length
        ? folders.map((f, i) => h('li', 'gf-row', icon('folder'),
          h('div', 'grow', h('div', 'trunc', baseName(f.path) || f.path), h('div', 'sub trunc', shortPath(f.path) + ' · ' + machineLabel(f.machine))),
          iconBtn('x', `Take ${baseName(f.path) || f.path} out`, () => {
            folders.splice(i, 1);
            paintList();
            paintFound();
            q.focus();
          })))
        : h('li', 'gf-empty', 'No folders yet: add them below.'));
    }
    function paintFound() {
      if (!found.isConnected && found.childElementCount) return;
      const all = hits();
      const shown = all.slice(0, q.value.trim() ? 8 : 5);
      fill(found, shown.map((c) => {
        const other = folderGroup(hostOfMachine(c.machine), c.path);
        const from = other && (!g || other.id !== g.id) ? ` · moves from ${other.name}` : '';
        return h('li', null, h('button', { type: 'button', class: 'gf-row gf-add', onclick: () => addFolder(c) }, icon('plus'),
          h('div', 'grow', h('div', 'trunc', c.name), h('div', 'sub trunc', shortPath(c.path) + ' · ' + c.where + from))));
      }),
      all.length > shown.length ? h('li', 'gf-empty', `${all.length - shown.length} more: type to narrow them down`) : null,
      !all.length ? h('li', 'gf-empty', q.value.trim() ? 'No folder matches.' : 'No other folders known.') : null);
    }
    q.addEventListener('input', paintFound);
    q.addEventListener('keydown', (ev) => {
      if (ev.key !== 'Enter' || ev.isComposing) return;
      ev.preventDefault();
      const c = hits()[0];
      if (c && q.value.trim()) {
        addFolder(c);
        q.value = '';
        paintFound();
      }
    });
    const submit = h('button', { type: 'submit', class: 'btn primary', form: 'grp-form' }, g ? 'Save' : 'Make the group');
    const form = h('form', { class: 'grp-form', id: 'grp-form', novalidate: true },
      h('label', 'field', h('span', 'field-l', 'Name'), name),
      h('div', 'field', h('span', 'field-l', 'Color'), colors),
      h('div', 'field', h('span', 'field-l', 'Folders'),
        h('span', 'field-hint', 'Sessions in these folders, and in the folders inside them, show together in the sidebar. A folder is in one group at most.'),
        list, q, found),
      status);
    form.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      if (busy) return;
      const n = name.value.trim();
      if (!n) {
        say('The group needs a name.', true);
        name.focus();
        return;
      }
      busy = true;
      submit.disabled = true;
      say('Saving…');
      const mine = { id: g ? g.id : '', name: n, color, folders };
      // A folder is in one group: this one takes its folders from the others.
      const taken = new Set(folders.map(folderKey));
      const list2 = S.groups.map((x) => (g && x.id === g.id ? mine : { ...x, folders: (x.folders || []).filter((f) => !taken.has(folderKey(f))) }));
      if (!list2.includes(mine)) list2.push(mine);
      try {
        await saveGroups(list2);
      } catch (e) {
        busy = false;
        submit.disabled = false;
        say(`Could not save: ${groupErr(e)}`, true);
        return;
      }
      busy = false;
      closeDialog();
      toast(g ? `Saved ${n}` : `Made the folder group ${n}`);
    });
    paintList();
    paintFound();
    openDialog({
      id: 'grp-form', title: g ? 'Edit ' + g.name : 'New folder group',
      sub: g ? '' : 'Its sessions show together in the sidebar, above the other folders, in its color.',
      body: form,
      foot: [
        g ? h('button', { type: 'button', class: 'btn left', onclick: () => {
          closeDialog();
          ungroup(g);
        } }, icon('layers'), 'Ungroup') : null,
        h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), submit],
      focus: touch() ? null : name,
      canClose: () => !busy,
    });
  }

  const HISTORY_MAX = 100;
  const HISTORY_FOUND = 40; // and of those a search finds

  // QF are the quick filter's choices above the sessions, in their order:
  // what each is called and the sessions it takes in.
  const inStates = (...keys) => (x) => keys.includes(stateKey(x.a));
  const QF = [
    { k: 'attn', label: 'Attention', title: 'Attention needed: asks you something, has an answer you have not read, or is stuck', none: 'No session needs your attention.',
      is: (x) => !!attention(x) || agentKey(x.host, x.a.id) === attnKeep },
    { k: 'coord', label: 'Coordinators', title: 'Made tasks on the board that other agents do', none: 'No session coordinates others.', is: (x) => !!coordinates(x) },
    { k: 'working', label: 'Working', none: 'No session is working.', is: inStates('working', 'starting', 'running') },
    { k: 'limit', label: 'Usage limit', none: 'No session waits out a usage limit.', is: inStates('limit') },
    { k: 'ready', label: 'Ready', none: 'No session is ready.', is: inStates('idle', 'unspecified') },
  ];

  // renderQuickFilter fills the bar above the sessions once more than one
  // runs: All, Attention, those that coordinate others and each state a
  // session is in, with how many are, and the machine chip once the fleet has more than one machine.
  // found are the running sessions the search lets through, without the
  // snoozed ones; total counts all that run.
  function renderQuickFilter(found, total) {
    const bar = $('side-qf');
    if (!bar) return;
    if (total < 2) {
      U.qf = 'all';
      U.qh = null;
      bar.hidden = true;
      return;
    }
    const box = $('side-qf-states');
    const had = document.activeElement && box.contains(document.activeElement) ? document.activeElement.dataset.k : '';
    const pick = (k) => {
      U.qf = U.qf === k ? 'all' : k;
      renderSideList();
      box.querySelector(`[data-k="${k}"]`)?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
      $('side-list').scrollTop = 0;
    };
    const chip = (k, text, n, title) => h('button', { type: 'button', class: 'qf-chip' + (k !== 'all' ? ' qf-' + k : '') + (n ? '' : ' none'), 'data-k': k, title, 'aria-pressed': String(U.qf === k), onclick: () => pick(k) },
      text, h('span', 'qf-n', String(n)));
    const here = found.filter(onHost);
    const chips = [chip('all', 'All', here.length)];
    for (const f of QF) {
      const n = here.filter(f.is).length;
      if (n || U.qf === f.k || f.k === 'attn') chips.push(chip(f.k, f.label, n, f.title));
    }
    bar.hidden = false;
    fill(box, chips);
    if (had) box.querySelector(`[data-k="${had}"]`)?.focus();

    const hb = qfHostBtn();
    hb.hidden = qfHosts(found).length < 2 && U.qh === null;
    hb.setAttribute('aria-pressed', String(U.qh !== null));
    hb.querySelector('.qf-host-name').textContent = U.qh === null ? '' : hostName(U.qh).replace(/\.local\.?$/i, '');
    hb.title = U.qh === null ? 'Show the sessions of one machine' : `Only the sessions on ${hostName(U.qh)}`;
    hb.setAttribute('aria-label', U.qh === null ? 'Machine: all machines' : `Machine: ${hostName(U.qh)}`);
  }

  const onHost = (x) => U.qh === null || x.host === U.qh;
  const inState = (x) => {
    if (isSnoozed(x.a)) return false;
    const f = QF.find((q) => q.k === U.qf);
    return !f || f.is(x);
  };

  // qfHosts are the machines the machine filter offers: the fleet's
  // machines, and any other one a session is on.
  function qfHosts(found) {
    const ids = pickerHosts().map((x) => x.id);
    for (const x of found) if (!ids.includes(x.host)) ids.push(x.host);
    return ids;
  }

  // qfHostBtn is the machine chip of the quick filter. It is made once and
  // stays, so its menu keeps its anchor while the list redraws.
  let qfHostEl = null;
  function qfHostBtn() {
    if (qfHostEl) return qfHostEl;
    qfHostEl = h('button', { type: 'button', class: 'qf-chip qf-host', hidden: true, 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-pressed': 'false', onclick: (ev) => hostFilterMenu(ev.currentTarget) },
      icon('server', 'i-sm'), h('span', 'qf-host-name trunc'), icon('chevron-down', 'i-sm'));
    return qfHostEl;
  }

  function hostFilterMenu(anchor) {
    openMenu(anchor, (el, close) => {
      const words = U.q.toLowerCase().split(/\s+/).filter(Boolean);
      const found = allAgents().filter((x) => !isFinished(x.a) && matches(x, words) && inState(x));
      const n = (id) => found.filter((x) => id === null || x.host === id).length;
      const set = (id) => () => {
        U.qh = id;
        close();
        renderSideList();
        $('side-list').scrollTop = 0;
      };
      el.append(h('div', 'menu-l', 'Show the sessions on'),
        mi({ icon: 'server', label: 'All machines', right: String(n(null)), checked: U.qh === null, onSelect: set(null) }));
      for (const id of qfHosts(found)) {
        el.append(mi({ icon: 'server', label: hostName(id).replace(/\.local\.?$/i, ''), sub: id ? '' : 'this machine', right: String(n(id)), checked: U.qh === id, onSelect: set(id) }));
      }
    }, { label: 'Filter by machine' });
  }

  function renderSideList() {
    const box = $('side-list');
    if (!box) return;
    if (swipe.drag) {
      swipe.stale = true;
      return;
    }
    const top = box.scrollTop;
    const words = U.q.toLowerCase().split(/\s+/).filter(Boolean);
    const all = allAgents();
    const every = all.filter((x) => matches(x, words));
    const running = every.filter((x) => !isFinished(x.a));
    const found = running.filter((x) => !isSnoozed(x.a));
    renderQuickFilter(found, all.filter((x) => !isFinished(x.a)).length);
    nextWake = Math.min(...all.map(({ a }) => (!isFinished(a) && isSnoozed(a) ? a.snoozedUntilMs : Infinity)));
    const qf = QF.find((f) => f.k === U.qf);
    const live = found.filter((x) => onHost(x) && inState(x));
    const asleep = qf ? [] : running.filter((x) => isSnoozed(x.a) && onHost(x)).sort((x, y) => x.a.snoozedUntilMs - y.a.snoozedUntilMs);
    const done = qf ? [] : every.filter((x) => isFinished(x.a) && onHost(x)).sort((x, y) => (y.a.updatedAtMs || 0) - (x.a.updatedAtMs || 0));
    const kids = [];

    const waiting = live.filter((x) => x.a.state === 'needs_input');
    if (waiting.length && !words.length && !qf && U.qh === null) {
      // The sidebar's link to the permissions is folded away, and phones
      // have none: the card leads there. The sidebar is narrow, so the
      // heading is shorter beside the link.
      const asks = waiting.reduce((n, x) => n + (x.a.permissions || []).length, 0);
      kids.push(h('section', { class: 'attn', 'aria-label': 'Sessions that need you' },
        h('div', 'attn-h', icon('alert'), h('span', 'grow', waiting.length === 1 ? 'Needs you' : asks ? [`${waiting.length} `, h('span', 'on-phone', 'sessions '), 'need you'] : `${waiting.length} sessions need you`),
          asks ? h('a', { class: 'attn-link', href: '#/permissions', 'aria-label': `Permissions, ${plural(asks, 'request')} waiting` }, icon('shield'), 'Permissions', h('span', 'attn-n', String(asks)), icon('chevron-right', 'on-phone')) : null),
        waiting.map(({ a, host }) => h('a', { class: 'attn-item', href: chatHash(host, a.id) },
          avatar(a, host),
          h('div', 'row-main', h('div', 'row-name', label(a)), h('div', 'attn-q', a.stateDetail || 'Waiting for you in its terminal')),
          h('span', 'attn-go', 'Answer')))));
    }

    if (!S.snapshotDone && !S.agents.size) kids.push(h('p', 'side-empty', 'Loading…'));
    else if (!live.length && !done.length && !asleep.length) {
      kids.push(h('p', 'side-empty', words.length ? `No session${qf ? ' under ' + qf.label : ''}${U.qh !== null ? ' on ' + hostName(U.qh) : ''} matches “${U.q}”.` : qf ? qf.none.replace(/\.$/, U.qh !== null ? ` on ${hostName(U.qh)}.` : '.') : U.qh !== null ? `No session runs on ${hostName(U.qh)}.` : admin ? 'No sessions yet. Start one with New session.' : 'No sessions yet.'));
    }

    const byFolder = U.groupBy === 'folder';
    // A header's toggle folds the group of key; a search shows them all open.
    const isOpen = (key) => !U.collapsed.has(key) || !!words.length;
    const toggleOf = (key, items, ...label) => h('button', { type: 'button', class: 'grp-toggle', 'aria-expanded': String(isOpen(key)), onclick: () => {
      if (isOpen(key)) U.collapsed.add(key);
      else U.collapsed.delete(key);
      save('fleet.collapsed', [...U.collapsed]);
      renderSideList();
      // Folded while its header stuck to the top, the group is above what
      // shows now: back to it.
      box.querySelector(`[data-grp="${CSS.escape(key)}"]`)?.scrollIntoView({ block: 'nearest' });
    } }, icon('chevron-down'), label, items.length > 1 ? h('span', 'grp-count', String(items.length)) : null);
    const menu = (label, fn) => h('button', { type: 'button', class: 'icon-btn grp-more', 'aria-label': label, title: label, 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => fn(ev.currentTarget) }, icon('more'));
    // folderActs start a session in folder path of host and put it in a folder group.
    const folderActs = (host, path, name) => (admin && path ? h('span', 'grp-acts',
      h('button', { type: 'button', class: 'icon-btn grp-add', 'aria-label': `New session in ${name}`, title: `New session in ${shortPath(path)}`, onclick: () => newIn(host, path) }, icon('plus')),
      menu(`Put ${name} in a folder group`, (el) => folderGroupMenu(el, host, path, name))) : null);
    // Pinned sessions stand above the groups and not in them, the last
    // pinned first.
    const pinned = live.filter((x) => onTop(x.a)).sort((x, y) => y.a.pinnedAtMs - x.a.pinnedAtMs || x.a.id.localeCompare(y.a.id));
    if (pinned.length) {
      kids.push(h('section', { class: 'grp pinned', 'data-grp': 'pinned', 'aria-label': 'Pinned' },
        h('div', 'grp-h', toggleOf('pinned', pinned, icon('pin'), 'Pinned')),
        isOpen('pinned') ? h('ul', 'rows', pinned.map((x) => sessionRow(x, true))) : null));
    }
    for (const g of groupsOf(live.filter((x) => !onTop(x.a)))) {
      if (!g.items.length && pinned.length) continue; // all of them are pinned
      const open = isOpen(g.key);
      const toggle = toggleOf(g.key, g.items, g.fg ? groupSwatch(g.fg) : null, h('span', 'trunc', g.label));
      toggle.title = g.fg ? groupWhat(g.fg, true) : g.folder ? shortPath(g.folder) : '';
      const where = g.host && byFolder ? h('span', 'grp-where', hostName(g.host)) : null;
      let acts = null;
      if (admin && g.fg) {
        acts = h('span', 'grp-acts',
          h('button', { type: 'button', class: 'icon-btn grp-add', 'aria-label': `New session in ${g.label}`, title: `New session in ${g.label}`, onclick: (ev) => groupNewIn(ev.currentTarget, g.fg) }, icon('plus')),
          menu(`Edit, move or ungroup ${g.label}`, (el) => tagGroupMenu(el, g.fg)));
      } else if (g.folder) acts = folderActs(g.host, g.folder, g.label);
      // A folder group's sessions show by folder, each under a header of
      // its own: the folder icon, its name, and its machine if not this one.
      let body = null;
      if (open && g.subs) {
        body = h('div', 'grp-body', g.subs.map((s) => {
          const t = toggleOf(s.key, s.items, icon('folder', 'grp-fi'), h('span', 'trunc', s.label));
          t.title = s.folder ? shortPath(s.folder) : '';
          return h('section', { class: 'grp-fold', 'data-grp': s.key, 'aria-label': 'Folder ' + s.label },
            h('div', 'grp-h', t, s.host ? h('span', 'grp-where', hostName(s.host)) : null, folderActs(s.host, s.folder, s.label)),
            isOpen(s.key) ? h('ul', 'rows', s.items.map((x) => sessionRow(x, false))) : null);
        }));
      } else if (open) body = h('ul', 'rows', g.items.map((x) => sessionRow(x, !byFolder)));
      kids.push(h('section', { class: 'grp' + (g.fg ? ' tagged' : ''), 'data-grp': g.key, 'data-gc': g.fg ? g.fg.color || null : null, 'aria-label': g.fg ? 'Folder group ' + g.label : g.label },
        h('div', 'grp-h', toggle, where, acts), body));
    }

    if (asleep.length) {
      const open = U.snoozedOpen || !!words.length;
      const toggle = h('button', { type: 'button', class: 'grp-toggle', 'aria-expanded': String(open), onclick: () => {
        U.snoozedOpen = !U.snoozedOpen;
        save('fleet.snoozedOpen', U.snoozedOpen);
        renderSideList();
      } }, icon('chevron-down'), 'Snoozed', h('span', 'grp-count', String(asleep.length)));
      kids.push(h('section', { class: 'grp snoozed', 'aria-label': 'Snoozed' },
        h('div', 'grp-h', toggle, h('span', { class: 'grp-where', title: 'When the next one is back' }, clock(asleep[0].a.snoozedUntilMs))),
        open ? h('ul', 'rows', asleep.map((x) => sessionRow(x, true))) : null));
    }

    if (done.length) {
      const open = U.archivedOpen || !!words.length;
      const max = words.length ? HISTORY_FOUND : HISTORY_MAX;
      const toggle = h('button', { type: 'button', class: 'grp-toggle', 'aria-expanded': String(open), onclick: () => {
        U.archivedOpen = !U.archivedOpen;
        renderSideList();
      } }, icon('chevron-down'), 'Archived', h('span', 'grp-count', String(done.length)));
      kids.push(h('section', { class: 'grp archived', 'aria-label': 'Archived' }, h('div', 'grp-h', toggle),
        open ? [h('ul', 'rows', done.slice(0, max).map((x) => sessionRow(x, true))),
          done.length > max ? h('p', 'more-row', `${done.length - max} older ones: ${words.length ? 'type on to narrow them down' : 'search finds them'}`) : null] : null));
    }

    fill(box, kids);
    if (ROWS.size > 500) for (const [k, r] of ROWS) if (!r.li.isConnected) ROWS.delete(k);
    if (top) box.scrollTop = top; // (setting it lays the list out at once)
    $('new-btn')?.setAttribute('aria-current', U.view === 'new' || (U.view === 'home' && !small()) ? 'page' : 'false');
  }

  // avatar is a session's logo, its state a badge on it; an idle session
  // whose workflow runs in the background spins as the run does.
  function avatar(a, host) {
    let k = stateKey(a);
    if (!['working', 'starting', 'needs_input', 'failed', 'limit'].includes(k)) {
      const runs = (admin && S.workflows.get(agentKey(host, a.id))) || [];
      k = !isFinished(a) && runs.some((r) => r.status === 'running') ? 'wf' : '';
    }
    const badge = k ? h('span', 'badge ' + k) : null;
    return h('span', { class: 'av', 'aria-hidden': 'true' }, logo(a.adapter), badge);
  }

  // hostPill names the machine a session runs on. It is on every row
  // once the fleet has more than one machine, this one's rows too, and
  // left out when the sessions are grouped by machine: the group says it
  // (apart: the row stands outside its group).
  function hostPill(host, apart) {
    if ((U.groupBy === 'machine' && !apart) || (!host && pickerHosts().length < 2)) return null;
    const name = hostName(host);
    return h('span', { class: 'host-pill', title: `On ${name}` }, icon('server'), h('span', null, name.replace(/\.local\.?$/i, '')));
  }

  // worktreeOf tells whether session a works in a git worktree and not in
  // the repository's main checkout: one fleet made for it (own), or one it
  // was started in. dir is the worktree ('' once it is removed), main the
  // checkout it belongs to ('' if unknown: an ended session, or a daemon
  // that does not tell). null in a main checkout, a clone or no repository.
  function worktreeOf(a) {
    const own = a.isolation === 'worktree';
    const main = (a.git && a.git.mainDir) || '';
    if (own) return { own, dir: a.worktree || '', main };
    return main ? { own, dir: a.git.dir, main } : null;
  }

  // worktreeTitle says it in a sentence.
  function worktreeTitle(a, wt) {
    const of = wt.main ? ` of ${shortPath(wt.main)}` : '';
    if (!wt.dir) return `Worked in its own git worktree${of}, removed since`;
    return `Works in ${wt.own ? 'its own' : 'a'} git worktree${of}: ` + shortPath(wt.dir);
  }

  // wtMark marks the row of a session that works in a worktree: before its
  // branch where the row names it, else after the machine.
  function wtMark(a) {
    const wt = worktreeOf(a);
    if (!wt) return null;
    const title = worktreeTitle(a, wt);
    return h('span', { class: 'wt-mark', title, role: 'img', 'aria-label': wt.dir ? 'In a git worktree' : 'Worked in a git worktree' }, icon('worktree'));
  }

  // placeMark names the folder of a session that stands under no header that
  // does (pinned, or the list is not grouped by folder): a folder in the
  // color of its folder group, and its name unless the session's own says
  // it ("claude-fleet-22" is in fleet).
  function placeMark(a, fg) {
    const name = baseName(folderOf(a));
    const plain = (s) => s.toLowerCase().replace(/[^a-z0-9]+/g, '-');
    const said = !name || (a.title && plain(a.name || '').includes(plain(name)));
    if (said && !fg) return null;
    return h('span', { class: 'row-place', 'data-gc': (fg && fg.color) || null, title: shortPath(folderOf(a)) + (fg ? `, in the folder group ${fg.name}` : '') },
      icon('folder'), said ? null : h('span', null, name));
  }

  // subLine is a row's second line: the machine, then what session a of
  // host is called on it, or what it waits for or ended with. That it works
  // is not said: its icon spins. tags: with its folder.
  function subLine(a, host, tags) {
    const k = stateKey(a);
    const mark = wtMark(a);
    const zz = !isFinished(a) && isSnoozed(a) ? h('span', { class: 't-snooze', title: `Snoozed until ${clock(a.snoozedUntilMs)}` }, icon('snooze'), clock(a.snoozedUntilMs)) : null;
    const out = [zz, hostPill(host, onTop(a)), mark];
    // say puts a state in words, then what it is about as far as there is room.
    const say = (cls, what, about) => out.push(h('span', { class: 'row-id', title: what + (about ? ': ' + about : '') },
      h('span', 'id-end ' + cls, what), about ? h('span', 'id-more', ' · ' + about) : null));
    const runs = (admin && S.workflows.get(agentKey(host, a.id))) || [];
    const run = runs[runs.length - 1];
    if (k === 'needs_input') say('t-needs_input', 'Needs input', a.stateDetail);
    else if (k === 'working' && a.stateDetail) out.push(h('span', { class: 't-working', title: a.stateDetail }, a.stateDetail.replace(/ the conversation$/, '')));
    else if (k === 'starting') out.push(h('span', 't-starting', 'Starting…'));
    else if (k === 'limit') say('t-limit', 'Usage limit', limitNext(a.usageLimit));
    else if (k === 'failed') say('t-failed', 'Failed', a.exitCode != null ? `exit ${a.exitCode}` : a.stateDetail);
    else if (run && k !== 'working') {
      const n = run.bars.length;
      const fin = run.counts.done + run.counts.failed + run.counts.stopped;
      const title = `${run.name}: ${run.phase ? run.phase + ', ' : ''}${fin} of ${n} done`;
      out.push(h('span', { class: 't-wf', title }, run.name), miniBar(run.bars));
    } else {
      // The branch fleet made for the session is named like it: the mark is enough.
      const branch = !a.branch || a.branch === 'fleet/' + a.name ? '' : mark ? [mark, ' ' + a.branch] : '⎇ ' + a.branch;
      if (branch && mark) out.pop(); // the mark stands for the branch sign
      // The logo says "claude", so a name shows without it, and a long one
      // is cut before its number, which tells it from its siblings.
      const called = a.title ? a.name : a.id;
      const [, name, nr] = /^(.*?)(-\d+)?$/.exec(called.startsWith(a.adapter + '-') ? called.slice(a.adapter.length + 1) : called);
      out.push(h('span', { class: 'row-id', title: `${a.name} (${a.id})` },
        k === 'exited' && a.exitCode ? h('span', 'id-end', `Exit ${a.exitCode} · `) : null, // that it ended, Archived says
        h('span', 'id-name', h('span', null, name), nr || null),
        branch ? h('span', 'id-more', ' · ', branch) : null));
    }
    if (!isFinished(a) && a.queue && a.queue.length) {
      const say = `${plural(a.queue.length, 'message')} queued${a.queuePaused ? ', paused' : ''}`;
      out.push(h('span', { class: 't-queue' + (a.queuePaused ? ' paused' : ''), title: say, role: 'img', 'aria-label': say }, icon('queue'), a.queue.length + (a.queuePaused ? ' paused' : '')));
    }
    if (tags) out.push(placeMark(a, groupOf(host, a)));
    return out;
  }

  function miniBar(bars) {
    return h('span', { class: 'mini-bar', 'aria-hidden': 'true' }, bars.slice(0, 12).map((s) => h('span', s === 'running' || s === 'failed' ? s : 'done')));
  }

  // taskChip names the tracker ticket an agent works (the row is a link
  // already, so it is no link itself).
  function taskChip(t) {
    return h('span', { class: 'chip mono', title: taskTitle(t) }, icon('ticket'), taskLabel(t));
  }

  // taskLabel is the first ticket's key, and how many more the agent works.
  const taskLabel = (t) => t.key + ((t.keys || []).length > 1 ? ` +${t.keys.length - 1}` : '');
  const taskTitle = (t) => ((t.keys || []).length > 1 ? t.keys.join(', ') + '\n' : '') + (t.title ? `${t.key}: ${t.title}` : t.key);

  function rowChips(a) {
    const prs = a.pullRequests || [];
    const open = prs.filter(prOpen);
    const shown = (open.length ? open : prs.slice(-1)).slice(-2);
    const chips = [a.task ? taskChip(a.task) : null, ...shown.map(prChip)].filter(Boolean);
    return chips.length ? h('div', 'row-chips', chips) : null;
  }

  // sessionRow is the row of session x; tags: with its folder (where no
  // header names it). The list is drawn anew on every change of any session
  // and every key of a search, but a row only when something it shows
  // changed: ROWS keeps them.
  const ROWS = new Map(); // agent key -> {li, sig}

  function sessionRow(x, tags) {
    const key = agentKey(x.host, x.a.id);
    const sig = [x.a, tags, U.view === 'chat' && U.key === key, splitShows(key), isUnread(x.host, x.a), isSnoozed(x.a), S.workflows.get(key), coordSig(x),
      U.groupBy, S.server, S.peers, S.labels, S.groups, admin, new Date().getDate()];
    const had = ROWS.get(key);
    const open = !!had && !!swipe.open && swipe.open.parentElement === had.li;
    if (had && sig.every((v, i) => v === had.sig[i]) && (open || !had.li.classList.contains('swiping'))) {
      const t = had.li.querySelector('.row-time');
      t.textContent = rel(Number(t.dataset.ts));
      return had.li;
    }
    const li = drawRow(x, tags);
    if (open) keepOpen(had.li, li);
    ROWS.set(key, { li, sig });
    return li;
  }

  function drawRow({ a, host }, tags) {
    const key = agentKey(host, a.id);
    const cur = U.view === 'chat' && U.key === key;
    const beside = splitShows(key);
    const done = isFinished(a);
    const unread = isUnread(host, a);
    const k = stateKey(a);
    const coord = coordinates({ a, host });
    const row = h('a', {
      class: 'row' + (unread ? ' unread' : '') + (done ? ' done' : '') + (beside ? ' beside' : '') + (coord ? ' coord' : ''),
      href: keyHash(key),
      'aria-current': cur ? 'page' : null,
      'data-key': key,
    },
    h('div', 'row-main',
      h('div', 'row-top', coord ? coordMark(coord) : null, h('span', { class: 'row-name', title: label(a) }, label(a)), beside ? icon('split', 'i-sm row-beside') : null,
        unread ? h('span', 'unread-dot') : null, relTime(a.updatedAtMs, 'row-time')),
      h('div', 'row-sub', subLine(a, host, tags),
        h('span', 'row-end', a.model ? h('span', { class: 'row-model', title: `Model: ${a.model}` }, modelName(a.model)) : null, avatar(a, host))),
      a.note ? h('div', 'row-note', icon('note'), h('span', null, a.note)) : null,
      rowChips(a),
      h('span', 'sr-only', [k === 'working' ? 'working' : '', unread ? 'new reply' : '', beside ? 'open in the split view' : ''].filter(Boolean).join(', '))));
    const li = h('li', 'row-wrap', row);
    if (admin) {
      const act = endAction(a);
      const swipeAct = (cls, ic, text, fn) => {
        const b = h('button', { type: 'button', class: 'swipe-act ' + cls, tabindex: '-1', 'aria-hidden': 'true', onclick: () => {
          closeSwipe(swipe.open);
          swipe.open = null;
          fn(b);
        } }, h('span', 'swipe-in', icon(ic), text));
        return b;
      };
      li.prepend(swipeAct(done ? 'delete' : 'archive', done ? 'trash' : 'archive', act.label, () => confirmEnd(host, a)));
      if (!done) {
        li.prepend(isSnoozed(a) ? swipeAct('start', 'bell', 'Wake', () => snooze(host, a, 0))
          : swipeAct('start', 'snooze', 'Snooze', (b) => snoozeMenu(b, host, a)));
      }
      li.append(h('div', 'row-acts',
        done ? null : iconBtn(a.pinnedAtMs ? 'pin-off' : 'pin', a.pinnedAtMs ? 'Unpin' : 'Pin to top', () => setPinned(host, a, !a.pinnedAtMs)),
        iconBtn('note', a.note ? 'Edit the note' : 'Add a note', (ev) => noteEditor(ev.currentTarget, host, a)),
        done ? null : iconBtn('snooze', isSnoozed(a) ? `Snoozed until ${clock(a.snoozedUntilMs)}` : 'Snooze', (ev) => snoozeMenu(ev.currentTarget, host, a), { attrs: { 'aria-haspopup': 'menu', 'aria-expanded': 'false' } }),
        iconBtn(done ? 'trash' : 'archive', `${act.label} ${label(a)}`, () => confirmEnd(host, a))));
    }
    return li;
  }

  // The sidebar's foot lists the machines, one a line, FOOT_MAX at most
  // (past that the last line counts the rest), and under them links
  // Permissions and Tokens. It starts folded: the sessions need the room.
  const FOOT_MAX = 4;
  const FOOT_STATE = { checking: 'checking…', not_joined: 'not joined', unreachable: 'unreachable', nodash: 'no dashboard' };

  // footMachine is one machine's line: its dot, its name (without
  // ".local"), and how busy it is, or why it cannot be reached.
  function footMachine(m) {
    const up = hostUp(m.state);
    const s = up && admin ? S.host.get(m.id === '' ? (S.server && S.server.id) : m.id) : null;
    const say = [`${m.name}: ${MACHINE_STATE[m.state][1]}`];
    let end = null;
    if (s && s.cpus) {
      const busy = (100 * s.load[0]) / s.cpus;
      const level = busy >= 150 ? 'full' : busy >= 100 ? 'warn' : '';
      const bar = h('span', 'meter-fill ' + level);
      bar.style.width = Math.max(4, Math.min(100, busy)) + '%';
      end = h('span', 'meter-bar', bar);
      say.push(`load ${s.load[0].toFixed(2)} on ${s.cpus} CPUs (${Math.round(busy)}% busy)`);
      if (s.memoryTotal) say.push(`memory ${Math.round((100 * (s.memoryTotal - s.memoryAvailable)) / s.memoryTotal)}% used`);
    } else if (!up) {
      end = h('span', 'fm-state', FOOT_STATE[m.state]);
    }
    return h('span', { class: 'fm' + (up ? '' : ' off'), title: say.join(' · ') },
      h('span', MACHINE_STATE[m.state][0]), h('span', 'fm-name', m.name.replace(/\.local\.?$/i, '')),
      starred(m.id) ? icon('star', 'fm-star fill') : null, end);
  }

  function renderSideFoot() {
    if (PANE) return;
    const ms = machines();
    const up = ms.filter((m) => hostUp(m.state)).length;
    const text = `Devices: ${up} of ${ms.length} machine${ms.length === 1 ? '' : 's'} online`;
    const foot = $('side-foot');
    if (foot) {
      const shown = ms.length > FOOT_MAX ? ms.slice(0, FOOT_MAX - 1) : ms;
      const open = U.footOpen;
      const foldTitle = () => (U.footOpen ? 'Fold away' : 'Show the machines, Permissions and Tokens');
      // Folding changes classes in place, so the list slides; a render
      // after it draws the same state.
      const toggle = h('button', { type: 'button', class: 'grp-toggle foot-toggle', 'aria-expanded': String(open), 'aria-controls': 'foot-body', onclick: () => {
        U.footOpen = !U.footOpen;
        save('fleet.footOpen', U.footOpen);
        foot.classList.toggle('shut', !U.footOpen);
        toggle.setAttribute('aria-expanded', String(U.footOpen));
        body.inert = !U.footOpen;
        toggle.title = foldTitle();
      } }, icon('chevron-down'), 'Machines', h('span', 'grp-count', `${up}/${ms.length}`),
      h('span', { class: 'fm-dots foot-dots', 'aria-hidden': 'true' }, ms.slice(0, 8).map((m) => h('span', MACHINE_STATE[m.state][0]))));
      toggle.title = foldTitle();
      const body = h('div', { class: 'foot-body', id: 'foot-body' }, h('div', 'foot-clip',
        h('a', { class: 'foot-machines', href: '#/devices', 'aria-current': U.view === 'devices' ? 'page' : null, 'aria-label': text, title: 'Devices' },
          shown.map(footMachine),
          shown.length < ms.length ? h('span', 'fm fm-more', h('span', 'fm-name', `${ms.length - shown.length} more`),
            h('span', 'fm-dots', ms.slice(shown.length, shown.length + 8).map((m) => h('span', MACHINE_STATE[m.state][0])))) : null),
        h('div', 'foot-links',
          h('a', { id: 'perm-nav', class: 'nav-link', href: '#/permissions' }, icon('shield'), h('span', 'grow', 'Permissions'), h('span', { class: 'nav-n', 'aria-hidden': 'true' })),
          h('a', { class: 'nav-link', href: '#/tokens', title: 'Tokens', 'aria-current': U.view === 'tokens' ? 'page' : null }, icon('chart'), h('span', 'grow', 'Tokens')))));
      body.inert = !open;
      foot.classList.toggle('shut', !open);
      fill(foot,
        h('div', 'foot-h',
          h('div', 'foot-title', toggle),
          h('a', { class: 'icon-btn', href: '#/teams', 'aria-label': 'Teams', title: 'Teams', 'aria-current': U.view === 'teams' ? 'page' : null }, icon('users')),
          iconBtn('settings', 'Settings', openSettings)),
        body);
      renderPermNav();
    }
    const dots = $('side-dots');
    if (dots) {
      fill(dots, h('a', { class: 'devdots', href: '#/devices', 'aria-label': text },
        ms.slice(0, 5).map((m) => h('span', MACHINE_STATE[m.state][0])), h('span', 'n', `${up}/${ms.length}`)));
    }
  }

  // newIn starts a new session in folder of machine host.
  function newIn(host, folder) {
    if (PANE) return PANE.newIn(host, folder);
    launchFor(host, folder);
    go('#/new');
  }

  // ------------------------------------------------------------ row swipes
  //
  // On phones and tablets a session row swiped to the left uncovers its end action
  // (Archive, or Delete for a finished one), swiped to the right Snooze (Wake
  // for a snoozed one, nothing for a finished one), done by a tap. Swiped on
  // past FULL of its width, letting go does it right away: Archive and Delete
  // ask first, Snooze asks for how long. A quick flick opens or closes it
  // whatever the distance. A swipe keeps to the side it began on. One row is
  // open at a time; a tap elsewhere or a scroll closes it. The list is not
  // rendered again while a finger drags a row.

  const SWIPE_W = 84;
  const FULL = 0.55;
  const swipe = { open: null, drag: false, stale: false };

  // swipeSide is the side row's action is on: 1 for the left one, uncovered
  // to the right (.to-right), -1 for the right one.
  const swipeSide = (row) => (row.parentElement?.classList.contains('to-right') ? 1 : -1);

  // setSwipe moves row d px off its action, the action's label along with it.
  function setSwipe(row, d, full) {
    row.style.translate = d ? swipeSide(row) * d + 'px 0' : '';
    const wrap = row.parentElement;
    wrap?.style.setProperty('--reveal', Math.max(0, d) + 'px');
    wrap?.classList.toggle('full', !!full);
  }

  // swipedAct is the action a row (its .row-wrap) uncovers on its side.
  const swipedAct = (wrap) => wrap.querySelector(wrap.classList.contains('to-right') ? '.swipe-act.start' : '.swipe-act:not(.start)');

  // keepOpen opens the row in li, drawn anew, as the one in old was, unless
  // its action is another now (its session ended, or woke up).
  function keepOpen(old, li) {
    swipe.open = null;
    li.classList.toggle('to-right', old.classList.contains('to-right'));
    if (swipedAct(li)?.textContent !== swipedAct(old)?.textContent) return;
    li.classList.add('swiping');
    swipe.open = li.querySelector('.row');
    setSwipe(swipe.open, SWIPE_W);
  }

  function closeSwipe(row) {
    if (!row) return;
    setSwipe(row, 0);
    setTimeout(() => {
      if (!row.style.translate) row.parentElement?.classList.remove('swiping');
    }, 340);
  }

  // A link to a session pressed, or pointed at for a moment, fetches its
  // conversation (warmFeed): it shows at once when it opens.
  function wireWarm() {
    const keyOf = (ev) => {
      const a = ev.target.closest && ev.target.closest('a[href^="#/s/"]');
      if (!a) return '';
      try {
        return decodeURIComponent(a.getAttribute('href').slice(4));
      } catch {
        return '';
      }
    };
    let timer = 0;
    document.addEventListener('pointerdown', (ev) => {
      const key = keyOf(ev);
      if (key) warmFeed(key);
    }, { passive: true });
    document.addEventListener('pointerover', (ev) => {
      clearTimeout(timer);
      const key = ev.pointerType === 'mouse' && keyOf(ev);
      if (key) timer = setTimeout(() => warmFeed(key), 120);
    }, { passive: true });
  }

  function wireSwipe() {
    const box = $('side-list');
    let g = null; // {row, id, x0, y0, side, base, d, on, w, full, t, v}; d, base: px off the action
    box.addEventListener('touchstart', (ev) => {
      if (g && g.on) return; // a second finger: the first one leads
      g = null;
      const row = ev.target.closest('.row');
      if (!admin || !touch() || !row || ev.touches.length !== 1) return;
      if (swipe.open && swipe.open !== row) {
        closeSwipe(swipe.open);
        swipe.open = null;
      }
      const t = ev.touches[0];
      const base = swipe.open === row ? SWIPE_W : 0;
      g = { row, id: t.identifier, x0: t.clientX, y0: t.clientY, side: swipeSide(row), base, d: base, on: false, w: row.offsetWidth, full: false, t: ev.timeStamp, v: 0 };
    }, { passive: true });
    box.addEventListener('touchmove', (ev) => {
      const t = g && [...ev.touches].find((x) => x.identifier === g.id);
      if (!t) return;
      const mx = t.clientX - g.x0;
      const my = t.clientY - g.y0;
      if (!g.on) {
        // The list scrolls already, or the finger goes up or down.
        if (!ev.cancelable || (Math.abs(my) > 10 && Math.abs(my) > Math.abs(mx))) return (g = null);
        if (Math.abs(mx) < 10 || Math.abs(mx) < 1.5 * Math.abs(my)) return;
        const wrap = g.row.parentElement;
        if (!g.base) {
          // In the browser the edge swipe is its own back: not twice.
          if (mx > 0 && g.x0 < 24 && !standalone()) return (g = null);
          g.side = mx > 0 && wrap.querySelector('.swipe-act.start') ? 1 : -1;
          wrap.classList.toggle('to-right', g.side > 0);
        }
        g.on = true;
        swipe.drag = true;
        wrap.classList.add('swiping');
        g.row.style.transition = 'none';
        g.x0 = t.clientX - (mx > 0 ? 10 : -10); // no jump by the slop
      }
      ev.preventDefault(); // the list holds still while a row moves
      let d = g.base + g.side * (t.clientX - g.x0);
      // Past closed it gives a little, then stops.
      if (d < 0) d = Math.max(d * 0.25, -16);
      d = Math.min(d, g.w);
      const dt = ev.timeStamp - g.t;
      if (dt > 0) g.v = 0.6 * g.v + 0.4 * ((d - g.d) / dt);
      g.t = ev.timeStamp;
      g.d = d;
      const full = d > g.w * FULL;
      if (full !== g.full && navigator.vibrate) navigator.vibrate(8);
      g.full = full;
      setSwipe(g.row, d, full);
    }, { passive: false });
    const end = (ev) => {
      if (ev.touches.length) return; // fingers still down
      const s = g;
      g = null;
      if (!s || !s.on) return;
      swipe.drag = false;
      s.row.style.transition = '';
      // A click follows the touch: it must not open the session.
      s.row.dataset.swiped = String(Date.now());
      let open = false;
      if (s.full && ev.type === 'touchend') {
        swipe.open = s.row;
        lastPointer = Date.now(); // a slow swipe is no key: see openMenu
        swipedAct(s.row.parentElement).click();
      } else {
        const flick = Math.abs(s.v) > 0.45;
        open = ev.type === 'touchend' && (flick ? s.v > 0 : s.d > SWIPE_W / 2);
        if (open) setSwipe(s.row, SWIPE_W);
        else closeSwipe(s.row);
        swipe.open = open ? s.row : null;
      }
      // Changes that came in meanwhile, once the row is back.
      if (swipe.stale && !open) {
        swipe.stale = false;
        setTimeout(() => swipe.drag || swipe.open ? (swipe.stale = true) : renderSideList(), 340);
      }
    };
    box.addEventListener('touchend', end);
    box.addEventListener('touchcancel', end);
    box.addEventListener('click', (ev) => {
      const row = ev.target.closest('.row');
      if (!row) return;
      if (Date.now() - Number(row.dataset.swiped || 0) < 400 || swipe.open === row) {
        ev.preventDefault();
        if (swipe.open === row && Date.now() - Number(row.dataset.swiped || 0) >= 400) {
          closeSwipe(row);
          swipe.open = null;
        }
      }
    });
    box.addEventListener('scroll', () => {
      if (swipe.open && !swipe.drag) {
        closeSwipe(swipe.open);
        swipe.open = null;
      }
    }, { passive: true });
  }

  // ------------------------------------------------------- menus, sheets
  //
  // One menu at a time, placed by its anchor on desktops and a bottom sheet
  // on phones. Arrow keys move through its items, Esc closes it and puts
  // the focus back. Opened with the keyboard, the first item takes the
  // focus; opened with a pointer, the menu holds it until the arrows move.

  let MENU = null; // {el, anchor, scrim, repaint}
  let lastPointer = 0;

  function openMenu(anchor, build, o = {}) {
    if (MENU && MENU.anchor === anchor) {
      closeMenu();
      return;
    }
    closeMenu(false);
    const el = h('div', { class: 'menu' + (o.wide ? ' wide' : ''), role: o.role || 'menu', 'aria-label': o.label || null, tabindex: '-1' });
    const close = (restore = true) => closeMenu(restore);
    MENU = { el, anchor, scrim: null, repaint: null, o };
    build(el, close, MENU);
    const layer = $('layer');
    if (small()) {
      MENU.scrim = h('div', { class: 'scrim', onclick: () => close() });
      layer.append(MENU.scrim);
    }
    layer.append(el);
    anchor.setAttribute('aria-expanded', 'true');
    if (!small()) placeMenu();
    const byPointer = Date.now() - lastPointer < 600;
    const first = o.focus ? el.querySelector(o.focus)
      : byPointer ? null : el.querySelector('.mi:not([aria-disabled="true"])') || el.querySelector('input, textarea');
    (first || el).focus({ preventScroll: true });
  }

  // placeMenu puts the menu under its anchor, or over it when there is
  // more room above, inside the window.
  function placeMenu() {
    if (!MENU || small()) return;
    const { el, anchor, o } = MENU;
    const r = anchor.getBoundingClientRect();
    const m = el.getBoundingClientRect();
    let left = o.alignRight ? r.right - m.width : r.left;
    left = Math.max(8, Math.min(left, innerWidth - m.width - 8));
    const below = innerHeight - r.bottom;
    let top = below >= m.height + 12 || below >= r.top ? r.bottom + 6 : r.top - m.height - 6;
    top = Math.max(8, Math.min(top, innerHeight - m.height - 8));
    el.style.left = left + 'px';
    el.style.top = top + 'px';
  }

  function closeMenu(restore = true) {
    if (!MENU) return;
    const { el, anchor, scrim } = MENU;
    MENU = null;
    el.remove();
    if (scrim) scrim.remove();
    anchor.setAttribute('aria-expanded', 'false');
    if (restore && anchor.isConnected) anchor.focus({ preventScroll: true });
  }

  function wireMenus() {
    document.addEventListener('pointerdown', (ev) => {
      lastPointer = Date.now();
      if (MENU && !MENU.el.contains(ev.target) && !MENU.anchor.contains(ev.target) && ev.target !== MENU.scrim) closeMenu(false);
    }, true);
    document.addEventListener('keydown', (ev) => {
      if (!MENU) return;
      if (ev.key === 'Escape') {
        ev.preventDefault();
        ev.stopPropagation();
        closeMenu();
        return;
      }
      if (ev.key === 'Tab' && MENU.el.getAttribute('role') === 'menu') {
        closeMenu(false);
        return;
      }
      if (ev.key !== 'ArrowDown' && ev.key !== 'ArrowUp') return;
      if (ev.target.matches('textarea')) return;
      const items = [...MENU.el.querySelectorAll('.mi:not([aria-disabled="true"])')];
      if (!items.length) return;
      ev.preventDefault();
      const i = items.indexOf(document.activeElement);
      (ev.key === 'ArrowDown' ? items[(i + 1) % items.length] : items[(i - 1 + items.length) % items.length]).focus();
    }, true);
    addEventListener('resize', () => {
      if (MENU && !small()) placeMenu();
    });
  }

  // mi is a menu item: o.icon, o.logo or o.custom first, o.label with
  // o.sub under it, o.right or o.kbd at the end; o.checked makes it one of
  // a choice, or with o.toggle a switch on its own.
  function mi(o) {
    const radio = o.checked !== undefined;
    const b = h('button', {
      type: 'button', class: 'mi' + (o.danger ? ' danger' : '') + (o.cls ? ' ' + o.cls : ''),
      role: o.toggle ? 'menuitemcheckbox' : radio ? 'menuitemradio' : 'menuitem', 'aria-checked': radio ? String(!!o.checked) : null,
      'aria-disabled': o.disabled ? 'true' : null, title: o.title || null,
    },
    o.icon ? icon(o.icon) : o.logo ? logo(o.logo) : o.custom || null,
    h('span', 'grow', h('span', null, o.label), o.sub ? h('span', 'sub', o.sub) : null),
    o.right ? h('span', 'right', o.right) : null,
    o.kbd ? h('kbd', null, o.kbd) : null,
    o.checked ? icon('check', 'check') : null);
    b.addEventListener('click', () => {
      if (!o.disabled) o.onSelect?.();
    });
    return b;
  }

  // ---------------------------------------------------------------- dialogs

  // Require both ends of the click to be outside the dialog's box, so
  // selecting text or clicking empty space inside never dismisses it.
  function wireBackdrop(dlg, close, canClose = () => true) {
    let downOutside = false;
    const outside = (ev) => {
      const r = dlg.getBoundingClientRect();
      return ev.target === dlg && (ev.clientX < r.left || ev.clientX > r.right || ev.clientY < r.top || ev.clientY > r.bottom);
    };
    dlg.addEventListener('pointerdown', (ev) => {
      downOutside = ev.button === 0 && outside(ev);
    });
    dlg.addEventListener('pointercancel', () => {
      downOutside = false;
    });
    dlg.addEventListener('close', () => {
      downOutside = false;
    });
    dlg.addEventListener('click', (ev) => {
      const dismiss = downOutside && outside(ev);
      downOutside = false;
      if (dismiss && canClose()) close();
    });
  }

  const dlgState = { onClose: null, canClose: () => true, back: null, id: '' };

  // openDialog shows the one dialog: a title, a line under it, a body and
  // the buttons at its foot. o.id names it (for repaints), o.focus is the
  // element to focus, o.canClose may keep it open (a request in flight).
  function openDialog(o) {
    const dlg = $('dlg');
    if (dlg.open) dlg.close();
    dlg.className = 'dlg' + (o.wide ? ' wide' : '');
    fill(dlg,
      h('div', 'dlg-h', h('div', 'grow', h('h2', { id: 'dlg-h' }, o.title), o.sub ? h('p', 'dlg-sub', o.sub) : null),
        iconBtn('x', 'Close', () => closeDialog())),
      o.body ? h('div', 'dlg-b', o.body) : null,
      o.foot ? h('div', 'dlg-f', o.foot) : null);
    Object.assign(dlgState, { onClose: o.onClose || null, canClose: o.canClose || (() => true), back: document.activeElement, id: o.id || '' });
    dlg.setAttribute('tabindex', '-1');
    dlg.showModal();
    if (o.focus) o.focus.focus();
    else if (Date.now() - lastPointer < 600 || touch()) dlg.focus();
  }

  function closeDialog() {
    const dlg = $('dlg');
    if (dlg.open && dlgState.canClose()) dlg.close();
  }

  function wireDialog() {
    const dlg = $('dlg');
    dlg.addEventListener('cancel', (ev) => {
      if (!dlgState.canClose()) ev.preventDefault();
    });
    dlg.addEventListener('close', () => {
      const { onClose, back } = dlgState;
      Object.assign(dlgState, { onClose: null, canClose: () => true, back: null, id: '' });
      if (onClose) onClose();
      if (back && back.isConnected) back.focus({ preventScroll: true });
    });
    wireBackdrop(dlg, closeDialog, () => dlgState.canClose());
  }

  const dialogShows = (id) => $('dlg').open && dlgState.id === id;

  // ----------------------------------------------------------------- toasts

  function toast(text, kind) {
    if (PANE) return PANE.toast(text, kind);
    const t = h('div', 'toast' + (kind && kind !== 'ok' ? ' ' + kind : ''), text);
    const box = $('toasts');
    box.append(t);
    while (box.children.length > 3) box.firstChild.remove();
    // The toasts are a popover, kept open: in the top layer, but under a
    // dialog opened later, unless shown again above it.
    if (box.popover && document.querySelector('dialog[open]')) {
      box.hidePopover();
      box.showPopover();
    }
    setTimeout(() => t.remove(), kind === 'error' || kind === 'warn' ? 7000 : 4000);
  }

  // copyText copies text. Plain HTTP has no Clipboard API: then a hidden
  // text box and the old copy command (inside an open dialog, which makes
  // the rest of the page inert).
  async function copyText(text, btn) {
    let ok = false;
    try {
      await navigator.clipboard.writeText(text);
      ok = true;
    } catch {
      const ta = h('textarea', { class: 'sr-only', readonly: true });
      ta.value = text;
      (document.querySelector('dialog[open]') || document.body).append(ta);
      ta.select();
      try {
        ok = document.execCommand('copy');
      } catch {
        ok = false;
      }
      ta.remove();
      if (btn) btn.focus();
    }
    if (btn && btn.classList.contains('btn')) {
      const was = btn.textContent;
      btn.textContent = ok ? 'Copied' : 'Copy failed';
      setTimeout(() => {
        btn.textContent = was;
      }, 1500);
    } else if (btn && ok && btn.classList.contains('icon-btn')) {
      // A copy icon turns into a check for a moment.
      btn.replaceChildren(icon('check'));
      setTimeout(() => btn.replaceChildren(icon('copy')), 1500);
    } else toast(ok ? 'Copied' : 'Could not copy: select the text and copy it', ok ? 'ok' : 'warn');
  }

  // --------------------------------------------------------------- settings

  function openSettings() {
    openDialog({ id: 'settings', title: 'Settings', sub: 'Kept in this browser.', body: settingsBody() });
  }

  function repaintSettings() {
    if (!dialogShows('settings')) return;
    const b = $('dlg').querySelector('.dlg-b');
    if (b) fill(b, settingsBody());
  }

  function settingsBody() {
    const s = S.server || {};
    const notify = h('input', {
      type: 'checkbox', class: 'switch', checked: push.on, disabled: !PUSH_OK || !admin || push.busy,
      'aria-label': 'Push notifications', onchange: () => toggleNotify(),
    });
    const shortcuts = [
      ['Search sessions, folders and views', [MOD, 'K']], ['Search the session list', ['/']], ['New session', ['N']],
      ['Open the 1st–9th live session', ['Ctrl', '1–9']], ['Open a session beside this one', [MOD, 'click']], ['Open it in a new window', [MOD, '⇧', 'click']], ['Start the session', [MOD, '↵']], ['Start it and show its terminal', [MOD, '⇧', '↵']],
      ['Interrupt the agent', ['Ctrl', 'C']], ['Archive the open session', [MAC ? '⌥' : 'Alt', 'A']], ['Close a menu or panel, go back', ['Esc']],
    ];
    const where = s.hostname || s.name || 'the server';
    return [
      h('section', 'set-sec', h('h3', null, 'Appearance'),
        h('div', 'set-row', h('div', 'grow', h('div', null, 'Theme'), h('div', 'sub', 'System follows your device’s light or dark mode.')), themeSeg())),
      h('section', 'set-sec', h('h3', null, 'Notifications'),
        h('label', 'set-row', h('div', 'grow', h('div', null, 'Push notifications on this device'),
          h('div', 'sub', !PUSH_OK ? pushHint() : !admin ? 'Unlock this browser first.' : 'When an agent needs you, finishes its work, hits a usage limit or opens a pull request.')), notify),
        push.on ? h('div', null, h('button', { type: 'button', class: 'btn sm', onclick: testPush }, icon('bell'), 'Send a test')) : null),
      h('section', 'set-sec', h('h3', null, 'Access'),
        admin
          ? h('div', 'set-row', h('div', 'grow', h('div', null, 'This browser can manage the fleet'),
            h('div', 'sub', 'It starts, answers and ends sessions on every machine that shares the fleet key.')),
          h('button', { type: 'button', class: 'btn sm', onclick: () => { closeDialog(); signOut(); } }, icon('logout'), 'Sign out'))
          : h('div', 'set-row', h('div', 'grow', h('div', null, 'This browser can only look'),
            h('div', 'sub', ['Unlock it with the fleet key, or open the link ', h('code', 'mono', 'fleet web'), ` prints on ${where}.`])),
          h('button', { type: 'button', class: 'btn sm primary', onclick: openUnlock }, icon('key'), 'Unlock'))),
      keyboard() ? h('section', 'set-sec', h('h3', null, 'Keyboard'),
        h('dl', 'shortcuts', shortcuts.map(([what, keys]) => [h('dt', null, what), h('dd', null, keys.map((k) => h('kbd', null, k)))]))) : null,
      h('section', 'set-sec', h('h3', null, 'About'),
        h('dl', 'about',
          h('dt', null, 'Version'), h('dd', null, 'fleet ' + (s.version || 'dev')),
          h('dt', null, 'Machine'), h('dd', null, [s.name, s.hostname && s.hostname !== s.name ? s.hostname : '', `${s.os || '?'}/${s.arch || '?'}`].filter(Boolean).join(' · ')),
          h('dt', null, 'Listening'), h('dd', null, (s.listen || '–') + (s.mdns ? ' · mDNS' : '')),
          h('dt', null, 'Up'), h('dd', null, s.startedAtMs ? elapsed(s.startedAtMs) : '–'),
          s.id ? [h('dt', null, 'Server'), h('dd', null, s.id)] : null)),
    ];
  }

  // ----------------------------------------------------------------- unlock
  //
  // Someone who knows the fleet key (or this machine's admin token) types
  // it in instead of opening a `fleet web` link: POST /api/unlock trades
  // either for the admin token, which is then kept like one from a link.

  function openUnlock() {
    if (admin) return;
    let busy = false;
    const key = h('input', { class: 'input mono', type: 'password', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', placeholder: 'the key, or a pasted link or join command', 'aria-label': 'Fleet key or admin token' });
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const btn = h('button', { type: 'submit', class: 'btn primary' }, 'Unlock');
    const say = (text, err) => {
      status.className = 'dlg-status' + (err ? ' err' : '');
      status.textContent = text;
    };
    const submit = async (ev) => {
      ev.preventDefault();
      if (busy) return;
      const k = unlockKey(key.value);
      if (!k) return say('Enter the fleet key or the admin token.', true);
      busy = true;
      btn.disabled = true;
      say('Checking…');
      let r;
      try {
        r = await api('POST', '/api/unlock', { key: k });
      } catch (e) {
        busy = false;
        btn.disabled = false;
        return say(e.message, true);
      }
      busy = false;
      if (!r || !r.token) {
        btn.disabled = false;
        return say('The daemon sent no token.', true);
      }
      setToken(r.token);
      closeDialog();
      setAdmin(true);
      checkSession(false); // what the daemon offers this browser now, as speech to text
      toast('This browser can now manage the fleet');
    };
    const where = (S.server && (S.server.hostname || S.server.name)) || 'the server';
    const form = h('form', { novalidate: true, onsubmit: submit }, h('label', 'field', h('span', 'field-l', 'Key'), key), status);
    openDialog({
      id: 'unlock',
      title: 'Unlock this browser',
      sub: `With the fleet key, or the admin token of ${where}: fleet web prints both. The browser keeps admin rights until you sign out.`,
      body: form,
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), h('button', { type: 'button', class: 'btn primary', onclick: (ev) => submit(ev) }, 'Unlock')],
      focus: touch() ? null : key,
      canClose: () => !busy,
      onClose: () => {
        key.value = ''; // a secret: gone once the dialog closes
      },
    });
  }

  // unlockKey is the key in what was typed or pasted: bare, or out of a
  // `fleet web` link (#token=...) or join command (--join ...).
  function unlockKey(text) {
    const m = /(?:#token=|--join\s+)([0-9A-Za-z]+)/.exec(text);
    return m ? m[1] : text.trim();
  }

  // --------------------------------------------------------- end a session

  // endAction is what ending agent a does: a live session is archived
  // (killed, kept under Archived with its chat and files), a finished one
  // deleted (forgotten). Either can remove the worktree or clone the daemon
  // made for it (wt names it), unless it holds work that would be lost; a
  // worktree's branch stays. Deleting removes it by default, archiving
  // keeps it.
  function endAction(a) {
    const iso = a.isolation === 'clone' ? 'clone' : 'worktree';
    const wt = a.worktree || '';
    return isFinished(a)
      ? { label: 'Delete', busy: 'Deleting…', forget: true, wt, iso, dropWt: true, note: 'It leaves Archived, with its chat.' }
      : { label: 'Archive', busy: 'Archiving…', forget: false, wt, iso, dropWt: false, note: 'The agent is ended and the session moves to Archived. Its chat stays readable.' };
  }

  // endAgent archives or deletes agent id of host (see endAction),
  // removing its worktree or clone if dropWt. It reports whether it worked.
  async function endAgent(host, id, a, dropWt) {
    const act = endAction(a || {});
    if (dropWt === undefined) dropWt = act.dropWt;
    const name = label(a || { id });
    const base = host ? `/api/hosts/${encodeURIComponent(host)}/agents/` : '/api/agents/';
    const body = {};
    if (act.forget) body.forget = true;
    if (dropWt) body.removeWorktree = true;
    try {
      const r = await api('POST', base + encodeURIComponent(id) + '/stop', body);
      const what = `${act.forget ? 'Deleted' : 'Archived'} ${name}`;
      if (act.forget) {
        saveDraft(host, id, '');
        agentsOf(host).delete(id);
      } else if (host && r && r.agent) {
        putAgent(host, r.agent);
      }
      if (r && r.worktreeKept) toast(`${what}; kept ${shortPath(act.wt || (a && a.cwd)) || 'its ' + act.iso}: ${r.reason}`, 'warn');
      else if (dropWt && act.wt) toast(`${what} and removed its ${act.iso}`);
      else toast(what);
      invalidate('agents');
      return true;
    } catch (e) {
      toast(`Could not ${act.label.toLowerCase()} ${name}: ${e.message}`, 'error');
      return false;
    }
  }

  // confirmEnd asks before archiving or deleting session a of host.
  function confirmEnd(host, a) {
    if (!admin || !a) return;
    const act = endAction(a);
    let busy = false;
    const cb = act.wt ? h('input', { type: 'checkbox', checked: act.dropWt }) : null;
    const yes = h('button', { type: 'button', class: 'btn danger', onclick: async () => {
      if (busy) return;
      busy = true;
      yes.disabled = true;
      yes.textContent = act.busy;
      const ok = await endAgent(host, a.id, a, cb ? cb.checked : undefined);
      busy = false;
      closeDialog();
      if (!ok) return;
      const key = agentKey(host, a.id);
      if (PANE) return U.key === key && PANE.close();
      if (split.key === key) setSplit('');
      if (U.view === 'chat' && U.key === key) go(small() ? '#/' : '#/new');
    } }, act.label);
    openDialog({
      id: 'end',
      title: `${act.label} “${label(a)}”?`,
      sub: act.note,
      body: cb ? h('label', 'check-row', cb, h('span', null, h('strong', null, `Also delete its ${act.iso} `), h('span', 'mono', shortPath(act.wt)),
        act.iso === 'worktree' && a.branch ? ` (branch ${a.branch} stays)` : '', '. Kept anyway if it holds unsaved work.')) : null,
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Keep'), yes],
      focus: yes,
      canClose: () => !busy,
    });
  }

  // ------------------------------------------------------------------- note
  //
  // A note left on a session ("customer is testing, keep it open"), shown
  // on its row and pinned in its chat, for everyone with this dashboard.

  function noteEditor(anchor, host, a) {
    if (!admin) return;
    openMenu(anchor, (el, close) => {
      let busy = false;
      const ta = h('textarea', { class: 'input', rows: 3, maxlength: 500, placeholder: 'e.g. customer is testing the preview, keep it open', 'aria-label': 'Note' });
      ta.value = a.note || '';
      const count = h('span', 'muted num');
      const status = h('span', { class: 'muted', role: 'status' });
      const paint = () => {
        count.textContent = ta.value.length > 400 ? `${ta.value.length}/500` : '';
      };
      const saveIt = async (text) => {
        if (busy) return;
        busy = true;
        status.textContent = 'Saving…';
        const base = host ? `/api/hosts/${encodeURIComponent(host)}/agents/` : '/api/agents/';
        try {
          const r = await api('POST', base + encodeURIComponent(a.id) + '/note', { note: text.trim() });
          if (r && r.agent) putAgent(host, r.agent);
          close();
        } catch (e) {
          busy = false;
          status.textContent = e.message;
        }
      };
      ta.addEventListener('input', paint);
      // Enter saves (Shift+Enter: a new line); on a touch keyboard Enter
      // is a new line and Save saves. Ctrl/Cmd+Enter saves everywhere.
      ta.addEventListener('keydown', (ev) => {
        if (ev.key !== 'Enter' || ev.isComposing) return;
        if (ev.ctrlKey || ev.metaKey || (!ev.shiftKey && !touch())) {
          ev.preventDefault();
          saveIt(ta.value);
        }
      });
      el.append(h('div', 'pop-pad',
        h('div', null, h('div', 'pop-title', `Note on “${label(a)}”`), h('p', 'field-hint', 'Shown on its row and in its chat, to everyone with this dashboard.')),
        ta,
        h('div', 'pop-row', status, count, h('span', 'grow'),
          a.note ? h('button', { type: 'button', class: 'btn ghost sm', onclick: () => saveIt('') }, 'Remove') : null,
          h('button', { type: 'button', class: 'btn sm', onclick: () => close() }, 'Cancel'),
          h('button', { type: 'button', class: 'btn primary sm', onclick: () => saveIt(ta.value) }, 'Save'))));
      paint();
      setTimeout(() => ta.setSelectionRange(ta.value.length, ta.value.length));
    }, { label: 'Note', role: 'dialog', wide: true, focus: touch() ? null : 'textarea', alignRight: true });
  }

  // -------------------------------------------------------------------- pin
  //
  // A pinned session stands above the groups of the list, under Pinned,
  // until it is unpinned or ends. Kept by its daemon, so it holds on every
  // device.

  async function setPinned(host, a, pinned) {
    try {
      const r = await api('POST', agentAPI(host, a.id, 'pin'), { pinned });
      if (r && r.agent) putAgent(host, r.agent);
      toast(pinned ? `Pinned “${label(a)}” to the top` : `Unpinned “${label(a)}”`);
    } catch (e) {
      const old = e.status === 405 || (e.status === 404 && /^request failed/.test(e.message));
      toast(old ? `${hostName(host)} cannot pin sessions yet: update fleet on it first` : `Could not ${pinned ? 'pin' : 'unpin'} “${label(a)}”: ${e.message}`, 'error');
    }
  }

  // ----------------------------------------------------------------- snooze
  //
  // A session put aside for some hours: it works on, but leaves the list for
  // the Snoozed group, needs no attention, and its machine sends no
  // notifications about it. Once the time is up it is back in its place, and
  // a notification says what it has for you. Kept by its daemon, so it holds
  // on every device.

  const SNOOZE = [[60, '1 hour'], [120, '2 hours'], [360, '6 hours'], [720, '12 hours']];
  let nextWake = Infinity; // when the first snoozed session is due (see tick)

  function snoozeMenu(anchor, host, a) {
    if (!admin) return;
    openMenu(anchor, (el, close) => {
      const on = isSnoozed(a);
      el.append(h('div', 'menu-l', on ? `Snoozed until ${clock(a.snoozedUntilMs)}` : 'Snooze for'));
      if (on) el.append(mi({ icon: 'bell', label: 'Wake now', onSelect: () => { close(); snooze(host, a, 0); } }), h('div', 'menu-sep'), h('div', 'menu-l', 'From now, for'));
      for (const [min, text] of SNOOZE) {
        el.append(mi({ icon: 'snooze', label: text, right: 'until ' + clock(Date.now() + min * 60000), onSelect: () => { close(); snooze(host, a, min); } }));
      }
      el.append(h('p', 'menu-note', 'It works on, without notifications.'));
    }, { label: 'Snooze', alignRight: true });
  }

  // snooze puts session a of host aside for min minutes; 0 wakes it.
  async function snooze(host, a, min) {
    try {
      const r = await api('POST', agentAPI(host, a.id, 'snooze'), { minutes: min });
      if (r && r.agent) putAgent(host, r.agent);
      toast(min ? `Snoozed “${label(a)}” until ${clock(r.agent.snoozedUntilMs)}` : `“${label(a)}” is back`);
    } catch (e) {
      const old = e.status === 405 || (e.status === 404 && /^request failed/.test(e.message));
      toast(old ? `${hostName(host)} cannot snooze sessions yet: update fleet on it first` : `Could not snooze “${label(a)}”: ${e.message}`, 'error');
    }
  }

  // ------------------------------------------------------ git, pull requests
  //
  // The open session's checkout and pull requests, in a popover from the
  // branch in its header: fetch, pull (fast-forward, rebase or merge,
  // remembered) and push; a branch that diverged from its upstream is a
  // force push, and merging a pull request, which a first click arms and a
  // second within ARM_MS runs.

  const ARM_MS = 5000;
  const PULL_MODE = 'fleet.pullMode';
  const PULL_MODES = [['ff_only', 'Fast-forward'], ['rebase', 'Rebase'], ['merge', 'Merge']];
  const pullMode = () => {
    const m = load(PULL_MODE, 'ff_only');
    return PULL_MODES.some(([v]) => v === m) ? m : 'ff_only';
  };

  function gitPop(anchor) {
    openMenu(anchor, (el, close, menu) => {
      menu.repaint = () => fill(el, gitBody());
      menu.repaint();
    }, { label: 'Git and pull requests', role: 'dialog', wide: true, focus: '.btn:not(:disabled)' });
  }

  function repaintGit() {
    if (MENU && MENU.repaint && MENU.o.label === 'Git and pull requests') MENU.repaint();
  }

  function gitBody() {
    const a = chat.agent || {};
    const g = a.git;
    const ui = chat.gitUI;
    const out = [];
    if (g) {
      const shortRef = (ref) => (g.remote && ref.startsWith(g.remote + '/') ? ref.slice(g.remote.length + 1) : ref);
      const busy = !!ui.busy;
      const btn = (text, ic, title, disabled, onclick, cls = '') => h('button', { type: 'button', class: 'btn sm ' + cls, title, disabled: busy || disabled, onclick }, icon(ic), text);
      const noRemote = !g.remote;
      const working = a.state === 'working';
      const why = working ? 'Waits until the agent is idle: a pull changes its files'
        : !g.branch ? 'Check out a branch to pull into' : g.operation ? `A ${g.operation} is in progress` : '';
      const from = g.upstream || g.base;
      const behind = g.upstream ? g.behind : g.baseBehind;
      const up = gitUnpushed(g);
      const diverged = !!(g.upstream && g.ahead && g.behind);
      // The remote's default branch is never force pushed from here.
      const onBase = !!(g.branch && ((g.defaultBranch && g.upstream === g.remote + '/' + g.branch) || g.base === g.remote + '/' + g.branch));
      const force = diverged && !onBase;
      const armed = force && ui.armed && Date.now() - ui.armed < ARM_MS;
      const pushWhy = noRemote ? 'The repository has no remote' : !g.branch ? 'Check out a branch to push'
        : g.upstream && !g.ahead ? `${g.upstream} has every commit`
          : diverged && onBase ? `${g.upstream} has ${plural(g.behind, 'commit')} ${g.branch} lacks: pull them in first (the default branch is not force pushed from here)` : '';
      const mode = h('select', { class: 'select', 'aria-label': 'Pull mode', disabled: busy, onchange: (ev) => save(PULL_MODE, ev.target.value) },
        PULL_MODES.map(([v, text]) => h('option', { value: v, selected: v === pullMode() }, text)));
      const facts = [];
      if (g.base && (g.baseAhead || g.baseBehind)) facts.push(h('span', 'mono', `${g.base} `, g.baseAhead ? h('span', 'add', '↑' + g.baseAhead + ' ') : '', g.baseBehind ? h('span', 'del', '↓' + g.baseBehind) : ''));
      if (g.changed) facts.push(h('span', 'chip warn', `${g.changed} uncommitted`));
      if (g.conflicts) facts.push(h('span', 'chip bad', `${g.conflicts} conflicted`));
      if (g.operation) facts.push(h('span', 'chip bad', g.operation + ' in progress'));
      out.push(
        h('div', 'git-line', icon('branch'), h('span', 'mono trunc', g.branch || 'detached HEAD'),
          g.upstream ? h('span', 'muted mono trunc', '→ ' + g.upstream) : g.branch ? h('span', 'chip', 'not pushed') : null,
          g.upstream && g.ahead ? h('span', 'add mono', '↑' + g.ahead) : null, g.upstream && g.behind ? h('span', 'del mono', '↓' + g.behind) : null),
        facts.length ? h('div', 'git-facts', facts) : null,
        g.mainDir ? h('div', { class: 'git-line git-wt', title: `${g.dir}\na git worktree of ${g.mainDir}` }, icon('worktree'),
          h('span', 'git-wt-l', a.isolation === 'worktree' ? 'Own worktree of' : 'Worktree of'), h('span', 'mono trunc', shortPath(g.mainDir)),
          h('span', 'muted mono trunc git-wt-dir', '\u200e' + shortPath(g.dir))) : null,
        g.head ? h('div', 'git-commit', h('span', 'mono', g.head), ' ', g.headSubject || '', g.headTimeMs ? [' · ', relTime(g.headTimeMs, '', true)] : null,
          g.fetchedAtMs ? [' · fetched ', relTime(g.fetchedAtMs, '', true)] : null) : null,
        g.detail ? h('div', 'git-note err', g.detail) : null,
        h('div', 'pop-acts',
          btn(ui.busy === 'fetch' ? 'Fetching…' : 'Fetch', 'refresh', noRemote ? 'The repository has no remote' : `git fetch ${g.remote}`, noRemote, () => runGit('fetch')),
          from ? [mode, btn(ui.busy === 'pull' ? 'Pulling…' : 'Pull' + (g.upstream ? '' : ' ' + shortRef(g.base)) + (behind ? ' ↓' + behind : ''), 'arrow-down',
            why || `Fetch, then bring ${from} into ${g.branch}`, !!why, () => runGit('pull', { mode: mode.value }))] : null,
          g.upstream && g.base && g.baseBehind ? btn(ui.busy === 'base' ? 'Pulling…' : `Pull ${shortRef(g.base)} ↓${g.baseBehind}`, 'arrow-down',
            why || `Fetch, then bring ${g.base} into ${g.branch}`, !!why, () => runGit('pull', { mode: mode.value, fromBase: true }, 'base')) : null,
          btn(ui.busy === 'push' ? 'Pushing…' : force ? (armed ? 'Confirm force push' : `Force push ↑${g.ahead}`) : 'Push' + (up ? ' ↑' + up : ''), 'arrow-up',
            pushWhy || (force ? `${g.upstream} has ${plural(g.behind, 'commit')} ${g.branch} lacks: overwrite them (--force-with-lease)` : `Push ${g.branch} to ${g.remote}` + (g.upstream ? '' : ' and track it')),
            !!pushWhy, () => {
              if (force && !(chat.gitUI.armed && Date.now() - chat.gitUI.armed < ARM_MS)) {
                chat.gitUI.armed = Date.now();
                repaintGit();
                setTimeout(repaintGit, ARM_MS + 50);
                return;
              }
              runGit('push', { force });
            }, force ? 'force' + (armed ? ' armed' : '') : up ? 'primary' : '')),
        ui.note ? h('p', { class: 'git-note' + (ui.note.error ? ' err' : ''), role: 'status' }, ui.note.text) : null);
    }
    const prs = (a.pullRequests || []).slice().reverse();
    if (prs.length) {
      if (g) out.push(h('div', 'pop-sep'));
      out.push(h('div', 'pop-title', prs.length === 1 ? 'Pull request' : 'Pull requests'));
      for (const p of prs) out.push(prRow(p));
    }
    return h('div', 'pop-pad', out);
  }

  function prRow(p) {
    const ui = chat.prUI.get(p.url) || {};
    const [word, cls] = prStatus(p);
    const facts = [h('span', 'mono', `${p.repo}#${p.number}`)];
    if (p.headBranch) facts.push(h('span', null, `${p.headBranch} → ${p.baseBranch}`));
    if (p.changedFiles || p.additions || p.deletions) facts.push(h('span', null, h('span', 'add', '+' + p.additions), ' ', h('span', 'del', '−' + p.deletions), ` · ${plural(p.changedFiles, 'file')}`));
    if (p.reviewDecision === 'approved') facts.push(h('span', 'add', 'approved'));
    if (p.reviewDecision === 'changes_requested') facts.push(h('span', 'del', 'changes requested'));
    if (p.state === 'merged' && p.mergedAtMs) facts.push(relTime(p.mergedAtMs, '', true));
    if (p.detail) facts.push(h('span', 'del', p.detail));
    const link = h('a', { href: p.url, target: '_blank', rel: 'noopener noreferrer', title: prTitle(p) }, p.title || p.url);
    const acts = h('div', 'pr-acts', h('span', 'chip ' + cls, word));
    if (p.state === 'open') {
      const methods = p.mergeMethods && p.mergeMethods.length ? p.mergeMethods : ['squash', 'merge', 'rebase'];
      const method = methods.includes(ui.method) ? ui.method : methods[0];
      if (methods.length > 1) {
        acts.append(h('select', { class: 'select', 'aria-label': 'Merge method', disabled: !!ui.busy, onchange: (ev) => chat.prUI.set(p.url, { ...ui, method: ev.target.value, armed: 0 }) },
          methods.map((m) => h('option', { value: m, selected: m === method }, m))));
      }
      acts.append(h('label', null, h('input', { type: 'checkbox', checked: !!ui.deleteBranch, disabled: !!ui.busy, onchange: (ev) => chat.prUI.set(p.url, { ...chat.prUI.get(p.url), deleteBranch: ev.target.checked }) }), 'delete branch'));
      const armed = ui.armed && Date.now() - ui.armed < ARM_MS;
      acts.append(h('button', {
        type: 'button', class: 'btn sm' + (armed ? ' armed' : ''), disabled: !!ui.busy,
        title: p.draft ? 'Marks the draft ready for review, then merges it on GitHub' : `Merge #${p.number} on GitHub (${method})`,
        onclick: () => {
          const cur = chat.prUI.get(p.url) || {};
          if (!(cur.armed && Date.now() - cur.armed < ARM_MS)) {
            chat.prUI.set(p.url, { ...cur, armed: Date.now() });
            repaintGit();
            setTimeout(repaintGit, ARM_MS + 50);
            return;
          }
          mergePull(p, method, !!cur.deleteBranch);
        },
      }, icon('merge'), ui.busy ? 'Merging…' : armed ? `Confirm ${method} merge` : 'Merge'));
    }
    return h('div', 'pr-row', icon(p.state === 'merged' ? 'merge' : 'pr'),
      h('div', 'grow', h('div', 'pr-title', link), h('div', 'pr-sub', facts), acts));
  }

  // runGit runs a git action on the open session's checkout; key names it
  // in chat.gitUI.busy (default: the action).
  async function runGit(action, body, key) {
    const { host, id, seq } = chat;
    chat.gitUI = { busy: key || action };
    repaintGit();
    let note;
    try {
      const r = await api('POST', chatAPI('git'), { action, ...body });
      setChatGit(host, id, seq, r && r.git);
      const g = (r && r.git) || {};
      const said = r && r.output ? r.output.trim().split('\n').pop().trim() : '';
      if (action === 'push') note = `Pushed ${g.branch} to ${g.upstream || g.remote}`;
      else if (action === 'pull') note = `Pulled into ${g.branch}` + (said ? ': ' + said : '');
      else note = `Fetched ${g.remote}`;
      note = { text: note };
    } catch (e) {
      note = { text: `git ${action}: ${e.message}`, error: true };
    }
    if (chat.seq === seq) {
      chat.gitUI = { note };
      repaintGit();
      renderChatHead();
    }
  }

  // setChatGit stores the git state an action returned on the agent.
  function setChatGit(host, id, seq, git) {
    const a = findAgent(host, id);
    if (!a || !git) return;
    const next = { ...a, git };
    agentsOf(host).set(id, next);
    if (chat.seq === seq) chat.agent = next;
    invalidate('agents');
  }

  // refreshGit reads the open session's checkout when it opens, fetching
  // first if the last fetch is older than GIT_FETCH_AGE, so ahead and behind
  // are current. Failures stay quiet: the header shows what was last read.
  const GIT_FETCH_AGE = 5 * 60 * 1000;
  async function refreshGit(seq) {
    const a = chat.agent;
    if (!a || !a.git) return;
    const g = a.git;
    const action = g.remote && Date.now() - (g.fetchedAtMs || 0) > GIT_FETCH_AGE ? 'fetch' : 'status';
    const { host, id } = chat;
    try {
      const r = await api('POST', chatAPI('git'), { action });
      setChatGit(host, id, seq, r && r.git);
      if (chat.seq === seq) {
        renderChatHead();
        if (!chat.gitUI.busy) repaintGit();
      }
    } catch {
      // not a repository, gone, or offline
    }
  }

  // mergePull merges pull request p of the open session.
  async function mergePull(p, method, deleteBranch) {
    const { host, id, seq } = chat;
    chat.prUI.set(p.url, { ...chat.prUI.get(p.url), busy: true, armed: 0 });
    repaintGit();
    try {
      const r = await api('POST', chatAPI('merge'), { pullRequest: p.url, method, deleteBranch });
      const merged = r && r.pullRequest;
      const a = findAgent(host, id);
      if (a && merged) {
        const next = { ...a, pullRequests: (a.pullRequests || []).map((q) => (q.url === merged.url ? merged : q)) };
        agentsOf(host).set(id, next);
        if (chat.seq === seq) chat.agent = next;
        invalidate('agents');
      }
      toast(`Merged ${p.repo}#${p.number}`);
    } catch (e) {
      toast(`Could not merge #${p.number}: ${e.message}`, 'error');
    }
    if (chat.seq === seq) {
      chat.prUI.set(p.url, { ...chat.prUI.get(p.url), busy: false, armed: 0 });
      repaintGit();
      renderChatHead();
    }
  }

  // ------------------------------------------------------ pull requests
  //
  // #/prs: the pull requests the sessions of every machine created, in one
  // list sorted by what each needs: ready to merge, a look (conflicts,
  // failing checks, changes asked for, blocked) or waiting (checks running,
  // a draft). Each links to GitHub and to its session and merges from here.
  // While the view shows, the open ones of a machine are looked up again
  // once they are over PR_STALE_MS old (POST /api/pulls/refresh), and
  // Refresh does it for all at once.

  const PR_STALE_MS = 60000;
  const PR_DONE_MS = 14 * DAY; // merged and closed ones are listed this long
  const PR_DONE_MAX = 30;
  const PV = {
    busy: false, // a Refresh is going on
    auto: new Map(), // machine ('' this one) -> when its open ones were last refreshed from here
    ui: new Map(), // pull request URL -> {method, armed (ms), busy}
    open: new Set(), // the URLs of the pull requests whose details show
    det: new Map(), // pull request URL -> {tab, loading, error, data (PullDetail), key (pullKey it was looked up at)}
    repo: '', // the repository shown, '' all
    doneOpen: false, // the merged and closed ones show
    sig: '', // what was drawn last: renderPullsSoon draws only changes
  };
  let prDelete = load('fleet.prDeleteBranch', false);

  // pullList gathers the pull requests of every session, one entry per
  // URL: the session that looked it up last carries it (and merges it);
  // others that name it too come along in also.
  function pullList() {
    const byURL = new Map();
    for (const { a, host } of allAgents()) {
      for (const p of a.pullRequests || []) {
        const cur = byURL.get(p.url);
        if (!cur) byURL.set(p.url, { p, a, host, also: [] });
        else if ((p.checkedAtMs || 0) > (cur.p.checkedAtMs || 0)) {
          cur.also.push({ a: cur.a, host: cur.host });
          Object.assign(cur, { p, a, host });
        } else cur.also.push({ a, host });
      }
    }
    return [...byURL.values()];
  }

  // prGroup sorts a pull request into the view's sections: 'ready',
  // 'look', 'wait' or 'done'.
  function prGroup(p) {
    if (!prOpen(p)) return 'done';
    if (p.state !== 'open') return 'wait'; // not looked up yet
    if (p.mergeState === 'dirty' || p.checks === 'failing' || p.reviewDecision === 'changes_requested') return 'look';
    if (p.draft || p.checks === 'pending') return 'wait';
    if (p.mergeState === 'blocked' || p.mergeState === 'behind') return 'look';
    return 'ready';
  }

  const PR_GROUPS = [
    ['ready', 'Ready to merge'],
    ['look', 'Needs a look'],
    ['wait', 'Waiting'],
  ];

  // prCounts counts the open pull requests, and those ready to merge.
  function prCounts(list) {
    let open = 0;
    let ready = 0;
    for (const { p } of list) {
      if (!prOpen(p)) continue;
      open++;
      if (prGroup(p) === 'ready') ready++;
    }
    return { open, ready };
  }

  // renderPRNav puts the counts on the sidebar's Pull requests links.
  function renderPRNav() {
    const { open, ready } = prCounts(pullList());
    const say = open ? `${open} open` + (ready ? `, ${ready} ready to merge` : '') : 'none open';
    for (const id of ['pr-nav', 'pr-nav-phone']) {
      const el = $(id);
      if (!el) continue;
      el.setAttribute('aria-current', U.view === 'prs' ? 'page' : 'false');
      el.setAttribute('aria-label', `Pull requests, ${say}`);
      el.title = `Pull requests: ${say}`;
      const n = el.querySelector('.nav-n');
      n.textContent = open ? String(open) : '';
      n.classList.toggle('ready', ready > 0);
    }
  }

  // prNames lists up to three names, then how many more.
  const prNames = (list) => (list.length > 3 ? `${list.slice(0, 3).join(', ')} +${list.length - 3}` : list.join(', '));

  // prSignals are a pull request's checks, conflicts and review, each a
  // word in its color.
  function prSignals(p) {
    const out = [];
    const sig = (cls, ic, text, title, href) => out.push(href
      ? h('a', { class: 'sig ' + cls, href, target: '_blank', rel: 'noopener noreferrer', title }, icon(ic), text)
      : h('span', { class: 'sig ' + cls, title }, icon(ic), text));
    if (p.state !== 'open') {
      if (p.state === 'merged') sig('sig-merged', 'merge', 'Merged', null);
      else if (p.state === 'closed') sig('sig-bad', 'x', 'Closed without merging', null);
      else if (p.detail) sig('sig-bad', 'alert', 'Could not look it up', p.detail);
      else sig('sig-off', 'clock', 'Looking it up…', null);
      return out;
    }
    const checks = p.url + '/checks';
    const total = (p.checksPassed || 0) + (p.checksFailed || 0) + (p.checksPending || 0);
    const tally = total ? [p.checksFailed ? `${p.checksFailed} failed` : '', p.checksPending ? `${p.checksPending} running` : '', p.checksPassed ? `${p.checksPassed} passed` : ''].filter(Boolean).join(', ') + '\n' : '';
    const failed = p.failedChecks || [];
    if (p.checks === 'passing') sig('sig-ok', 'check', total === 1 ? '1 check passes' : total ? `${total} checks pass` : 'Checks pass', tally + 'Open the checks on GitHub', checks);
    else if (p.checks === 'failing') sig('sig-bad', 'x', failed.length ? `Failed: ${prNames(failed)}` : 'Checks fail', tally + 'Open the checks on GitHub', checks);
    else if (p.checks === 'pending') sig('sig-warn', 'clock', total ? `${p.checksPending} of ${plural(total, 'check')} running` : 'Checks running', tally + 'Open the checks on GitHub', checks);
    else sig('sig-off', 'check', 'No checks', null);
    if (p.mergeState === 'dirty') sig('sig-bad', 'alert', `Conflicts with ${p.baseBranch || 'the base'}`, 'Resolve them before it can merge');
    else if (p.mergeState === 'behind') sig('sig-warn', 'arrow-down', `Behind ${p.baseBranch || 'the base'}`, 'The branch rules want it up to date first');
    // Blocked while required checks run or a review is missing says no more.
    else if (p.mergeState === 'blocked' && p.reviewDecision !== 'review_required' && p.checks !== 'pending') sig('sig-warn', 'lock', 'Blocked', 'The branch rules hold it back');
    else if (['clean', 'has_hooks', 'unstable'].includes(p.mergeState)) sig('sig-ok', 'check', 'No conflicts', null);
    // Reviews by name: who asked for changes, who approved, who is asked.
    const by = (state) => (p.reviews || []).filter((r) => r.state === state).map((r) => r.login);
    const [changes, approved, asked] = [by('changes_requested'), by('approved'), by('requested')];
    if (changes.length) sig('sig-bad', 'message', `Changes requested by ${prNames(changes)}`, changes.join('\n'));
    else if (p.reviewDecision === 'changes_requested') sig('sig-bad', 'message', 'Changes requested', null);
    if (approved.length) sig('sig-ok', 'check', `Approved by ${prNames(approved)}`, approved.join('\n'));
    else if (p.reviewDecision === 'approved') sig('sig-ok', 'check', 'Approved', null);
    if (asked.length) sig(p.reviewDecision === 'review_required' ? 'sig-warn' : 'sig-off', 'eye', `Review requested from ${prNames(asked)}`, asked.join('\n'));
    else if (p.reviewDecision === 'review_required' && !approved.length) sig('sig-warn', 'eye', 'Review required', null);
    if (p.autoMerge) sig('sig-ok', 'merge', `Auto-merge (${p.autoMerge})`, `GitHub merges it (${p.autoMerge}) once its checks and reviews allow`);
    if (p.draft) sig('sig-off', 'pencil', 'Draft', 'Merging marks it ready for review first');
    if (p.detail) sig('sig-bad', 'alert', 'Last lookup failed', p.detail);
    return out;
  }

  // prWho names the session that made pull request x, where it runs and
  // what it is doing.
  function prWho(x) {
    const { a, host } = x;
    const k = stateKey(a);
    const doing = { needs_input: ['t-needs_input', 'needs input'], working: ['t-working', 'working'], starting: ['t-starting', 'starting'], limit: ['t-limit', 'usage limit'], failed: ['t-failed', 'failed'], exited: ['', 'ended'] }[k];
    return h('div', 'prv-who',
      logo(a.adapter),
      h('a', { class: 'trunc', href: chatHash(host, a.id), title: `Open the session ${label(a)}` }, label(a)),
      host ? h('span', 'nowrap', '· ' + hostName(host)) : null,
      doing ? h('span', 'nowrap ' + doing[0], '· ' + doing[1]) : null,
      x.also.length ? h('span', { class: 'nowrap', title: x.also.map((o) => label(o.a)).join('\n') }, `· +${plural(x.also.length, 'session')}`) : null);
  }

  function prvRow(x) {
    const { p } = x;
    const g = prGroup(p);
    const ui = PV.ui.get(p.url) || {};
    const gh = (href, title, ...kids) => h('a', { class: 'prv-diff', href, target: '_blank', rel: 'noopener noreferrer', title }, kids);
    const facts = [h('span', 'mono', `${p.repo}#${p.number}`)];
    if (p.headBranch) facts.push(h('span', { class: 'mono trunc', title: `${p.headBranch} → ${p.baseBranch}` }, `${p.headBranch} → ${p.baseBranch}`));
    if (p.changedFiles || p.additions || p.deletions) {
      facts.push(gh(p.url + '/files', 'Open the changes on GitHub', h('span', 'add', '+' + p.additions), ' ', h('span', 'del', '−' + p.deletions), ` · ${plural(p.changedFiles, 'file')}`));
    }
    if (p.commits) facts.push(gh(p.url + '/commits', 'Open the commits on GitHub', plural(p.commits, 'commit')));
    if (p.comments) facts.push(gh(p.url, 'Open the conversation on GitHub', plural(p.comments, 'comment')));
    if (p.state === 'merged' && p.mergedAtMs) facts.push(h('span', null, 'merged ', relTime(p.mergedAtMs, '', true)));
    else if (p.createdAtMs) facts.push(h('span', null, 'opened ', relTime(p.createdAtMs, '', true)));
    // Changed since it was opened: a push, a comment, a review.
    if (p.state === 'open' && p.updatedAtMs && p.updatedAtMs - (p.createdAtMs || 0) > 60000) facts.push(h('span', null, 'updated ', relTime(p.updatedAtMs, '', true)));

    const open = PV.open.has(p.url);
    const detID = 'prd-' + p.url.replace(/[^a-z0-9]+/gi, '-');
    const acts = h('div', 'prv-acts');
    if (admin) {
      acts.append(h('button', {
        type: 'button', class: 'btn sm prv-more', 'aria-expanded': String(open), 'aria-controls': open ? detID : null, 'data-focus': 'det-' + p.url,
        title: open ? 'Hide the details' : 'Show its description, checks, files, commits and conversation',
        onclick: () => {
          if (PV.open.has(p.url)) PV.open.delete(p.url);
          else {
            PV.open.add(p.url);
            // A lookup that failed is tried again.
            const st = PV.det.get(p.url);
            if (st && st.error && !st.loading) PV.det.set(p.url, { ...st, error: '', key: '' });
          }
          renderPulls();
        },
      }, icon('chevron-down'), h('span', 'prv-more-t', 'Details')));
    }
    acts.append(h('a', { class: 'btn sm', href: p.url, target: '_blank', rel: 'noopener noreferrer', title: `Open ${p.repo}#${p.number} on GitHub` }, icon('external'), 'GitHub'));
    if (admin && p.state === 'open') {
      const methods = p.mergeMethods && p.mergeMethods.length ? p.mergeMethods : ['squash', 'merge', 'rebase'];
      const method = methods.includes(ui.method) ? ui.method : methods[0];
      if (methods.length > 1) {
        acts.append(h('select', {
          class: 'select', 'aria-label': `Merge method for #${p.number}`, 'data-focus': 'method-' + p.url, disabled: !!ui.busy,
          onchange: (ev) => {
            PV.ui.set(p.url, { ...PV.ui.get(p.url), method: ev.target.value, armed: 0 });
            renderPulls();
          },
        }, methods.map((m) => h('option', { value: m, selected: m === method }, m))));
      }
      const armed = ui.armed && Date.now() - ui.armed < ARM_MS;
      const conflicts = p.mergeState === 'dirty';
      acts.append(h('button', {
        type: 'button', class: 'btn sm' + (armed ? ' armed' : g === 'ready' ? ' primary' : ''), 'data-focus': 'merge-' + p.url,
        disabled: !!ui.busy || conflicts,
        title: conflicts ? 'It has conflicts: resolve them first' : p.draft ? 'Marks the draft ready for review, then merges it on GitHub'
          : `Merge #${p.number} on GitHub (${method}${prDelete ? ', then delete its branch' : ''})`,
        onclick: () => {
          const cur = PV.ui.get(p.url) || {};
          if (!(cur.armed && Date.now() - cur.armed < ARM_MS)) {
            PV.ui.set(p.url, { ...cur, armed: Date.now() });
            renderPulls();
            setTimeout(() => renderPulls(), ARM_MS + 50);
            return;
          }
          mergeListed(x, method);
        },
      }, icon('merge'), ui.busy ? 'Merging…' : armed ? `Confirm ${method}` : 'Merge'));
    }
    const ic = g === 'done' ? (p.state === 'merged' ? 'merged' : 'closed') : g;
    return h('li', 'prv-row ' + ic + (open ? ' open' : ''),
      h('span', 'prv-ic', icon(p.state === 'merged' ? 'merge' : 'pr')),
      h('div', 'prv-main',
        h('div', 'prv-title', h('a', { href: p.url, target: '_blank', rel: 'noopener noreferrer', title: prTitle(p) }, p.title || `${p.repo}#${p.number}`),
          (p.labels || []).map((l) => [' ', h('span', 'prv-label', l)])),
        h('div', 'prv-facts', facts),
        h('div', 'prv-sigs', prSignals(p)),
        prWho(x)),
      acts,
      open && admin ? prvDetail(x, detID) : null);
  }

  // ------------------------------------------- a pull request in detail
  //
  // Details opens a pull request in its row: its description, checks,
  // files, commits and conversation, looked up on GitHub by the machine of
  // the session that carries it (GET .../agents/{id}/pull). They are looked
  // up again when its status shows it changed.

  const PRD_TABS = [['about', 'Description'], ['checks', 'Checks'], ['files', 'Files'], ['commits', 'Commits'], ['talk', 'Conversation']];

  // pullKey is what of a pull request's status tells its details changed.
  const pullKey = (p) => [p.state, p.updatedAtMs, p.checksPassed, p.checksFailed, p.checksPending, p.comments, p.commits].join('/');

  // noComments drops the HTML comments of GitHub's templates.
  const noComments = (s) => (s || '').replace(/<!--[\s\S]*?(?:-->|$)/g, '').trim();

  function prvDetail(x, id) {
    const { p } = x;
    const st = PV.det.get(p.url) || {};
    if (!st.loading && st.key !== pullKey(p)) queueMicrotask(() => loadPullDetail(x));
    const d = st.data;
    if (!d) {
      return h('div', { class: 'prv-det', id },
        st.error && st.key === pullKey(p) ? h('p', 'prv-note err', icon('alert'), st.error) : h('p', 'prv-note', h('span', 'spin'), 'Looking it up on GitHub…'));
    }
    const counts = { checks: d.checks.length, files: Math.max(p.changedFiles || 0, d.files.length), commits: d.commits.length, talk: d.comments.length };
    const tab = st.tab || (p.checks === 'failing' ? 'checks' : p.reviewDecision === 'changes_requested' ? 'talk' : 'about');
    const tabs = h('div', { class: 'seg prv-tabs', role: 'group', 'aria-label': `Details of #${p.number}` }, PRD_TABS.map(([k, text]) => h('button', {
      type: 'button', 'aria-pressed': String(k === tab), 'data-focus': `tab-${k}-${p.url}`,
      onclick: () => {
        PV.det.set(p.url, { ...PV.det.get(p.url), tab: k });
        renderPulls();
      },
    }, text, k === 'about' ? null : h('span', 'prv-n', String(counts[k])))));
    const pane = { about: prdAbout, checks: prdChecks, files: prdFiles, commits: prdCommits, talk: prdTalk }[tab](p, d);
    return h('div', { class: 'prv-det', id },
      h('div', 'prv-det-h', tabs,
        st.loading ? h('span', { class: 'spin', role: 'status', 'aria-label': 'Looking it up again' }) : null,
        st.error ? h('span', { class: 'prv-note err', title: st.error }, icon('alert'), 'Could not look it up again') : null),
      h('div', { class: 'prv-pane', tabindex: '0', 'aria-label': PRD_TABS.find(([k]) => k === tab)[1], 'data-pane': `${tab} ${p.url}` }, pane));
  }

  function prdAbout(p, d) {
    const body = noComments(d.body);
    return [
      d.author ? h('p', 'prv-by', 'Opened by ', h('b', null, d.author), p.createdAtMs ? [' ', relTime(p.createdAtMs, '', true)] : null) : null,
      body ? md(body) : h('p', 'prv-note', 'No description.'),
    ];
  }

  const CHECK_LOOK = { failed: ['x', 'sig-bad'], pending: ['clock', 'sig-warn'], passed: ['check', 'sig-ok'], skipped: ['check', 'sig-off'] };

  function prdChecks(p, d) {
    if (!d.checks.length) return h('p', 'prv-note', 'No checks ran on it.');
    return h('ul', 'prv-items', d.checks.map((c) => {
      const [ic, cls] = CHECK_LOOK[c.state] || CHECK_LOOK.skipped;
      let time = '';
      if (c.state === 'pending') time = c.startedAtMs ? elapsed(c.startedAtMs, 0) : 'queued';
      else if (c.state === 'skipped') time = 'skipped';
      else if (c.startedAtMs && c.completedAtMs >= c.startedAtMs) time = dur(c.completedAtMs - c.startedAtMs);
      const kids = [
        h('span', 'prv-st ' + cls, icon(ic)),
        h('span', 'prv-item-main', h('span', 'prv-item-t', c.name || 'check'), c.workflow ? h('span', 'prv-item-s', c.workflow) : null),
        h('span', 'prv-item-r', time),
      ];
      const title = `${c.name}: ${c.state}`;
      return h('li', null, c.url ? h('a', { class: 'prv-item', href: c.url, target: '_blank', rel: 'noopener noreferrer', title: title + ' · open on GitHub' }, kids) : h('div', { class: 'prv-item', title }, kids));
    }));
  }

  function prdFiles(p, d) {
    if (!d.files.length) return h('p', 'prv-note', 'No files changed.');
    const rows = d.files.map((f) => {
      const i = f.path.lastIndexOf('/');
      return h('li', null, h('a', { class: 'prv-item', href: p.url + '/files', target: '_blank', rel: 'noopener noreferrer', title: f.path },
        h('span', 'prv-item-main prv-path', i >= 0 ? h('span', 'prv-dir', f.path.slice(0, i + 1)) : null, f.path.slice(i + 1)),
        h('span', 'prv-item-r', h('span', 'add', '+' + f.additions), ' ', h('span', 'del', '−' + f.deletions))));
    });
    if (p.changedFiles > d.files.length) rows.push(h('li', 'prv-note prv-more-n', `${plural(p.changedFiles - d.files.length, 'more file')} on GitHub`));
    return h('ul', 'prv-items', rows);
  }

  function prdCommits(p, d) {
    if (!d.commits.length) return h('p', 'prv-note', 'No commits.');
    const rows = d.commits.slice().reverse().map((c) => h('li', null, h('a', { class: 'prv-item', href: `${p.url}/commits/${c.oid}`, target: '_blank', rel: 'noopener noreferrer', title: 'Open the commit on GitHub' },
      h('span', 'prv-st sig-off', icon('commit')),
      h('span', 'prv-item-main', h('span', 'prv-item-t', c.headline || c.oid), h('span', 'prv-item-s', c.author ? c.author + ' · ' : '', c.atMs ? relTime(c.atMs, '', true) : null)),
      h('span', 'prv-item-r mono', (c.oid || '').slice(0, 7)))));
    if (p.commits > d.commits.length) rows.push(h('li', 'prv-note prv-more-n', `${plural(p.commits - d.commits.length, 'older commit')} on GitHub`));
    return h('ul', 'prv-items', rows);
  }

  const REVIEW_LOOK = { approved: ['sig-ok', 'approved'], changes_requested: ['sig-bad', 'asked for changes'], commented: ['', 'reviewed'], dismissed: ['', 'review dismissed'] };

  function prdTalk(p, d) {
    if (!d.comments.length) return h('p', 'prv-note', 'No comments or reviews yet.');
    return h('ul', 'prv-talk', d.comments.slice().reverse().map((c) => {
      const [cls, did] = REVIEW_LOOK[c.review] || ['', 'commented'];
      const when = c.atMs ? relTime(c.atMs, '', true) : null;
      const body = noComments(c.body);
      return h('li', null,
        h('p', 'prv-talk-h', h('b', null, c.author || 'someone'), ' ', h('span', cls, did), when ? [' · ', c.url ? h('a', { href: c.url, target: '_blank', rel: 'noopener noreferrer', title: 'Open it on GitHub' }, when) : when] : null),
        body ? md(body) : null);
    }));
  }

  // loadPullDetail looks up pull request x in detail, through the session
  // that carries it, and keeps the status that came with it.
  async function loadPullDetail(x) {
    const { p, a, host } = x;
    const st = PV.det.get(p.url) || {};
    if (st.loading) return;
    PV.det.set(p.url, { ...st, loading: true });
    const base = host ? `/api/hosts/${encodeURIComponent(host)}/agents/` : '/api/agents/';
    try {
      const r = await api('GET', `${base}${encodeURIComponent(a.id)}/pull?pr=${encodeURIComponent(p.url)}`);
      const fresh = (r && r.pullRequest) || p;
      PV.det.set(p.url, { ...PV.det.get(p.url), loading: false, error: '', data: r.detail, key: pullKey(fresh) });
      const cur = findAgent(host, a.id);
      if (cur && r && r.pullRequest) putAgent(host, { ...cur, pullRequests: (cur.pullRequests || []).map((q) => (q.url === fresh.url ? fresh : q)) });
    } catch (e) {
      // An older fleet there answers 404 for the route.
      const old = e.status === 404 && host && !/pull request/i.test(e.message || '');
      PV.det.set(p.url, { ...PV.det.get(p.url), loading: false, error: old ? `Update fleet on ${hostName(host)} to see the details` : e.message || 'Could not look it up', key: pullKey(p) });
    }
    if (U.view === 'prs') renderPulls();
  }

  // renderPullsSoon draws the view again when what it shows changed (the
  // agents change all the time: states, chats).
  function renderPullsSoon() {
    if (U.view !== 'prs') return;
    if (pullsSig() !== PV.sig) renderPulls();
    autoRefreshPulls();
  }

  function pullsSig() {
    return JSON.stringify([admin, prDelete, PV.busy, PV.repo, PV.doneOpen,
      pullList().map((x) => [x.p, x.host, x.a.id, label(x.a), stateKey(x.a), x.also.length])]);
  }

  function renderPulls() {
    const main = $('main');
    const page = main.querySelector('.page');
    const top = page ? page.scrollTop : 0;
    const focused = main.contains(document.activeElement) ? document.activeElement.dataset.focus : '';
    // How far each open details pane was scrolled, kept across the redraw.
    const panes = new Map([...main.querySelectorAll('.prv-pane')].map((el) => [el.dataset.pane, el.scrollTop]));
    PV.sig = pullsSig();
    const lead = leadBtn();
    const all = pullList();
    const now = Date.now();
    const repos = [...new Set(all.filter((x) => prOpen(x.p)).map((x) => x.p.repo))].sort();
    if (PV.repo && !all.some((x) => x.p.repo === PV.repo)) PV.repo = '';
    const shown = all.filter((x) => !PV.repo || x.p.repo === PV.repo);
    const newest = (x, y) => (y.p.createdAtMs || 0) - (x.p.createdAtMs || 0);
    const open = shown.filter((x) => prOpen(x.p)).sort(newest);
    const done = shown.filter((x) => !prOpen(x.p) && now - (x.p.mergedAtMs || x.p.checkedAtMs || x.p.createdAtMs || 0) < PR_DONE_MS)
      .sort((x, y) => (y.p.mergedAtMs || y.p.checkedAtMs || 0) - (x.p.mergedAtMs || x.p.checkedAtMs || 0));
    const { ready } = prCounts(shown);
    const oldest = open.reduce((m, x) => (x.p.checkedAtMs ? Math.min(m, x.p.checkedAtMs) : m), Infinity);

    const sub = [open.length ? `${open.length} open` : 'None open'];
    if (ready) sub.push(`${ready} ready to merge`);
    const subEl = h('p', 'page-sub', sub.join(' · '),
      PV.busy ? ' · looking them up…' : oldest !== Infinity ? [' · looked up ', relTime(oldest, '', true)] : null);

    const acts = [];
    if (repos.length > 1) {
      acts.push(h('select', {
        class: 'select prv-repo', 'aria-label': 'Repository', 'data-focus': 'repo',
        onchange: (ev) => {
          PV.repo = ev.target.value;
          renderPulls();
        },
      }, h('option', { value: '', selected: !PV.repo }, 'All repositories'), repos.map((r) => h('option', { value: r, selected: r === PV.repo }, r))));
    }
    if (admin && open.length) {
      acts.push(h('label', { class: 'prv-del', title: 'Delete the branch on GitHub once its pull request is merged' },
        h('input', { type: 'checkbox', checked: prDelete, 'data-focus': 'del', onchange: (ev) => {
          prDelete = ev.target.checked;
          save('fleet.prDeleteBranch', prDelete);
          renderPulls();
        } }), 'Delete branch after merge'));
      acts.push(h('button', { type: 'button', class: 'btn', 'data-focus': 'refresh', disabled: PV.busy, onclick: () => refreshPulls(null, false) },
        PV.busy ? h('span', 'spin') : icon('refresh'), PV.busy ? 'Refreshing…' : 'Refresh'));
    }

    let body;
    if (!all.length) {
      body = h('div', 'no-chat prv-empty',
        h('span', 'big-ic', icon('pr', 'i-lg')),
        h('h2', null, S.snapshotDone ? 'No pull requests yet' : 'Loading…'),
        S.snapshotDone ? h('p', null, 'When a session opens a pull request (', h('code', 'mono', 'gh pr create'), '), it shows here with its checks and review, ready to merge.') : null);
    } else {
      body = [];
      for (const [g, title] of PR_GROUPS) {
        const items = open.filter((x) => prGroup(x.p) === g);
        if (!items.length) continue;
        body.push(h('section', { class: 'prv-sec ' + g, 'aria-label': title },
          h('h2', 'sec-title', title, h('span', 'muted', String(items.length))),
          h('ul', 'list-card prv-list', items.map(prvRow))));
      }
      if (!open.length) body.push(h('p', 'prv-none', PV.repo ? `Nothing open in ${PV.repo}.` : 'Nothing open: every pull request is merged or closed.'));
      if (done.length) {
        body.push(h('section', { class: 'prv-sec done', 'aria-label': 'Merged and closed' },
          h('h2', 'sec-title', h('button', {
            type: 'button', class: 'prv-toggle', 'aria-expanded': String(PV.doneOpen), 'data-focus': 'done',
            onclick: () => {
              PV.doneOpen = !PV.doneOpen;
              renderPulls();
            },
          }, icon('chevron-down'), 'Merged and closed'), h('span', 'muted', String(done.length))),
          PV.doneOpen ? h('ul', 'list-card prv-list', done.slice(0, PR_DONE_MAX).map(prvRow)) : null));
      }
    }

    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Pull requests')) : null,
      h('div', 'page', h('div', 'page-in',
        h('div', 'page-h',
          h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Pull requests'), subEl),
          acts.length ? h('div', 'page-acts prv-head-acts', acts) : null),
        body))));
    const p2 = main.querySelector('.page');
    if (p2) p2.scrollTop = top;
    for (const el of main.querySelectorAll('.prv-pane')) if (panes.get(el.dataset.pane)) el.scrollTop = panes.get(el.dataset.pane);
    // A details tab past the strip's edge (phones) scrolls into it.
    for (const t of main.querySelectorAll('.prv-tabs')) {
      const b = t.querySelector('[aria-pressed="true"]');
      const over = b ? b.getBoundingClientRect().right - t.getBoundingClientRect().right : 0;
      if (over > 0) t.scrollLeft += over + 4;
    }
    if (focused) main.querySelector(`[data-focus="${CSS.escape(focused)}"]`)?.focus();
  }

  // autoRefreshPulls refreshes the machines whose open pull requests are
  // over PR_STALE_MS old, each at most once in that time.
  function autoRefreshPulls() {
    if (!admin || PV.busy || document.hidden || U.view !== 'prs') return;
    const now = Date.now();
    const hosts = new Set();
    for (const x of pullList()) {
      if (!prOpen(x.p) || now - (x.p.checkedAtMs || 0) < PR_STALE_MS) continue;
      for (const o of [x, ...x.also]) if (now - (PV.auto.get(o.host) || 0) >= PR_STALE_MS) hosts.add(o.host);
    }
    if (hosts.size) refreshPulls([...hosts], true);
  }

  // refreshPulls has machines hosts (all with open pull requests if null)
  // look up their open pull requests now; quiet keeps failures to itself.
  async function refreshPulls(hosts, quiet) {
    if (!admin || PV.busy) return;
    if (!hosts) {
      const all = new Set();
      for (const x of pullList()) if (prOpen(x.p)) for (const o of [x, ...x.also]) all.add(o.host);
      hosts = [...all];
    }
    if (!hosts.length) return;
    PV.busy = true;
    const now = Date.now();
    for (const host of hosts) PV.auto.set(host, now);
    if (U.view === 'prs') renderPulls();
    const failed = [];
    await Promise.all(hosts.map(async (host) => {
      try {
        const r = await api('POST', host ? `/api/hosts/${encodeURIComponent(host)}/pulls/refresh` : '/api/pulls/refresh');
        for (const a of (r && r.agents) || []) putAgent(host, a);
      } catch (e) {
        failed.push((host ? hostName(host) : 'this machine') + (e.status === 404 ? ' (update fleet there)' : ''));
      }
    }));
    PV.busy = false;
    if (failed.length && !quiet) toast(`Could not look them up on ${failed.join(', ')}`, 'error');
    if (U.view === 'prs') renderPulls();
  }

  // mergeListed merges pull request x of the list, through the session
  // that carries it.
  async function mergeListed(x, method) {
    const { p, a, host } = x;
    PV.ui.set(p.url, { ...PV.ui.get(p.url), busy: true, armed: 0 });
    renderPulls();
    const base = host ? `/api/hosts/${encodeURIComponent(host)}/agents/` : '/api/agents/';
    try {
      const r = await api('POST', base + encodeURIComponent(a.id) + '/merge', { pullRequest: p.url, method, deleteBranch: prDelete });
      const merged = r && r.pullRequest;
      const cur = findAgent(host, a.id);
      if (cur && merged) putAgent(host, { ...cur, pullRequests: (cur.pullRequests || []).map((q) => (q.url === merged.url ? merged : q)) });
      toast(`Merged ${p.repo}#${p.number}`);
    } catch (e) {
      toast(`Could not merge #${p.number}: ${e.message}`, 'error');
    }
    PV.ui.set(p.url, { ...PV.ui.get(p.url), busy: false, armed: 0 });
    if (U.view === 'prs') renderPulls();
  }

  // -------------------------------------------------------- permissions
  //
  // #/permissions: the tool calls the sessions of every machine wait to be
  // allowed to make (a command, a file edit, a web page, an MCP tool), the
  // oldest first, each with Allow, Always allow (when the agent CLI offers
  // it: it also allows what it lists from now on) and Deny (with a word for
  // the agent). Sessions that wait for you another way (a question, a
  // dialog fleet cannot answer) follow. The chat of a session that waits
  // shows the same card above its message box.
  //
  // Agents carry their requests in short (anyone may watch the agents, and
  // what a call writes may be secret); the rest comes from
  // GET .../permissions, for the admin.

  const PERM_RETRY_MS = 3000;
  const PM = {
    detail: new Map(), // agent key + '/' + request id -> the request in full
    loading: new Set(), // agent keys whose requests are being fetched
    fetched: new Map(), // agent key -> when they were fetched last
    timers: new Map(), // agent key -> a fetch waiting for PERM_RETRY_MS
    ui: new Map(), // agent key + '/' + request id -> {busy, denying, note}
    sig: '', // what the view drew last: renderPermsSoon draws only changes
  };

  const agentAPI = (host, id, rest) =>
    (host ? `/api/hosts/${encodeURIComponent(host)}/agents/` : '/api/agents/') + encodeURIComponent(id) + '/' + rest;
  const permKey = (host, a, p) => agentKey(host, a.id) + '/' + p.id;

  // permList lists the requests of every live session, the oldest first; a
  // snoozed one's wait with it.
  function permList() {
    const out = [];
    for (const { a, host } of allAgents()) {
      if (isFinished(a) || isSnoozed(a)) continue;
      for (const p of a.permissions || []) out.push({ p, a, host });
    }
    return out.sort((x, y) => (x.p.askedAtMs || 0) - (y.p.askedAtMs || 0));
  }

  // otherWaiting lists the live sessions that wait for you without a
  // request fleet can answer.
  const otherWaiting = () => allAgents().filter(({ a }) => !isFinished(a) && !isSnoozed(a) && a.state === 'needs_input' && !(a.permissions || []).length);

  // permFull is request x.p in full once fetched, else as its agent carries
  // it (and the fetch starts).
  function permFull(x) {
    const full = PM.detail.get(permKey(x.host, x.a, x.p));
    if (full) return full;
    loadPerms(x.host, x.a.id);
    return x.p;
  }

  // loadPerms fetches the requests of agent id of host in full, at most
  // once in PERM_RETRY_MS, and draws them.
  async function loadPerms(host, id) {
    const k = agentKey(host, id);
    if (!admin || PM.loading.has(k) || PM.timers.has(k)) return;
    const wait = (PM.fetched.get(k) || 0) + PERM_RETRY_MS - Date.now();
    if (wait > 0) {
      PM.timers.set(k, setTimeout(() => {
        PM.timers.delete(k);
        repaintPerms(host, id);
      }, wait));
      return;
    }
    PM.loading.add(k);
    PM.fetched.set(k, Date.now());
    try {
      const r = await api('GET', agentAPI(host, id, 'permissions'));
      for (const key of PM.detail.keys()) if (key.startsWith(k + '/')) PM.detail.delete(key);
      for (const p of (r && r.permissions) || []) PM.detail.set(k + '/' + p.id, p);
    } catch {
      // Shown in short meanwhile; tried again on the next change.
    }
    PM.loading.delete(k);
    repaintPerms(host, id);
  }

  // repaintPerms draws the requests of agent id of host again, where they
  // show.
  function repaintPerms(host, id) {
    if (U.view === 'permissions') renderPerms();
    if (chat.open && chat.host === host && chat.id === id) {
      renderChatPerms();
      renderDialogCard();
      renderChatStatus();
    }
  }

  // renderPermNav puts the count on the Permissions link in the sidebar's
  // foot. The foot may be folded, and phones have none: while something
  // waits, the sidebar's "Needs you" card leads there too.
  function renderPermNav() {
    const live = new Set();
    for (const x of permList()) live.add(permKey(x.host, x.a, x.p));
    for (const key of PM.detail.keys()) if (!live.has(key)) PM.detail.delete(key);
    for (const key of PM.ui.keys()) if (!live.has(key)) PM.ui.delete(key);
    const n = live.size;
    const say = n ? `${plural(n, 'request')} waiting` : 'nothing waiting';
    const el = $('perm-nav');
    if (!el) return;
    el.setAttribute('aria-current', U.view === 'permissions' ? 'page' : 'false');
    el.setAttribute('aria-label', `Permissions, ${say}`);
    el.title = `Permissions: ${say}`;
    const c = el.querySelector('.nav-n');
    c.textContent = n ? String(n) : '';
    c.classList.toggle('wait', n > 0);
  }

  // What a tool asks to do, by its name.
  const PERM_TOOLS = [
    [/^(Bash|PowerShell|Monitor)$/, 'terminal', 'Run a command', 'Run'],
    [/^(Edit|MultiEdit)$/, 'pencil', 'Edit a file', 'Allow'],
    [/^Write$/, 'pencil', 'Write a file', 'Allow'],
    [/^NotebookEdit$/, 'pencil', 'Edit a notebook', 'Allow'],
    [/^WebFetch$/, 'globe', 'Fetch a web page', 'Allow'],
    [/^WebSearch$/, 'search', 'Search the web', 'Allow'],
    [/^Read$/, 'file', 'Read a file', 'Allow'],
    [/^(Glob|Grep|LS)$/, 'search', 'Search files', 'Allow'],
    [/^ExitPlanMode$/, 'checklist', 'Approve the plan', 'Approve'],
  ];

  function permWhat(p) {
    for (const [re, ic, text, yes] of PERM_TOOLS) if (re.test(p.tool || '')) return { ic, text, yes };
    const m = /^mcp__(.+?)__(.+)$/.exec(p.tool || '');
    if (m) return { ic: 'layers', text: `Use ${m[2].replace(/_/g, ' ')} (${m[1]})`, yes: 'Allow' };
    return { ic: 'alert', text: `Use ${p.tool || 'a tool'}`, yes: 'Allow' };
  }

  // permBody shows what the call runs, changes or sends.
  function permBody(p) {
    if (!p.body) return null;
    if (p.bodyKind === 'diff') {
      return h('div', { class: 'perm-body diff', role: 'group', 'aria-label': 'The change' }, p.body.split('\n').map((l) => {
        const mark = l[0];
        const sign = mark === '+' || mark === '-';
        return h('div', 'dr' + (mark === '+' ? ' add' : mark === '-' ? ' del' : ''),
          h('span', { class: 'sg', 'aria-hidden': 'true' }, sign ? mark : ''),
          h('span', 'lc', sign || mark === ' ' ? l.slice(1) : l));
      }));
    }
    return h('pre', 'perm-body ' + (p.bodyKind || 'text'), p.body);
  }

  // permWho names the session that asks, where it runs and in what folder.
  function permWho(x) {
    const { a, host } = x;
    const folder = baseName(folderOf(a));
    return h('div', 'prv-who perm-who',
      logo(a.adapter),
      h('a', { class: 'trunc', href: chatHash(host, a.id), title: `Open the session ${label(a)}` }, label(a)),
      host ? h('span', 'nowrap', '· ' + hostName(host)) : null,
      folder ? h('span', { class: 'nowrap', title: folderOf(a) }, '· ' + folder) : null);
  }

  // permCard is request x.p of session x.a with its answers; listed (the
  // view) names the session, else (the chat) a bar says who asks.
  function permCard(x, listed, more) {
    const { a, host } = x;
    const p = permFull(x);
    const k = permKey(host, a, p);
    const ui = PM.ui.get(k) || {};
    const what = permWhat(p);
    const full = PM.detail.has(k);
    const set = (o) => {
      PM.ui.set(k, { ...(PM.ui.get(k) || {}), ...o });
      repaintPerms(host, a.id);
    };

    const head = h('div', 'perm-h',
      h('span', 'perm-ic', icon(what.ic)),
      h('div', 'perm-ht',
        h('div', 'perm-what', h('span', null, what.text), p.subagent ? h('span', { class: 'perm-tag', title: `Subagent ${p.subagent}` }, 'subagent') : null),
        p.target ? h('div', { class: 'perm-target', title: p.target }, p.target) : null),
      p.askedAtMs ? relTime(p.askedAtMs, 'perm-time', true) : null);

    let detail;
    if (full) detail = [p.description ? h('p', 'perm-desc', p.description) : null, permBody(p)];
    else detail = h('pre', 'perm-body text', p.summary || p.tool);

    const busy = ui.busy || '';
    const acts = [];
    let always = null;
    if (ui.denying) {
      const note = h('textarea', {
        class: 'input perm-note', rows: 2, 'data-focus': 'note-' + k, disabled: !!busy,
        placeholder: 'Tell the agent why, or what to do instead (optional)', 'aria-label': 'Why you deny it (optional)',
        oninput: (ev) => PM.ui.set(k, { ...(PM.ui.get(k) || {}), note: ev.target.value }),
        onkeydown: (ev) => {
          if (ev.key === 'Enter' && (ev.metaKey || ev.ctrlKey)) {
            ev.preventDefault();
            permit(x, p, false, false);
          } else if (ev.key === 'Escape') {
            ev.stopPropagation();
            set({ denying: false });
          }
        },
      });
      note.value = ui.note || '';
      acts.push(note, h('div', 'perm-btns',
        h('button', { type: 'button', class: 'btn sm danger', 'data-focus': 'deny-send-' + k, disabled: !!busy, onclick: () => permit(x, p, false, false) },
          busy === 'deny' ? h('span', 'spin') : icon('x'), busy === 'deny' ? 'Denying…' : p.tool === 'ExitPlanMode' ? 'Keep planning' : 'Deny'),
        h('button', { type: 'button', class: 'btn sm', 'data-focus': 'deny-cancel-' + k, disabled: !!busy, onclick: () => set({ denying: false }) }, 'Back')));
    } else if (admin && full) {
      acts.push(h('div', 'perm-btns',
        h('button', { type: 'button', class: 'btn sm primary', 'data-focus': 'allow-' + k, disabled: !!busy, onclick: () => permit(x, p, true, false) },
          busy === 'allow' ? h('span', 'spin') : icon('check'), busy === 'allow' ? 'Allowing…' : what.yes),
        (p.always || []).length ? h('button', {
          type: 'button', class: 'btn sm', 'data-focus': 'always-' + k, disabled: !!busy, onclick: () => permit(x, p, true, true),
          title: 'Also allows from now on: ' + p.always.join('; '),
        }, busy === 'always' ? h('span', 'spin') : null, busy === 'always' ? 'Allowing…' : 'Always allow') : null,
        h('button', { type: 'button', class: 'btn sm', 'data-focus': 'deny-' + k, disabled: !!busy, onclick: () => {
          set({ denying: true });
          document.querySelector(`[data-focus="${CSS.escape('note-' + k)}"]`)?.focus();
        } }, p.tool === 'ExitPlanMode' ? 'Keep planning…' : 'Deny…')));
      if ((p.always || []).length) {
        always = h('div', 'perm-always', h('span', null, h('strong', null, 'Always allow'), ' also allows from now on:'),
          p.always.length === 1 ? h('span', 'perm-rule', p.always[0]) : h('ul', null, p.always.map((t) => h('li', 'perm-rule', t))));
      }
    } else if (admin) {
      acts.push(h('p', 'perm-wait', h('span', 'spin'), 'Reading the request…'));
    }

    const body = h('div', 'perm-in', head, listed ? permWho(x) : null, detail, always, acts.length ? h('div', 'perm-acts', acts) : null);
    if (listed) return h('article', { class: 'perm listed', 'aria-label': `${what.text}: ${p.summary || p.tool}` }, body);
    return h('section', { class: 'perm in-chat', 'aria-label': `${AGENT_NAMES[a.adapter] || 'The agent'} asks permission` },
      h('div', 'dlgcard-h', icon('shield'),
        h('span', 'grow trunc', `${AGENT_NAMES[a.adapter] || 'The agent'} asks permission` + (more > 1 ? ` · 1 of ${more}` : '')),
        h('button', { type: 'button', class: 'btn sm', onclick: () => openInsp('terminal') }, 'Terminal')),
      body);
  }

  // permit answers request p of x.a: allow (always: what it lists from now
  // on too) or deny, with the note typed for the agent.
  async function permit(x, p, allow, always) {
    const { a, host } = x;
    const k = permKey(host, a, p);
    const ui = PM.ui.get(k) || {};
    if (ui.busy) return;
    PM.ui.set(k, { ...ui, busy: allow ? (always ? 'always' : 'allow') : 'deny' });
    repaintPerms(host, a.id);
    const message = allow ? '' : (ui.note || '').trim();
    let gone = false;
    try {
      await api('POST', agentAPI(host, a.id, 'permit'), { permission: p.id, allow, always, message });
      gone = true;
      if (U.view === 'permissions') toast(`${allow ? 'Allowed' : 'Denied'}: ${p.summary || p.tool}`);
    } catch (e) {
      if (e.status === 404) {
        gone = true;
        toast('It was answered already, or the agent no longer asks', 'warn');
      } else toast(`Could not answer: ${e.message}`, 'error');
    }
    if (!gone) {
      PM.ui.set(k, { ...(PM.ui.get(k) || {}), busy: '' });
      repaintPerms(host, a.id);
      return;
    }
    PM.ui.delete(k);
    PM.detail.delete(k);
    // The daemon has the agent work again unless another dialog waits;
    // its update follows.
    const cur = findAgent(host, a.id);
    if (!cur) return repaintPerms(host, a.id);
    const left = (cur.permissions || []).filter((q) => q.id !== p.id);
    const state = !left.length && cur.state === 'needs_input' && cur.stateDetail === p.summary ? 'working' : cur.state;
    putAgent(host, { ...cur, permissions: left, state, stateDetail: state === cur.state ? cur.stateDetail : '' });
  }

  // focusState notes the element of box with a data-focus that has the
  // focus, and its caret; refocus puts it back after box was drawn again.
  function focusState(box) {
    const el = document.activeElement;
    if (!el || !box.contains(el) || !el.dataset.focus) return null;
    return { key: el.dataset.focus, start: el.selectionStart, end: el.selectionEnd };
  }

  function refocus(box, f) {
    if (!f) return;
    const el = box.querySelector(`[data-focus="${CSS.escape(f.key)}"]`);
    if (!el || el.disabled) return;
    el.focus({ preventScroll: true });
    if (f.start != null && el.setSelectionRange) {
      try {
        el.setSelectionRange(f.start, f.end);
      } catch {}
    }
  }

  function renderPermsSoon() {
    if (U.view === 'permissions' && permsSig() !== PM.sig) renderPerms();
  }

  function permsSig() {
    return JSON.stringify([admin, S.snapshotDone,
      permList().map((x) => {
        const k = permKey(x.host, x.a, x.p);
        const ui = PM.ui.get(k) || {};
        return [k, x.p.summary, label(x.a), x.a.adapter, folderOf(x.a), PM.detail.has(k), ui.busy || '', !!ui.denying];
      }),
      otherWaiting().map(({ a, host }) => [agentKey(host, a.id), label(a), a.stateDetail])]);
  }

  function renderPerms() {
    const main = $('main');
    if (!admin) return lockedView(main);
    const page = main.querySelector('.page');
    const top = page ? page.scrollTop : 0;
    const f = focusState(main);
    PM.sig = permsSig();
    const lead = leadBtn();
    const list = permList();
    const others = otherWaiting();
    const sub = h('p', 'page-sub', list.length ? `${plural(list.length, 'request')} waiting for you` : 'Nothing waits to be allowed');

    let body;
    if (!list.length && !others.length) {
      body = h('div', 'no-chat prv-empty',
        h('span', 'big-ic', icon('shield', 'i-lg')),
        h('h2', null, S.snapshotDone ? 'Nothing to allow' : 'Loading…'),
        S.snapshotDone ? h('p', null, 'When a session asks to run a command, change a file or use a tool it may not use on its own, it waits here until you allow it.') : null);
    } else {
      body = [];
      if (list.length) body.push(h('div', 'perm-list', list.map((x) => permCard(x, true))));
      if (others.length) {
        body.push(h('section', { class: 'prv-sec', 'aria-label': 'Also waiting for you' },
          h('h2', 'sec-title', 'Also waiting for you', h('span', 'muted', String(others.length))),
          h('ul', 'list-card prv-list', others.map(({ a, host }) => h('li', null,
            h('a', { class: 'perm-other', href: chatHash(host, a.id) },
              avatar(a, host),
              h('div', 'row-main', h('div', 'row-name', label(a)), h('div', 'attn-q', a.stateDetail || 'Waits in its terminal')),
              h('span', 'attn-go', 'Answer')))))));
      }
    }

    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Permissions')) : null,
      h('div', 'page', h('div', 'page-in perm-page',
        h('div', 'page-h', h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Permissions'), sub)),
        body))));
    const p2 = main.querySelector('.page');
    if (p2) p2.scrollTop = top;
    refocus(main, f);
  }

  // permShown: the open session waits on a request answered in its card.
  const permShown = () => admin && chatLive() && !!(chat.agent.permissions || []).length;

  // renderChatPerms shows the first request the open session waits on,
  // with its answers, above the message box; the terminal's dialog card
  // steps back meanwhile.
  function renderChatPerms() {
    if (!C.perm) return;
    const ps = permShown() ? chat.agent.permissions : [];
    const x = ps.length ? { p: ps[0], a: chat.agent, host: chat.host } : null;
    let sig = '';
    if (x) {
      const k = permKey(x.host, x.a, x.p);
      const ui = PM.ui.get(k) || {};
      sig = JSON.stringify([k, ps.length, PM.detail.has(k), ui.busy || '', !!ui.denying]);
    }
    if (C.permSig === sig) return;
    C.permSig = sig;
    const f = focusState(C.perm);
    fill(C.perm, x ? permCard(x, false, ps.length) : null);
    refocus(C.perm, f);
  }

  // limitAction posts body to the open session's resume route: resume now,
  // or switch auto-resume after a usage limit.
  async function limitAction(btn, body, done) {
    const { host, id } = chat;
    btn.disabled = true;
    try {
      const r = await api('POST', chatAPI('resume'), body);
      if (r && r.agent) putAgent(host, r.agent);
      toast(`${label((r && r.agent) || { id })}: ${done}`);
    } catch (e) {
      btn.disabled = false;
      toast(`Could not resume: ${e.message}`, 'error');
    }
  }

  // -------------------------------------------------------------- the board
  //
  // #/board: the tasks and threads the whole fleet shares, kept by one of
  // its machines (internal/board), as lists: what needs an answer, what is
  // worked on, what is ready, what waits for other tasks, the threads, and
  // what is finished (folded). #/board/<id> is one of them with its thread.
  //
  // The daemon says in short how the board is and when it changed (the
  // "board" message, S.board); the page reads the rest over POST
  // /api/board, a BoardRequest (fleet.proto) as JSON, for the admin.

  const BOARD_OPEN = ['BLOCKED', 'CLAIMED', 'READY', 'WAITING'];
  const BOARD_DONE = ['COMPLETED', 'FAILED', 'CANCELED'];
  const BOARD_DONE_MAX = 100; // finished tasks read; more to filter them
  const BOARD_DONE_FILTER_MAX = 500;
  const BOARD_WAIT_MS = 700; // between two reads while the board keeps changing
  const BOARD_ALL = { project: '', at: '', by: '' }; // no filter
  const BD = {
    lists: null, // {tasks, talk, projects} as read last
    done: null, // the finished tasks, once their section was opened
    doneOpen: false,
    project: load('fleet.boardProject', ''), // the filter: the project shown, '' all,
    at: load('fleet.boardAt', ''), // the machine: its server id, 'none' for unassigned tasks, '' all,
    by: load('fleet.boardBy', ''), // and who made it (boardBy), '' anyone
    error: '', // why the lists could not be read
    rev: -1, // the board's revision they were read at
    loading: false,
    again: false, // it changed while it was read
    timer: 0,
    top: 0, // how far the lists were scrolled, for the way back
    threads: new Map(), // id -> {data (thread), error}
    drafts: new Map(), // 'say ' or 'ask ' and the thread's id -> what is typed there
    machines: [], // the machines that take part, with their roots and agents
    sending: new Map(), // where files go (a thread's id, a project) -> what the upload says
    saved: new Map(), // file id -> the File fetched, waiting for a tap (iOS)
  };

  const boardOp = (op) => api('POST', '/api/board', op);
  const boardStates = (names) => names.map((s) => 'BOARD_TASK_STATE_' + s);
  const taskState = (k) => (k.state || '').replace('BOARD_TASK_STATE_', '').toLowerCase();

  // boardTitle is a thread's first line without Markdown's signs.
  function boardTitle(th) {
    const line = (th.text || '').split('\n').find((l) => l.trim()) || '';
    return line.trim().replace(/^#+\s*/, '').replace(/[*_`]{1,3}([^*_`]+)[*_`]{1,3}/g, '$1') || '#' + th.id;
  }

  // boardHost is the key of a machine of the board among the dashboard's.
  const boardHost = (machineId) => (S.server && machineId === S.server.id ? '' : machineId || '');
  const boardMachine = (id, name) => {
    pickerHosts();
    return hostsMemo.names.get(boardHost(id)) || (name || '').split('.')[0] || 'a machine';
  };

  // boardWho names who wrote or works: an agent with its logo, linked to
  // its session while that is known (not in a row, which is a link
  // itself), a person as name@machine.
  function boardWho(a, plain) {
    if (!a) return h('span', null, 'fleet');
    if (!a.agentId) return h('span', 'bd-who', (a.name || 'someone') + (a.machine ? '@' + boardMachine(a.machineId, a.machine) : ''));
    const host = boardHost(a.machineId);
    const known = findAgent(host, a.agentId);
    // By its name, not its title: what @name and the CLI take.
    const kids = [logo(a.adapter || (known && known.adapter)), a.name || a.agentId];
    const at = host ? [' on ', boardMachine(a.machineId, a.machine)] : null;
    return h('span', 'bd-who', known && !plain ? h('a', { href: chatHash(host, a.agentId), title: `Open its session: ${label(known)}` }, kids) : kids, at);
  }

  // boardTarget says who a task is kept for.
  function boardTarget(t) {
    const m = boardMachine(t.machineId, t.machine);
    if (t.agentId) return (t.agent || t.agentId) + (boardHost(t.machineId) ? ' on ' + m : '');
    return m + ':' + (t.root || t.folder || '') + (t.path && t.path !== '.' ? '/' + t.path : '');
  }

  const TASK_LOOK = {
    blocked: ['alert', 'Needs an answer', 'needs_input'],
    claimed: ['play', 'In work', 'working'],
    ready: ['checklist', 'Ready', 'exited'],
    waiting: ['clock', 'Waiting', 'exited'],
    completed: ['check', 'Done', 'done'],
    failed: ['x', 'Failed', 'failed'],
    canceled: ['x', 'Canceled', 'exited'],
  };
  const BOARD_GROUPS = [['blocked', 'Needs an answer'], ['claimed', 'In work'], ['ready', 'Ready'], ['waiting', 'Waiting for other tasks']];

  // boardOpen counts the open tasks, and those that need an answer.
  function boardOpen() {
    const n = (S.board && S.board.tasks) || {};
    return { open: BOARD_OPEN.reduce((sum, s) => sum + (n[s.toLowerCase()] || 0), 0), asks: n.blocked || 0 };
  }

  // renderBoardNav puts the count of open tasks on the sidebar's Board
  // links, amber while one needs an answer. Phones have the link once a
  // machine keeps a board.
  function renderBoardNav() {
    const { open, asks } = boardOpen();
    const say = open ? `${plural(open, 'open task')}` + (asks ? `, ${asks} ${asks === 1 ? 'needs' : 'need'} an answer` : '') : 'no open tasks';
    for (const id of ['board-nav', 'board-nav-phone']) {
      const el = $(id);
      if (!el) continue;
      if (id === 'board-nav-phone') el.hidden = !(S.board && S.board.keeperId);
      el.setAttribute('aria-current', U.view === 'board' ? 'page' : 'false');
      el.setAttribute('aria-label', 'Board, ' + say);
      el.title = 'Board: ' + say;
      const n = el.querySelector('.nav-n');
      n.textContent = open ? String(open) : '';
      n.classList.toggle('wait', asks > 0);
    }
  }

  // boardChanged reads the board again, at most every BOARD_WAIT_MS.
  function boardChanged() {
    if (!S.board || (S.board.rev === BD.rev && !S.board.error === !BD.error)) return void renderBoard();
    if (BD.timer) return;
    BD.timer = setTimeout(() => {
      BD.timer = 0;
      if (U.view === 'board') loadBoard();
    }, BD.rev < 0 ? 0 : BOARD_WAIT_MS);
  }

  // loadBoard reads what the view shows: the thread open, or the lists.
  async function loadBoard() {
    if (!admin || !S.board || !S.board.keeperId) return;
    if (BD.loading) {
      BD.again = true;
      return;
    }
    BD.loading = true;
    BD.again = false;
    const rev = S.board.rev;
    const id = U.thread;
    try {
      if (id) {
        const r = await boardOp({ read: { id } });
        BD.threads.set(id, { data: r.threads[0], error: '' });
      } else {
        const list = (kind, states, limit) => boardOp({ list: { kind, states, limit } }).then((r) => r.threads || []);
        const [tasks, talk, projects, done, files] = await Promise.all([
          list('KIND_TASKS', boardStates(BOARD_OPEN), 500),
          list('KIND_THREADS', [], 200),
          boardOp({ projects: {} }).then((r) => r.projects || []),
          BD.doneOpen ? list('KIND_TASKS', boardStates(BOARD_DONE), boardFiltered() ? BOARD_DONE_FILTER_MAX : BOARD_DONE_MAX) : null,
          // A keeper from before files knows none.
          boardOp({ file: { action: 'BOARD_FILE_ACTION_LIST' } }).then((r) => r.files || [], () => []),
        ]);
        BD.lists = { tasks, talk, projects, files };
        BD.done = done;
      }
      BD.error = '';
    } catch (e) {
      if (id) BD.threads.set(id, { ...BD.threads.get(id), error: e.message });
      else BD.error = e.message;
    }
    BD.rev = rev;
    BD.loading = false;
    if (U.view !== 'board') return;
    renderBoard();
    if (BD.again || id !== U.thread) loadBoard();
  }

  // boardAct changes the task or thread shown with op and reads it again;
  // btn shows it is busy with text.
  async function boardAct(op, btn, text) {
    const undo = btn ? teamBusy(btn, text) : null;
    try {
      const r = await boardOp(op);
      if (U.view === 'board') loadBoard();
      return r;
    } catch (e) {
      if (undo) undo();
      throw e;
    }
  }

  const boardTaskOp = (id, action, o) => ({ task: { id, action: 'BOARD_ACTION_' + action, ...o } });

  function boardRow(th) {
    const k = th.task;
    const st = k ? taskState(k) : 'talk';
    const facts = [h('span', 'mono', '#' + th.id)];
    if (th.project !== BD.project) facts.push(h('span', null, th.project));
    if (k && k.holder) facts.push(boardWho(k.holder, true));
    else if (k && k.assignee) facts.push(h('span', null, 'for ' + boardTarget(k.assignee)));
    else if (!k) facts.push(h('span', null, 'by ', boardWho(th.author, true)));
    // The agent that has others do it, unless the filter names it already.
    if (k && th.author && th.author.agentId && !BD.by && (k.holder || {}).agentId !== th.author.agentId) {
      facts.push(h('span', { class: 'bd-from', title: 'Made by ' + boardMaker(boardBy(th.author), th.author) }, icon('coordinator'), 'from ' + (th.author.name || th.author.agentId)));
    }
    if (st === 'waiting' && k.openNeeds) facts.push(h('span', null, 'after ' + k.openNeeds.map((n) => '#' + n).join(', ')));
    if (th.replies) facts.push(h('span', null, plural(th.replies, 'comment')));
    const ask = st === 'blocked' ? h('p', 'bd-ask', k.detail)
      : k && k.startDetail && BOARD_OPEN.includes(st.toUpperCase()) ? h('p', 'bd-start', k.startDetail)
        : st === 'failed' && k.detail ? h('p', 'bd-fail', k.detail) : null;
    return h('li', 'bd-row ' + st, h('a', { href: '#/board/' + th.id, 'data-focus': 'th-' + th.id },
      h('span', 'prv-ic', icon(k ? TASK_LOOK[st][0] : 'message')),
      h('span', 'bd-main', h('span', 'bd-title', boardTitle(th)), ask, h('span', 'prv-facts', facts)),
      relTime(Number((k && k.doneAtMs) || th.updatedAtMs || th.createdAtMs), 'bd-time')));
  }

  // boardAt is the machine a task belongs to: where it is worked on or was
  // finished, else where it is kept for; 'none' while it is anyone's. A
  // thread that is no task belongs to the machine it was started on.
  function boardAt(th) {
    const k = th.task;
    const a = k ? k.holder || k.assignee : th.author;
    return (a && a.machineId) || 'none';
  }

  // boardBy is the key of who made a task or thread: machine and agent id,
  // or '@' and the name of a person.
  const boardBy = (a) => (a ? (a.machineId || '') + '/' + (a.agentId || '@' + (a.name || '')) : '');

  // boardShown tells whether th passes the filter: a project (with those
  // below it, "shop/checkout"), a machine and who made it, '' for all.
  function boardShown(th, project, at, by) {
    return (!project || th.project === project || th.project.startsWith(project + '/')) && (!at || boardAt(th) === at) && (!by || boardBy(th.author) === by);
  }
  const boardFiltered = () => !!(BD.project || BD.at || BD.by);

  // boardMaker names who a boardBy key stands for; a is one of its authors.
  function boardMaker(by, a) {
    const [machine, id] = by.split('/');
    const known = findAgent(boardHost(machine), id);
    const name = (a && a.name) || (known && known.name) || id.replace(/^@/, '');
    return name + (id.startsWith('@') ? '@' + boardMachine(machine, a && a.machine) : boardHost(machine) ? ' on ' + boardMachine(machine, a && a.machine) : '');
  }

  // boardFilter sets parts of the filter and draws the lists with it.
  function boardFilter(set) {
    if (PANE) return PANE.boardFilter(set);
    Object.assign(BD, set);
    save('fleet.boardProject', BD.project);
    save('fleet.boardAt', BD.at);
    save('fleet.boardBy', BD.by);
    if (U.view !== 'board') return; // it is read when it opens
    if (BD.doneOpen && BD.done && BD.done.length >= BOARD_DONE_MAX) loadBoard();
    renderBoard();
  }

  // boardFilters are the choices of project, machine and maker, each with
  // how many open tasks it leaves beside the others. The makers are those
  // who made tasks, the one with the most open ones first.
  function boardFilters(L) {
    const all = [...L.tasks, ...L.talk, ...(BD.done || [])];
    const names = L.projects.map((p) => p.name);
    if (BD.project && !names.includes(BD.project)) BD.project = '';
    const machines = new Map();
    for (const th of all) {
      const k = th.task;
      const a = k ? k.holder || k.assignee : th.author;
      if (a && a.machineId) machines.set(a.machineId, boardMachine(a.machineId, a.machine));
    }
    // The one chosen stays, also once it has nothing left.
    if (BD.at && BD.at !== 'none' && !machines.has(BD.at)) machines.set(BD.at, boardMachine(BD.at, ''));
    const makers = new Map();
    for (const th of all) if (th.task && th.author) makers.set(boardBy(th.author), th.author);
    if (BD.by && !makers.has(BD.by)) makers.set(BD.by, null);
    const left = (project, at, by) => L.tasks.filter((th) => boardShown(th, project, at, by)).length;
    const count = (...f) => {
      const n = left(...f);
      return n ? ` (${n})` : '';
    };
    const byOpen = [...makers].map(([k, a]) => [k, boardMaker(k, a), left(BD.project, BD.at, k)]).sort((x, y) => y[2] - x[2] || x[1].localeCompare(y[1]));
    const pick = (key, what, all, opts) => h('select', {
      class: 'select prv-repo bd-pick' + (BD[key] ? ' on' : ''), 'aria-label': what, 'data-focus': 'pick-' + key,
      onchange: (ev) => boardFilter({ [key]: ev.target.value }),
    }, h('option', { value: '', selected: !BD[key] }, all), opts.map(([v, text]) => h('option', { value: v, selected: v === BD[key] }, text)));
    const byName = [...machines].sort((x, y) => x[1].localeCompare(y[1]));
    return [
      names.length ? pick('project', 'Project', 'All projects', names.map((n) => [n, n + count(n, BD.at, BD.by)])) : null,
      all.length || BD.at ? pick('at', 'Machine', 'All machines', [...byName, ['none', 'Unassigned']].map(([id, n]) => [id, n + count(BD.project, id, BD.by)])) : null,
      makers.size ? pick('by', 'Made by', 'Made by anyone', byOpen.map(([k, n, open]) => [k, n + (open ? ` (${open})` : '')])) : null,
      boardFiltered() ? h('button', { type: 'button', class: 'btn ghost bd-clear', 'data-focus': 'clear', onclick: () => boardFilter(BOARD_ALL) }, 'Clear') : null,
    ];
  }

  function renderBoard() {
    const main = $('main');
    if (!admin) return lockedView(main);
    if (U.thread) return renderBoardThread();
    const page = main.querySelector('.bd-lists');
    if (page) BD.top = page.scrollTop;
    const f = focusState(main);
    const lead = leadBtn();
    const b = S.board;
    const kept = b && b.keeperId;
    const L = BD.lists;
    const { open, asks } = boardOpen();
    const picks = kept && L ? boardFilters(L) : [];
    const filtered = boardFiltered() && kept && L;
    const shown = (th) => boardShown(th, BD.project, BD.at, BD.by);
    const sub = [];
    if (kept) {
      if (filtered) sub.push(`${L.tasks.filter(shown).length} of ${plural(L.tasks.length, 'open task')}`);
      else if (open || !b.error) sub.push(open ? plural(open, 'open task') : 'No open tasks');
      if (asks) sub.push(`${asks} ${asks === 1 ? 'needs' : 'need'} an answer`);
      sub.push((sub.length ? 'kept on ' : 'Kept on ') + boardMachine(b.keeperId, b.keeper));
    } else if (b) sub.push('Tasks and threads the whole fleet shares');

    const acts = [];
    if (kept && L) {
      acts.push(...picks, h('button', { type: 'button', class: 'btn primary', 'data-focus': 'new', onclick: () => boardTaskDialog() }, icon('plus'), 'New task'));
    }

    let body;
    const empty = (ic, title, ...kids) => h('div', 'no-chat prv-empty', h('span', 'big-ic', icon(ic, 'i-lg')), h('h2', null, title), kids);
    if (!b) body = empty('checklist', 'Loading…');
    else if (!kept) {
      const here = hostName('');
      const btn = h('button', { type: 'button', class: 'btn primary', onclick: async () => {
        try {
          await boardAct({ keep: {} }, btn, 'Setting it up…');
        } catch (e) {
          toast(e.message, 'error');
        }
      } }, `Keep it on ${here}`);
      body = empty('checklist', 'No board yet',
        h('p', null, 'Agents and people of every machine share projects, tasks and threads on it. One machine keeps it, best one that is always on; the others find it by themselves.'),
        btn, h('p', 'field-hint', 'For another machine: run ', h('code', 'mono', 'fleet board host --here'), ' there.'));
    } else {
      const why = b.error || BD.error;
      body = [why ? h('p', 'tm-callout warn bd-why', why) : null];
      if (!L) body.push(why ? null : h('p', 'prv-none', 'Loading…'));
      else {
        const tasks = L.tasks.filter(shown);
        const talk = L.talk.filter(shown);
        // A question the filter hides still waits for an answer.
        const hidden = L.tasks.filter((th) => taskState(th.task) === 'blocked' && !shown(th)).length;
        if (hidden) {
          body.push(h('p', 'bd-hidden', icon('alert'), h('span', null, `${plural(hidden, 'task')} outside this filter ${hidden === 1 ? 'needs' : 'need'} an answer. `,
            h('button', { type: 'button', class: 'link-btn', 'data-focus': 'show-all', onclick: () => boardFilter(BOARD_ALL) }, 'Show all'))));
        }
        const sec = (cls, title, items, n) => h('section', { class: 'prv-sec ' + cls, 'aria-label': typeof title === 'string' ? title : 'Finished' },
          h('h2', 'sec-title', title, n ? h('span', 'muted', String(n)) : null),
          items ? h('ul', 'list-card prv-list', items.map(boardRow)) : null);
        for (const [st, title] of BOARD_GROUPS) {
          const items = tasks.filter((th) => taskState(th.task) === st);
          if (items.length) body.push(sec(st, title, items, items.length));
        }
        if (!tasks.length && !talk.length) {
          body.push(h('p', 'prv-none', filtered ? 'Nothing open matches this filter.' : 'Nothing open. Agents make tasks with ', filtered ? null : [h('code', 'bd-code', 'fleet board tasks create'), '.']));
        }
        if (talk.length) body.push(sec('talk', 'Threads', talk, talk.length));
        const inProject = (f) => !BD.project || f.project === BD.project || f.project.startsWith(BD.project + '/');
        const files = L.files.filter((f) => inProject(f) && (!BD.at || (f.author && f.author.machineId) === BD.at) && (!BD.by || boardBy(f.author) === BD.by));
        if (files.length || BD.project) {
          body.push(h('section', { class: 'prv-sec files', 'aria-label': 'Files' },
            h('h2', 'sec-title', 'Files', files.length ? h('span', 'muted', String(files.length)) : null),
            files.length ? boardFileList(files, 0) : null,
            BD.project ? boardAddFiles({ project: BD.project }, 'Add file to ' + BD.project) : null));
        }
        const total = BOARD_DONE.reduce((sum, s) => sum + (b.tasks[s.toLowerCase()] || 0), 0);
        if (total) {
          const done = BD.done && BD.done.filter(shown);
          body.push(sec('done', h('button', {
            type: 'button', class: 'prv-toggle', 'aria-expanded': String(BD.doneOpen), 'data-focus': 'done',
            onclick: () => {
              BD.doneOpen = !BD.doneOpen;
              if (BD.doneOpen && !BD.done) loadBoard();
              renderBoard();
            },
          }, icon('chevron-down'), 'Finished'), BD.doneOpen && done && done.length ? done : null, filtered ? (done || []).length : total));
          if (BD.doneOpen && !(done && done.length)) body.push(h('p', 'prv-none', done ? 'Nothing finished matches this filter.' : 'Loading…'));
        }
      }
    }

    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Board')) : null,
      h('div', 'page bd-lists', h('div', 'page-in',
        h('div', 'page-h',
          h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Board'), h('p', 'page-sub', sub.join(' · '))),
          acts.length ? h('div', 'page-acts prv-head-acts', acts) : null),
        body))));
    main.querySelector('.bd-lists').scrollTop = BD.top;
    refocus(main, f);
  }

  // What happened to a task, as its thread tells it after who did it.
  const BOARD_DID = {
    task: () => 'made it a task',
    assigned: (t) => 'assigned it to ' + t,
    needs: (t) => 'has it wait for ' + t,
    started: (t) => 'was started for it on ' + t,
    start_failed: () => 'could not start an agent for it',
    claimed: () => 'took it',
    released: () => 'gave it back',
    completed: () => 'completed it',
    failed: () => 'gave it up as failed',
    blocked: () => 'asks',
    unblocked: () => 'answered',
    file: () => 'added a file',
    file_removed: () => 'removed a file',
    reopened: () => 'reopened it',
    canceled: () => 'canceled it',
  };
  const BOARD_NO_TEXT = ['assigned', 'needs', 'started', 'ready'];

  // boardMessage is a post, or what happened to the task; above: its text
  // shows over the thread already.
  function boardMessage(m, above) {
    const when = relTime(Number(m.createdAtMs), '', true);
    const text = m.text && !above && !BOARD_NO_TEXT.includes(m.kind) ? md(m.text) : null;
    if (m.kind === 'post') {
      return h('li', 'bd-post', h('p', 'bd-by', boardWho(m.author), ' · ', when, m.editedAtMs ? ' · edited' : null), text);
    }
    const did = m.kind === 'ready' ? `Ready: ${m.text} completed` : [boardWho(m.author), ' ', (BOARD_DID[m.kind] || (() => m.kind))(m.text)];
    return h('li', 'bd-ev ' + m.kind, h('p', 'bd-by', did, ' · ', when), text);
  }

  // boardBox is a field to write in, with its button; Ctrl/Cmd+Enter
  // sends. What is typed is kept until it went out.
  function boardBox(o) {
    const key = o.kind + ' ' + o.id;
    const ta = h('textarea', { class: 'input', rows: o.rows || 3, placeholder: o.placeholder, 'aria-label': o.label, 'data-focus': key,
      oninput: () => {
        BD.drafts.set(key, ta.value);
        btn.disabled = !ta.value.trim();
      },
      onkeydown: (ev) => {
        if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey) && !ev.isComposing) {
          ev.preventDefault();
          send();
        }
      } });
    ta.value = BD.drafts.get(key) || '';
    const btn = h('button', { type: 'button', class: 'btn' + (o.primary ? ' primary' : ''), disabled: !ta.value.trim(), onclick: () => send() }, o.button);
    const send = async () => {
      const text = ta.value.trim();
      if (!text || btn.getAttribute('aria-busy')) return;
      try {
        await boardAct(o.op(text), btn, o.busy);
        BD.drafts.delete(key);
        ta.value = '';
        fill(btn, o.button);
        btn.removeAttribute('aria-busy');
        btn.disabled = true;
      } catch (e) {
        toast(e.message, 'error');
      }
    };
    return h('div', 'bd-box', ta, h('div', 'bd-box-f', btn));
  }

  function renderBoardThread() {
    const main = $('main');
    const id = U.thread;
    const T = BD.threads.get(id) || {};
    const th = T.data;
    // The page stays while its parts change: what is typed is not touched.
    let v = main.querySelector('.bd-view');
    if (!v || v.dataset.thread !== String(id)) {
      const part = (cls) => h('div', 'bd-' + cls);
      v = h('div', { class: 'view bd-view', 'data-thread': id }, part('top'),
        h('div', 'page', h('div', 'page-in bd-page', part('head'), part('askp'), part('text'), part('files'), part('log'), part('say'))));
      fill(main, v);
    }
    const at = (cls) => v.querySelector('.bd-' + cls);
    // draw fills a part when what it shows changed.
    const draw = (cls, sig, kids) => {
      const el = at(cls);
      sig = JSON.stringify(sig);
      if (el.dataset.sig === sig) return;
      el.dataset.sig = sig;
      const f = focusState(el);
      fill(el, kids());
      refocus(el, f);
    };
    const lead = small() ? iconBtn('chevron-left', 'Back to the board', () => go('#/board'), { cls: 'back-btn' }) : leadBtn();
    fill(at('top'), lead ? h('div', 'topbar', lead, h('h1', 'trunc', th ? '#' + th.id + ' in ' + th.project : 'Board')) : null);
    if (!th) {
      draw('head', [T.error], () => [boardBack(), T.error ? h('p', 'tm-callout warn', T.error) : h('p', 'prv-none', 'Loading…')]);
      return;
    }
    const k = th.task;
    const st = k ? taskState(k) : '';
    const need = (n) => h('a', { href: '#/board/' + n, class: (k.openNeeds || []).includes(n) ? null : 'met' }, '#' + n);
    const [title, ...rest] = (th.text || '').trim().split('\n');
    draw('head', [k, th.project, th.updatedAtMs, T.error], () => [
      boardBack(),
      h('div', 'bd-h',
        h('h1', null, boardTitle(th)),
        k ? h('span', 'pill ' + TASK_LOOK[st][2], st === 'claimed' || st === 'blocked' ? h('span', 'dot') : null, TASK_LOOK[st][1]) : null),
      h('p', 'bd-facts',
        h('span', null, h('span', 'mono', '#' + th.id), ' in ', th.project),
        h('span', null, 'by ', boardWho(th.author), ', ', relTime(Number(th.createdAtMs), '', true)),
        k && k.holder ? h('span', null, BOARD_OPEN.includes(st.toUpperCase()) ? 'held by ' : 'worked on by ', boardWho(k.holder)) : null,
        k && k.assignee ? h('span', null, 'for ', boardTarget(k.assignee)) : null,
        k && (k.needs || []).length ? h('span', 'bd-needs', 'needs ', k.needs.map((n, i) => [i ? ', ' : '', need(n)])) : null),
      T.error ? h('p', 'tm-callout warn', T.error) : null,
      k && k.startDetail && !k.holder && BOARD_OPEN.includes(st.toUpperCase()) ? h('p', 'bd-start', icon('alert'), k.startDetail) : null,
      boardButtons(th, st)]);
    // What it stands at in words: the question it waits on, with a field
    // for the answer, or how it ended.
    const log = th.messages || [];
    const last = k && k.detail ? log.findLast((m) => m.kind === st) : null;
    draw('askp', [st, k && k.detail, last && last.id], () => st !== 'blocked' ? last && h('section', { class: 'bd-q ' + st, 'aria-label': TASK_LOOK[st][1] },
      h('p', 'bd-by', boardWho(last.author), ' ', BOARD_DID[st]()), md(k.detail)) : h('section', { class: 'bd-q blocked', 'aria-label': 'The question' },
      h('p', 'bd-by', last ? [boardWho(last.author), ' asks'] : 'The question'), md(k.detail || ''),
      boardBox({ kind: 'ask', id, rows: 2, primary: true, label: 'Your answer', placeholder: 'Your answer', button: 'Answer', busy: 'Answering…', op: (text) => boardTaskOp(id, 'UNBLOCK', { text }) })));
    draw('text', [th.text], () => {
      const about = title.length > 140 ? th.text : rest.join('\n').trim();
      return about ? md(about) : null;
    });
    draw('files', [th.files, BD.sending.get(id), [...BD.saved.keys()]], () => [
      (th.files || []).length ? [h('h2', 'sec-title', 'Files', h('span', 'muted', String(th.files.length))), boardFileList(th.files, id)] : null,
      boardAddFiles({ thread: id }, 'Add file')]);
    draw('log', [log, th.earlier, last && last.id], () => log.length ? h('ul', 'bd-thread', th.earlier ? h('li', 'prv-note', 'Older messages are left out here.') : null, log.map((m) => boardMessage(m, m === last))) : null);
    draw('say', 1, () => boardBox({ kind: 'say', id, label: 'Comment', placeholder: 'Comment. @name tells an agent.', button: 'Comment', busy: 'Sending…', op: (text) => ({ post: { thread: id, text } }) }));
  }

  // ---- files on the board: they go and come a piece per request

  const BOARD_PIECE = 1 << 20;
  const BOARD_FILE_MAX = 100 << 20;

  // boardFileList lists files, in the view of thread id (0: the lists).
  function boardFileList(files, id) {
    return h('ul', 'list-card bd-filelist', files.map((f) => {
      const from = !id ? f.project + (f.thread ? ' #' + f.thread : '')
        : !f.thread ? 'of ' + f.project : f.thread !== id ? 'from #' + f.thread : '';
      const ready = BD.saved.get(f.id);
      const get = h('button', { type: 'button', class: 'bd-file', 'data-focus': 'file-' + f.id, title: 'Download ' + f.name,
        onclick: () => (ready ? shareFile(ready, f.id) : boardDownload(f, get)) },
      icon('file'), h('span', 'bd-main', h('span', 'bd-file-n', f.name),
        h('span', 'prv-facts', h('span', null, ready ? 'Tap again to save' : fmtSize(Number(f.size || 0))),
          from ? h('span', null, from) : null, boardWho(f.author, true), relTime(Number(f.createdAtMs), '', true))));
      return h('li', null, get, iconBtn('x', 'Remove ' + f.name, () => boardForm({
        title: 'Remove this file', sub: f.name, button: 'Remove', busy: 'Removing…',
        body: h('p', 'field-hint', 'It is gone for everyone, agents too.'),
        run: () => boardAct({ file: { action: 'BOARD_FILE_ACTION_REMOVE', id: f.id } }),
      })));
    }));
  }

  // boardAddFiles is the button that puts files into where ({thread} or
  // {project}).
  function boardAddFiles(where, label) {
    const key = where.thread || where.project;
    const busy = BD.sending.get(key);
    const input = h('input', { type: 'file', multiple: true, hidden: true, onchange: () => boardUpload(where, key, [...input.files]) });
    return h('div', 'bd-file-add', input, h('button', { type: 'button', class: 'btn sm', disabled: !!busy, 'data-focus': 'add-file', onclick: () => input.click() }, icon('plus'), busy || label));
  }

  async function boardUpload(where, key, list) {
    const big = list.find((f) => f.size > BOARD_FILE_MAX);
    if (big) return void toast(`${big.name} is ${fmtSize(big.size)}: the board keeps files of at most ${fmtSize(BOARD_FILE_MAX)}.`, 'error');
    const say = (text) => {
      if (text) BD.sending.set(key, text);
      else BD.sending.delete(key);
      if (U.view === 'board') renderBoard();
    };
    try {
      for (const f of list) {
        let id = 0;
        let offset = 0;
        do {
          say(`Sending ${f.name}… ${f.size ? Math.floor((offset / f.size) * 100) : 0}%`);
          const piece = new Uint8Array(await f.slice(offset, offset + BOARD_PIECE).arrayBuffer());
          const r = await boardOp({ file: { action: 'BOARD_FILE_ACTION_PUT', id, offset, data: toB64(piece), ...(id ? {} : { ...where, name: f.name, size: f.size }) } });
          if (!r.files) throw new Error('the board did not take the file (is its machine’s fleet older?)');
          id = r.files[0].id;
          offset += piece.length;
        } while (offset < f.size);
      }
    } catch (e) {
      toast(e.message, 'error');
    }
    say('');
    if (U.view === 'board') loadBoard();
  }

  function toB64(bytes) {
    let s = '';
    for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
    return btoa(s);
  }

  async function boardDownload(f, btn) {
    if (btn.getAttribute('aria-busy')) return;
    btn.setAttribute('aria-busy', 'true');
    const size = Number(f.size || 0);
    try {
      const pieces = [];
      for (let offset = 0; offset < size;) {
        const r = await boardOp({ file: { action: 'BOARD_FILE_ACTION_GET', id: f.id, offset } });
        const piece = b64bytes(r.data);
        if (!piece.length) throw new Error('it ends early');
        pieces.push(piece);
        offset += piece.length;
      }
      const file = new File(pieces, f.name, { type: 'application/octet-stream' });
      // The share sheet wants a fresh tap, which the reading used up.
      if (IOS && navigator.canShare && navigator.canShare({ files: [file] })) {
        BD.saved.set(f.id, file);
        renderBoard();
      } else {
        const url = URL.createObjectURL(file);
        saveLink(url, f.name);
        setTimeout(() => URL.revokeObjectURL(url), 60000);
      }
    } catch (e) {
      toast(`Could not download ${f.name}: ${e.message}`, 'error');
    }
    btn.removeAttribute('aria-busy');
  }

  function shareFile(file, id) {
    navigator.share({ files: [file] }).then(() => {
      BD.saved.delete(id);
      renderBoard();
    }, (e) => {
      if (e.name !== 'AbortError') toast(`Could not save ${file.name}: ${e.message}`, 'error');
    });
  }

  const boardBack = () => (small() ? null : h('a', { class: 'bd-back', href: '#/board' }, icon('chevron-left'), 'Board'));

  // boardButtons are what the user can do to a task in state st.
  function boardButtons(th, st) {
    const id = th.id;
    const btn = (text, ic, onclick, cls) => h('button', { type: 'button', class: 'btn sm' + (cls ? ' ' + cls : ''), 'data-focus': 'act-' + text, onclick }, ic ? icon(ic) : null, text);
    if (!th.task) return h('div', 'bd-acts', btn('Make it a task…', 'checklist', () => boardAssignDialog(th)));
    if (!BOARD_OPEN.includes(st.toUpperCase())) {
      return h('div', 'bd-acts', btn('Reopen…', 'refresh', () => boardTextDialog(th, { action: 'REOPEN', title: 'Reopen', label: 'What is missing (optional)', button: 'Reopen', busy: 'Reopening…' })));
    }
    return h('div', 'bd-acts',
      btn('Done…', 'check', () => boardTextDialog(th, { action: 'COMPLETE', title: 'Mark as done', label: 'What came out of it (optional)', button: 'Mark as done', busy: 'Saving…' })),
      btn(th.task.assignee || th.task.holder ? 'Reassign…' : 'Assign…', 'bot', () => boardAssignDialog(th)),
      th.task.holder ? btn('Take back…', 'arrow-up', () => boardTextDialog(th, { action: 'RELEASE', title: 'Take it back', label: 'Why (optional)', button: 'Take back', busy: 'Taking it back…',
        sub: `${th.task.holder.name} is told to stop. Whoever it is for can take it again.` })) : null,
      btn('Cancel task…', 'x', () => boardTextDialog(th, { action: 'CANCEL', title: 'Cancel this task', label: 'Why (optional)', button: 'Cancel task', busy: 'Canceling…',
        sub: th.task.holder ? `${th.task.holder.name} is told to stop. It can be reopened.` : 'It can be reopened.' }), 'ghost'));
  }

  // boardForm shows a dialog whose form does o.run and then closes.
  function boardForm(o) {
    let busy = false;
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const submit = h('button', { type: 'submit', class: 'btn primary', form: 'board-form' }, o.button);
    const form = h('form', { class: 'tm-form', id: 'board-form', novalidate: true, onsubmit: async (ev) => {
      ev.preventDefault();
      if (busy) return;
      status.className = 'dlg-status';
      status.textContent = '';
      busy = true;
      const undo = teamBusy(submit, o.busy);
      try {
        await o.run();
        busy = false;
        closeDialog();
      } catch (e) {
        busy = false;
        undo();
        status.className = 'dlg-status err';
        status.textContent = e.message;
      }
    } }, o.body, status);
    form.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey) && !ev.isComposing) {
        ev.preventDefault();
        form.requestSubmit();
      }
    });
    openDialog({ id: 'board', title: o.title, sub: o.sub, body: form, foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Close'), submit], focus: touch() ? null : o.focus, canClose: () => !busy });
  }

  const boardField = (text, input, hint) => h('label', 'field', h('span', 'field-l', text), input, hint ? h('span', 'field-hint', hint) : null);

  function boardTextDialog(th, o) {
    const ta = h('textarea', { class: 'input', rows: 4 });
    boardForm({ title: o.title, sub: o.sub || boardTitle(th), body: boardField(o.label, ta), focus: ta, button: o.button, busy: o.busy,
      run: () => boardAct(boardTaskOp(th.id, o.action, { text: ta.value.trim() })) });
  }

  // boardFor is the choice of who a task is for: anyone, a folder of a
  // machine (fleet starts an agent there, with the agent CLI chosen) or an
  // agent that runs. value() gives what the request takes of it.
  function boardFor(cur) {
    const sel = h('select', { class: 'input', onchange: () => paint() });
    const cli = h('select', { class: 'input' }, h('option', { value: '' }, 'Default'), Object.entries(AGENT_NAMES).map(([v, t]) => h('option', { value: v }, t)));
    const start = h('input', { type: 'checkbox', checked: true, onchange: () => paint() });
    const startL = h('label', 'prv-del', start, 'Start an agent for it there');
    const cliF = boardField('Agent', cli);
    const paint = () => {
      const root = sel.value.startsWith('r ');
      startL.hidden = !root;
      cliF.hidden = !root || !start.checked;
    };
    const draw = () => {
      const had = sel.value;
      fill(sel, h('option', { value: '' }, 'Anyone'), BD.machines.map((m) => {
        const name = boardMachine(m.id, m.name) + (m.online ? '' : ' (offline)');
        const roots = (m.roots || []).map((r) => h('option', { value: `r ${m.id}:${r.name}` }, `${r.name} on ${boardMachine(m.id, m.name)}`));
        const agents = (m.agents || []).map((a) => h('option', { value: `a ${a.agentId}@${m.id}` }, `${a.name} on ${boardMachine(m.id, m.name)} (agent)`));
        return roots.length || agents.length ? h('optgroup', { label: name }, roots, agents) : null;
      }));
      const want = had || (cur ? (cur.agentId ? `a ${cur.agentId}@${cur.machineId}` : `r ${cur.machineId}:${cur.root}`) : '');
      sel.value = want;
      if (sel.selectedIndex < 0) sel.value = '';
      paint();
    };
    draw();
    boardOp({ status: {} }).then((r) => {
      BD.machines = (r.status && r.status.machines) || [];
      if (sel.isConnected) draw();
    }, () => {});
    return {
      el: [boardField('For', sel), startL, cliF],
      value: () => {
        const v = sel.value;
        const spec = { assign: v.slice(2) };
        if (v.startsWith('r ')) spec.start = start.checked ? { adapter: cli.value } : { hold: true };
        return spec;
      },
    };
  }

  function boardAssignDialog(th) {
    const who = boardFor(th.task && th.task.assignee);
    boardForm({ title: th.task ? 'Assign this task' : 'Make it a task', sub: th.task && th.task.holder ? `${th.task.holder.name} is told to stop working on it.` : boardTitle(th), body: who.el,
      button: th.task ? 'Assign' : 'Make it a task', busy: 'Saving…',
      run: () => boardAct(th.task ? boardTaskOp(th.id, 'ASSIGN', who.value()) : { post: { thread: th.id, task: who.value() } }) });
  }

  function boardTaskDialog() {
    const names = BD.lists ? BD.lists.projects.map((p) => p.name) : [];
    const project = h('input', { class: 'input', list: 'board-projects', autocomplete: 'off', autocapitalize: 'none', spellcheck: 'false', placeholder: 'website', value: BD.project || load('fleet.boardLast', '') || names[0] || '' });
    const text = h('textarea', { class: 'input', rows: 6, placeholder: 'What to do. The first line is its title.' });
    const needs = h('input', { class: 'input', autocomplete: 'off', inputmode: 'text', placeholder: '12, 14' });
    const who = boardFor(null);
    boardForm({
      title: 'New task',
      body: [boardField('Task', text), boardField('Project', project, names.length ? '' : 'A name for what belongs together: a new one is made.'), h('datalist', { id: 'board-projects' }, names.map((n) => h('option', { value: n }))),
        who.el, boardField('After these tasks (optional)', needs, 'Their numbers: it waits until they are done.')],
      focus: text, button: 'Create task', busy: 'Creating…',
      run: async () => {
        if (!text.value.trim()) {
          text.focus();
          throw new Error('Say what to do.');
        }
        const name = project.value.trim();
        if (!name) {
          project.focus();
          throw new Error('Which project is it part of?');
        }
        await boardAct({ post: { project: name, text: text.value.trim(), task: { ...who.value(), needs: needs.value.split(/[\s,#]+/).filter(Boolean) } } });
        save('fleet.boardLast', name);
        toast('Task created');
      },
    });
  }

  // ------------------------------------------------------------------- chat
  //
  // One session: the conversation parsed from the agent's transcript (GET
  // .../chat, long-polled; see feeds), messages and keys typed into its
  // terminal, its questions as a form, its model and effort, and its
  // workflow, files, media and terminal in the panel beside it.

  const chat = {
    open: false,
    host: '',
    id: '',
    agent: null,
    seq: 0, // bumped on open and leave: requests of an old session are dropped
    feed: null, // the conversation (see feeds)
    pending: null, // options of openChat, applied once its view shows
    sending: false,
    held: false, // the last message went into a dialog, without Enter
    model: null, // {model, name, effort, switch, models, efforts}; null: the agent offers no choice
    switching: false, // a model switch is in flight
    busyLine: null, // what the working agent is busy with, at the end of the conversation (see renderBusyLine)
    switchedAt: 0, // when the last one ended: replies read before it are stale
    interrupting: false,
    queueing: false, // a message is being queued
    asks: [], // questions the agent waits on, the first shown first
    answered: new Set(), // ids of questions answered here: late replies may still list them
    askForm: null, // the form of asks[0]
    images: [], // {data (base64), url (data: URL), name} to send with the next message; no data yet while read
    videos: [], // uploaded to the agent's machine for the next message (see addVideos)
    secrets: [], // {name, value} to share with the next message (see secretDialog)
    keys: false, // the keys for the terminal's dialogs show
    prUI: new Map(), // pull request URL -> {method, deleteBranch, armed (ms), busy}
    gitUI: {}, // {busy: the git action in flight, armed: when force push was clicked once, note: {text, error}}
  };
  const C = {}; // the chat view's elements

  const chatAPI = (rest) => {
    const base = chat.host ? `/api/hosts/${encodeURIComponent(chat.host)}/agents/` : '/api/agents/';
    return base + encodeURIComponent(chat.id) + '/' + rest;
  };
  const chatLive = () => !!chat.agent && !isFinished(chat.agent);
  const chatDialog = () => chatLive() && chat.agent.state === 'needs_input';
  // chatBusy: the agent works on a turn, or waits on a dialog of one; Stop
  // and Ctrl+C interrupt it then.
  const chatBusy = () => chatLive() && (chat.agent.state === 'working' || chat.agent.state === 'needs_input');

  // A session's draft: what is typed into its message box stays in
  // localStorage until it is sent, across closing the session or reloading.
  const draftKey = (host, id) => 'fleet.draft.' + agentKey(host, id);
  function loadDraft(host, id) {
    try {
      return localStorage.getItem(draftKey(host, id)) || '';
    } catch {
      return '';
    }
  }
  function saveDraft(host, id, text) {
    try {
      if (text) localStorage.setItem(draftKey(host, id), text);
      else localStorage.removeItem(draftKey(host, id));
    } catch {
      // storage full or blocked: the draft lives only in the box
    }
  }

  // openChat shows a session: opts.view 'wf' opens its workflow (run
  // opts.run unfolded), opts.screen its terminal.
  function openChat(host, id, agent, opts) {
    if (!admin) return;
    // A session just started may not be in the lists yet.
    if (agent && !findAgent(host, id)) putAgent(host, agent);
    chat.pending = opts || null;
    go(chatHash(host, id));
  }

  function showChat(host, id) {
    if (chat.open && chat.host === host && chat.id === id && C.root && C.root.isConnected) {
      applyPending();
      return;
    }
    if (chat.open) leaveChat();
    chat.seq++;
    Object.assign(chat, {
      open: true, host, id, agent: findAgent(host, id), sending: false, held: false, model: null, tokens: null, switching: false, switchedAt: 0,
      interrupting: false, queueing: false, asks: [], askForm: null, images: [], videos: [], secrets: [], keys: false, gitUI: {},
    });
    chat.answered.clear();
    chat.prUI.clear();
    resetWorkflows(host, id);
    resetMedia();
    resetFiles();
    insp.tab = '';
    insp.open = insp.open && !small();
    buildChatView();
    let firstReply = true;
    chat.feed = newFeed({
      scroller: C.scroll,
      log: C.log,
      url: (q) => chatAPI('chat?' + q),
      imageURL: (q) => chatAPI('image?' + q),
      live: chatLive,
      working: () => !!chat.agent && chat.agent.state === 'working',
      empty: chatEmpty,
      query: (q) => q.set('asks', chat.asks.map((a) => a.id).join(',')),
      onReply: (r) => {
        if (r.agent) chatAgent(chat.host, r.agent);
        chatModel(r.model);
        chatTokens(r.tokens && { ...r.tokens, usd: r.cost || 0 });
        chatAsks(r.asks);
        // The media follow: in full at first, then with each image; so do
        // the files (read when the session opens, a shell has no chat), a
        // moment after some were written.
        if (r.reset || (r.entries || []).some((e) => e.images && e.images.length)) loadMedia();
        if (r.reset) {
          if (!firstReply) loadFiles();
          firstReply = false;
        } else if ((r.entries || []).some((e) => e.files && e.files.length)) {
          filesSoon(1500);
          treeSoon(1500);
        }
      },
      onStatus: renderChatStatus,
      cacheKey: agentKey(host, id),
      onCopy: (copy) => chatModel(copy.model),
    });
    renderChatHead();
    renderBanners();
    renderDock();
    startFeed(chat.feed);
    loadFiles();
    wfLoop(chat.seq);
    refreshGit(chat.seq);
    if (chat.agent) markSeen(host, chat.agent);
    clearNotices(id);
    renderInsp();
    applyPending();
    // A pane takes the keyboard only if it has it (see openSplit).
    if (keyboard() && C.comp && (!PANE || document.hasFocus())) C.comp.ta.focus({ preventScroll: true });
  }

  // applyPending opens what openChat asked for: the workflow or terminal.
  function applyPending() {
    const o = chat.pending;
    chat.pending = null;
    if (!o) return;
    if (o.view === 'wf') openRun(o.run || '');
    else if (o.screen) openInsp('terminal');
  }

  // leaveChat stops following the session shown.
  function leaveChat() {
    if (!chat.open) return;
    chat.open = false;
    chat.seq++;
    chat.videos = dropVideos(chat.videos);
    chat.secrets = [];
    stopScreen();
    clearTimeout(files.timer);
    revokeFileURL();
    if (chat.feed) stopFeed(chat.feed);
    storeFeed(agentKey(chat.host, chat.id));
    stopFeed(wf.feed);
    wf.sub = null;
    if (MENU && MENU.anchor && C.root && C.root.contains(MENU.anchor)) closeMenu(false);
    insp.panes = null;
    renderInsp();
  }

  // chatAgent takes a newer state of an agent from the socket or a poll.
  function chatAgent(host, a) {
    if (split.pane) split.pane.chatAgent(host, a);
    if (!chat.open || chat.host !== host || chat.id !== a.id) return;
    if (chat.agent && (a.updatedAtMs || 0) < (chat.agent.updatedAtMs || 0)) return;
    const was = chat.agent && chat.agent.state;
    chat.agent = a;
    markSeen(host, a);
    if (a.state !== was && chat.feed) paintPending(chat.feed);
    renderChatHead();
    renderBanners();
    renderDock();
    repaintGit();
    if (insp.open) renderInspTabs();
  }

  function chatEmpty() {
    const a = chat.agent || {};
    return a.adapter === 'shell' ? 'A shell keeps no chat: type into it in its terminal.'
      : chatLive() ? 'No messages yet. The conversation shows here once the first message is sent.'
        : 'This session left no conversation.';
  }

  function buildChatView() {
    C.head = h('header', 'topbar chead');
    C.banners = h('div');
    C.log = h('div', { class: 'col', role: 'log', 'aria-label': 'Conversation', 'aria-live': 'polite' });
    C.scroll = h('div', 'cscroll', C.log);
    C.ask = h('div');
    C.perm = h('div');
    C.permSig = '';
    C.dlg = h('div');
    // The dialog card of the chat shown before went with its view.
    C.dlgPre = C.dlgLogin = null;
    C.keys = h('div');
    C.queue = h('div');
    C.queueKey = '';
    C.compBox = h('div');
    C.status = h('div', { class: 'dock-status', role: 'status', 'aria-live': 'polite' });
    C.comp = null;
    const dock = h('div', 'dock', h('div', 'dock-in', C.ask, C.perm, C.dlg, C.keys, C.queue, C.compBox, C.status));
    stickToBottom(C.scroll, dock);
    C.root = h('div', 'view chat', C.head, C.banners, C.scroll, dock);
    fill($('main'), C.root);
    wireChatDrop(C.root);
  }

  // ---- header, banners

  function renderChatHead() {
    if (!chat.open || !C.head) return;
    const a = chat.agent || { id: chat.id, name: chat.id, state: 'unspecified' };
    const k = stateKey(a);
    const g = a.git;
    const meta = [];
    meta.push(h('span', { class: 'dev hide-phone', title: (a.adapter || 'agent') + ' session' }, logo(a.adapter, 'i-xs'), h('span', 'mono', a.name || a.id)));
    if (chat.host || S.remote.size) {
      const st = hostState(chat.host);
      meta.push(h('span', { class: 'dev', title: `${hostName(chat.host)}: ${MACHINE_STATE[st][1]}` }, h('span', MACHINE_STATE[st][0]), hostName(chat.host)));
    }
    if (!cramped()) meta.push(h('span', { class: 'path', title: a.cwd || a.path || '' }, shortPath(a.path || a.cwd || '')));
    const wt = worktreeOf(a);
    if (wt) meta.push(h('span', { class: 'wt-chip', title: worktreeTitle(a, wt) }, icon('worktree'), wt.dir ? 'worktree' : 'worktree removed'));
    if (g || (a.pullRequests || []).length) {
      const up = g ? gitUnpushed(g) : 0;
      meta.push(h('button', {
        type: 'button', class: 'meta-btn', 'aria-haspopup': 'dialog', 'aria-expanded': 'false', title: g ? gitTitle(g) : 'Pull requests',
        'aria-label': g ? `Git: branch ${g.branch || 'detached HEAD'}. Fetch, pull, push and pull requests` : 'Pull requests',
        onclick: (ev) => gitPop(ev.currentTarget),
      }, icon(g ? 'branch' : 'pr'),
      g ? [h('span', 'trunc', g.branch || 'detached HEAD'),
        up ? h('span', 'up', '↑' + up) : null, g.upstream && g.behind ? h('span', 'down', '↓' + g.behind) : null,
        g.changed ? h('span', { class: 'dirty', title: `${g.changed} uncommitted` }, '●' + g.changed) : null,
        g.operation || g.conflicts ? h('span', 'dirty', g.operation || 'conflicts') : null,
        !g.upstream && g.branch && !isFinished(a) ? h('span', 'muted', 'not pushed') : null] : 'Pull requests'));
    }
    C.tokens = chat.tokens ? h('button', { type: 'button', class: 'meta-btn hide-phone', 'aria-haspopup': 'dialog', 'aria-expanded': 'false', onclick: (ev) => tokensPop(ev.currentTarget) }) : null;
    if (C.tokens) {
      paintChatTokens();
      meta.push(C.tokens);
    }
    const co = coordinates({ a, host: chat.host });
    if (co) {
      const by = boardBy({ agentId: a.id, machineId: chat.host || (S.server && S.server.id) });
      meta.push(h('a', { class: 'chip coord', href: '#/board', title: coordTitle(co) + '. Show them', onclick: () => boardFilter({ ...BOARD_ALL, by }) }, coordKids(co)));
    }
    for (const p of (a.pullRequests || []).filter(prOpen).slice(-2)) meta.push(h('span', 'hide-phone', prChip(p)));
    if (a.task) {
      const t = a.task;
      meta.push(/^https?:/i.test(t.url || '')
        ? h('a', { class: 'chip mono task-link', href: t.url, target: '_blank', rel: 'noopener noreferrer', title: 'Open ' + taskTitle(t),
          onclick: (ev) => { ev.preventDefault(); openOut(t.url); } }, icon('ticket'), taskLabel(t))
        : taskChip(t));
    }

    const acts = [];
    if (!small()) {
      if (!a.note && !cramped()) acts.push(iconBtn('note', 'Add a note', (ev) => noteEditor(ev.currentTarget, chat.host, a)));
      if (chatLive() && !cramped()) acts.push(iconBtn('snooze', isSnoozed(a) ? `Snoozed until ${clock(a.snoozedUntilMs)}` : 'Snooze', (ev) => snoozeMenu(ev.currentTarget, chat.host, a), { attrs: { 'aria-haspopup': 'menu', 'aria-expanded': 'false' } }));
      if (chatLive()) acts.push(iconBtn('terminal', 'Terminal', () => toggleInsp('terminal'), { attrs: { 'aria-pressed': String(insp.open && insp.tab === 'terminal') } }));
    }
    const tabs = inspTabs();
    if (tabs.some((t) => t.id !== 'terminal') || small()) {
      const panel = iconBtn(small() ? 'layers' : 'panel-right', 'Workflow, files and media', () => toggleInsp(), { attrs: { 'aria-pressed': String(insp.open && insp.tab !== 'terminal') } });
      if (wf.runs.some((r) => r.status === 'running')) panel.append(h('span', 'dot-mark'));
      acts.push(panel);
    }
    acts.push(iconBtn('more', 'More actions', (ev) => moreMenu(ev.currentTarget)));
    if (PANE) acts.push(iconBtn('x', 'Close the split view', () => PANE.close()));

    fill(C.head,
      leadBtn(),
      h('div', 'chead-title',
        h('div', 'chead-row', h('h1', { title: label(a) }, label(a)),
          k !== 'idle' && k !== 'running' ? h('span', 'pill ' + (k === 'unspecified' ? 'idle' : k), k === 'working' ? h('span', 'spin') : h('span', 'dot'), h('span', small() ? 'sr-only' : null, KEY_LABEL[k])) : null),
        h('div', 'chead-meta', meta)),
      h('div', 'chead-acts', acts));
  }

  function moreMenu(anchor) {
    const a = chat.agent;
    if (!a) return;
    const act = endAction(a);
    openMenu(anchor, (el, close) => {
      if (admin && chatLive()) {
        el.append(mi({ icon: a.pinnedAtMs ? 'pin-off' : 'pin', label: a.pinnedAtMs ? 'Unpin' : 'Pin to top', onSelect: () => { close(); setPinned(chat.host, a, !a.pinnedAtMs); } }));
      }
      if (cramped()) {
        el.append(mi({ icon: 'note', label: a.note ? 'Edit the note' : 'Add a note', onSelect: () => { close(false); noteEditor(anchor, chat.host, a); } }));
        if (chatLive()) {
          el.append(mi({ icon: 'snooze', label: 'Snooze', sub: isSnoozed(a) ? `until ${clock(a.snoozedUntilMs)}` : 'out of the way for some hours', onSelect: () => { close(false); snoozeMenu(anchor, chat.host, a); } }));
          if (small()) el.append(mi({ icon: 'terminal', label: 'Terminal', onSelect: () => { close(false); openInsp('terminal'); } }));
        }
      }
      if (small() && chat.tokens) el.append(mi({ icon: 'chart', label: 'Tokens', sub: tokensSay(chat.tokens), onSelect: () => { close(false); tokensPop(anchor); } }));
      if (PANE) el.append(mi({ icon: 'panel-left', label: 'Open on the left', sub: 'the left one comes here', onSelect: () => { close(false); PANE.swap(); } }));
      if (!small()) el.append(mi({ icon: 'external', label: 'Open in a new window', kbd: keyboard() ? (MAC ? '⌘⇧ click' : 'Ctrl+Shift+click') : null, onSelect: () => { close(false); openWindow(agentKey(chat.host, a.id)); } }));
      el.append(
        mi({ icon: 'copy', label: 'Copy the attach command', sub: `fleet attach ${a.name || a.id}`, onSelect: () => { close(); copyText(`fleet attach ${a.name || a.id}`); } }),
        mi({ icon: 'folder', label: 'New session in this folder', sub: shortPath(a.path || a.cwd || ''), onSelect: () => { close(false); newIn(chat.host, a.path || a.cwd || ''); } }),
        h('div', 'menu-sep'),
        mi({ icon: act.forget ? 'trash' : 'archive', label: act.label, kbd: keyboard() ? (MAC ? '⌥A' : 'Alt+A') : null, danger: act.forget, onSelect: () => { close(false); confirmEnd(chat.host, a); } }));
    }, { label: 'More actions', alignRight: true });
  }

  function renderBanners() {
    if (!C.banners) return;
    const a = chat.agent;
    const out = [];
    if (a && a.note) {
      out.push(h('div', 'banner note', icon('note'), h('div', 'banner-text', a.note),
        h('div', 'banner-acts', h('button', { type: 'button', class: 'btn sm', onclick: (ev) => noteEditor(ev.currentTarget, chat.host, a) }, 'Edit'))));
    }
    if (a && !isFinished(a) && isSnoozed(a)) {
      out.push(h('div', { class: 'banner snooze', role: 'status' }, icon('snooze'), h('div', 'banner-text', h('strong', null, `Snoozed until ${clock(a.snoozedUntilMs)}`), ' · no notifications until then'),
        h('div', 'banner-acts', h('button', { type: 'button', class: 'btn sm', onclick: () => snooze(chat.host, a, 0) }, 'Wake now'))));
    }
    const l = a && !isFinished(a) && a.usageLimit;
    if (l) {
      const text = h('div', 'banner-text', h('strong', null, 'Usage limit reached' + (l.window ? ` (${l.window})` : '')));
      if (l.resetsAtMs) text.append(` · resets ${clock(l.resetsAtMs)}`);
      if (l.detail) text.append(' · ' + l.detail);
      else if (l.resumeAtMs) text.append(` · fleet types “continue” at ${clock(l.resumeAtMs)}`);
      else if (!l.autoResume) text.append(' · auto-resume is off');
      const now = h('button', { type: 'button', class: 'btn sm', title: 'Type “continue” into the session now' }, icon('play'), 'Resume now');
      now.addEventListener('click', () => limitAction(now, { now: true }, 'resumed'));
      const auto = h('button', { type: 'button', class: 'btn sm' }, l.autoResume ? 'Turn auto-resume off' : 'Turn auto-resume on');
      auto.addEventListener('click', () => limitAction(auto, { auto: !l.autoResume }, l.autoResume ? 'auto-resume off' : 'auto-resume on'));
      out.push(h('div', { class: 'banner limit', role: 'status' }, icon('clock'), text, h('div', 'banner-acts', now, auto)));
    }
    fill(C.banners, out);
  }

  // ---- the dock: questions, a dialog, keys, the message box

  function renderDock() {
    if (!chat.open || !C.compBox) return;
    const a = chat.agent;
    renderChatAsk();
    renderChatPerms();
    renderDialogCard();
    renderKeys();
    renderQueue();
    if (a && isFinished(a)) {
      C.comp = null;
      fill(C.compBox, h('div', 'banner locked', icon(a.state === 'failed' ? 'alert' : 'archive'),
        h('div', 'banner-text', h('strong', null, a.state === 'failed' ? 'This session failed' : 'This session ended'),
          a.exitCode != null ? ` · exit ${a.exitCode}` : '', a.stateDetail ? ' · ' + a.stateDetail : '', a.updatedAtMs ? [' · ', relTime(a.updatedAtMs, '', true)] : null),
        h('div', 'banner-acts',
          h('button', { type: 'button', class: 'btn sm', onclick: () => newIn(chat.host, a.path || a.cwd || '') }, 'New session here'),
          h('button', { type: 'button', class: 'btn sm', onclick: () => confirmEnd(chat.host, a) }, icon('trash'), 'Delete'))));
    } else {
      if (!C.comp || !C.compBox.contains(C.comp.el)) {
        C.comp = chatComposer();
        fill(C.compBox, C.comp.el);
      }
      C.comp.update();
    }
    renderChatStatus();
  }

  function renderChatStatus() {
    const st = C.status;
    if (!st || !chat.open) return;
    st.className = 'dock-status';
    const a = chat.agent;
    let t = '';
    if (chat.feed && chat.feed.error) {
      st.className = 'dock-status warn';
      t = chat.feed.error;
    } else if (chat.held && chatLive()) {
      st.className = 'dock-status warn';
      t = 'The agent shows a dialog: your text was typed, but Enter was not pressed. Answer with the keys.';
    } else if (!a || !chatLive()) {
      t = '';
    } else if (a.adapter === 'shell') t = 'A shell takes input in its terminal: open it from the header.';
    else if (chat.switching) t = 'Switching the model…';
    else if (askShown()) t = 'A message sent now answers none of the questions: the agent reads it instead.';
    else if (chat.interrupting) t = 'Interrupting…';
    else if (permShown()) t = 'Answer the request above. Text sent now is typed into the terminal’s dialog, without Enter.';
    else if (chatDialog()) t = 'In a dialog, Send types your text without pressing Enter: Enter picks the highlighted option.';
    else if (a.state === 'working') t = (a.stateDetail ? a.stateDetail + '…' : 'Working… replies show as the agent writes them') + (keyboard() ? ' · Ctrl+C interrupts' : '');
    else if (a.state === 'starting') t = 'Starting the agent…';
    st.textContent = t;
    renderBusyLine();
  }

  // renderBusyLine shows what a working agent is busy with, when it says
  // (it compacts its conversation), at the end of the conversation.
  function renderBusyLine() {
    const f = chat.feed;
    const a = chat.agent;
    const text = f && a && chatLive() && a.state === 'working' ? a.stateDetail || '' : '';
    if (!text) {
      if (chat.busyLine) chat.busyLine.remove();
      chat.busyLine = null;
      return;
    }
    if (!chat.busyLine) chat.busyLine = h('div', { class: 'meta-line busy', role: 'status' });
    fill(chat.busyLine, h('span', 'spin'), text);
    if (f.log.lastElementChild !== chat.busyLine) f.log.append(chat.busyLine);
  }

  // The keys of the agent's own dialogs (permissions, trust, menus).
  const KEYS = [
    ['escape', 'Esc'], ['up', '↑'], ['down', '↓'], ['left', '←'], ['right', '→'], ['tab', 'Tab'],
    ['enter', 'Enter'], ['1', '1'], ['2', '2'], ['3', '3'], ['4', '4'], ['5', '5'], ['6', '6'], ['ctrl-c', 'Ctrl‑C'],
  ];

  function keysStrip() {
    return h('div', { class: 'keys', role: 'group', 'aria-label': 'Keys for the terminal' }, h('span', 'keys-l', 'Keys'),
      KEYS.map(([k, text]) => h('button', { type: 'button', class: 'key', title: `Press ${text} in the agent’s terminal`, onclick: () => sendKey(k) }, text)));
  }

  function renderKeys() {
    if (!C.keys) return;
    const show = chat.keys && chatLive() && chat.agent.adapter !== 'shell' && !dialogShown();
    fill(C.keys, show ? keysStrip() : null);
  }

  // A dialog in the terminal the chat has no form for (a permission, a
  // trust prompt, a menu): its screen and the keys, under the chat.
  const dialogShown = () => chatLive() && !askShown() && !permShown() && (chatDialog() || chat.held);

  function renderDialogCard() {
    if (!C.dlg) return;
    if (!dialogShown()) {
      if (C.dlgPre) {
        fill(C.dlg);
        C.dlgPre = C.dlgLogin = null;
        screenNeeded();
      }
      return;
    }
    if (!C.dlgPre) {
      C.dlgPre = h('pre', { 'aria-label': 'The bottom of the terminal' }, screen.text || 'Reading the terminal…');
      C.dlgDetail = h('span', 'grow trunc');
      C.dlgLogin = h('div', 'login');
      fill(C.dlg, h('section', { class: 'dlgcard', 'aria-label': 'The agent waits in its terminal' },
        h('div', 'dlgcard-h', icon('alert'), C.dlgDetail,
          h('button', { type: 'button', class: 'btn sm', onclick: () => openInsp('terminal') }, 'Terminal')),
        C.dlgLogin, C.dlgPre, keysStrip()));
      paintLogin();
      // The dialog is at the bottom of the screen.
      C.dlgPre.scrollTop = C.dlgPre.scrollHeight;
      screenNeeded();
    }
    paintDialogDetail();
  }

  function paintDialogDetail() {
    const a = chat.agent;
    C.dlgDetail.textContent = chat.held && !chatDialog() ? 'Your text went into a dialog: answer it with the keys'
      : loginStep() ? loginStep().detail
        : `${AGENT_NAMES[a.adapter] || 'The agent'} waits in its terminal${a.stateDetail ? ': ' + a.stateDetail : ''}`;
  }

  // paintLogin shows the step of signing in the terminal shows (the
  // screen's login): the sign-in page as a button, its one-time code, and
  // a field for the code the page gives back, instead of a URL wrapped over
  // the terminal's lines.
  const loginStep = () => (screen.login && screen.loginSeq === chat.seq ? screen.login : null);

  function paintLogin() {
    if (!C.dlgLogin) return;
    const l = loginStep();
    const key = l ? JSON.stringify(l) : '';
    if (C.dlgLogin.dataset.key === key) return;
    C.dlgLogin.dataset.key = key;
    paintDialogDetail();
    const url = l && /^https:\/\//.test(l.url || '') ? l.url : '';
    // Hidden, the terminal lost its place at the bottom.
    if (C.dlgPre.hidden && !url) {
      C.dlgPre.hidden = false;
      C.dlgPre.scrollTop = C.dlgPre.scrollHeight;
    } else C.dlgPre.hidden = !!url;
    if (!l || (!url && !l.code && !l.paste)) return fill(C.dlgLogin);
    const machine = chat.host ? hostName(chat.host) : (S.server && S.server.name) || 'this machine';
    const rows = [];
    if (url) {
      rows.push(h('div', 'login-row',
        h('button', { type: 'button', class: 'btn primary sm', onclick: () => openOut(url) }, icon('external'), 'Open the sign-in page'),
        h('button', { type: 'button', class: 'btn sm', onclick: (ev) => copyText(url, ev.currentTarget) }, 'Copy link')));
    }
    if (l.local) rows.push(h('p', 'login-note', `This page finishes the sign-in on ${machine} itself, so open it in a browser there. From another device, press Esc and choose Sign in with Device Code.`));
    if (l.code) {
      rows.push(h('div', 'login-row', h('span', 'login-l', 'Code'), h('code', 'login-code', l.code),
        h('button', { type: 'button', class: 'btn sm', onclick: (ev) => copyText(l.code, ev.currentTarget) }, 'Copy')));
    }
    if (l.paste) {
      const inp = h('input', { class: 'input mono', type: 'text', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', placeholder: url ? 'Paste the code the page shows' : 'Paste it here', 'aria-label': url ? 'Code from the sign-in page' : 'Answer' });
      const btn = h('button', { type: 'submit', class: 'btn primary sm' }, 'Send');
      rows.push(h('form', { class: 'login-row', novalidate: true, onsubmit: (ev) => {
        ev.preventDefault();
        if (inp.value.trim()) sendLoginCode(inp.value.trim(), btn);
      } }, inp, btn));
    }
    fill(C.dlgLogin, rows);
  }

  // sendLoginCode types the code a sign-in page gave into the terminal and
  // presses Enter. The sign-in step counts as a dialog, where a message's
  // Enter is held back, so Enter goes as a key of its own.
  async function sendLoginCode(text, btn) {
    btn.disabled = true;
    try {
      await api('POST', chatAPI('input'), { text });
      await new Promise((r) => setTimeout(r, 300));
      await api('POST', chatAPI('input'), { keys: ['enter'] });
    } catch (e) {
      toast(`Could not send the code: ${e.message}`, 'error');
      btn.disabled = false;
      return;
    }
    chat.held = false;
    renderDock();
    setTimeout(refreshScreen, 500);
  }

  // ---- the message box

  // effortLevel is how many bars an effort gets: its place among the
  // agent's efforts, for names the page does not know.
  const EFFORT_LEVEL = { none: 0, minimal: 1, low: 1, medium: 2, high: 3, xhigh: 4, max: 5, ultra: 6, ultracode: 6 };
  const effortLevel = (id, list) => EFFORT_LEVEL[id] ?? Math.max(1, Math.min(6, (list || []).findIndex((e) => e.id === id) + 1));

  function effortBars(n) {
    return h('span', { class: 'effort-bars', 'aria-hidden': 'true' }, [4, 5.5, 7, 8.5, 10, 12].map((ht, i) => {
      const b = h('span', i < n ? 'on' : null);
      b.style.height = ht + 'px';
      return b;
    }));
  }

  // moreBtn is the "+" of a message box's toolbar on phones (and in a
  // narrow split, see fitBar), where the row has no room for every button: those marked .not-phone are under it,
  // as the menu items items(close) gives.
  function moreBtn(items) {
    const b = h('button', { type: 'button', class: 'cpick icon-only more-btn', 'aria-label': 'Attach and more', 'aria-haspopup': 'menu', 'aria-expanded': 'false' }, icon('plus'));
    b.addEventListener('click', () => openMenu(b, (el, close) => el.append(...items(close).filter(Boolean)), { label: 'Attach and more' }));
    return b;
  }

  // fitBar: a toolbar too narrow for the pickers' names (one is cut short)
  // is .tight, where the effort picker shows its bars and not its name and
  // the plan usage no window name, so the model's name gets the room. If
  // it is cut even so, the bar is .tighter too: the usage is its bar
  // alone; and .few last (half a window can be that narrow), with the "+"
  // of phones. What goes stays in the buttons' labels, titles and menus.
  // Widths to the fraction of a pixel: the ellipsis shows for a cut that
  // scrollWidth and clientWidth round away.
  function fitBar(bar) {
    bar.classList.remove('tight', 'tighter', 'few');
    const text = document.createRange();
    const cut = () => [...bar.querySelectorAll('.cpick .lbl')].some((l) => {
      if (!l.getClientRects().length) return false; // hidden, not squeezed to nothing
      text.selectNodeContents(l);
      return text.getBoundingClientRect().width > l.getBoundingClientRect().width + 0.01;
    });
    if (!cut()) return;
    bar.classList.add('tight');
    if (cut()) bar.classList.add('tighter');
    if (cut()) bar.classList.add('few');
  }

  // watchBar fits bar again, in the next frame, whenever it or one of its
  // buttons changes size (a button shows or hides, the phone turns) or a
  // name in it changes: under .tight a new effort name resizes nothing.
  function watchBar(bar) {
    let raf = 0;
    const later = () => {
      if (!raf) raf = requestAnimationFrame(() => {
        raf = 0;
        if (bar.isConnected) fitBar(bar);
      });
    };
    const ro = new ResizeObserver(later);
    ro.observe(bar);
    for (const c of bar.children) ro.observe(c);
    new MutationObserver(later).observe(bar, { childList: true, subtree: true, characterData: true });
    return bar;
  }

  function chatComposer() {
    const ta = h('textarea', { id: 'chat-input', rows: 1, spellcheck: 'true' });
    ta.value = loadDraft(chat.host, chat.id);
    const thumbs = h('div', 'attach-list');
    const file = h('input', { type: 'file', multiple: true, hidden: true, tabindex: '-1', 'aria-hidden': 'true' });
    const attach = h('button', { type: 'button', class: 'cpick icon-only not-phone', 'aria-label': 'Attach images or files', title: 'Attach images or files (or paste, or drop them)', onclick: () => file.click() }, icon('clip'));
    const secretBtn = h('button', { type: 'button', class: 'cpick icon-only not-phone', 'aria-label': 'Share a secret', onclick: openChatSecret }, icon('key'));
    const modelBtn = h('button', { type: 'button', class: 'cpick model', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => chatModelMenu(ev.currentTarget) });
    const effortBtn = h('button', { type: 'button', class: 'cpick effort', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => chatEffortMenu(ev.currentTarget) });
    const usageBtn = h('button', { type: 'button', class: 'cpick usage', 'aria-haspopup': 'dialog', 'aria-expanded': 'false', onclick: (ev) => usagePop(ev.currentTarget) });
    const keysBtn = h('button', { type: 'button', class: 'cpick icon-only not-phone', 'aria-label': 'Terminal keys', title: 'Keys for the agent’s own dialogs', 'aria-pressed': 'false', onclick: () => { chat.keys = !chat.keys; renderKeys(); api_.update(); } }, icon('keyboard'));
    // Phones: attaching, a secret and the terminal keys under one "+".
    const more = moreBtn((close) => {
      const shared = ((chat.agent || {}).secrets || []).length;
      return [
        mi({ icon: 'clip', label: 'Attach images or files', disabled: attach.disabled, onSelect: () => { close(); file.click(); } }),
        mi({ icon: 'key', label: 'Share a secret', sub: 'Such as an API key' + (shared ? ` · ${shared} shared` : ''), disabled: secretBtn.disabled, onSelect: () => { close(); openChatSecret(); } }),
        keysBtn.hidden ? null : mi({ icon: 'keyboard', label: 'Terminal keys', sub: 'Keys for the agent’s own dialogs', toggle: true, checked: keysBtn.getAttribute('aria-pressed') === 'true', onSelect: () => { close(); keysBtn.click(); } }),
      ];
    });
    const stop = h('button', { type: 'button', class: 'stop-btn', 'aria-label': 'Stop', title: 'Interrupt the agent’s turn, as Esc in its terminal (Ctrl+C)', onclick: interruptChat }, icon('stop'), h('span', 'stop-lbl', 'Stop'));
    const queueBtn = h('button', { type: 'button', class: 'cpick icon-only queue-btn', 'aria-label': 'Queue', onclick: queueMessage }, icon('queue'));
    const send = h('button', { type: 'submit', class: 'send', 'aria-label': 'Send' }, icon('arrow-up'));
    const { host: draftHost, id: draftId } = chat;
    const mic = micButton(ta, (text) => {
      saveDraft(draftHost, draftId, joinDraft(loadDraft(draftHost, draftId), text));
      const a = findAgent(draftHost, draftId);
      return a ? `“${label(a)}”` : 'the session you left';
    }, () => chatLive() && (chat.agent || {}).adapter !== 'shell');
    const prog = sendBar();
    const form = h('form', { class: 'composer', novalidate: true },
      prog.el, thumbs, ta, watchBar(h('div', 'ctoolbar', more, attach, secretBtn, modelBtn, effortBtn, usageBtn, h('span', 'grow'), keysBtn, stop, queueBtn, mic.el, send)), file);

    const fit = () => {
      ta.style.height = 'auto';
      ta.style.height = Math.min(ta.scrollHeight + 2, viewHeight() * 0.4) + 'px';
    };
    file.addEventListener('change', () => {
      addChatFiles(file.files);
      file.value = '';
    });
    ta.addEventListener('paste', (ev) => {
      const files = mediaFiles(ev.clipboardData);
      if (!files.length) return;
      ev.preventDefault();
      addChatFiles(files);
    });
    ta.addEventListener('input', () => {
      fit();
      if (chat.open) saveDraft(chat.host, chat.id, ta.value);
      api_.update();
    });
    // Enter sends (Shift+Enter: a new line). On touch devices Enter is a
    // new line, and Shift+Enter or Ctrl/Cmd+Enter on a hardware keyboard
    // sends. The on-screen keyboard sets shiftKey on Return while it
    // auto-capitalizes, so Shift counts only if its own key went down.
    let shift = false;
    ta.addEventListener('keyup', (ev) => { if (ev.key === 'Shift') shift = false; });
    ta.addEventListener('blur', () => { shift = false; });
    ta.addEventListener('keydown', (ev) => {
      if (ev.key === 'Shift') shift = true;
      if (ev.key !== 'Enter' || ev.isComposing) return;
      if (ev.altKey && !ev.shiftKey && !ev.ctrlKey && !ev.metaKey) {
        ev.preventDefault();
        queueMessage();
        return;
      }
      if (touch() ? ev.ctrlKey || ev.metaKey || (ev.shiftKey && shift) : !ev.shiftKey) {
        ev.preventDefault();
        sendMessage();
      }
    });
    form.addEventListener('submit', (ev) => {
      ev.preventDefault();
      sendMessage();
    });
    thumbs.addEventListener('click', (ev) => {
      const b = ev.target.closest('button[data-image], button[data-video], button[data-secret]');
      if (!b) return;
      if (b.dataset.video) dropVideos(chat.videos.splice(Number(b.dataset.video), 1));
      else if (b.dataset.secret) chat.secrets.splice(Number(b.dataset.secret), 1);
      else chat.images.splice(Number(b.dataset.image), 1);
      api_.paint();
      if (!touch()) ta.focus();
    });

    const api_ = {
      el: form, ta, fit, mic, progress: prog.set,
      paint() {
        renderThumbs(thumbs, chat.images, chat.videos, chat.secrets);
        api_.update();
      },
      update() {
        const a = chat.agent || {};
        const live = chatLive();
        const shell = a.adapter === 'shell';
        const short = AGENT_NAMES[a.adapter] || 'the agent';
        ta.disabled = !live || shell;
        ta.setAttribute('aria-label', 'Message ' + short);
        ta.placeholder = shell ? 'A shell takes input in its terminal'
          : askShown() ? 'Or reply in your own words instead'
            : chatDialog() ? 'Type into the dialog (Enter is not pressed)'
              : keyboard() && !cramped() ? `Message ${short} · Enter sends, Shift+Enter adds a line` : 'Message ' + short;
        attach.disabled = !live || shell || chat.sending || askShown();
        secretBtn.disabled = !live || shell || chat.sending || askShown();
        const shared = (a.secrets || []).length;
        secretBtn.title = `Share a secret, such as an API key: ${short} gets it as a file, the chat only its name` + (shared ? ` · ${shared} shared` : '');
        secretBtn.classList.toggle('has', shared > 0);
        more.classList.toggle('has', shared > 0);
        stop.hidden = !chatBusy();
        stop.disabled = chat.interrupting;
        queueBtn.hidden = !live || shell;
        queueBtn.disabled = chat.queueing || askShown() || chat.images.length > 0 || (!ta.value.trim() && !chat.videos.length && !chat.secrets.length);
        queueBtn.title = chat.images.length ? 'Images cannot be queued: send them now'
          : `Queue it: sent once ${short} is done${keyboard() ? ` (${MAC ? '⌥' : 'Alt+'}Enter)` : ''}`;
        keysBtn.hidden = shell || !live;
        keysBtn.setAttribute('aria-pressed', String(chat.keys || dialogShown()));
        more.disabled = attach.disabled && secretBtn.disabled && keysBtn.hidden;
        syncMic(mic);
        send.disabled = !live || shell || chat.sending || (!ta.value.trim() && !chat.images.length && !chat.videos.length && !chat.secrets.length);
        // plan usage: the fullest window that counts the model in use
        const use = chatUsage();
        const top = use && use.top;
        usageBtn.hidden = !top || !live;
        const useKey = top ? JSON.stringify([use.model, use.mine]) : '';
        if (top && usageBtn._key !== useKey) {
          usageBtn._key = useKey;
          fill(usageBtn, usageMini(top, true));
          usageBtn.title = `${use.u.name || a.adapter} plan usage${use.model ? ' for ' + use.model : ''}: ` + use.mine.map(limitSays).join(' · ');
          usageBtn.setAttribute('aria-label', `Plan usage: ${top.label} ${Math.round(top.percent)}% used`);
        }
        // model and effort
        const m = chat.model;
        modelBtn.hidden = !m;
        effortBtn.hidden = true;
        if (!m) return;
        const cur = m.models.find((x) => x.id === m.model);
        fill(modelBtn, logo(a.adapter), h('span', 'lbl', cur ? cur.label : m.name || 'default model'), icon('chevron-down', 'chev'));
        modelBtn.setAttribute('aria-label', 'Model: ' + (cur ? cur.label : m.name || 'default'));
        const efforts = cur ? m.efforts.filter((e) => cur.efforts.includes(e.id)) : m.efforts;
        const ecur = efforts.find((e) => e.id === m.effort);
        effortBtn.hidden = !efforts.length && !m.effort;
        fill(effortBtn, effortBars(effortLevel(m.effort, m.efforts)), h('span', 'lbl', ecur ? ecur.label : m.effort || 'Effort'), icon('chevron-down', 'chev'));
        effortBtn.setAttribute('aria-label', 'Effort: ' + (ecur ? ecur.label : m.effort || 'default'));
        const can = m.switch && live && !chat.switching;
        const why = !live ? 'the session has ended' : !m.switch ? 'this agent cannot switch a running session: choose when starting one' : 'a switch holds for this session only';
        modelBtn.title = `Model${m.name ? ': ' + m.name : ''} · ${why}`;
        effortBtn.title = `Effort${m.effort ? ': ' + m.effort : ''} · ${why}`;
        modelBtn.disabled = !can && !m.models.length;
        effortBtn.disabled = !can || !efforts.length;
      },
    };
    api_.paint();
    requestAnimationFrame(fit);
    return api_;
  }

  function chatModelMenu(anchor) {
    const m = chat.model;
    if (!m) return;
    const can = m.switch && chatLive() && !chat.switching;
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Model'));
      if (!m.models.some((x) => x.id === m.model)) el.append(mi({ label: m.name || 'default model', checked: true, disabled: true }));
      for (const x of m.models) {
        el.append(mi({ label: x.label, checked: x.id === m.model, disabled: !can && x.id !== m.model, onSelect: () => {
          close();
          if (x.id !== m.model) switchChatModel(x.id, '');
        } }));
      }
      el.append(h('div', 'menu-sep'), h('p', 'menu-note', can ? 'Switches this session only; your defaults stay.'
        : !chatLive() ? 'The session has ended.' : 'This agent cannot switch a running session: choose the model when you start one.'));
    }, { label: 'Model' });
  }

  function chatEffortMenu(anchor) {
    const m = chat.model;
    if (!m) return;
    const cur = m.models.find((x) => x.id === m.model);
    const efforts = cur ? m.efforts.filter((e) => cur.efforts.includes(e.id)) : m.efforts;
    const can = m.switch && chatLive() && !chat.switching;
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Effort'));
      for (const e of efforts) {
        el.append(mi({ custom: effortBars(effortLevel(e.id, m.efforts)), label: e.label, checked: e.id === m.effort, disabled: !can && e.id !== m.effort, onSelect: () => {
          close();
          if (e.id !== m.effort) switchChatModel('', e.id);
        } }));
      }
      el.append(h('div', 'menu-sep'), h('p', 'menu-note', can ? 'For this session only.' : 'This agent cannot change it mid-session.'));
    }, { label: 'Effort' });
  }

  // limitModel names the model a plan limit counts, '' if it counts every
  // model. Daemons that do not tell have it in the label only ("week
  // Fable"): there it is the model of the session's agent the label names.
  function limitModel(l, models) {
    if (l.model) return l.model;
    const words = (l.label || '').toLowerCase().split(/\s+/).slice(1);
    const m = (models || []).find((x) => words.includes(x.id.toLowerCase()) || words.includes((x.label || '').toLowerCase()));
    return m ? m.label || m.id : '';
  }

  // chatUsage is the plan usage of the account the session's agent CLI is
  // signed in with on its machine: mine are the limits that count the model
  // the session runs on (top the fullest of them), others those of other
  // models. null if it is unknown or the agent has no plan limits.
  function chatUsage() {
    const a = chat.agent;
    if (!admin || !a) return null;
    const list = S.usage.get(chat.host || (S.server && S.server.id));
    const u = list && list.find((x) => x.id === a.adapter);
    if (!u || !u.available || u.noUsage) return null;
    const m = chat.model;
    const cur = m && m.models.find((x) => x.id === m.model);
    const names = m ? [m.model, cur && cur.label, m.name].filter(Boolean).map((s) => s.toLowerCase()) : [];
    const mine = [];
    const others = [];
    for (const l of u.limits || []) {
      const scope = limitModel(l, m && m.models).toLowerCase();
      (!scope || names.some((n) => n.includes(scope) || scope.includes(n)) ? mine : others).push(l);
    }
    const top = mine.reduce((t, l) => (!t || l.percent > t.percent ? l : t), null);
    return { u, mine, others, top, model: cur ? cur.label : (m && m.name) || '' };
  }

  const limitSays = (l) => `${l.label} ${Math.round(l.percent)}%` + (l.resetsAtMs ? ` (resets ${clock(l.resetsAtMs)})` : '');

  function usagePop(anchor) {
    openMenu(anchor, (el, close, menu) => {
      menu.repaint = () => fill(el, usageBody());
      menu.repaint();
    }, { label: 'Plan usage', role: 'dialog' });
  }

  function repaintUsage() {
    if (MENU && MENU.repaint && MENU.o.label === 'Plan usage') MENU.repaint();
  }

  function usageBody() {
    const use = chatUsage();
    const a = chat.agent || {};
    if (!use) return h('div', 'pop-pad use-pop', h('p', 'ag-none', 'The plan usage is unknown.'));
    const { u } = use;
    const row = (l) => meter(l.label, l.percent, `${Math.round(l.percent)}%`, 70, 90,
      `${l.label}: ${Math.round(l.percent)}% used` + (l.resetsAtMs ? `, resets ${new Date(l.resetsAtMs).toLocaleString()}` : ''), l.resetsAtMs ? clock(l.resetsAtMs) : '');
    const where = chat.host || S.remote.size ? ' on ' + hostName(chat.host) : '';
    return h('div', 'pop-pad use-pop',
      h('div', 'ag-h', logo(a.adapter), h('span', 'trunc', (u.name || a.adapter) + ' plan usage'), u.plan ? h('span', 'chip', u.plan) : null),
      u.account ? h('div', { class: 'ag-acct', title: 'Signed in as ' + u.account.email + (u.account.org ? ' (' + u.account.org + ')' : '') + where },
        h('span', 'trunc', u.account.email), u.account.org ? h('span', 'muted', u.account.org) : null) : null,
      use.mine.length ? h('div', 'use-sec',
        h('div', 'use-l', use.model ? [`Counts for this session · `, h('strong', null, use.model)] : 'Counts for this session'),
        use.mine.map(row)) : h('p', 'ag-none', u.error ? 'Usage unknown: ' + u.error : 'No plan limits'),
      use.others.length ? h('div', 'use-sec', h('div', 'use-l', 'Other models'), use.others.map(row)) : null,
      u.asOfMs && Date.now() - u.asOfMs >= USAGE_STALE_MS ? h('p', 'ag-none', 'as of ' + clock(u.asOfMs) + (u.error ? ' · ' + u.error : '')) : null);
  }

  // chatModel takes the model of a chat reply. Replies read while a switch
  // went on, or just before it ended, would undo it on the page.
  function chatModel(m) {
    if (chat.switching || Date.now() - chat.switchedAt < 2000) return;
    if (same(m || null, chat.model)) return;
    chat.model = m || null;
    if (C.comp) C.comp.update();
  }

  // chatTokens takes what the session used so far, its subagents included,
  // from a chat reply. The header's count changes in place: drawing the
  // header again would take the focus from its buttons.
  function chatTokens(t) {
    if (same(t || null, chat.tokens)) return;
    const had = !!chat.tokens;
    chat.tokens = t || null;
    if (had && t && C.tokens) paintChatTokens();
    else renderChatHead();
    if (MENU && MENU.repaint && MENU.o.label === 'Tokens') MENU.repaint();
  }

  function paintChatTokens() {
    fill(C.tokens, icon('chart'), h('span', null, fmtTokens(newTokens(chat.tokens))));
    C.tokens.title = 'Tokens used: ' + tokensSay(chat.tokens);
    C.tokens.setAttribute('aria-label', C.tokens.title);
  }

  function tokensPop(anchor) {
    openMenu(anchor, (el, close, menu) => {
      menu.repaint = () => fill(el, h('div', 'pop-pad use-pop',
        h('div', 'ag-h', icon('chart', 'i-sm'), 'Tokens this session used'),
        tokenSplit(chat.tokens || {}),
        h('p', 'ag-none', 'Its subagents included. ', h('a', { class: 'link-btn', href: '#/tokens', onclick: () => close(false) }, 'All sessions'))));
      menu.repaint();
    }, { label: 'Tokens', role: 'dialog' });
  }

  // switchChatModel switches the session to model and/or effort; a new
  // model keeps the effort shown if it runs at it.
  async function switchChatModel(model, effort) {
    const m = chat.model;
    if (!m || chat.switching || !chatLive()) return;
    const body = { model: model && model !== m.model ? model : '', effort: '' };
    const to = m.models.find((x) => x.id === (body.model || m.model));
    if (body.model) body.effort = to && to.efforts.includes(m.effort) ? m.effort : '';
    else if (effort && effort !== m.effort) body.effort = effort;
    if (!body.model && !body.effort) return;
    const text = [to ? to.label : m.name, (m.efforts.find((e) => e.id === (body.effort || m.effort)) || {}).label].filter(Boolean).join(' · ');
    const seq = chat.seq;
    chat.switching = true;
    C.comp?.update();
    renderChatStatus();
    try {
      const r = await api('POST', chatAPI('model'), body);
      if (seq !== chat.seq) return;
      chat.model = (r && r.model) || m;
      toast(`${text || 'Switched'} for this session`);
    } catch (e) {
      if (seq !== chat.seq) return;
      toast(`Could not switch: ${e.message}`, 'error');
    }
    chat.switching = false;
    chat.switchedAt = Date.now();
    C.comp?.update();
    renderChatStatus();
  }

  async function sendMessage() {
    if (!C.comp) return;
    const ta = C.comp.ta;
    const text = ta.value;
    const images = chat.images;
    const videos = chat.videos.slice();
    const secrets = chat.secrets.slice();
    const { host, id } = chat;
    if ((!text.trim() && !images.length && !videos.length && !secrets.length) || chat.sending || !chatLive()) return;
    if (askShown() && chat.askForm) {
      if (images.length || videos.length || secrets.length) {
        toast(`Answer the questions first, then send the ${images.length ? 'images' : videos.length ? 'files' : 'secrets'}`, 'warn');
        return;
      }
      // In place of answers: the agent gets the text instead.
      if (await sendAnswer(chat.askForm, { decline: text }) && ta.value === text) {
        ta.value = '';
        C.comp.fit();
        saveDraft(host, id, '');
      }
      return;
    }
    const problem = imagesProblem(images) || videosProblem(videos);
    if (problem) {
      toast(problem, 'warn');
      return;
    }
    const seq = chat.seq;
    chat.sending = true;
    chat.held = false;
    C.comp.update();
    let held = false;
    try {
      // The secrets go first, into their files; the message names them.
      const said = await shareSecrets(secrets);
      // The daemon holds Enter back if the agent shows a dialog, where
      // Enter picks the highlighted option whatever was typed.
      const body = { text: withSecrets(withVideos(text, videos), said), submit: true };
      let r;
      if (images.length) {
        body.images = images.map((im) => im.data);
        C.comp.progress(0, images.length);
        r = await apiUpload('POST', chatAPI('input'), body, (frac) => {
          if (seq === chat.seq) C.comp?.progress(frac, images.length);
        });
      } else r = await api('POST', chatAPI('input'), body);
      held = !!(r && r.held);
      if (seq === chat.seq || loadDraft(host, id) === text) saveDraft(host, id, '');
      if (seq === chat.seq) {
        ta.value = '';
        C.comp.fit();
        chat.images = chat.images.filter((im) => !images.includes(im));
        chat.videos = chat.videos.filter((v) => !videos.includes(v));
        chat.secrets = chat.secrets.filter((x) => !secrets.includes(x));
        C.comp.paint();
        C.scroll.scrollTop = C.scroll.scrollHeight;
      }
    } catch (e) {
      toast(`Could not send: ${e.message}`, 'error');
    }
    if (seq !== chat.seq) return;
    C.comp?.progress(null);
    chat.sending = false;
    chat.held = held;
    renderDock();
    if (keyboard()) ta.focus();
  }

  // queueMessage queues the text in the message box (POST .../queue): the
  // daemon types it in once the agent is done with its turn and anything
  // queued before it.
  async function queueMessage() {
    if (!C.comp || chat.queueing || !chatLive() || askShown()) return;
    const ta = C.comp.ta;
    const text = ta.value;
    const videos = chat.videos.slice();
    const secrets = chat.secrets.slice();
    const { host, id, seq } = chat;
    if (!text.trim() && !videos.length && !secrets.length) return;
    if (chat.images.length) {
      toast('Images cannot be queued: send them now, or remove them', 'warn');
      return;
    }
    const problem = videosProblem(videos);
    if (problem) {
      toast(problem, 'warn');
      return;
    }
    chat.queueing = true;
    C.comp.update();
    try {
      const said = await shareSecrets(secrets);
      const r = await api('POST', chatAPI('queue'), { add: withSecrets(withVideos(text, videos), said) });
      if (seq === chat.seq || loadDraft(host, id) === text) saveDraft(host, id, '');
      if (seq === chat.seq) {
        ta.value = '';
        C.comp.fit();
        chat.videos = chat.videos.filter((v) => !videos.includes(v));
        chat.secrets = chat.secrets.filter((x) => !secrets.includes(x));
        C.comp.paint();
      }
      if (r && r.agent) putAgent(host, r.agent);
    } catch (e) {
      toast(`Could not queue: ${e.message}`, 'error');
    }
    if (seq !== chat.seq) return;
    chat.queueing = false;
    renderDock();
    if (keyboard()) ta.focus();
  }

  // editQueue removes a queued message ({remove: id}) or resumes the
  // queue ({paused: false}).
  async function editQueue(body) {
    const { host } = chat;
    try {
      const r = await api('POST', chatAPI('queue'), body);
      if (r && r.agent) putAgent(host, r.agent);
    } catch (e) {
      toast(`Could not ${body.remove ? 'remove it' : 'resume the queue'}: ${e.message}`, 'error');
    }
  }

  // renderQueue shows the messages queued for the agent above the box.
  function renderQueue() {
    if (!C.queue) return;
    const a = chat.agent;
    const q = (chatLive() && a.queue) || [];
    const key = JSON.stringify([q, a && a.queuePaused, a && a.adapter]);
    if (key === C.queueKey) return;
    C.queueKey = key;
    if (!q.length) {
      fill(C.queue);
      return;
    }
    const short = AGENT_NAMES[a.adapter] || 'the agent';
    const resume = a.queuePaused ? h('button', { type: 'button', class: 'btn sm', title: 'Stop pauses the queue: go on sending it', onclick: () => editQueue({ paused: false }) }, icon('play'), 'Resume') : null;
    fill(C.queue, h('section', { class: 'queue' + (a.queuePaused ? ' paused' : ''), 'aria-label': 'Queued messages' },
      h('div', 'queue-h', icon('queue'),
        h('span', 'grow', `${q.length} queued · `, a.queuePaused ? 'paused' : `the next goes in once ${short} is done`), resume),
      h('ol', 'queue-list', q.map((m, i) => h('li', 'queue-item',
        h('span', 'queue-n', String(i + 1)),
        m.from ? h('span', 'queue-from', m.reply ? `${m.from}’s answer` : `from ${m.from}`) : null,
        h('span', { class: 'queue-text', title: m.text }, m.text),
        iconBtn('x', `Remove “${m.text.length > 40 ? m.text.slice(0, 40) + '…' : m.text}” from the queue`, () => editQueue({ remove: m.id })))))));
  }

  async function sendKey(key) {
    if (!chatLive()) return;
    chat.held = false;
    try {
      await api('POST', chatAPI('input'), { keys: [key] });
    } catch (e) {
      toast(`Could not send the key: ${e.message}`, 'error');
      return;
    }
    renderDock();
    setTimeout(refreshScreen, 150);
  }

  // interruptChat interrupts the agent's turn as Esc in its terminal does
  // (POST .../interrupt): the daemon waits for the transcript to record it
  // and makes the agent idle. A daemon without that route gets Esc.
  async function interruptChat() {
    if (!chatBusy() || chat.interrupting) return;
    const { host, seq } = chat;
    chat.interrupting = true;
    C.comp?.update();
    renderChatStatus();
    let r = null;
    try {
      r = await api('POST', chatAPI('interrupt'));
    } catch (e) {
      if (e.status === 404 || e.status === 405) {
        r = await api('POST', chatAPI('input'), { keys: ['escape'] }).then(() => ({ interrupted: true }), (e2) => ({ error: e2 }));
      } else r = { error: e };
    }
    if (seq !== chat.seq) return;
    chat.interrupting = false;
    if (r.error) toast(`Could not interrupt: ${r.error.message}`, 'error');
    else if (!r.interrupted) toast('Esc was pressed, but the agent shows no interruption yet', 'warn');
    if (r.agent) putAgent(host, r.agent);
    renderDock();
    setTimeout(refreshScreen, 150);
  }

  // ---- questions
  //
  // Questions the agent asks in a dialog of choices (Claude's
  // AskUserQuestion), as a form above the message box: each chat reply
  // lists those it waits on (asks), POST .../answer answers one. The dialog
  // stays open in the terminal too; whichever answers first wins. A message
  // sent while the form shows replies in place of answers.

  const askShown = () => (chatLive() && chat.asks[0]) || null;

  function chatAsks(asks) {
    asks = (asks || []).filter((a) => !chat.answered.has(a.id));
    if (asks.map((a) => a.id).join(',') === chat.asks.map((a) => a.id).join(',')) return;
    chat.asks = asks;
    renderDock();
  }

  function renderChatAsk() {
    if (!C.ask) return;
    const a = askShown();
    if (!a) {
      if (chat.askForm) fill(C.ask);
      chat.askForm = null;
      return;
    }
    // Built once per question: a reply must not undo the picks.
    if (!chat.askForm || chat.askForm.id !== a.id) {
      chat.askForm = askForm(a);
      fill(C.ask, chat.askForm.el);
    }
    paintAsk();
  }

  // askForm builds the form of a question: per question its options, one to
  // type, a preview of the option looked at, and a note.
  function askForm(a) {
    const form = { id: a.id, sending: false, qs: [] };
    const body = h('div', 'ask-body');
    a.questions.forEach((q, qi) => {
      const name = `ask-${a.id}-${qi}`;
      const type = q.multiSelect ? 'checkbox' : 'radio';
      const fq = { q, opts: [], other: null, note: null };
      const opts = h('div', 'opts');
      // The preview of the option looked at, else of the one picked. Its
      // box keeps its size: options moving under the pointer would take
      // the click meant for another.
      const hasPreview = (q.options || []).some((o) => o.preview);
      const preview = h('pre', 'opt-preview');
      preview.hidden = !hasPreview;
      const showPreview = (o) => {
        if (!hasPreview) return;
        const p = (o && o.preview) || (fq.opts.find((x) => x.input.checked && x.preview) || {}).preview;
        preview.textContent = p || 'Point at an option to see its preview.';
        preview.classList.toggle('empty-p', !p);
      };
      for (const o of q.options || []) {
        const input = h('input', { type, name, value: o.label, onchange: () => { showPreview(o.preview ? o : null); paintAsk(); } });
        const lab = h('label', 'opt', input, h('span', null, h('span', 'opt-l', o.label), o.description ? h('span', 'opt-d', o.description) : null));
        if (o.preview) {
          lab.addEventListener('mouseenter', () => showPreview(o));
          lab.addEventListener('mouseleave', () => showPreview(null));
          lab.addEventListener('focusin', () => showPreview(o));
        }
        fq.opts.push({ label: o.label, input, preview: o.preview || '' });
        opts.append(lab);
      }
      // One of their own, as in the terminal's "Type something".
      const oin = h('input', { type, name, 'aria-label': 'Your own answer' });
      const otext = h('input', { class: 'input', type: 'text', maxlength: 8000, placeholder: 'Something else…', 'aria-label': `Your own answer to: ${q.question}` });
      otext.addEventListener('input', () => {
        oin.checked = otext.value.trim() !== '' || (!q.multiSelect && oin.checked);
        paintAsk();
      });
      otext.addEventListener('focus', () => {
        if (!q.multiSelect && otext.value.trim()) oin.checked = true;
        paintAsk();
      });
      otext.addEventListener('keydown', (ev) => {
        if (ev.key === 'Enter' && !ev.isComposing) {
          ev.preventDefault();
          submitAsk();
        }
      });
      oin.addEventListener('change', () => {
        if (oin.checked && !otext.value.trim()) otext.focus();
        paintAsk();
      });
      fq.other = { input: oin, text: otext };
      opts.append(h('label', 'opt own', oin, otext));
      const note = h('textarea', { class: 'input', rows: 2, maxlength: 8000, placeholder: 'A note for the agent on this answer', 'aria-label': `Note on: ${q.question}`, hidden: true });
      const addNote = h('button', { type: 'button', class: 'btn ghost sm ask-note-btn', onclick: () => { note.hidden = false; addNote.hidden = true; note.focus(); } }, icon('plus'), 'Note');
      fq.note = note;
      body.append(h('fieldset', 'ask-fs',
        h('legend', 'ask-q', q.header ? h('span', 'ask-tag', q.header) : null, h('span', null, q.question), q.multiSelect ? h('span', 'ask-multi', 'pick any') : null),
        opts, preview, addNote, note));
      showPreview(null);
      form.qs.push(fq);
    });
    form.progress = h('span', 'prog');
    form.send = h('button', { type: 'button', class: 'btn primary sm', onclick: submitAsk }, 'Answer');
    form.more = h('span', 'more');
    const who = chat.agent && chat.agent.adapter === 'claude' ? 'Claude asks' : 'The agent asks';
    form.el = h('section', { class: 'ask', 'aria-label': 'Questions from the agent' },
      h('div', 'ask-h', icon('alert'), who, form.more),
      body,
      h('div', 'ask-foot', h('span', 'hint', 'Answer here or in the terminal, or reply below instead'), form.progress, form.send));
    return form;
  }

  // askAnswer is what the form says: {answers, notes}, and how many
  // questions are still unanswered.
  function askAnswer(form) {
    const answers = {};
    const notes = {};
    let open = 0;
    for (const fq of form.qs) {
      const picks = fq.opts.filter((o) => o.input.checked).map((o) => o.label);
      const own = fq.other.text.value.trim();
      if (fq.other.input.checked && own) picks.push(own);
      if (!picks.length) open++;
      else answers[fq.q.question] = picks;
      const note = fq.note.value.trim();
      if (note) notes[fq.q.question] = note;
    }
    return { answers, notes, open };
  }

  function paintAsk() {
    const form = chat.askForm;
    if (!form) return;
    const { open } = askAnswer(form);
    const n = form.qs.length;
    form.progress.textContent = n > 1 ? `${n - open} of ${n} answered` : '';
    form.send.disabled = open > 0 || form.sending || !chatLive();
    form.send.textContent = form.sending ? 'Sending…' : 'Answer';
    form.more.textContent = chat.asks.length > 1 ? `${chat.asks.length - 1} more after this` : '';
  }

  async function submitAsk() {
    const form = chat.askForm;
    if (!form) return;
    const { answers, notes, open } = askAnswer(form);
    if (open) return;
    await sendAnswer(form, Object.keys(notes).length ? { answers, notes } : { answers });
  }

  // sendAnswer answers the form's question; it reports whether that worked.
  async function sendAnswer(form, body) {
    if (form.sending || !chatLive()) return false;
    const seq = chat.seq;
    form.sending = true;
    paintAsk();
    let ok = false;
    try {
      await api('POST', chatAPI('answer'), Object.assign({ ask: form.id }, body));
      ok = true;
    } catch (e) {
      toast(e.status === 404 ? 'That question was answered already, or is gone' : `Could not answer: ${e.message}`, 'error');
      if (e.status !== 404) {
        form.sending = false;
        if (seq === chat.seq) paintAsk();
        return false;
      }
    }
    if (seq !== chat.seq) return ok;
    chat.answered.add(form.id);
    chat.asks = chat.asks.filter((x) => x.id !== form.id);
    renderDock();
    return ok;
  }

  // ---- images and other files sent with a message
  //
  // Images: the daemon pastes each into the agent's prompt, where Claude and
  // Codex show it as [Image #n]. Big photos are scaled down here (the models
  // shrink them anyway) to keep requests small; formats the agents cannot
  // read (HEIC, …) are re-encoded as JPEG. Any other file (a video, a PDF,
  // an archive, …), and an image this browser cannot read, does not go with
  // a message: each is uploaded to the agent's machine as soon as it is
  // picked (POST .../uploads, streamed), and the message gets a line with
  // its path there, for the agent to open with its own tools. They share
  // the videos list; an entry's kind says what it is.

  const MAX_IMAGES = 10;
  const IMAGE_SIDE = 2000; // longest side, px
  const IMAGE_BYTES = 3.5 * 1024 * 1024; // the daemon's limit per image
  const IMAGE_TYPES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp'];
  const MAX_VIDEOS = 10;
  const VIDEO_BYTES = 4 * 1024 ** 3; // the daemon's limit per file
  const VIDEO_EXT = /\.(?:mp4|m4v|mov|webm|mkv|avi|3gp|mpe?g|ogv|wmv|flv)$/i;

  const isImage = (f) => f.type.startsWith('image/');
  // Some browsers give no type for some videos (MKV): the name tells.
  const isVideo = (f) => f.type.startsWith('video/') || (!f.type && VIDEO_EXT.test(f.name || ''));
  const isPDF = (f) => f.type === 'application/pdf' || /\.pdf$/i.test(f.name || '');
  // isUpload: a file that goes up to the agent's machine (addVideos).
  const isUpload = (f) => !isImage(f);
  // uploadKind names what f is in the line the message gets for it.
  const uploadKind = (f) => (isVideo(f) ? 'Video' : isPDF(f) ? 'PDF' : 'File');
  const UPLOAD_NAME = { Video: 'video', PDF: 'document.pdf', File: 'file' };
  // mediaFiles is the files pasted or dropped, if any.
  const mediaFiles = (dt) => [...(dt ? dt.files : [])];
  const chatUploads = () => (chat.host ? `/api/hosts/${encodeURIComponent(chat.host)}/uploads` : '/api/uploads');

  async function addChatFiles(files) {
    if (!chatLive() || chat.sending || askShown()) return;
    const seq = chat.seq;
    const upload = (fs) => addVideos(fs, chat.videos, chatUploads(), chat.host ? hostName(chat.host) : '', () => {
      if (seq === chat.seq) C.comp?.paint();
    });
    upload(files);
    await readImages(files, chat.images, () => seq === chat.seq, () => C.comp?.paint(), upload);
  }

  // A file dropped anywhere on the chat goes with the next message; it
  // must not open in the tab.
  function wireChatDrop(el) {
    el.addEventListener('dragover', (ev) => {
      if (ev.dataTransfer && [...ev.dataTransfer.types].includes('Files') && chatLive()) ev.preventDefault();
    });
    el.addEventListener('drop', (ev) => {
      if (!ev.dataTransfer || !ev.dataTransfer.files.length) return;
      ev.preventDefault();
      addChatFiles(ev.dataTransfer.files);
    });
  }

  // readImages adds the image files among files to images, up to
  // MAX_IMAGES in all: each at once, without data while it is read (and
  // perhaps scaled down), then ready to send. changed() runs after each
  // step; upload([f]) takes an image this browser cannot read. It stops
  // once alive() is false: the message they were for is gone.
  async function readImages(files, images, alive, changed, upload) {
    const picked = [];
    for (const f of [...files].filter(isImage)) {
      if (images.length >= MAX_IMAGES) {
        toast(`At most ${MAX_IMAGES} images per message`, 'warn');
        break;
      }
      const im = { data: '', url: '', name: f.name || 'pasted image', file: f };
      images.push(im);
      picked.push(im);
    }
    if (!picked.length) return;
    changed();
    for (const im of picked) {
      try {
        const url = await blobURL(await fitImage(im.file));
        if (!alive()) return;
        Object.assign(im, { data: url.slice(url.indexOf(',') + 1), url });
      } catch (e) {
        if (!alive()) return;
        const i = images.indexOf(im);
        if (i >= 0) images.splice(i, 1);
        if (e.unreadable && upload) upload([im.file]);
        else toast(`${im.name}: ${e.message}`, 'error');
      }
      im.file = null;
      changed();
    }
  }

  function imagesProblem(images) {
    return images.some((im) => !im.data) ? 'Wait for the images to be ready.' : '';
  }

  // sendBar shows how far the images going with a message or a start have
  // gone up: set(frac, n) for n images, frac 0 to 1 (1: all sent, the reply
  // awaited); set(null) hides it.
  function sendBar() {
    const lbl = h('span', 'lbl');
    const done = h('span');
    const bar = h('span', 'bar', done);
    const el = h('div', { class: 'send-prog', hidden: true, role: 'progressbar', 'aria-valuemin': '0', 'aria-valuemax': '100' }, lbl, bar);
    return {
      el,
      set(frac, n = 1) {
        el.hidden = frac == null;
        if (frac == null) return;
        const pct = Math.round(frac * 100);
        const what = n === 1 ? 'the image' : `${n} images`;
        lbl.textContent = frac < 1 ? `Uploading ${what} · ${pct}%` : `Uploaded ${what} · delivering…`;
        el.setAttribute('aria-valuenow', String(pct));
        el.setAttribute('aria-valuetext', lbl.textContent);
        bar.classList.toggle('wait', frac >= 1);
        done.style.width = pct + '%';
      },
    };
  }

  // fitImage returns f as is if the agents can read it and it is small
  // enough, else scaled down and re-encoded (GIFs lose their animation).
  async function fitImage(f) {
    let bmp;
    try {
      bmp = await createImageBitmap(f);
    } catch {
      throw Object.assign(new Error('this browser cannot read the image'), { unreadable: true });
    }
    try {
      const scale = Math.min(1, IMAGE_SIDE / Math.max(bmp.width, bmp.height));
      if (IMAGE_TYPES.includes(f.type) && scale === 1 && f.size <= IMAGE_BYTES) return f;
      const c = document.createElement('canvas');
      c.width = Math.max(1, Math.round(bmp.width * scale));
      c.height = Math.max(1, Math.round(bmp.height * scale));
      c.getContext('2d').drawImage(bmp, 0, 0, c.width, c.height);
      // PNG keeps screenshots sharp; photos (and PNGs too big) go JPEG.
      for (const [type, q] of [['image/png'], ['image/jpeg', 0.9], ['image/jpeg', 0.75]]) {
        if (type === 'image/png' && f.type !== 'image/png') continue;
        const b = await new Promise((res) => c.toBlob(res, type, q));
        if (b && b.size <= IMAGE_BYTES) return b;
      }
      throw new Error('too large, even scaled down');
    } finally {
      bmp.close();
    }
  }

  function blobURL(blob) {
    return new Promise((res, rej) => {
      const r = new FileReader();
      r.onload = () => res(r.result);
      r.onerror = () => rej(new Error('cannot read the image'));
      r.readAsDataURL(blob);
    });
  }

  // addVideos starts uploading the files among files that are no images
  // (all of them if all) to url, the uploads route of the agent's machine
  // (dest names it if it is another one), adding each to videos as {name,
  // size, sent, path, error, xhr, dest, kind}; changed() runs when one is
  // added, done or failed.
  function addVideos(files, videos, url, dest, changed, all = false) {
    let added = false;
    for (const f of [...files].filter((f) => all || isUpload(f))) {
      const kind = uploadKind(f);
      if (videos.length >= MAX_VIDEOS) {
        toast(`At most ${MAX_VIDEOS} files per message`, 'warn');
        break;
      }
      if (f.size > VIDEO_BYTES) {
        toast(`${f.name || UPLOAD_NAME[kind]}: too large (at most 4 GB)`, 'error');
        continue;
      }
      if (!f.size) {
        toast(`${f.name || UPLOAD_NAME[kind]}: empty, or a folder`, 'error');
        continue;
      }
      const v = { name: f.name || UPLOAD_NAME[kind], size: f.size, sent: 0, path: '', error: '', xhr: null, dest, kind };
      v.xhr = uploadFile(url, f, (sent) => {
        v.sent = sent;
        paintVideo(v);
      }, (err, r) => {
        v.xhr = null;
        if (err) v.error = err;
        else v.path = r.path;
        changed();
      });
      videos.push(v);
      added = true;
    }
    if (added) changed();
  }

  // uploadFile posts file to url (XHR, for its progress), named after it.
  // done gets an error message, or '' and the decoded reply.
  function uploadFile(url, file, progress, done) {
    const xhr = new XMLHttpRequest();
    xhr.open('POST', url + '?' + new URLSearchParams({ name: file.name || UPLOAD_NAME[uploadKind(file)] }));
    const token = getToken();
    if (token) xhr.setRequestHeader('Authorization', 'Bearer ' + token);
    xhr.upload.onprogress = (ev) => progress(ev.loaded);
    xhr.upload.onload = () => progress(file.size);
    xhr.onload = () => {
      let data = null;
      try {
        data = JSON.parse(xhr.responseText);
      } catch {
        // not JSON
      }
      if (xhr.status === 401) lostAdmin();
      if (xhr.status >= 200 && xhr.status < 300 && data && data.path) done('', data);
      else done((data && data.error) || `upload failed (${xhr.status})`);
    };
    xhr.onerror = () => done('cannot reach the daemon');
    xhr.send(file);
    return xhr;
  }

  // dropVideos stops the uploads of files still on their way and returns
  // an empty list. What has arrived stays on the machine until pruned.
  function dropVideos(videos) {
    for (const v of videos || []) if (v.xhr) v.xhr.abort();
    return [];
  }

  function videosProblem(videos) {
    if (videos.some((v) => v.error)) return 'A file could not be uploaded: remove it.';
    if (videos.some((v) => !v.path)) return 'Wait for the uploads to finish.';
    return '';
  }

  // withVideos is text with a line for each uploaded file's path appended.
  function withVideos(text, videos) {
    if (!videos.length) return text;
    const lines = videos.map((v) => `${v.kind}: ${v.path}`).join('\n');
    return text.trim() ? text.trimEnd() + '\n\n' + lines : lines;
  }

  // renderThumbs shows the images, other files and secrets to send in box,
  // each with a button to remove it (data-image, data-video or data-secret
  // is its index).
  function renderThumbs(box, images, videos = [], secrets = []) {
    box.hidden = !images.length && !videos.length && !secrets.length;
    const remove = (kind, i, name) => h('button', { type: 'button', class: 'icon-btn', ['data-' + kind]: String(i), 'aria-label': `Remove ${name}` }, icon('x'));
    fill(box, images.map((im, i) => h('div', im.data ? 'att' : 'att wait', im.data ? h('img', { src: im.url, alt: im.name, title: im.name })
      : h('span', { class: 'spin', role: 'img', 'aria-label': `Preparing ${im.name}`, title: `Preparing ${im.name}` }), remove('image', i, im.name))),
      videos.map((v, i) => {
        v.statusEl = h('span', 'st');
        v.barEl = h('span');
        const el = h('div', { class: 'att video', title: v.path || v.name }, h('span', 'nm', (v.kind === 'Video' ? '▶ ' : '▤ ') + v.name), v.statusEl, h('span', 'bar', v.barEl), remove('video', i, v.name));
        paintVideo(v);
        return el;
      }),
      secrets.map((x, i) => h('div', { class: 'att secret', title: `Secret ${x.name}: the agent gets it as a file, the chat only its name` },
        icon('key'), h('span', 'nm', x.name), remove('secret', i, 'secret ' + x.name))));
  }

  // paintVideo shows how far v's upload (a file other than an image) is.
  function paintVideo(v) {
    if (!v.statusEl) return;
    const pct = v.path ? 100 : v.size ? Math.min(99, Math.floor((v.sent / v.size) * 100)) : 0;
    // All sent from here: the daemon still stores it, or passes it on.
    const after = !v.path && !v.error && v.sent >= v.size;
    v.statusEl.textContent = v.error ? v.error : v.path ? `${fmtSize(v.size)} · uploaded`
      : after ? (v.dest ? `sending on to ${v.dest}…` : 'saving…') : `uploading ${pct}%`;
    v.statusEl.className = 'st' + (v.error ? ' bad' : '');
    v.barEl.style.width = (v.error ? 0 : after ? 100 : pct) + '%';
    v.barEl.parentNode?.classList.toggle('wait', after);
  }

  // ----------------------------------------------------------------- speech
  //
  // The microphone button of the message boxes: it records what is said
  // and puts it in as text at the cursor. The audio goes to a machine whose
  // daemon has a speech service ([speech] in its config.toml), this one
  // first; each machine's session check tells whether it has one.

  const speech = { hosts: PANE ? PANE.speech() : new Map(), rec: null }; // hosts: server id ('' here) -> has a service
  const SPEECH_MAX_MS = 10 * 60 * 1000; // a recording ends itself after 10 minutes
  // Asked for in this order: Chrome and Firefox record WebM, Safari MP4.
  const SPEECH_TYPES = ['audio/webm;codecs=opus', 'audio/mp4', 'audio/ogg;codecs=opus', 'audio/webm'];

  // setSpeech notes whether machine id has a speech service.
  function setSpeech(id, on) {
    if (speech.hosts.get(id) === on) return;
    speech.hosts.set(id, on);
    paintMics();
  }

  // speechHost is the machine that turns speech into text: this one if it
  // can, else a joined one that can; null if none can.
  function speechHost() {
    if (speech.hosts.get('')) return '';
    for (const [id, on] of speech.hosts) if (id && on && hostStates.get(id) === 'joined') return id;
    return null;
  }

  // micButton makes the microphone button of a message box: text goes in at
  // ta's cursor, or to keep(text) (it returns where it went) when the box
  // has gone by then; usable() tells whether the box takes text now.
  function micButton(ta, keep, usable) {
    const el = h('button', { type: 'button', class: 'cpick icon-only mic-btn' });
    const m = { el, ta, keep, usable };
    el.addEventListener('click', () => (speech.rec && speech.rec.mic === m ? stopDictation() : startDictation(m)));
    paintMic(m, '');
    return m;
  }

  // syncMic shows a microphone button while some machine can transcribe and
  // its box takes text, and always while it records.
  function syncMic(m) {
    if (!m) return;
    const host = speechHost();
    m.el.hidden = !(speech.rec && speech.rec.mic === m) && (host === null || !m.usable());
    if (!m.el.classList.contains('rec') && !m.el.classList.contains('busy')) {
      m.el.title = 'Dictate: speak, then click again to put it in as text' + (host === null ? '' : ` (speech to text on ${hostName(host)})`);
    }
  }

  function paintMics() {
    if (split.pane) split.pane.mics();
    if (C.comp) syncMic(C.comp.mic);
    syncMic(N.mic);
  }

  // paintMic draws state: '' (idle), 'starting' (waiting for the
  // microphone), 'rec' (recording for ms), 'busy' (turning it into text).
  function paintMic(m, state, ms) {
    const b = m.el;
    b.classList.toggle('rec', state === 'rec' || state === 'starting');
    b.classList.toggle('busy', state === 'busy');
    b.disabled = state === 'busy';
    b.setAttribute('aria-pressed', String(state === 'rec' || state === 'starting'));
    const label = state === 'rec' || state === 'starting' ? 'Stop dictating' : state === 'busy' ? 'Turning speech into text' : 'Dictate';
    b.setAttribute('aria-label', label);
    b.title = state === 'starting' ? 'Waiting for the microphone · click to cancel'
      : state === 'rec' ? 'Recording · click to stop: the text goes in at the cursor'
        : state === 'busy' ? 'Turning speech into text…' : ''; // idle: syncMic names the machine
    const secs = Math.floor((ms || 0) / 1000);
    fill(b, state === 'busy' ? h('span', { class: 'spin', 'aria-hidden': 'true' }) : icon('mic'),
      state === 'rec' ? h('span', { class: 'mic-time', 'aria-hidden': 'true' }, `${Math.floor(secs / 60)}:${String(secs % 60).padStart(2, '0')}`) : null);
    syncMic(m);
  }

  async function startDictation(m) {
    if (speech.rec) stopDictation(); // one at a time: another box's recording ends, into its box
    if (!window.isSecureContext || !navigator.mediaDevices || !navigator.mediaDevices.getUserMedia || !window.MediaRecorder) {
      toast('The browser gives the microphone only to HTTPS pages (or localhost): open the dashboard over HTTPS, as through `tailscale serve`', 'warn');
      return;
    }
    const rec = { mic: m, chunks: [], stream: null, recorder: null, started: 0, timer: 0, cancel: false };
    speech.rec = rec;
    paintMic(m, 'starting');
    let stream;
    try {
      stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    } catch (e) {
      if (speech.rec === rec) speech.rec = null;
      paintMic(m, '');
      const name = e && e.name;
      toast(name === 'NotAllowedError' ? 'The microphone is blocked: allow it for this page in the browser'
        : name === 'NotFoundError' ? 'No microphone found'
          : 'The microphone did not start: ' + ((e && e.message) || e), 'warn');
      return;
    }
    if (speech.rec !== rec) { // cancelled while the browser asked
      stream.getTracks().forEach((t) => t.stop());
      return;
    }
    const type = SPEECH_TYPES.find((t) => MediaRecorder.isTypeSupported(t));
    let recorder;
    try {
      recorder = new MediaRecorder(stream, { mimeType: type, audioBitsPerSecond: 48000 });
    } catch {
      try {
        recorder = new MediaRecorder(stream);
      } catch (e) {
        stream.getTracks().forEach((t) => t.stop());
        speech.rec = null;
        paintMic(m, '');
        toast('This browser cannot record: ' + ((e && e.message) || e), 'warn');
        return;
      }
    }
    Object.assign(rec, { stream, recorder, started: Date.now() });
    recorder.ondataavailable = (ev) => {
      if (ev.data && ev.data.size) rec.chunks.push(ev.data);
    };
    recorder.onstop = () => finishDictation(rec);
    recorder.start();
    // A box that goes (another chat opened) or hides ends its recording.
    rec.timer = setInterval(() => {
      const ms = Date.now() - rec.started;
      if (ms >= SPEECH_MAX_MS || !m.el.isConnected) stopDictation();
      else paintMic(m, 'rec', ms);
    }, 250);
    paintMic(m, 'rec', 0);
  }

  // stopDictation ends the recording: into text, or dropped if cancel.
  function stopDictation(cancel) {
    const rec = speech.rec;
    if (!rec) return;
    speech.rec = null;
    rec.cancel = !!cancel;
    clearInterval(rec.timer);
    if (rec.recorder && rec.recorder.state !== 'inactive') {
      rec.ms = Date.now() - rec.started;
      paintMic(rec.mic, cancel ? '' : 'busy');
      rec.recorder.stop(); // the last data, then finishDictation
    } else {
      paintMic(rec.mic, ''); // still waiting for the microphone: startDictation lets it go
    }
  }

  async function finishDictation(rec) {
    rec.stream.getTracks().forEach((t) => t.stop());
    const m = rec.mic;
    if (speech.rec === rec) { // it stopped by itself: the microphone went away
      speech.rec = null;
      clearInterval(rec.timer);
      rec.ms = Date.now() - rec.started;
    }
    if (rec.cancel || rec.ms < 400 || !rec.chunks.length) {
      paintMic(m, '');
      return;
    }
    const audio = new Blob(rec.chunks, { type: (rec.recorder.mimeType || rec.chunks[0].type || 'audio/webm') });
    let text;
    try {
      text = await transcribe(audio);
    } catch (e) {
      paintMic(m, '');
      toast('Speech to text failed: ' + e.message, 'error');
      return;
    }
    paintMic(m, '');
    if (!text) toast('No words heard', 'warn');
    else putSpeech(m, text);
  }

  // transcribe turns audio into text on the machine that can, and tries a
  // second time when the way there or the service broke off.
  async function transcribe(audio) {
    const host = speechHost();
    if (host === null) throw new Error('no machine of the fleet has a speech service now');
    const path = (host ? `/api/hosts/${encodeURIComponent(host)}/transcribe` : '/api/transcribe') +
      // The type goes in the URL too: a body passed on to another machine loses its own.
      '?type=' + encodeURIComponent(audio.type);
    for (let n = 1; ; n++) {
      try {
        const r = await api('POST', path, audio);
        return ((r && r.text) || '').trim();
      } catch (e) {
        if (n > 1 || ![0, 502, 503, 504].includes(e.status)) throw e;
        await new Promise((ok) => setTimeout(ok, 1500));
      }
    }
  }

  // putSpeech puts dictated text in at the cursor, spaced from the words
  // around it; a box that is gone keeps it in its draft.
  function putSpeech(m, text) {
    const ta = m.ta;
    if (!ta.isConnected) {
      toast(`The dictated text went into the draft of ${m.keep(text)}`);
      return;
    }
    const start = ta.selectionStart ?? ta.value.length;
    const end = ta.selectionEnd ?? start;
    const before = ta.value.slice(0, start);
    const after = ta.value.slice(end);
    ta.setRangeText((before && !/\s$/.test(before) ? ' ' : '') + text + (after && !/^\s/.test(after) ? ' ' : ''), start, end, 'end');
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    if (!touch()) ta.focus();
  }

  // joinDraft adds dictated text to the end of a draft.
  const joinDraft = (draft, text) => (draft.trim() ? draft.replace(/\s+$/, '') + ' ' + text : text);

  // ---------------------------------------------------------------- secrets
  //
  // A secret (an API key, a password) the agent needs: it goes to the
  // agent's machine only, into a file of its own, and the agent is told the
  // file's path with the message (POST .../secrets, or with a start), so its
  // chat, transcript and the daemon's records only ever see the name. Until
  // the message goes, it stays in this page; never in a draft or storage.

  const SECRET_NAME = /^[A-Za-z_][A-Za-z0-9_]{0,63}$/;
  const SECRET_BYTES = 64 << 10;

  // secretNameOf makes a secret's name of a file's: key.json is KEY_JSON.
  const secretNameOf = (s) => s.toUpperCase().replace(/[^A-Z0-9_]+/g, '_').replace(/^_+|_+$/g, '').replace(/^(?=\d)/, '_').slice(0, 64);

  // shareSecrets shares secrets with the open session and returns what to
  // tell the agent ('' for none).
  async function shareSecrets(secrets) {
    if (!secrets.length) return '';
    const { host } = chat;
    const r = await api('POST', chatAPI('secrets'), { add: secrets.map(({ name, value }) => ({ name, value })) });
    if (r && r.agent) putAgent(host, r.agent);
    return (r && r.text) || '';
  }

  // withSecrets is text with what tells the agent about its secrets after it.
  function withSecrets(text, said) {
    if (!said) return text;
    return text.trim() ? text.trimEnd() + '\n\n' + said : said;
  }

  function openChatSecret() {
    if (!chatLive()) return;
    const short = AGENT_NAMES[chat.agent.adapter] || 'The agent';
    const { host, id } = chat;
    secretDialog({
      who: short,
      where: hostName(host),
      list: () => chat.secrets,
      shared: () => (chat.open && chat.host === host && chat.id === id && chat.agent && chat.agent.secrets) || [],
      remove: async (name) => {
        const r = await api('POST', chatAPI('secrets'), { remove: [name] });
        if (r && r.agent) putAgent(host, r.agent);
      },
      add: (x) => {
        if (!chat.open || chat.host !== host || chat.id !== id) return;
        chat.secrets = chat.secrets.filter((y) => y.name !== x.name).concat(x);
        C.comp?.paint();
        if (keyboard()) C.comp?.ta.focus();
      },
    });
  }

  function openLaunchSecret() {
    if (launch.busy) return;
    secretDialog({
      who: AGENT_NAMES[launch.adapter] || 'The agent',
      where: hostName(launch.host),
      list: () => launch.secrets,
      add: (x) => {
        launch.secrets = launch.secrets.filter((y) => y.name !== x.name).concat(x);
        renderLaunch();
        if (keyboard()) N.ta.focus();
      },
    });
  }

  // secretDialog asks for a secret to go with the message or the start:
  // o.add({name, value}) takes it (one of the same name in o.list() is
  // replaced), o.who is the agent, o.where its machine. For a session,
  // o.shared() are the names it has, which o.remove(name) deletes.
  function secretDialog(o) {
    let busy = false;
    const name = h('input', { id: 'sec-name', class: 'input mono', autocomplete: 'off', autocapitalize: 'characters', spellcheck: 'false', maxlength: 64, placeholder: 'STRIPE_API_KEY', 'aria-describedby': 'sec-name-h' });
    const value = h('textarea', { id: 'sec-value', class: 'input mono secret-val', rows: 3, autocomplete: 'off', autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', 'data-1p-ignore': '', 'data-lpignore': 'true' });
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const say = (text, err) => {
      status.className = 'dlg-status' + (err ? ' err' : '');
      status.textContent = text;
    };
    const show = h('button', { type: 'button', class: 'btn sm', 'aria-pressed': 'false', onclick: () => {
      const on = !value.classList.contains('shown');
      value.classList.toggle('shown', on);
      show.setAttribute('aria-pressed', String(on));
      show.textContent = on ? 'Hide' : 'Show';
    } }, 'Show');
    const file = h('input', { type: 'file', hidden: true, tabindex: '-1', 'aria-hidden': 'true' });
    file.addEventListener('change', async () => {
      const f = file.files[0];
      file.value = '';
      if (!f) return;
      if (f.size > SECRET_BYTES) return say(`${f.name} is too large for a secret (at most 64 KB).`, true);
      const text = await f.text();
      if (text.includes('�')) return say(`${f.name} is not a text file: share it with fleet secret --file on the machine.`, true);
      value.value = text;
      if (!name.value.trim()) name.value = secretNameOf(f.name.replace(/^\./, ''));
      say(`Took ${f.name} (${fmtSize(f.size)}).`);
    });
    const fromFile = h('button', { type: 'button', class: 'btn sm', onclick: () => file.click() }, icon('file'), 'From a file');
    const add = (ev) => {
      ev?.preventDefault();
      const n = name.value.trim();
      const v = value.value;
      if (!SECRET_NAME.test(n)) {
        say(n ? 'Use letters, digits and _ in the name, not starting with a digit.' : 'Name the secret.', true);
        return name.focus();
      }
      if (!v) {
        say('Enter the value.', true);
        return value.focus();
      }
      if (new TextEncoder().encode(v).length > SECRET_BYTES) return say('The value is too long (at most 64 KB).', true);
      o.add({ name: n, value: v });
      closeDialog();
    };
    name.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter' && !ev.isComposing) {
        ev.preventDefault();
        value.focus();
      }
    });
    for (const el of [name, value]) el.addEventListener('input', () => say(''));
    value.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey) && !ev.isComposing) add(ev);
    });
    const sharedBox = h('div');
    const paintShared = () => {
      const names = o.shared ? o.shared() : [];
      fill(sharedBox, names.length ? h('section', 'sec-shared', h('h3', null, 'Shared with this session'),
        h('ul', 'sec-list', names.map((n) => h('li', null, icon('key'), h('span', 'mono grow', n),
          iconBtn('trash', `Delete ${n}`, async (ev) => {
            if (busy) return;
            busy = true;
            ev.currentTarget.disabled = true;
            try {
              await o.remove(n);
              say(`Deleted ${n}.`);
            } catch (e) {
              say(`Could not delete ${n}: ${e.message}`, true);
            }
            busy = false;
            paintShared();
          }))))) : null);
    };
    paintShared();
    const form = h('form', { class: 'sec-form', novalidate: true, onsubmit: add },
      h('label', 'field', h('span', 'field-l', 'Name'), name,
        h('span', { class: 'field-hint', id: 'sec-name-h' }, 'Letters, digits and _, like an environment variable. Also the file’s name.')),
      h('div', 'field', h('div', 'sec-vh', h('label', { class: 'field-l grow', for: 'sec-value' }, 'Value'), show, fromFile), value),
      status, file);
    openDialog({
      id: 'secret',
      title: 'Share a secret',
      sub: `${o.who} gets it as a file on ${o.where}, holding just the value, and is told to use it without showing it; the chat only names it. ${o.shared ? 'It goes with your next message' : 'It goes when the session starts'} and is deleted when the session ends.`,
      body: [sharedBox, form],
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), h('button', { type: 'button', class: 'btn primary', onclick: add }, 'Add')],
      focus: touch() ? null : name,
      canClose: () => !busy,
      onClose: () => {
        value.value = ''; // the secret: gone from the page once the dialog closes
      },
    });
  }

  // ------------------------------------------------------------------ feeds
  //
  // A feed shows one transcript in a log: its latest entries first, then new
  // ones as they are written (long polls), older ones on request. The
  // session's conversation is one, a workflow agent's another. The tool
  // calls between two messages fold into one line, a group, open while the
  // agent works on them.

  // newFeed makes a feed. o holds its scroller and log elements; url(query)
  // of its chat requests; live() while more may be written; working() while
  // its agent works (a call without output yet is running then); empty(),
  // the note for no transcript; imageURL(query) of its images; and
  // optionally query(q) to add to its long polls, onReply(reply),
  // onStatus() when its error or entries changed, and cacheKey, the agent
  // key its copy is kept under (see the cache) with onCopy(copy) when it
  // shows one.
  function newFeed(o) {
    return Object.assign({
      seq: 0, // bumped on start and stop: loops of an old start stop
      file: '', // transcript the offsets belong to; '' = none yet
      start: 0, // offset of the oldest entry shown
      end: 0, // offset after the newest
      loaded: false,
      earlier: false, // loading older entries
      error: '',
      tools: new Map(), // tool call id -> step (or a card that shows a call)
      orphans: new Map(), // tool call id -> {t, output, error, images}: a result shown before its call
      watch: new Set(), // repaints of the nodes that show workflow runs (see applyWorkflows)
      group: null, // the group the next tool call joins
      groups: [], // every group shown
      day: '', // the day of the last message shown
      last: null, // {el, ts, text?} of the newest message shown (text: an answer's), which stamp marks
      stamp: null, // the time under it
      stamped: null, // the last the stamp was made for
      catchup: false, // a copy shows: the next request asks for what came after it, without waiting
    }, o);
  }

  function startFeed(f) {
    stopFeed(f);
    Object.assign(f, { file: '', start: 0, end: 0, loaded: false, earlier: false, error: '', group: null, groups: [], day: '', last: null, catchup: false });
    fill(f.log, h('p', 'empty-note wait', 'Loading…'));
    feedLoop(f, f.seq);
  }

  function stopFeed(f) {
    if (!f) return;
    f.seq++;
    f.tools.clear();
    f.orphans.clear();
    f.watch.clear();
  }

  // feedLoop follows a transcript until the feed stops or the session
  // leaves: the latest entries first, then long polls for more.
  async function feedLoop(f, seq) {
    if (f.cacheKey) {
      // From memory, before the page paints: no "Loading…" in between.
      let copy = feedCopy(f.cacheKey);
      if (copy && copy.then) copy = await copy;
      if (seq !== f.seq) return;
      if (copy && copy.file) {
        feedApply(f, copy, true);
        f.loaded = true;
        f.catchup = true;
        if (f.onCopy) f.onCopy(copy);
      }
    }
    let failures = 0;
    while (chat.open && seq === f.seq) {
      const q = new URLSearchParams();
      if (f.loaded) {
        q.set('file', f.file);
        q.set('after', String(f.end));
        if (!f.catchup) q.set('wait', '1');
        q.set('v', String((chat.agent && chat.agent.updatedAtMs) || 0));
        if (f.query) f.query(q);
      }
      let r;
      try {
        r = await api('GET', f.url(q));
      } catch (e) {
        if (seq !== f.seq) return;
        f.error = e.message;
        if (f.onStatus) f.onStatus();
        if (e.status === 404) return; // gone
        await retryIn(Math.min(10000, 1000 * 2 ** failures++));
        continue;
      }
      if (seq !== f.seq) return;
      failures = 0;
      f.error = '';
      if (f.catchup) {
        f.catchup = false;
        // Far behind: the latest entries instead, as for a first look.
        if (r.more) {
          f.loaded = false;
          continue;
        }
      }
      const first = !f.loaded;
      f.loaded = true;
      if (f.onReply) f.onReply(r);
      if (f.cacheKey) keepFeed(f.cacheKey, r, first);
      feedApply(f, r, first);
      // A finished transcript read to the end is done.
      if (!first && !r.more && !r.entries.length && !f.live()) return;
    }
  }

  function feedApply(f, r, first) {
    const { log, scroller } = f;
    const atBottom = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 120;
    f.file = r.file || '';
    f.end = r.end || 0;
    if (r.reset || first) {
      f.start = r.start || 0;
      f.tools.clear();
      f.orphans.clear();
      f.watch.clear();
      Object.assign(f, { group: null, groups: [], day: '', last: null });
      fill(log, feedHead(f), entryNodes(f, r.entries));
      stampLast(f);
      if (f.onStatus) f.onStatus();
      scroller.scrollTop = scroller.scrollHeight;
      return;
    }
    const nodes = entryNodes(f, r.entries);
    if (nodes.length) {
      log.querySelector('[data-empty]')?.remove();
      log.append(...nodes);
    }
    stampLast(f);
    if (f.onStatus) f.onStatus();
    if (atBottom) scroller.scrollTop = scroller.scrollHeight;
  }

  // stampLast puts when the newest message arrived under it, and under an
  // answer a button that copies it (its markdown).
  function stampLast(f) {
    const l = f.last;
    if (!l || !l.ts) {
      if (f.stamp) f.stamp.remove();
      return;
    }
    if (!f.stamp || f.stamped !== l) {
      if (f.stamp) f.stamp.remove();
      f.stamp = h('div', 'msg-time' + (l.el.classList.contains('msg-user') ? ' mine' : ''),
        l.text ? iconBtn('copy', 'Copy the answer', (ev) => copyText(l.text, ev.currentTarget), { cls: 'msg-copy' }) : null,
        relTime(l.ts, '', true));
      f.stamped = l;
    }
    if (l.el.nextElementSibling !== f.stamp) l.el.after(f.stamp);
  }

  // stickToBottom keeps a conversation at its end, when it was there, as
  // it gets shorter (a question or a dialog opens under it, a keyboard) or
  // its content taller (images load). Not right after a click or a key in
  // it: what that unfolded stays in view. A dock floats over the
  // scroller's end; the conversation makes room for it (--dock-h).
  function stickToBottom(scroller, dock) {
    let end = true;
    let touched = 0;
    scroller.addEventListener('scroll', () => {
      end = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 120;
    }, { passive: true });
    for (const type of ['pointerdown', 'keydown']) scroller.addEventListener(type, () => (touched = Date.now()), { passive: true });
    const ro = new ResizeObserver(() => {
      if (dock) scroller.style.setProperty('--dock-h', dock.offsetHeight + 'px');
      if (end && Date.now() - touched > 600) scroller.scrollTop = scroller.scrollHeight;
    });
    ro.observe(scroller);
    if (scroller.firstElementChild) ro.observe(scroller.firstElementChild);
    if (dock) ro.observe(dock);
  }

  // feedHead is what goes above the entries: "load earlier", or a note
  // when there is nothing to show.
  function feedHead(f) {
    if (f.start > 0) {
      return [h('button', { type: 'button', class: 'btn sm load-earlier', onclick: (ev) => loadEarlier(f, ev) }, 'Load earlier messages')];
    }
    if (!f.file) return [h('p', { class: 'empty-note', 'data-empty': '1' }, f.empty())];
    return [];
  }

  async function loadEarlier(f, ev) {
    if (f.earlier || f.start <= 0) return;
    const seq = f.seq;
    const btn = ev.currentTarget;
    f.earlier = true;
    btn.disabled = true;
    btn.textContent = 'Loading…';
    let r = null;
    try {
      r = await api('GET', f.url(new URLSearchParams({ file: f.file, before: String(f.start) })));
    } catch (e) {
      toast(`Could not load earlier messages: ${e.message}`, 'error');
    }
    f.earlier = false;
    if (seq !== f.seq) return;
    if (!r || r.reset || r.file !== f.file) {
      btn.disabled = false;
      btn.textContent = 'Load earlier messages';
      return;
    }
    const scroller = f.scroller;
    const fromBottom = scroller.scrollHeight - scroller.scrollTop;
    f.start = r.start || 0;
    // The page gets its own groups and days; results in it attach to the
    // calls in it; later results whose call is in it already showed on
    // their own.
    const keep = { tools: f.tools, group: f.group, day: f.day, last: f.last };
    Object.assign(f, { tools: new Map(), group: null, day: '' });
    const nodes = entryNodes(f, r.entries);
    if (f.group) f.group.closed = true;
    for (const t of f.tools.values()) {
      if (!t.done && t.g) {
        t.done = true;
        t.stale = true;
        paintStep(t);
      }
    }
    for (const g of f.groups) paintGroup(g);
    for (const [k, v] of keep.tools) f.tools.set(k, v);
    f.group = keep.group;
    const lastDay = [...nodes].reverse().find((n) => n.classList && n.classList.contains('day'));
    f.day = keep.day;
    f.last = keep.last || f.last;
    btn.replaceWith(...feedHead(f), ...nodes);
    stampLast(f);
    // The page's last day and the next one shown may be the same.
    if (lastDay) {
      let n = lastDay.nextElementSibling;
      while (n && !n.classList.contains('day')) n = n.nextElementSibling;
      if (n && n.textContent === lastDay.textContent) n.remove();
    }
    scroller.scrollTop = scroller.scrollHeight - fromBottom;
  }

  // entryNodes renders entries: a tool call joins the open group (its node
  // is returned when the group starts), a result attaches to its call.
  function entryNodes(f, entries) {
    const out = [];
    for (const e of entries || []) out.push(...entryNode(f, e));
    return out;
  }

  const timeTitle = (el, e) => {
    if (e.ts) el.title = new Date(e.ts).toLocaleString();
    return el;
  };

  function closeGroup(f) {
    const g = f.group;
    if (!g) return;
    f.group = null;
    g.closed = true;
    paintGroup(g);
  }

  function dayLabel(ts) {
    const d = new Date(ts);
    const today = new Date();
    if (d.toDateString() === today.toDateString()) return 'Today';
    if (d.toDateString() === new Date(today.getTime() - DAY).toDateString()) return 'Yesterday';
    return d.toLocaleDateString([], { weekday: 'long', month: 'short', day: 'numeric' });
  }

  // The notes that mark a point in the conversation, drawn as a rule.
  const MARKS = { interrupted: 'Interrupted', compacted: 'Conversation compacted' };

  function entryNode(f, e) {
    const main = f === chat.feed;
    switch (e.kind) {
      case 'title':
        return [];
      case 'tool': {
        if (e.name === 'Workflow' && main) {
          closeGroup(f);
          return [workflowNode(f, e)];
        }
        if ((e.name === 'Agent' || e.name === 'Task') && main) {
          closeGroup(f);
          return [agentCallNode(f, e)];
        }
        const fresh = !f.group;
        const g = f.group || newGroup(f);
        addStep(g, e);
        return fresh ? [g.el] : [];
      }
      case 'result': {
        const t = e.id && f.tools.get(e.id);
        if (t) {
          setToolOutput(t, e.output, e.error, e.images, e.ts);
          return [];
        }
        // The call is before the loaded range (or, rarely, written after
        // its result): shown on its own until the call turns up.
        const fresh = !f.group;
        const g = f.group || newGroup(f);
        const o = addStep(g, { kind: 'tool', name: 'result', text: oneLine(e.output) || (e.images ? 'image' : ''), output: e.output, error: e.error, images: e.images, ts: e.ts });
        if (e.id) f.orphans.set(e.id, { t: o, output: e.output, error: e.error, images: e.images });
        return fresh ? [g.el] : [];
      }
      case 'user': {
        closeGroup(f);
        if (!main) return [taskNode(e)];
        const out = [];
        if (e.ts) {
          const day = dayLabel(e.ts);
          if (day !== f.day) {
            f.day = day;
            out.push(h('div', 'day', day));
          }
        }
        const el = timeTitle(h('div', 'msg-user',
          e.images && e.images.length ? imagesNode(f, e.images) : null,
          e.text ? h('div', 'bubble', e.text) : null), e);
        f.last = { el, ts: e.ts };
        out.push(el);
        return out;
      }
      case 'assistant': {
        closeGroup(f);
        const el = timeTitle(md(e.text || ''), e);
        f.last = { el, ts: e.ts, text: e.text || '' };
        return [el];
      }
      case 'task':
        closeGroup(f);
        return [taskEndNode(f, e)];
      case 'message': {
        closeGroup(f);
        const el = messageNode(e);
        f.last = { el, ts: e.ts };
        return [el];
      }
      default: {
        closeGroup(f);
        const mark = MARKS[e.text];
        return [timeTitle(h('div', mark ? 'meta-line' : 'note-line', mark || e.text || ''), e)];
      }
    }
  }

  const oneLine = (s) => ((s || '').split('\n').find((l) => l.trim()) || '').trim();

  // ---- groups of tool calls

  function newGroup(f) {
    const g = { f, steps: [], open: null, closed: false, t0: 0, t1: 0 };
    g.sum = h('button', { type: 'button', class: 'act-sum', 'aria-expanded': 'false', onclick: () => {
      g.open = !groupOpen(g);
      paintGroup(g);
    } });
    g.list = h('ul', 'steps');
    g.imgs = h('div', 'imgs');
    g.imgs.hidden = true;
    g.el = h('div', 'act', g.sum, g.list, g.imgs);
    f.group = g;
    f.groups.push(g);
    return g;
  }

  const groupLive = (g) => !g.closed && g.f.working() && g.steps.some((t) => !t.done);
  const groupOpen = (g) => (g.open !== null ? g.open : groupLive(g));

  function paintGroup(g) {
    const live = groupLive(g);
    const open = groupOpen(g);
    g.el.classList.toggle('live', live);
    g.list.hidden = !open;
    g.sum.setAttribute('aria-expanded', String(open));
    if (live) {
      const cur = [...g.steps].reverse().find((t) => !t.done) || g.steps[g.steps.length - 1];
      fill(g.sum, h('span', 'spin'), h('span', 'trunc', stepVerb(cur)), g.t0 ? elapsed(g.t0, 0, 'dur') : null);
      return;
    }
    const failed = g.steps.filter((t) => t.done && t.error).length;
    fill(g.sum, icon('chevron-right', 'chev'), h('span', 'trunc', summarize(g.steps)),
      g.t1 > g.t0 && g.t0 ? h('span', 'dur', '· ' + dur(g.t1 - g.t0)) : null,
      failed ? h('span', 'bad', `· ${failed} failed`) : null);
  }

  const READS = new Set(['Read', 'NotebookRead', 'read_file', 'view']);
  const EDITS = new Set(['Edit', 'MultiEdit', 'Write', 'NotebookEdit', 'edit', 'apply_patch', 'write_file']);
  const RUNS = new Set(['Bash', 'shell', 'exec_command', 'local_shell', 'BashOutput']);
  const FINDS = new Set(['Grep', 'Glob', 'LS', 'search', 'find', 'ToolSearch']);
  const WEB = new Set(['WebFetch', 'WebSearch', 'web_search', 'web_fetch']);

  // summarize sums up a group: "Read 3 files, searched twice, ran a command".
  function summarize(steps) {
    const n = (set) => steps.filter((t) => set.has(t.name)).length;
    const parts = [];
    const reads = n(READS);
    const finds = n(FINDS);
    const edits = n(EDITS);
    const runs = n(RUNS);
    const web = n(WEB);
    const other = steps.length - reads - finds - edits - runs - web;
    if (reads) parts.push(reads === 1 ? 'read a file' : `read ${reads} files`);
    if (finds) parts.push(finds === 1 ? 'searched once' : finds === 2 ? 'searched twice' : `searched ${finds} times`);
    if (edits) parts.push(edits === 1 ? 'edited a file' : `edited ${edits} files`);
    if (runs) parts.push(runs === 1 ? 'ran a command' : `ran ${runs} commands`);
    if (web) parts.push(web === 1 ? 'looked something up' : `looked up ${web} things`);
    if (other) parts.push(other === 1 ? `used ${steps.find((t) => ![READS, FINDS, EDITS, RUNS, WEB].some((s) => s.has(t.name))).name}` : `used ${other} more tools`);
    const s = parts.join(', ') || 'Worked';
    return s[0].toUpperCase() + s.slice(1);
  }

  function stepVerb(t) {
    if (!t) return 'Working…';
    const e = t.call;
    const arg = stepArg(e);
    const short = FILE_TOOLS.has(e.name) ? baseName(arg) || arg : arg;
    if (READS.has(e.name)) return 'Reading ' + short;
    if (EDITS.has(e.name)) return 'Editing ' + short;
    if (RUNS.has(e.name)) return 'Running ' + short;
    if (FINDS.has(e.name)) return 'Searching ' + short;
    if (WEB.has(e.name)) return 'Looking up ' + short;
    return `${e.name} ${short}`.trim();
  }

  // Tools whose summary is a file's path.
  const FILE_TOOLS = new Set(['Read', 'Write', 'Edit', 'MultiEdit', 'NotebookEdit', 'NotebookRead']);
  const TOOL_ICON = { Read: 'file', NotebookRead: 'file', Edit: 'pencil', MultiEdit: 'pencil', Write: 'pencil', NotebookEdit: 'pencil', Bash: 'terminal', shell: 'terminal', Grep: 'search', Glob: 'search', WebFetch: 'globe', WebSearch: 'globe', TodoWrite: 'checklist', Skill: 'sliders' };

  // relPath shortens a path in the session's folder to the part in it, so
  // the file's name shows.
  function relPath(p) {
    const cwd = chat.agent && chat.agent.cwd;
    return cwd && p && p.startsWith(cwd + '/') ? p.slice(cwd.length + 1) : shortPath(p);
  }

  const stepArg = (e) => (FILE_TOOLS.has(e.name) ? relPath(e.text) : e.text || '');

  // diffCount counts the lines a diff adds and removes.
  function diffCount(text) {
    let add = 0;
    let del = 0;
    for (const l of (text || '').split('\n')) {
      if (l.startsWith('+') && !l.startsWith('+++')) add++;
      else if (l.startsWith('-') && !l.startsWith('---')) del++;
    }
    return [add, del];
  }

  function addStep(g, e) {
    const f = g.f;
    const t = { f, g, call: e, name: e.name, done: false, stale: false, output: null, error: false, images: null, built: false, open: false };
    t.status = h('span', 'st');
    t.meta = h('span', 'step-meta');
    t.row = h('button', { type: 'button', class: 'step-row', 'aria-expanded': 'false', onclick: () => {
      t.open = !t.open;
      if (t.open) buildTool(t);
      t.body.hidden = !t.open;
      t.row.setAttribute('aria-expanded', String(t.open));
    } }, t.status, h('span', 'step-name', e.name || 'tool'), h('span', 'step-arg', stepArg(e)), t.meta);
    timeTitle(t.row, e);
    t.body = h('div', 'step-detail');
    t.body.hidden = true;
    t.el = h('li', 'step', t.row, t.body);
    g.steps.push(t);
    g.list.append(t.el);
    if (e.ts) {
      if (!g.t0) g.t0 = e.ts;
      g.t1 = Math.max(g.t1, e.ts);
    }
    trackTool(f, t, e);
    paintStep(t);
    paintGroup(g);
    return t;
  }

  function paintStep(t) {
    const e = t.call;
    t.el.classList.toggle('err', t.done && t.error);
    if (!t.done) fill(t.status, t.f.working() ? h('span', 'spin') : h('span', { class: 'st-stale', title: 'No result: interrupted, or waiting' }));
    else fill(t.status, icon(TOOL_ICON[e.name] || (EDITS.has(e.name) ? 'pencil' : RUNS.has(e.name) ? 'terminal' : FINDS.has(e.name) ? 'search' : 'sliders')));
    let meta = '';
    if (!t.done) meta = t.f.working() ? 'running' : '';
    else if (t.error) meta = h('span', 'bad', 'failed');
    else if ((e.name === 'Edit' || e.name === 'MultiEdit' || e.name === 'edit') && e.detail) {
      const [a, d] = diffCount(e.detail);
      meta = [h('span', 'add', '+' + a), ' ', h('span', 'del', '−' + d)];
    } else if (e.name === 'Write') meta = 'written';
    fill(t.meta, meta);
  }

  // trackTool gives a call its output: its own, a result shown before the
  // call turned up, or (Claude) the result that follows.
  function trackTool(f, t, e) {
    const early = e.id && f.orphans.get(e.id);
    if (early) {
      f.orphans.delete(e.id);
      dropStep(early.t);
      f.tools.set(e.id, t);
      setToolOutput(t, early.output, early.error, early.images);
    } else if (e.id) {
      f.tools.set(e.id, t);
    } else if (e.output != null || e.error) {
      setToolOutput(t, e.output, e.error, e.images, e.ts);
    }
  }

  // dropStep removes step t (an orphan result whose call turned up).
  function dropStep(t) {
    if (!t || !t.g) return;
    const g = t.g;
    g.steps = g.steps.filter((x) => x !== t);
    t.el.remove();
    if (!g.steps.length) g.el.remove();
    else paintGroup(g);
  }

  // paintPending shows calls without output as running while the feed's
  // agent works, and as unfinished otherwise (interrupted, or waiting for a
  // permission).
  function paintPending(f) {
    for (const g of f.groups) {
      if (g.steps.some((t) => !t.done)) for (const t of g.steps) if (!t.done) paintStep(t);
      paintGroup(g);
    }
    for (const t of f.tools.values()) if (!t.g && t.paint) t.paint();
  }

  // setToolOutput gives a call what it returned. Images it returned show
  // under its group, folded or not.
  function setToolOutput(t, output, error, images, ts) {
    t.done = true;
    t.output = output || '';
    t.error = !!error;
    t.images = images && images.length ? images : null;
    if (t.onOutput) {
      t.onOutput();
      return;
    }
    if (ts && t.g) t.g.t1 = Math.max(t.g.t1, ts);
    paintStep(t);
    if (t.built) addOutput(t);
    if (t.images && t.g) {
      t.g.imgs.hidden = false;
      t.g.imgs.append(imagesNode(t.f, t.images));
    }
    if (t.g) paintGroup(t.g);
  }

  function buildTool(t) {
    if (t.built) return;
    t.built = true;
    // A Read of an image says all in its summary: the image is what counts.
    if (t.call.detail && !(t.images && t.name === 'Read')) t.body.append(inputView(t.call));
    if (t.done) addOutput(t);
  }

  function addOutput(t) {
    if (t.output == null) return;
    if (t.output) t.body.append(outputView(t));
    else if (!t.images && !t.body.childElementCount) t.body.append(h('p', 'note-line', 'No output'));
  }

  // Tools whose output is the agent's or a page's text, in markdown.
  const MD_OUTPUT = new Set(['Agent', 'Task', 'WebFetch', 'WebSearch']);

  // inputView shows a call's input: a command, a diff, a file's content, a
  // script, a plan, or JSON.
  function inputView(e) {
    const n = e.name;
    if (n === 'ExitPlanMode') return mdView(e.detail, 'Plan');
    const o = { label: 'Input', text: e.detail, wrap: true, max: true };
    if (n === 'Bash' || n === 'shell') o.lang = 'sh';
    else if (n === 'Edit' || n === 'MultiEdit' || n === 'edit') {
      o.lang = 'diff';
      o.inner = extLang((e.text || '').split(', ')[0]);
    } else if (n === 'Write') o.lang = extLang(e.text);
    else if (n === 'Workflow') o.lang = 'js';
    else if (looksJSON(e.detail)) o.lang = 'json';
    return codeView(o);
  }

  // outputView shows what a call returned: a file with its line numbers
  // (Read), markdown, JSON, a diff, or text.
  function outputView(t) {
    const out = t.output;
    const o = { label: t.error ? 'Error' : 'Output', text: out, error: t.error, wrap: true, max: true };
    if (t.error) return codeView(o);
    // MCP tools (Codex names them server.tool) often answer in markdown.
    if (MD_OUTPUT.has(t.name) || (/^mcp__|\./.test(t.name || '') && looksMarkdown(out))) return mdView(out, o.label);
    if (t.name === 'Read' && READ_LINE.test(out)) {
      o.lang = extLang(t.call.text);
      o.read = true;
    } else if (looksJSON(out)) o.lang = 'json';
    else if (looksDiff(out)) o.lang = 'diff';
    return codeView(o);
  }

  const looksJSON = (s) => /^\s*[[{]\s*["[{\]}]/.test(s || '');
  const looksDiff = (s) => /^diff --git /m.test(s) || (/^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@/m.test(s) && /^[+-]/m.test(s));
  const looksMarkdown = (s) => /^#{1,6} \S/m.test(s) || /^\s*(?:```|~~~)/m.test(s) || /^\s*\|.*\|\s*\n\s*\|?[\s:|-]*-[\s:|-]*$/m.test(s) ||
    (/\*\*[^*\n]+\*\*/.test(s) && /^\s*(?:[-*]|\d+\.) \S/m.test(s));

  // ---- images: pasted into a message, or returned by a tool
  //
  // Images stay in the transcript: the page asks for each as it scrolls
  // into view (GET .../image, its data as JSON) and keeps the latest few.

  const IMG_KEEP = 48;
  const imgCache = new Map(); // url -> Promise of a data: URL, oldest first

  function loadImage(url) {
    let p = imgCache.get(url);
    if (p) imgCache.delete(url); // most recent again
    else {
      p = api('GET', url).then((r) => `data:${r.type};base64,${r.data}`);
      p.catch(() => imgCache.delete(url));
    }
    imgCache.set(url, p);
    while (imgCache.size > IMG_KEEP) imgCache.delete(imgCache.keys().next().value);
    return p;
  }

  const imgSeen = 'IntersectionObserver' in window ? new IntersectionObserver((list) => {
    for (const en of list) {
      if (!en.isIntersecting) continue;
      imgSeen.unobserve(en.target);
      en.target.loadImage();
    }
  }, { rootMargin: '600px' }) : null;

  // imagesNode shows images of feed f's entries as thumbnails that open
  // full size.
  function imagesNode(f, images) {
    const row = h('div', 'imgs');
    for (const im of images) {
      const url = f.imageURL(new URLSearchParams({ file: f.file, line: String(im.line), n: String(im.n) }));
      const img = h('img', { alt: 'image' });
      const b = h('button', { type: 'button', class: 'img-btn', title: 'Open full size' }, 'image…');
      b.loadImage = () => loadImage(url).then((src) => {
        img.src = src;
        fill(b, img);
      }, (e) => {
        fill(b, 'image: ' + e.message);
        b.disabled = true;
      });
      b.addEventListener('click', () => {
        if (img.src) openImage(img.src);
      });
      if (imgSeen) imgSeen.observe(b);
      else b.loadImage();
      row.append(b);
    }
    return row;
  }

  // ---- the workflow a call started, and background tasks that ended

  const WF = {
    running: ['working', 'Running'],
    completed: ['idle', 'Completed'],
    done: ['idle', 'Done'],
    failed: ['failed', 'Failed'],
    stopped: ['exited', 'Stopped'],
  };
  const wfPill = (status) => {
    const [cls, text] = WF[status] || WF.stopped;
    return h('span', 'pill ' + cls, status === 'running' ? h('span', 'spin') : h('span', 'dot'), text);
  };

  // workflowNode shows a Workflow call as the run it started, live from the
  // panel's data: its phases, the agents at work, its totals. Its output
  // names the run.
  function workflowNode(f, e) {
    const [name, ...desc] = (e.text || '').split(': ');
    const title = h('div', 'wf-name', name || 'workflow');
    const kind = h('div', 'wf-kind', 'Workflow');
    const pill = h('span', null);
    const time = h('span', 'wf-time');
    const about = h('p', 'wf-desc', desc.join(': '));
    const live = h('div');
    const out = h('div');
    const card = h('section', { class: 'wf', 'aria-label': 'Workflow' },
      h('div', 'wf-h', h('span', 'wf-ic', icon('workflow')), h('div', 'wf-title', title, kind), pill, time), about, live, out);
    timeTitle(card, e);
    const t = { el: card, name: e.name, call: e, done: false, output: null, error: false, run: '' };
    const paint = () => {
      const run = t.run && wf.runs.find((r) => r.id === t.run);
      if (!run) {
        fill(kind, t.error ? 'Workflow · did not start' : !t.done ? 'Workflow · launching…' : 'Workflow · starting…');
        return;
      }
      title.textContent = run.name;
      if (run.description) about.textContent = run.description;
      kind.textContent = run.status === 'running' && run.phase ? `Workflow · ${run.phase}` : 'Workflow';
      fill(pill, wfPill(run.status));
      fill(time, elapsed(run.startedMs, run.status === 'running' ? 0 : run.endedMs || run.updatedMs));
      card.classList.toggle('done', run.status !== 'running');
      fill(live, runLive(run));
    };
    t.onOutput = () => {
      const m = /\bRun ID: (wf_[\w-]+)/.exec(t.output);
      if (m) t.run = m[1];
      // A launch that failed, or said something else than expected.
      if (t.error || !m) fill(out, h('div', 'wf-out', codeView({ label: t.error ? 'Error' : 'Output', text: t.output || '(no output)', error: t.error, wrap: true, max: true })));
      paint();
    };
    if (e.detail) {
      const script = h('details', 'wf-script', h('summary', 'act-sum', icon('chevron-right', 'chev'), 'Script', h('span', 'dur', `· ${e.detail.split('\n').length} lines`)));
      script.addEventListener('toggle', () => {
        if (script.open && script.childElementCount === 1) script.append(h('div', 'wf-out', codeView({ text: e.detail, lang: 'js', tag: 'js', wrap: true, max: true })));
      });
      out.after(script);
    }
    trackTool(f, t, e);
    paint();
    f.watch.add(paint);
    return card;
  }

  // runLive is a run in the chat: its phases at a glance, the agents at
  // work (each opens its conversation), and its totals.
  function runLive(run) {
    const busy = run.agents.filter((a) => a.status === 'running');
    const fin = run.counts.done + run.counts.failed + run.counts.stopped;
    return [
      phaseStrip(run),
      busy.length ? h('ul', 'wf-agents', busy.slice(-3).map((a) => h('li', null, wfAgentBtn(run, a))),
        busy.length > 3 ? h('li', 'more-row', `+${busy.length - 3} more at work`) : null) : null,
      h('div', 'wf-foot',
        h('span', null, `${fin}/${run.agents.length} agents`),
        run.counts.failed ? h('span', 'del', `${run.counts.failed} failed`) : null,
        h('span', null, `${run.toolUses} tool calls`),
        h('span', null, `${fmtTokens(run.tokens)} tokens`),
        h('button', { type: 'button', class: 'btn ghost sm', onclick: () => openRun(run.id) }, 'Open run', icon('chevron-right', 'i-xs'))),
    ];
  }

  // agentCallNode is an Agent call with the subagent it started, live from
  // the panel's data: what it does now, a way to its conversation, and its
  // report once it is done.
  function agentCallNode(f, e) {
    const status = h('span');
    const what = h('span', 'what');
    const open = h('button', { type: 'button', class: 'btn ghost sm', hidden: true }, 'Open', icon('chevron-right', 'i-xs'));
    const report = h('div', 'sub-report');
    const card = h('div', 'sub-call', icon('bot'), h('div', 'grow', h('div', 'trunc', e.text || 'Subagent'), what), status, open);
    const box = timeTitle(h('div', 'act', card, report), e);
    const t = { el: box, name: e.name, call: e, done: false, output: null, error: false };
    const find = () => {
      let byLabel = null;
      for (const run of wf.runs) {
        if (!run.id.startsWith('agents-')) continue;
        for (const a of run.agents) {
          if (a.call && a.call === e.id) return { run, a };
          if (!a.call && !byLabel && a.label && a.label === e.text) byLabel = { run, a };
        }
      }
      return byLabel;
    };
    let shown = '';
    t.paint = () => {
      const m = find();
      const sig = JSON.stringify([m && m.run.id, m && m.a.status, m && m.a.tool, m && m.a.activity, t.done, t.error]);
      if (sig === shown) return;
      shown = sig;
      if (m) {
        open.hidden = false;
        open.onclick = () => openSub(m.run.id, m.a.id);
        fill(status, wfPill(m.a.status));
        fill(what, m.a.status === 'running' ? [m.a.tool ? h('b', null, m.a.tool + ' ') : null, m.a.activity || 'starting…'] : '');
      } else {
        fill(status, t.done ? wfPill(t.error ? 'failed' : 'done') : chat.feed.working() ? wfPill('running') : null);
      }
    };
    t.onOutput = () => {
      t.paint();
      if (!t.output) return;
      const d = h('details', null, h('summary', 'act-sum', icon('chevron-right', 'chev'), t.error ? 'The error' : 'Its report'));
      d.addEventListener('toggle', () => {
        if (d.open && d.childElementCount === 1) d.append(t.error ? codeView({ label: 'Error', text: t.output, error: true, wrap: true, max: true }) : mdView(t.output, 'Report'));
      });
      fill(report, d);
    };
    trackTool(f, t, e);
    t.paint();
    f.watch.add(t.paint);
    return box;
  }

  // taskEndNode shows that a background task ended: a workflow run, with
  // what it returned, or a background command or agent.
  function taskEndNode(f, e) {
    const st = e.error ? 'failed' : e.name === 'completed' ? 'completed' : 'stopped';
    const call = e.id ? f.tools.get(e.id) : null;
    const runOf = () => (call && call.run && wf.runs.find((r) => r.id === call.run)) || wf.runs.find((r) => r.summary && r.summary === e.text);
    if (!(call && call.name === 'Workflow') && !runOf() && !/^Dynamic workflow\b/.test(e.text || '')) return bgTaskNode(e, st);
    const title = h('div', 'wf-name');
    const kind = h('div', 'wf-kind');
    const openBtn = h('button', { type: 'button', class: 'btn ghost sm', onclick: () => { const r = runOf(); openRun(r ? r.id : ''); } }, 'Open run', icon('chevron-right', 'i-xs'));
    const part = h('div');
    const box = timeTitle(h('section', { class: 'wf done' + (st === 'failed' ? ' failed' : ''), 'aria-label': 'Workflow ended' },
      h('div', 'wf-h', h('span', 'wf-ic ' + (st === 'failed' ? 'bad' : 'ok'), icon(st === 'failed' ? 'alert' : 'check')), h('div', 'wf-title', title, kind), openBtn), part), e);
    let shown = null;
    let folded = true;
    const paint = () => {
      const run = runOf();
      title.textContent = run ? run.name : call ? (call.call.text || '').split(': ')[0] : (/"(.*)"/.exec(e.text || '') || [])[1] || 'workflow';
      title.title = e.text || '';
      openBtn.hidden = !run;
      kind.textContent = `Workflow ${WF[st][1].toLowerCase()}` + (run ? ` · ${plural(run.agents.length, 'agent')} · ${dur((run.endedMs || run.updatedMs) - run.startedMs)}` : '');
      // The notification cuts the result at 8000 characters; the run has
      // all of it.
      const result = (run && run.result) || e.output || '';
      if (result === shown) return;
      shown = result;
      if (!result) {
        fill(part, st === 'failed' ? h('pre', 'result-err', e.text || '') : null);
        return;
      }
      const res = h('div', 'result' + (folded ? ' folded' : ''), resultNode(result));
      const long = result.length > 600 || result.split('\n').length > 8;
      const more = long ? h('div', 'result-more', h('button', { type: 'button', class: 'btn ghost sm', 'aria-expanded': String(!folded), onclick: (ev) => {
        folded = !folded;
        res.classList.toggle('folded', folded);
        ev.currentTarget.textContent = folded ? 'Show the whole result' : 'Show less';
        ev.currentTarget.setAttribute('aria-expanded', String(!folded));
      } }, folded ? 'Show the whole result' : 'Show less')) : null;
      if (!long) res.classList.remove('folded');
      fill(part, res, more);
    };
    paint();
    f.watch.add(paint);
    return box;
  }

  // bgTaskNode shows a background command or agent that ended, and what it
  // returned (an agent's report) when opened.
  function bgTaskNode(e, st) {
    const dot = h('span', 'dot' + (st === 'failed' ? ' bad' : st === 'stopped' ? ' off' : ''));
    if (!e.output) return timeTitle(h('div', 'bg-task', dot, h('span', null, e.text || '')), e);
    const d = h('details', null, h('summary', null, e.text || 'A background task ended'));
    d.addEventListener('toggle', () => {
      if (d.open && d.childElementCount === 1) d.append(mdView(e.output, 'Result'));
    });
    return timeTitle(h('div', 'bg-task', dot, d), e);
  }

  // taskNode shows what a workflow agent was told: written by the script,
  // often pages long, so folded to its start.
  function taskNode(e) {
    const text = e.text || '';
    const body = h('div', 'md', h('p', null, text));
    const box = h('div', 'answered', h('div', 'answered-l', 'Task'), body);
    if (text.length > 600 || text.split('\n').length > 8) {
      body.classList.add('folded-task');
      box.append(h('button', { type: 'button', class: 'btn ghost sm', onclick: (ev) => {
        ev.currentTarget.textContent = body.classList.toggle('folded-task') ? 'Show all' : 'Show less';
      } }, 'Show all'));
    }
    return timeTitle(box, e);
  }

  // messageNode shows a message from another agent (a teammate, a subagent
  // handing back its report, another session) the way a group chat shows
  // someone else's: a bubble on the left under the sender's name, in the
  // color their agent CLI gave them. Long ones are folded; a teammate that
  // only went idle is a note.
  const PEER_COLORS = new Set(['red', 'blue', 'green', 'yellow', 'purple', 'orange', 'pink', 'cyan']);

  function messageNode(e) {
    const from = e.name || 'Another agent';
    if (!e.output) return timeTitle(h('div', 'note-line', e.text === 'idle' ? `${from} is idle` : `${from}: ${e.text || ''}`), e);
    const about = e.text || (e.error ? 'Stopped on an error' : '');
    const body = h('div', 'peer-b', md(e.output));
    const box = h('div', { class: 'msg-peer' + (e.error ? ' failed' : ''), 'data-c': PEER_COLORS.has(e.color) ? e.color : null },
      h('div', 'peer-from', h('b', null, from), about ? h('span', { title: about }, about) : null), body);
    if (e.output.length > 700 || e.output.split('\n').length > 10) {
      body.classList.add('folded');
      box.append(h('button', { type: 'button', class: 'link-btn peer-more', 'aria-expanded': 'false', onclick: (ev) => {
        const folded = body.classList.toggle('folded');
        ev.currentTarget.textContent = folded ? 'Show more' : 'Show less';
        ev.currentTarget.setAttribute('aria-expanded', String(!folded));
      } }, 'Show more'));
    }
    return timeTitle(box, e);
  }

  // resultNode draws a run's result: JSON (mostly objects and lists of
  // them, with markdown text) as labelled parts, text as markdown, and JSON
  // cut short as JSON.
  function resultNode(text) {
    try {
      return resultValue(JSON.parse(text), 0);
    } catch {
      return looksJSON(text) ? codeView({ text, lang: 'json', tag: 'json', wrap: true }) : md(text);
    }
  }

  function resultValue(x, depth) {
    if (typeof x === 'string') return md(x);
    if (x === null || typeof x !== 'object') return h('div', 'mono', String(x));
    if (depth > 2) return codeView({ text: JSON.stringify(x, null, 2), lang: 'json', tag: 'json', wrap: true });
    const box = h('div', depth ? 'res-part nested' : 'res-part');
    const labelOf = (v, i) => {
      const t = v && typeof v === 'object' && !Array.isArray(v) && [v.title, v.name, v.id, v.page, v.key].find((s) => typeof s === 'string' && s);
      return t || String(i + 1);
    };
    const parts = Array.isArray(x) ? x.map((v, i) => [labelOf(v, i), v]) : Object.entries(x);
    if (!parts.length) box.append(h('p', 'note-line', Array.isArray(x) ? 'An empty list' : 'Empty'));
    for (const [k, v] of parts) box.append(h('div', null, h('div', 'res-key', k), resultValue(v, depth + 1)));
    return box;
  }

  // ---------------------------------------------------------------- code

  // A clipped text ends with this note (transcript.Clip).
  const CLIP = /\n… \((\d+) more bytes\)$/;
  // A line of a Read output: its number, then a tab.
  const READ_LINE = /^ *(\d+)(?:\t|→)/;

  // codeView frames o.text as code, highlighted as o.lang ('diff': a diff,
  // its code highlighted as o.inner). o.read shows the line numbers of a
  // Read output in a gutter; o.wrap wraps long lines; o.max caps the
  // height; o.error tints it; o.label or o.tag heads it.
  function codeView(o) {
    let text = o.text || '';
    const clip = CLIP.exec(text);
    if (clip) text = text.slice(0, clip.index);
    let raw = text;
    let body;
    const rows = o.lang === 'diff' || o.read;
    if (o.lang === 'diff') body = diffRows(text, o.inner || '');
    else if (o.read) [body, raw] = readRows(text, o.lang);
    else body = hlInto(h('code'), text, langKey(o.lang));
    const copy = h('button', { type: 'button', class: 'btn' }, 'Copy');
    copy.addEventListener('click', () => copyText(raw, copy));
    return h('div', 'codev' + (o.error ? ' err' : ''),
      h('div', 'codev-h', o.label ? h('span', 'lbl', o.label) : null, o.tag ? h('span', 'tag', o.tag) : null, copy),
      h('pre', [rows ? 'rows' : '', !rows && o.wrap ? 'wrap' : '', o.max ? 'capped' : ''].filter(Boolean).join(' '), body),
      clip ? h('div', 'clipped', `… ${fmtBytes(Number(clip[1]))} more not shown`) : null);
  }

  // mdView frames markdown text, rendered.
  function mdView(text, lbl) {
    const copy = h('button', { type: 'button', class: 'btn' }, 'Copy');
    copy.addEventListener('click', () => copyText(text, copy));
    return h('div', 'codev', h('div', 'codev-h', lbl ? h('span', 'lbl', lbl) : null, copy), h('div', 'codev-md', md(text)));
  }

  // readRows shows a Read output ("N\tline" a line) with the numbers in a
  // gutter. It returns the rows and the file's text without them.
  function readRows(text, lang) {
    const nums = [];
    const code = text.split('\n').map((l) => {
      const m = READ_LINE.exec(l);
      nums.push(m ? m[1] : '');
      return m ? l.slice(m[0].length) : l;
    });
    const raw = code.join('\n');
    const box = h('div');
    hlLines(raw, langKey(lang)).forEach((nodes, i) => box.append(h('div', 'gl', h('span', 'ln', nums[i]), h('span', 'lc', nodes.length ? nodes : ' '))));
    return [box, raw];
  }

  // A diff's file header: git's, or Codex's "M path" (A, M, D).
  const DIFF_FILE = /^(?:diff --git |index [\da-f]+\.\.|--- (?:a\/|\/dev\/null)|\+\+\+ (?:b\/|\/dev\/null)|[^+\- @\\])/;

  // diffRows shows a diff: added and removed lines marked and tinted, their
  // code highlighted as lang, or as the file a header names.
  function diffRows(text, lang) {
    const box = h('div');
    let cur = langKey(lang);
    let code = []; // [mark, line] of the current hunk
    const flush = () => {
      if (!code.length) return;
      const lines = hlLines(code.map((c) => c[1]).join('\n'), cur);
      code.forEach(([mark], i) => {
        box.append(h('div', 'dr' + (mark === '+' ? ' add' : mark === '-' ? ' del' : ''),
          h('span', 'sg', mark === '-' ? '−' : mark.trim()), h('span', 'lc', lines[i].length ? lines[i] : ' ')));
      });
      code = [];
    };
    for (const l of text.split('\n')) {
      if (l && DIFF_FILE.test(l)) {
        flush();
        const p = /^diff --git a\/.* b\/(.*)$/.exec(l) || /^\+\+\+ b\/(.*)$/.exec(l) || /^[AMD] (?:.* -> )?(\S.*)$/.exec(l);
        if (p) cur = extLang(p[1]) || langKey(lang);
        box.append(h('div', /^(?:diff --git |[AMD] )/.test(l) ? 'dr-file' : 'dr-meta', l));
      } else if (l.startsWith('@@') || l.startsWith('\\')) {
        flush();
        box.append(h('div', 'dr-hunk', l));
      } else {
        const mark = l[0] === '+' || l[0] === '-' ? l[0] : ' ';
        code.push([mark, l[0] === mark ? l.slice(1) : l]);
      }
    }
    flush();
    return box;
  }

  // ---- highlighting
  //
  // A tokenizer per language family (comments, strings, numbers, keywords,
  // a few more), not a parser: enough to read code by.

  const words = (s) => new Set(s.split(' '));

  // Parts of the patterns. Every group is (?:…): tokens numbers the parts.
  const P = {
    slash: String.raw`\/\/[^\n]*|\/\*[\s\S]*?(?:\*\/|(?![\s\S]))`,
    hash: String.raw`(?:^|[ \t])#[^\n]*`,
    dq: String.raw`"(?:[^"\\\n]|\\.)*"?`,
    sq: String.raw`'(?:[^'\\\n]|\\.)*'?`,
    bq: String.raw`\x60(?:[^\x60\\]|\\[\s\S])*\x60?`,
    num: String.raw`\b(?:0[xX][\da-fA-F_]+|0[bBoO][\d_]+|\d[\d_]*(?:\.\d[\d_]*)?(?:[eE][+-]?\d+)?)[a-zA-Z]*\b`,
    word: String.raw`[A-Za-z_$][\w$]*`,
  };

  const KW = {
    js: words('as async await break case catch class const continue debugger default delete do else enum export extends finally for from function if implements import in instanceof interface let new of private protected public readonly return satisfies static super switch this throw try type typeof var void while with yield declare namespace abstract keyof infer'),
    go: words('break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var'),
    py: words('and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield match case'),
    rust: words('as async await break const continue crate dyn else enum extern fn for if impl in let loop match mod move mut pub ref return static struct super trait type unsafe use where while'),
    c: words('abstract break case catch class const continue default delete do else enum export extends extern final finally for fun func goto if implements import in inline interface internal let namespace new operator override package private protected public return sealed static struct super switch template throw throws try typedef typename union using val var virtual volatile when where while yield guard defer'),
    sh: words('if then else elif fi for while until do done case esac function in select return export local readonly declare unset shift source exit break continue trap eval exec time'),
    sql: words('select from where insert into values update set delete create table index view drop alter add column primary key foreign references join left right inner outer full cross on as and or not is in exists between like ilike group by order asc desc having limit offset distinct union all case when then else end begin commit rollback transaction returning with default unique check constraint if replace grant revoke cascade'),
  };
  const LIT = {
    js: words('true false null undefined NaN Infinity'),
    go: words('true false nil iota'),
    py: words('True False None self cls'),
    rust: words('true false self None Some Ok Err'),
    c: words('true false null nullptr nil NULL None this self'),
    json: words('true false null'),
    yaml: words('true false null yes no on off True False Null TRUE FALSE NULL'),
  };
  const TYPES = {
    js: words('string number boolean any unknown never object symbol bigint'),
    go: words('bool byte complex64 complex128 error float32 float64 int int8 int16 int32 int64 rune string uint uint8 uint16 uint32 uint64 uintptr any comparable'),
    py: words('int float str bool list dict set tuple bytes object type frozenset complex'),
    rust: words('i8 i16 i32 i64 i128 isize u8 u16 u32 u64 u128 usize f32 f64 bool char str Self String Vec Option Result Box'),
    c: words('void int char float double long short unsigned signed bool boolean byte string auto size_t int8_t int16_t int32_t int64_t uint8_t uint16_t uint32_t uint64_t'),
    sql: words('int integer bigint smallint serial bigserial text varchar char boolean bool date time timestamp timestamptz uuid json jsonb real numeric decimal float double'),
  };

  // tokenizer builds one from [kind, pattern] parts, tried in order at each
  // position. Kind w is a word (see wordKind), x a word after a lead
  // (o.lead; the word is o.xkind, or a command), g an HTML tag.
  function tokenizer(parts, o) {
    return Object.assign({
      re: new RegExp(parts.map((p) => '(' + p[1] + ')').join('|'), o && o.i ? 'gmi' : 'gm'),
      kinds: parts.map((p) => p[0]),
    }, o);
  }

  const PY_STR = String.raw`[rRbBfFuU]{0,2}(?:"""[\s\S]*?(?:"""|(?![\s\S]))|'''[\s\S]*?(?:'''|(?![\s\S]))|${P.dq}|${P.sq})`;

  const LANGS = {
    js: tokenizer([['c', P.slash], ['s', P.bq], ['s', P.dq], ['s', P.sq], ['m', '@[A-Za-z_][\\w.]*'], ['n', P.num], ['w', P.word]],
      { kw: KW.js, lit: LIT.js, ty: TYPES.js, caps: true }),
    go: tokenizer([['c', P.slash], ['s', P.bq], ['s', P.dq], ['s', P.sq], ['n', P.num], ['w', P.word]],
      { kw: KW.go, lit: LIT.go, ty: TYPES.go, caps: true }),
    rust: tokenizer([['c', P.slash], ['s', P.dq], ['s', String.raw`'(?:\\.|[^'\\\n])'`], ['m', String.raw`'[A-Za-z_]\w*|#!?\[[^\]\n]*\]`],
      ['f', String.raw`[A-Za-z_]\w*!(?=[(\[{])`], ['n', P.num], ['w', P.word]],
    { kw: KW.rust, lit: LIT.rust, ty: TYPES.rust, caps: true }),
    c: tokenizer([['c', P.slash], ['s', P.dq], ['s', P.sq], ['m', String.raw`^[ \t]*#[ \t]*[a-z]+|@[A-Za-z_]\w*`], ['n', P.num], ['w', P.word]],
      { kw: KW.c, lit: LIT.c, ty: TYPES.c, caps: true }),
    py: tokenizer([['c', P.hash], ['s', PY_STR], ['m', String.raw`@[A-Za-z_][\w.]*`], ['n', P.num], ['w', P.word]],
      { kw: KW.py, lit: LIT.py, ty: TYPES.py, caps: true }),
    sh: tokenizer([['c', P.hash], ['s', String.raw`"(?:[^"\\]|\\[\s\S])*"?`], ['s', String.raw`'[^']*'?`],
      ['p', String.raw`\$\{[^}\n]*\}|\$[A-Za-z_]\w*|\$[\d@#?$!*-]`],
      ['x', String.raw`(?:^|&&|\|\||\$\(|[|;&({\x60])[ \t]*[A-Za-z_./~][\w./+~-]*(?![\w./+~=-])`],
      ['m', String.raw`(?:^|[ \t])--?[A-Za-z][\w-]*`], ['n', P.num], ['w', String.raw`[A-Za-z_][\w-]*`]],
    { kw: KW.sh, lead: /^(?:&&|\|\||\$\(|[|;&({`])?[ \t]*/ }),
    json: tokenizer([['p', String.raw`"(?:[^"\\\n]|\\.)*"(?=\s*:)`], ['s', P.dq], ['n', String.raw`-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?`], ['w', P.word]],
      { lit: LIT.json }),
    yaml: tokenizer([['c', P.hash], ['m', String.raw`^(?:---|\.\.\.)[ \t]*$|[&*][\w-]+`],
      ['x', String.raw`^[ \t]*(?:-[ \t]+)*[^\s#'"{}\[\],:&*!|>%@\x60-][^\n:#]*(?=:(?:[ \t]|$))`],
      ['s', P.dq], ['s', P.sq], ['n', P.num], ['w', P.word]],
    { lit: LIT.yaml, lead: /^[ \t]*(?:-[ \t]+)*/, xkind: 'p' }),
    toml: tokenizer([['c', String.raw`(?:^|[ \t])[#;][^\n]*`], ['m', String.raw`^[ \t]*\[[^\n]*\]`], ['p', String.raw`[\w.-]+(?=[ \t]*=)`],
      ['s', String.raw`"""[\s\S]*?(?:"""|(?![\s\S]))|'''[\s\S]*?(?:'''|(?![\s\S]))`], ['s', P.dq], ['s', P.sq], ['n', P.num], ['w', P.word]],
    { lit: LIT.json }),
    css: tokenizer([['c', String.raw`\/\*[\s\S]*?(?:\*\/|(?![\s\S]))`], ['s', P.dq], ['s', P.sq], ['k', String.raw`@[\w-]+|!important`],
      ['n', String.raw`#[\da-fA-F]{3,8}(?![\w-])`], ['p', String.raw`-{0,2}[A-Za-z][\w-]*(?=[ \t]*:(?:[ \t]|[^\n{]*;))`],
      ['n', String.raw`-?(?:\d+\.?\d*|\.\d+)(?:%|[A-Za-z]+)?`], ['w', String.raw`[A-Za-z_-][\w-]*`]], {}),
    html: tokenizer([['c', String.raw`<!--[\s\S]*?(?:-->|(?![\s\S]))`], ['m', String.raw`<![A-Za-z][^>]*>?|<\?[\s\S]*?(?:\?>|(?![\s\S]))`],
      ['g', String.raw`<\/?[A-Za-z][\w:.-]*(?:[^<>"']|"[^"]*"|'[^']*')*>?`], ['n', String.raw`&#?\w+;`]], {}),
    sql: tokenizer([['c', String.raw`--[^\n]*|\/\*[\s\S]*?(?:\*\/|(?![\s\S]))`], ['s', P.sq], ['p', P.dq], ['n', P.num], ['w', P.word]],
      { i: true, kw: KW.sql, lit: LIT.json, ty: TYPES.sql }),
    md: tokenizer([['m', String.raw`^#{1,6}[ \t][^\n]*`], ['c', String.raw`^[ \t]*(?:\x60{3,}|~{3,})[^\n]*|^[ \t]*>[^\n]*`],
      ['s', String.raw`\x60[^\x60\n]+\x60`], ['k', String.raw`\*\*[^*\n]+\*\*|__[^_\n]+__`], ['f', String.raw`!?\[[^\]\n]*\]\([^)\n]*\)`],
      ['p', String.raw`^[ \t]*(?:[-*+]|\d+[.)])(?=[ \t])`]], {}),
  };

  // Names of languages (in fences, file extensions) for the tokenizers.
  const LANG_NAMES = {
    javascript: 'js', mjs: 'js', cjs: 'js', jsx: 'js', ts: 'js', tsx: 'js', mts: 'js', cts: 'js', typescript: 'js', json5: 'js',
    golang: 'go',
    python: 'py', python3: 'py', pyi: 'py', rb: 'py', ruby: 'py',
    bash: 'sh', shell: 'sh', zsh: 'sh', ksh: 'sh', fish: 'sh', console: 'sh', shellscript: 'sh', dockerfile: 'sh', makefile: 'sh', make: 'sh', mk: 'sh', env: 'sh',
    jsonl: 'json', jsonc: 'json', geojson: 'json',
    yml: 'yaml',
    ini: 'toml', cfg: 'toml', conf: 'toml', properties: 'toml',
    rs: 'rust',
    h: 'c', cc: 'c', cpp: 'c', cxx: 'c', hpp: 'c', 'c++': 'c', java: 'c', kt: 'c', kts: 'c', kotlin: 'c', cs: 'c', csharp: 'c', swift: 'c', scala: 'c',
    dart: 'c', php: 'c', proto: 'c', groovy: 'c', gradle: 'c', m: 'c', mm: 'c', objc: 'c', zig: 'c', sol: 'c',
    scss: 'css', less: 'css',
    htm: 'html', xml: 'html', svg: 'html', xhtml: 'html', vue: 'html', svelte: 'html', plist: 'html',
    psql: 'sql', pgsql: 'sql', mysql: 'sql', sqlite: 'sql', postgres: 'sql',
    markdown: 'md', mdx: 'md',
    patch: 'diff', diff: 'diff',
  };

  const langKey = (name) => {
    const k = (name || '').toLowerCase();
    return LANGS[k] ? k : LANG_NAMES[k] || '';
  };

  // extLang is the language of a file, by its name.
  function extLang(path) {
    const base = (path || '').split(/[\\/]/).pop().toLowerCase();
    if (/^(?:makefile|gnumakefile|dockerfile|containerfile|\.(?:bash|zsh)rc|\.profile)$/.test(base)) return 'sh';
    const dot = base.lastIndexOf('.');
    return dot < 0 ? '' : langKey(base.slice(dot + 1));
  }

  // wordKind colours a word: a keyword, a constant, a call, a type.
  function wordKind(L, w, text, at, end) {
    let j = end;
    while (text[j] === ' ') j++;
    const call = text[j] === '(';
    if (text[at - 1] === '.') return call ? 'f' : L.caps && /^[A-Z][a-z]/.test(w) ? 't' : '';
    const k = L.i ? w.toLowerCase() : w;
    if (L.kw && L.kw.has(k)) return 'k';
    if (L.lit && L.lit.has(k)) return 'n';
    if (call) return 'f';
    if (L.ty && L.ty.has(k)) return 't';
    if (L.caps && /^[A-Z]/.test(w)) return /[a-z]/.test(w) || w.length === 1 ? 't' : 'n';
    return '';
  }

  // tokens splits text into [text, kind] for lang; kind '' is plain.
  function tokens(text, name) {
    const L = LANGS[name];
    if (!L || text.length > 200000) return [[text, '']];
    const out = [];
    const re = L.re;
    re.lastIndex = 0;
    let last = 0;
    let m;
    while ((m = re.exec(text))) {
      const s = m[0];
      if (!s) {
        re.lastIndex++;
        continue;
      }
      let g = 1;
      while (m[g] === undefined) g++;
      const kind = L.kinds[g - 1];
      if (m.index > last) out.push([text.slice(last, m.index), '']);
      last = m.index + s.length;
      if (kind === 'x') {
        const lead = L.lead.exec(s)[0];
        const w = s.slice(lead.length);
        if (lead) out.push([lead, '']);
        out.push([w, L.xkind || (L.kw.has(w) ? 'k' : 'f')]);
      } else if (kind === 'g') {
        tagTokens(s, out);
      } else {
        out.push([s, kind === 'w' ? wordKind(L, s, text, m.index, last) : kind]);
      }
    }
    if (last < text.length) out.push([text.slice(last), '']);
    return out;
  }

  // tagTokens splits an HTML tag: its name, attributes and their values.
  function tagTokens(s, out) {
    const name = /^<\/?[\w:.-]*/.exec(s)[0];
    out.push([name.slice(0, name[1] === '/' ? 2 : 1), ''], [name.slice(name[1] === '/' ? 2 : 1), 'p']);
    const rest = s.slice(name.length);
    const re = /"[^"]*"?|'[^']*'?|[^\s=>"'/]+/g;
    let last = 0;
    let m;
    while ((m = re.exec(rest))) {
      if (m.index > last) out.push([rest.slice(last, m.index), '']);
      out.push([m[0], m[0][0] === '"' || m[0][0] === "'" ? 's' : 't']);
      last = re.lastIndex;
    }
    if (last < rest.length) out.push([rest.slice(last), '']);
  }

  // hlInto appends text to el, highlighted as lang.
  function hlInto(el, text, name) {
    for (const [s, k] of tokens(text, name)) el.append(k ? h('span', 'hl-' + k, s) : s);
    return el;
  }

  // hlLines highlights text as lang, a list of nodes per line.
  function hlLines(text, name) {
    const lines = [[]];
    for (const [s, k] of tokens(text, name)) {
      s.split('\n').forEach((part, i) => {
        if (i) lines.push([]);
        if (part) lines[lines.length - 1].push(k ? h('span', 'hl-' + k, part) : part);
      });
    }
    return lines;
  }

  // ---- markdown

  const MD_ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
  const MD_TABLE_SEP = /^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?\s*$/;

  // md renders the agent's markdown: headings, paragraphs, lists, quotes,
  // tables, rules and fenced code (highlighted), with inline code, bold,
  // italics and links. Nothing is parsed as HTML.
  function md(text) {
    const box = h('div', 'md');
    const lines = text.split('\n');
    let para = [];
    let list = null; // {el, ordered, depth}
    const flush = () => {
      if (para.length) box.append(inline(h('p'), para.join('\n')));
      para = [];
    };
    const end = () => {
      flush();
      list = null;
    };
    for (let i = 0; i < lines.length; i++) {
      const l = lines[i];
      const fence = /^(\s*)(`{3,}|~{3,})\s*([^\s`]*)/.exec(l);
      if (fence) {
        end();
        const close = new RegExp(`^\\s*${fence[2][0] === '`' ? '`' : '~'}{${fence[2].length},}\\s*$`);
        const indent = new RegExp(`^ {0,${fence[1].length}}`);
        const code = [];
        for (i++; i < lines.length && !close.test(lines[i]); i++) code.push(lines[i].replace(indent, ''));
        const src = code.join('\n');
        box.append(codeView({ text: src, lang: langKey(fence[3]) || (looksJSON(src) ? 'json' : ''), tag: fence[3] || 'text' }));
        continue;
      }
      if (!l.trim()) {
        end();
        continue;
      }
      const head = /^\s{0,3}(#{1,6})\s+(.*?)(?:\s+#+)?\s*$/.exec(l);
      if (head) {
        end();
        box.append(inline(h('h' + Math.min(6, head[1].length + 2)), head[2]));
        continue;
      }
      if (/^\s{0,3}([-*_])(?:\s*\1){2,}\s*$/.test(l)) {
        end();
        box.append(h('hr'));
        continue;
      }
      if (l.includes('|') && i + 1 < lines.length && lines[i + 1].includes('|') && MD_TABLE_SEP.test(lines[i + 1])) {
        end();
        const sep = lines[i + 1];
        const rows = [];
        for (i += 2; i < lines.length && lines[i].includes('|') && lines[i].trim(); i++) rows.push(lines[i]);
        i--;
        box.append(mdTable(l, sep, rows));
        continue;
      }
      if (/^\s{0,3}>/.test(l)) {
        end();
        const quote = [];
        for (; i < lines.length && /^\s{0,3}>/.test(lines[i]); i++) quote.push(lines[i].replace(/^\s{0,3}>\s?/, ''));
        i--;
        box.append(h('blockquote', null, md(quote.join('\n'))));
        continue;
      }
      const item = MD_ITEM.exec(l);
      if (item) {
        flush();
        const ordered = /\d/.test(item[2]);
        const depth = Math.min(3, Math.floor(item[1].replace(/\t/g, '    ').length / 2));
        if (!list || list.ordered !== ordered || list.depth !== depth) {
          const el = h(ordered ? 'ol' : 'ul');
          if (ordered && parseInt(item[2], 10) > 1) el.start = parseInt(item[2], 10);
          if (depth) el.style.marginLeft = depth * 18 + 'px';
          list = { el, ordered, depth };
          box.append(el);
        }
        list.el.append(mdItem(item[3]));
        continue;
      }
      if (list && /^\s{2,}\S/.test(l)) {
        // More of the item above.
        inline(list.el.lastElementChild, '\n' + l.trim());
        continue;
      }
      list = null;
      para.push(l);
    }
    end();
    return box;
  }

  function mdItem(text) {
    const task = /^\[([ xX])\]\s+/.exec(text);
    if (!task) return inline(h('li'), text);
    return inline(h('li', { class: 'task', 'data-mark': task[1] === ' ' ? '☐' : '☑' }), text.slice(task[0].length));
  }

  // mdTable renders a table: its head row, the separator (which aligns the
  // columns) and the body rows.
  function mdTable(head, sep, rows) {
    const align = splitRow(sep).map((c) => {
      const s = c.trim();
      return !s.endsWith(':') ? '' : s.startsWith(':') ? 'c' : 'n';
    });
    return h('div', 'tbl', h('table', null,
      h('thead', null, h('tr', null, splitRow(head).map((c, j) => inline(h('th', align[j] || null), c.trim())))),
      h('tbody', null, rows.map((r) => h('tr', null, splitRow(r).map((c, j) => inline(h('td', align[j] || null), c.trim())))))));
  }

  // splitRow splits a table row into cells: on | outside `code`, not \|.
  function splitRow(s) {
    s = s.trim();
    if (s.startsWith('|')) s = s.slice(1);
    if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
    const cells = [];
    let cell = '';
    let code = false;
    for (let i = 0; i < s.length; i++) {
      const c = s[i];
      if (c === '\\' && s[i + 1] === '|') {
        cell += '|';
        i++;
        continue;
      }
      if (c === '`') code = !code;
      if (c === '|' && !code) {
        cells.push(cell);
        cell = '';
        continue;
      }
      cell += c;
    }
    cells.push(cell);
    return cells;
  }

  const INLINE = /`[^`\n]+`|\*\*(?=\S)[^*\n]*?\S\*\*|__(?=\S)[^_\n]*?\S__|~~(?=\S)[^~\n]*?\S~~|\[([^\]\n]+)\]\(((?:https?:\/\/|mailto:)[^\s)]+)\)|\*(?=[^\s*])[^*\n]*?[^\s*]\*|_(?=[^\s_])[^_\n]*?[^\s_]_|https?:\/\/[^\s<>()`]*[^\s<>()`.,;:!?'"*_\]]/g;

  // inline renders inline markdown into el: `code`, **bold**, *italics*,
  // ~~struck~~, [links](https://…) and bare links, which open in a new
  // tab. Other link targets stay text.
  function inline(el, text) {
    let last = 0;
    let m;
    INLINE.lastIndex = 0;
    while ((m = INLINE.exec(text))) {
      const t = m[0];
      // _ and * inside a word (snake_case, a*b) are no emphasis.
      if ((t[0] === '_' || (t[0] === '*' && t[1] !== '*')) &&
        (/\w/.test(text[m.index - 1] || '') || /\w/.test(text[m.index + t.length] || ''))) {
        INLINE.lastIndex = m.index + 1;
        continue;
      }
      if (m.index > last) el.append(text.slice(last, m.index));
      last = m.index + t.length;
      el.append(inlineNode(m));
      INLINE.lastIndex = last; // inlineNode used the pattern too
    }
    if (last < text.length) el.append(text.slice(last));
    return el;
  }

  function inlineNode(m) {
    const t = m[0];
    if (t[0] === '`') return h('code', null, t.slice(1, -1));
    if (m[1] !== undefined) return link(m[2], m[1]);
    if (t.startsWith('http')) return link(t, t);
    if (t.startsWith('**') || t.startsWith('__')) return inline(h('strong'), t.slice(2, -2));
    if (t.startsWith('~~')) return inline(h('del'), t.slice(2, -2));
    return inline(h('em'), t.slice(1, -1));
  }

  function link(href, text) {
    return h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, text);
  }

  // -------------------------------------------------------------- the panel
  //
  // Beside the chat (over it below 1200 px, a screen of its own on phones):
  // the session's workflow runs and their agents' conversations, the files
  // it wrote and a search through its folder, the images of its
  // conversation, and its terminal.

  const insp = { open: false, tab: '', panes: null };

  // inspTabs are the tabs the open session has.
  function inspTabs() {
    if (!chat.open) return [];
    const out = [];
    if (wf.runs.length || wf.hint) out.push({ id: 'workflow', text: 'Workflow', icon: 'workflow', extra: wf.runs.some((r) => r.status === 'running') ? h('span', 'spin') : wf.runs.length ? h('span', 'n', String(wf.runs.length)) : null });
    if (!files.missing && (files.dir || files.total)) out.push({ id: 'files', text: 'Files', icon: 'files', extra: files.total ? h('span', 'n', String(files.total)) : null });
    if (media.items.length) out.push({ id: 'media', text: 'Media', icon: 'image', extra: h('span', 'n', String(media.items.length)) });
    if (chatLive()) out.push({ id: 'terminal', text: 'Terminal', icon: 'terminal', extra: null });
    return out;
  }

  function openInsp(tab) {
    if (!chat.open) return;
    insp.open = true;
    if (tab) insp.tab = tab;
    renderInsp();
    renderChatHead();
  }

  function closeInsp() {
    insp.open = false;
    renderInsp();
    renderChatHead();
    if (keyboard() && C.comp) C.comp.ta.focus({ preventScroll: true });
  }

  // toggleInsp opens the panel on tab (the terminal) or on its last other
  // tab (the panel button), or closes it when that is what it shows.
  function toggleInsp(tab) {
    const showing = insp.open && (tab ? insp.tab === tab : insp.tab !== 'terminal');
    if (showing) return closeInsp();
    if (!tab && insp.tab === 'terminal') insp.tab = '';
    openInsp(tab || insp.tab);
  }

  // openRun shows the workflow tab with run id unfolded ('' none).
  function openRun(id) {
    if (id) wf.shown.add(id);
    if (wf.sub) closeSub();
    openInsp('workflow');
    const card = id && insp.panes && insp.panes.workflow.list.querySelector(`[data-run="${CSS.escape(id)}"]`);
    if (card) card.scrollIntoView({ block: 'start' });
  }

  function buildPanes() {
    if (insp.panes) return insp.panes;
    const p = {};
    // workflow: the runs, or one agent's conversation
    const list = h('div', 'insp-body');
    const subHead = h('div', 'insp-sub-h');
    const subLog = h('div', 'col');
    const subScroll = h('div', 'sub-log', subLog);
    stickToBottom(subScroll);
    const sub = h('div', { class: 'insp-pane', hidden: true }, subHead, h('p', 'ro-note', 'Read-only: workflow agents take no input'), subScroll);
    p.workflow = { el: h('div', 'insp-pane', list, sub), list, sub, subHead, subLog, subScroll };
    wf.feed = newFeed({
      scroller: subScroll,
      log: subLog,
      url: (q) => chatAPI(`workflows/${encodeURIComponent(wf.sub.run)}/agents/${encodeURIComponent(wf.sub.id)}/chat?` + q),
      imageURL: (q) => chatAPI(`workflows/${encodeURIComponent(wf.sub.run)}/agents/${encodeURIComponent(wf.sub.id)}/image?` + q),
      live: subLive,
      working: subLive,
      empty: () => 'This agent has written nothing yet.',
      onReply: (r) => {
        if (r.agent) chatAgent(chat.host, r.agent);
      },
      onStatus: renderSubHead,
    });
    // files: the list and a search, or one file
    const q = h('input', { type: 'search', placeholder: 'Search files', 'aria-label': 'Search files in the session’s folder', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false' });
    q.addEventListener('input', () => filesSoon(250));
    q.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        loadFiles();
      } else if (ev.key === 'Escape' && q.value) {
        ev.preventDefault();
        ev.stopPropagation();
        q.value = '';
        loadFiles();
      }
    });
    const reload = iconBtn('refresh', 'Look again', () => {
      loadFiles();
      if (files.view === 'tree') refreshTree();
    });
    const fmode = h('div', { class: 'seg files-mode', role: 'group', 'aria-label': 'Which files' });
    const flist = h('div', { class: 'insp-body flush', 'aria-live': 'polite' });
    const browse = h('div', 'insp-pane', h('div', 'files-search', fmode, h('div', 'pop-row', h('label', 'search grow', icon('search', 'i-sm'), q), reload)), flist);
    const fview = h('div', { class: 'insp-pane', hidden: true });
    p.files = { el: h('div', 'insp-pane', browse, fview), q, reload, mode: fmode, list: flist, browse, view: fview };
    // media
    const grid = h('div', 'media-grid');
    const more = h('div', { class: 'media-more', hidden: true });
    const mbody = h('div', 'insp-body', grid, more);
    p.media = { el: h('div', 'insp-pane', mbody), grid, more, seen: mediaSeen(mbody, more) };
    // terminal
    const pre = h('pre', { class: 'term', 'aria-label': 'Terminal screen', tabindex: '0' });
    const termNote = h('span', 'grow', 'Live');
    p.terminal = { el: h('div', 'insp-pane', h('div', 'term-pane',
      h('div', 'term-bar', h('span', 'dot'), termNote, h('button', { type: 'button', class: 'btn ghost sm', onclick: () => refreshScreen() }, icon('refresh'), 'Refresh')),
      pre, h('div', 'term-keys'))), pre, note: termNote };
    insp.panes = p;
    return p;
  }

  function renderInsp() {
    const el = $('insp');
    const tabs = inspTabs();
    const show = insp.open && chat.open && U.view === 'chat' && admin && tabs.length > 0;
    el.hidden = !show;
    el.classList.toggle('shown', show);
    if (!show) {
      el.replaceChildren();
      screenNeeded();
      return;
    }
    if (!tabs.some((t) => t.id === insp.tab)) insp.tab = tabs[0].id;
    const p = buildPanes();
    if (!el.querySelector('.insp-h')) {
      el.replaceChildren(h('div', 'insp-h'), p.workflow.el, p.files.el, p.media.el, p.terminal.el);
    }
    renderInspTabs();
    for (const id of ['workflow', 'files', 'media', 'terminal']) p[id].el.hidden = id !== insp.tab;
    if (insp.tab === 'workflow') renderWorkflows();
    else if (insp.tab === 'files') {
      renderFiles();
      if (!files.loaded) loadFiles();
    } else if (insp.tab === 'media') renderMedia();
    else if (insp.tab === 'terminal') {
      fill(p.terminal.el.querySelector('.term-keys'), chat.agent && chat.agent.adapter !== 'shell' ? keysStrip() : null);
      const pre = p.terminal.pre;
      const text = screen.text || 'Reading the terminal…';
      if (pre.textContent !== text) {
        pre.textContent = text;
        pre.scrollTop = pre.scrollHeight;
      }
    }
    screenNeeded();
  }

  // renderInspTabs draws the panel's tab bar.
  function renderInspTabs() {
    const el = $('insp');
    const head = el.querySelector('.insp-h');
    if (!head) return;
    const tabs = inspTabs();
    if (!tabs.some((t) => t.id === insp.tab)) return renderInsp();
    const bar = h('div', { class: 'tabs', role: 'tablist', 'aria-label': 'Session details' }, tabs.map((t) =>
      h('button', {
        type: 'button', class: 'tab', role: 'tab', 'aria-selected': String(insp.tab === t.id), tabindex: insp.tab === t.id ? '0' : '-1',
        onclick: () => {
          insp.tab = t.id;
          renderInsp();
          renderChatHead();
        },
      }, icon(t.icon), t.text, t.extra)));
    bar.addEventListener('keydown', (ev) => {
      if (ev.key !== 'ArrowRight' && ev.key !== 'ArrowLeft') return;
      const i = tabs.findIndex((t) => t.id === insp.tab);
      const j = (i + (ev.key === 'ArrowRight' ? 1 : tabs.length - 1)) % tabs.length;
      insp.tab = tabs[j].id;
      renderInsp();
      renderChatHead();
      el.querySelectorAll('.tab')[j]?.focus();
    });
    fill(head, small() ? iconBtn('chevron-left', 'Back to the chat', closeInsp, { cls: 'back-btn' }) : null, bar, small() ? null : iconBtn('x', 'Close the panel', closeInsp));
  }

  // ---- workflows
  //
  // A workflow is a script a Claude Code session runs in the background: it
  // starts many subagents, in phases, and returns a result. The session
  // list shows the runs going on (GET /api/workflows, here and on every
  // joined fleet); the panel shows all of the session's runs, long-polled,
  // and each of their agents' conversations.

  const wf = {
    runs: [], // the open session's runs, oldest first
    v: '', // their version, for the next long poll
    loaded: false,
    hint: 0, // runs the session list knew of when the session opened
    shown: new Set(), // run ids unfolded
    known: new Set(), // run ids seen: a new one unfolds by itself
    cards: new Map(), // run id -> {sig, el}: cards only change with their run
    sub: null, // {run, id}: the workflow agent shown
    feed: null, // its conversation
  };

  function resetWorkflows(host, id) {
    Object.assign(wf, { runs: [], v: '', loaded: false, sub: null, hint: (S.workflows.get(agentKey(host, id)) || []).length });
    wf.shown.clear();
    wf.known.clear();
    wf.cards.clear();
  }

  const subRun = () => wf.sub && wf.runs.find((r) => r.id === wf.sub.run);
  const subAgent = () => {
    const run = subRun();
    return run && run.agents.find((a) => a.id === wf.sub.id);
  };
  // subLive: the agent may write more (also while not known yet).
  const subLive = () => {
    const a = subAgent();
    return !a || a.status === 'running';
  };

  // wfLoop follows the session's runs while it shows; a finished session's
  // runs no longer change. Only while one goes does a request wait for the
  // news: a browser has six connections to a server, and two sessions side
  // by side need them. Else it looks once pollWorkflows sees one start, and
  // now and then.
  const WF_LOOK_S = 30;
  const wfGoing = () => wf.runs.some((r) => r.status === 'running');

  async function wfLoop(seq) {
    let failures = 0;
    while (chat.open && seq === chat.seq) {
      const q = new URLSearchParams();
      if (wf.loaded && !wfGoing()) {
        const key = agentKey(chat.host, chat.id);
        for (let s = 0; s < WF_LOOK_S && seq === chat.seq; s++) {
          await sleep(1000);
          if ((S.workflows.get(key) || []).some((r) => r.status === 'running')) break;
        }
        if (seq !== chat.seq) return;
      } else if (wf.loaded) {
        q.set('wait', '1');
        q.set('v', wf.v);
      }
      let r;
      try {
        r = await api('GET', chatAPI('workflows?' + q));
      } catch (e) {
        if (seq !== chat.seq) return;
        if (e.status === 404) return; // gone, or a fleet without workflows
        await retryIn(Math.min(15000, 1000 * 2 ** failures++));
        continue;
      }
      if (seq !== chat.seq) return;
      failures = 0;
      const first = !wf.loaded;
      wf.loaded = true;
      wf.v = r.v || '';
      if (r.agent) chatAgent(chat.host, r.agent);
      applyWorkflows(r.runs || [], first);
      if (!first && !chatLive()) return;
    }
  }

  function applyWorkflows(runs, first) {
    const was = subAgent();
    wf.runs = runs;
    for (const r of runs) {
      // At first the runs going on unfold; later every new one.
      if (!wf.known.has(r.id) && (!first || r.status === 'running')) wf.shown.add(r.id);
      wf.known.add(r.id);
    }
    if (first && runs.length) wf.shown.add(runs[runs.length - 1].id);
    for (const f of [chat.feed, wf.feed]) if (f) for (const paint of f.watch) paint();
    renderChatHead();
    if (insp.open) {
      if (insp.tab === 'workflow' && !wf.sub) renderWorkflows();
      else renderInspTabs();
    }
    if (wf.sub) {
      const now = subAgent();
      if (was && now && was.status !== now.status) paintPending(wf.feed);
      renderSubHead();
    }
  }

  function renderWorkflows() {
    const p = insp.panes && insp.panes.workflow;
    if (!p) return;
    p.list.hidden = !!wf.sub;
    p.sub.hidden = !wf.sub;
    if (wf.sub) return renderSubHead();
    if (!wf.loaded || !wf.runs.length) {
      wf.cards.clear();
      fill(p.list, h('p', 'empty-note', !wf.loaded ? 'Loading…' : 'This session has started no workflow.'));
      return;
    }
    const cards = [];
    for (const run of [...wf.runs].reverse()) {
      const sig = JSON.stringify(run) + wf.shown.has(run.id);
      let c = wf.cards.get(run.id);
      if (!c || c.sig !== sig) {
        c = { sig, el: runCard(run) };
        wf.cards.set(run.id, c);
      }
      cards.push(c.el);
    }
    for (const id of wf.cards.keys()) if (!wf.runs.some((r) => r.id === id)) wf.cards.delete(id);
    // Cards already in place stay (a moved element loses its scroll position).
    for (const el of [...p.list.children]) if (!cards.includes(el)) el.remove();
    cards.forEach((el, i) => {
      if (p.list.children[i] !== el) p.list.insertBefore(el, p.list.children[i] || null);
    });
  }

  function runCard(run) {
    const open = wf.shown.has(run.id);
    const fin = run.agents.filter((a) => a.status !== 'running').length;
    const head = h('button', { type: 'button', class: 'run-h', 'aria-expanded': String(open), onclick: () => {
      if (open) wf.shown.delete(run.id);
      else wf.shown.add(run.id);
      renderWorkflows();
    } },
    icon('chevron-right', 'chev'),
    h('div', 'grow',
      h('div', 'chead-row', h('span', 'wf-name', run.name), wfPill(run.status)),
      h('div', 'run-stats', h('span', null, `${fin}/${run.agents.length} agents`), h('span', null, `${run.toolUses} tool calls`),
        h('span', null, `${fmtTokens(run.tokens)} tokens`), elapsed(run.startedMs, run.status === 'running' ? 0 : run.endedMs || run.updatedMs))));
    return h('section', { class: 'run', 'data-run': run.id }, head, phaseStrip(run), open ? runBody(run) : null);
  }

  // phaseGroups puts a run's agents under its phases, in order; agents of
  // no phase go last.
  function phaseGroups(run) {
    const groups = run.phases.map((p) => ({ title: p.title, detail: p.detail || '', agents: [] }));
    for (const a of run.agents) {
      let g = groups.find((x) => x.title === (a.phase || ''));
      if (!g) {
        g = { title: a.phase || '', detail: '', agents: [] };
        groups.push(g);
      }
      g.agents.push(a);
    }
    return groups;
  }

  // phaseStrip is a run at a glance: its phases side by side, an agent a
  // bar (many agents: a bar per stretch of the same status).
  function phaseStrip(run) {
    return h('div', 'phases', phaseGroups(run).map((g) => {
      const fin = g.agents.filter((a) => a.status !== 'running').length;
      const now = run.status === 'running' && g.title === run.phase;
      return h('div', 'phase' + (now ? ' now' : ''),
        h('div', 'phase-h', h('span', 'trunc', g.title || 'Agents'), h('span', 'num', g.agents.length ? `${fin}/${g.agents.length}` : '–')),
        h('div', { class: 'bars', role: 'img', 'aria-label': `${g.title || 'Agents'}: ${fin} of ${g.agents.length} agents done` }, bars(g.agents.map((a) => a.status))));
    }));
  }

  const BARS_MAX = 16;
  function bars(statuses) {
    if (!statuses.length) return h('span', null);
    const runs = [];
    for (const s of statuses) {
      const last = runs[runs.length - 1];
      if (statuses.length > BARS_MAX && last && last.s === s) last.n++;
      else runs.push({ s, n: 1 });
    }
    return runs.map(({ s, n }) => {
      const b = h('span', s === 'running' ? 'running' : s === 'failed' ? 'failed' : 'done');
      b.style.flexGrow = String(n);
      return b;
    });
  }

  function runBody(run) {
    const out = [];
    if (run.description) out.push(h('p', 'wf-desc', run.description));
    if (run.status === 'failed' || (run.status === 'stopped' && run.summary)) out.push(h('pre', 'result-err', run.summary || 'No reason given.'));
    else if (run.status === 'stopped') out.push(h('p', 'note-line', 'Stopped: the session ended before the run did.'));
    for (const g of phaseGroups(run)) {
      const busy = g.agents.some((a) => a.status === 'running');
      out.push(h('div', null,
        h('div', 'ph-sec-h', busy ? h('span', 'spin') : null, g.title || 'Agents', g.detail ? h('span', 'muted', g.detail) : null),
        g.agents.length ? h('ul', 'wf-agents', g.agents.map((a) => h('li', null, wfAgentBtn(run, a))))
          : h('p', 'menu-note', run.status === 'running' ? 'Not started yet' : 'Not reached')));
    }
    if (run.logs && run.logs.length) out.push(h('div', 'run-log', h('div', 'out-l', 'Log'), h('pre', 'out', run.logs.join('\n'))));
    if (run.result) out.push(h('div', 'result', resultNode(run.result)));
    return h('div', 'run-body', out);
  }

  function wfAgentBtn(run, a) {
    return h('button', { type: 'button', class: 'wf-agent', onclick: () => openSub(run.id, a.id), 'aria-label': `${a.label || a.id}, ${a.status}. Open its conversation` },
      a.status === 'running' ? h('span', 'spin') : a.status === 'failed' ? icon('alert', 'bad-ic') : icon('check', 'ok-ic'),
      h('span', 'txt',
        h('span', 'name', a.label || a.id),
        h('span', 'what', a.status === 'running' ? [a.tool ? h('b', null, a.tool + ' ') : null, a.activity || 'starting…'] : `${a.toolUses} tool calls · ${fmtTokens(a.tokens)} tokens`)),
      elapsed(a.startedMs, a.status === 'running' ? 0 : a.updatedMs, 'muted num'),
      icon('chevron-right', 'chev'));
  }

  // openSub shows one workflow agent's conversation in the panel.
  function openSub(run, id) {
    openInsp('workflow');
    wf.sub = { run, id };
    renderWorkflows();
    startFeed(wf.feed);
  }

  function closeSub() {
    stopFeed(wf.feed);
    wf.sub = null;
    renderWorkflows();
  }

  function renderSubHead() {
    const p = insp.panes && insp.panes.workflow;
    if (!wf.sub || !p) return;
    const run = subRun();
    const a = subAgent() || { id: wf.sub.id, status: 'running' };
    fill(p.subHead,
      iconBtn('chevron-left', 'Back to ' + (run ? run.name : 'the workflow'), closeSub),
      h('div', 'grow',
        h('div', 'chead-row', h('span', 'insp-sub-title', a.label || a.id), wfPill(a.status)),
        h('div', 'insp-sub-meta', wf.feed.error || [a.phase ? a.phase + ' · ' : '', a.model ? a.model.replace(/^claude-/, '') + ' · ' : '',
          `${a.toolUses || 0} tool calls · ${fmtTokens(a.tokens)} tokens · `, elapsed(a.startedMs, a.status === 'running' ? 0 : a.updatedMs)])));
  }

  // ---- media: every image of the session's conversation
  //
  // GET .../media lists them (offsets into the transcript, like the chat);
  // the page asks again for newer ones whenever the chat shows an image.
  // There can be thousands: the grid grows as it is scrolled, and each cell
  // loads a thumbnail once it is near.

  const MEDIA_PAGE = 90; // cells added at a time
  const THUMBS_MAX = 4; // thumbnails asked for at once

  const media = {
    items: [], // {line, n, type, ts, from, tool, text}, oldest first
    file: '',
    end: 0,
    loaded: false,
    error: '',
    busy: false,
    again: false, // ask once more after the request in flight
    els: new Map(), // file:line:n -> grid cell, kept across renders
    show: MEDIA_PAGE, // how many of the newest the grid shows
    want: new Set(), // cells in view that wait for their thumbnail
    loading: 0, // thumbnails being loaded
  };

  // viewer is what the full-size view steps through: the media, newest
  // first; null for a single image of the chat.
  const viewer = { list: null, i: 0, seq: 0 };

  const mediaKey = (m) => `${media.file}:${m.line}:${m.n}`;
  const mediaURL = (m) => chatAPI('image?' + new URLSearchParams({ file: media.file, line: String(m.line), n: String(m.n) }));

  function mediaLabel(m) {
    if (m.from === 'user') return 'sent by you';
    const t = m.text || m.tool || 'tool output';
    return /^\S+$/.test(t) ? t.split('/').pop() : t; // a path: its file name
  }

  function resetMedia() {
    Object.assign(media, { items: [], file: '', end: 0, loaded: false, error: '', busy: false, again: false, show: MEDIA_PAGE });
    media.els.clear();
    media.want.clear();
  }

  async function loadMedia() {
    if (media.busy) {
      media.again = true;
      return;
    }
    const seq = chat.seq;
    media.busy = true;
    try {
      for (;;) {
        media.again = false;
        const q = new URLSearchParams();
        if (media.file) {
          q.set('file', media.file);
          q.set('after', String(media.end));
        }
        const r = await api('GET', chatAPI('media?' + q));
        if (seq !== chat.seq) return;
        if (r.reset) {
          media.items = [];
          media.els.clear();
          media.want.clear();
        }
        const had = media.items.length;
        media.items.push(...(r.media || []));
        Object.assign(media, { file: r.file || '', end: r.end || 0, loaded: true, error: '' });
        if (!had && media.items.length) renderChatHead();
        if (insp.open) {
          if (insp.tab === 'media') renderMedia();
          renderInspTabs();
        }
        if (!r.more && !media.again) break;
      }
    } catch (e) {
      if (seq !== chat.seq) return;
      Object.assign(media, { loaded: true, error: e.status === 404 ? '' : e.message });
    } finally {
      if (seq === chat.seq) media.busy = false;
    }
  }

  function renderMedia() {
    const p = insp.panes && insp.panes.media;
    if (!p) return;
    if (!media.items.length) {
      p.more.hidden = true;
      fill(p.grid, h('p', 'empty-note', !media.loaded ? 'Loading…' : media.error || 'No images in this conversation yet.'));
      return;
    }
    const cells = [];
    for (let i = media.items.length - 1; i >= 0 && cells.length < media.show; i--) {
      const m = media.items[i];
      const key = mediaKey(m);
      let b = media.els.get(key);
      if (!b) {
        b = mediaThumb(m, p.seen);
        media.els.set(key, b);
      }
      cells.push(b);
    }
    // Cells already in place stay untouched: a new image adds one in front.
    let at = p.grid.firstChild;
    for (const b of cells) {
      if (b === at) at = at.nextSibling;
      else p.grid.insertBefore(b, at);
    }
    while (at) {
      const next = at.nextSibling;
      at.remove();
      at = next;
    }
    // Observed anew, the end is reported again if it is still near.
    p.seen.unobserve(p.more);
    p.more.hidden = cells.length >= media.items.length;
    if (!p.more.hidden) p.seen.observe(p.more);
  }

  // mediaSeen follows what is near the visible part of the media pane: its
  // cells, and its end (more), where the grid grows.
  function mediaSeen(root, more) {
    return new IntersectionObserver((list) => {
      let grow = false;
      for (const en of list) {
        if (en.target === more) grow = en.isIntersecting;
        else if (en.isIntersecting) media.want.add(en.target);
        else media.want.delete(en.target); // scrolled past
      }
      if (grow && media.show < media.items.length) {
        media.show += MEDIA_PAGE;
        renderMedia();
      }
      nextThumb();
    }, { root, rootMargin: '600px 0px' });
  }

  function nextThumb() {
    while (media.loading < THUMBS_MAX && media.want.size) {
      const b = media.want.values().next().value;
      media.want.delete(b);
      media.loading++;
      b.loadImage().finally(() => {
        media.loading--;
        nextThumb();
      });
    }
  }

  function mediaThumb(m, seen) {
    const text = mediaLabel(m);
    const when = m.ts ? new Date(m.ts).toLocaleString() : '';
    const ph = h('span', 'ph', 'image…');
    const b = h('button', { type: 'button', class: 'media-cell', title: [m.from === 'user' ? 'sent by you' : [m.tool, m.text].filter(Boolean).join(': '), when].filter(Boolean).join('\n'), 'aria-label': `${text}${when ? ', ' + when : ''}. Open full size` },
      ph, h('span', 'cap', text));
    const url = mediaURL(m) + '&thumb=1';
    b.loadImage = () => {
      seen.unobserve(b);
      return api('GET', url).then((r) => {
        ph.replaceWith(h('img', { src: `data:${r.type};base64,${r.data}`, alt: '', decoding: 'async' }));
      }, (e) => {
        ph.textContent = e.message;
      });
    };
    b.addEventListener('click', () => openMedia(media.items.length - 1 - media.items.indexOf(m)));
    seen.observe(b);
    return b;
  }

  function openImage(src) {
    viewer.list = null;
    viewer.seq++;
    $('viewer-prev').hidden = $('viewer-next').hidden = true;
    $('viewer-cap').textContent = '';
    showImage(src);
  }

  function showImage(src) {
    const img = $('viewer-img');
    img.src = src;
    const d = $('viewer');
    if (d.open) return;
    d.showModal();
    lockZoom();
    d.focus(); // not its first button: the arrow keys step from anywhere
  }

  // openMedia shows image i of the media (newest first) full size.
  function openMedia(i) {
    const list = viewer.list && $('viewer').open ? viewer.list : [...media.items].reverse();
    const m = list[i];
    if (!m) return;
    Object.assign(viewer, { list, i });
    const seq = ++viewer.seq;
    $('viewer-prev').hidden = $('viewer-next').hidden = list.length < 2;
    $('viewer-cap').textContent = `${i + 1}/${list.length} · ${mediaLabel(m)}${m.ts ? ' · ' + new Date(m.ts).toLocaleString() : ''}`;
    $('viewer-prev').disabled = i === 0;
    $('viewer-next').disabled = i === list.length - 1;
    $('viewer-img').alt = mediaLabel(m);
    loadImage(mediaURL(m)).then((src) => {
      if (seq === viewer.seq) showImage(src);
    }, (e) => {
      if (seq === viewer.seq) toast(`Could not load the image: ${e.message}`, 'error');
    });
  }

  function wireViewer() {
    const d = $('viewer');
    $('viewer-prev').addEventListener('click', () => openMedia(viewer.i - 1));
    $('viewer-next').addEventListener('click', () => openMedia(viewer.i + 1));
    $('viewer-close').addEventListener('click', () => d.close());
    d.addEventListener('click', (ev) => {
      if (ev.target === d || ev.target.id === 'viewer-img') d.close();
    });
    d.addEventListener('keydown', (ev) => {
      if (!viewer.list || (ev.key !== 'ArrowLeft' && ev.key !== 'ArrowRight')) return;
      ev.preventDefault();
      openMedia(viewer.i + (ev.key === 'ArrowLeft' ? -1 : 1));
    });
    // Swiping sideways steps through the images too. The image follows the
    // finger, held back past the first and the last; let go far enough or
    // flicked, it slides out and the next one comes in from the other side.
    const img = $('viewer-img');
    let g = null; // {id, x0, y0, dx, on, t, v}
    const move = (x, fade) => {
      img.style.transform = x ? `translateX(${x}px)` : '';
      img.style.opacity = fade ? '0' : '';
    };
    d.addEventListener('touchstart', (ev) => {
      if (g && g.on) return;
      g = null;
      if (!viewer.list || ev.touches.length !== 1) return;
      const t = ev.touches[0];
      g = { id: t.identifier, x0: t.clientX, y0: t.clientY, dx: 0, on: false, t: ev.timeStamp, v: 0 };
    }, { passive: true });
    d.addEventListener('touchmove', (ev) => {
      const t = g && [...ev.touches].find((x) => x.identifier === g.id);
      if (!t) return;
      if (ev.touches.length > 1 && !g.on) return (g = null); // pinching
      const dx = t.clientX - g.x0;
      const dy = t.clientY - g.y0;
      if (!g.on) {
        if (!ev.cancelable || (Math.abs(dy) > 10 && Math.abs(dy) > Math.abs(dx))) return (g = null);
        if (Math.abs(dx) < 10) return;
        g.on = true;
        img.style.transition = 'none';
      }
      ev.preventDefault();
      const edge = (dx > 0 && viewer.i === 0) || (dx < 0 && viewer.i === viewer.list.length - 1);
      const x = edge ? dx * 0.3 : dx;
      const dt = ev.timeStamp - g.t;
      if (dt > 0) g.v = 0.6 * g.v + 0.4 * ((x - g.dx) / dt);
      g.t = ev.timeStamp;
      g.dx = x;
      move(x);
    }, { passive: false });
    const end = (ev) => {
      if (ev.touches.length) return;
      const s = g;
      g = null;
      if (!s || !s.on) return;
      ev.preventDefault(); // no click: it would close the view
      img.style.transition = 'transform 0.2s var(--ease), opacity 0.2s';
      const flick = Math.abs(s.v) > 0.45;
      const dir = ev.type !== 'touchend' ? 0 : flick ? -Math.sign(s.v) : Math.abs(s.dx) > 60 ? -Math.sign(s.dx) : 0;
      const to = viewer.i + dir;
      if (!dir || to < 0 || to >= viewer.list.length) return move(0);
      move(-dir * innerWidth * 0.5, true);
      setTimeout(() => {
        img.style.transition = 'none';
        move(dir * innerWidth * 0.3, true);
        // In once the new image is there (or could not be loaded).
        let done = false;
        const slideIn = () => {
          if (done) return;
          done = true;
          img.removeEventListener('load', slideIn);
          img.style.transition = 'transform 0.22s var(--ease), opacity 0.22s';
          move(0);
        };
        img.addEventListener('load', slideIn);
        setTimeout(slideIn, 1500);
        openMedia(to);
      }, 200);
    };
    d.addEventListener('touchend', end);
    d.addEventListener('touchcancel', end);
    d.addEventListener('close', () => {
      g = null;
      img.style.transition = '';
      move(0);
      lockZoom();
    });
  }

  // ---- files: what the agent wrote and changed, and a search through its
  // folder
  //
  // GET .../files lists them, newest first: the files its tool calls wrote,
  // wherever they are, and those of its folder changed since the session
  // started; with q, those whose path holds every word of it, and in found
  // the folder's other files that do. GET .../file reads one, in base64.

  const files = {
    list: [], // {path, rel, size, mtimeMs, written, gone}, newest first
    found: [], // with a search: the folder's other files that match
    q: '',
    dir: '', // the agent's folder, '' if it has none
    total: 0, // files written and changed, without a search
    partial: false,
    loaded: false,
    error: '',
    missing: false, // the fleet has no files route
    busy: false,
    again: false,
    timer: 0, // a search typed or files written: waits for a pause
    open: null, // the file shown
    shown: null, // its content: {path, rel, size, mtimeMs, type, text, data, big}; big: links instead of data (see linkFile)
    seq: 0, // file reads: only the latest is shown
    url: '', // object URL of the video or audio shown
    sendNote: null, // {text, kind} of the last send
    view: load('fleet.filesView', 'changed'), // 'changed', or 'tree': the whole folder
  };

  // Images shown from a data: URL (in an <img> an SVG runs no script).
  const IMG_TYPE = /^image\/(?:png|jpeg|gif|webp|avif|bmp|svg\+xml|x-icon|vnd\.microsoft\.icon)$/;
  const FILE_TEXT_MAX = 512 << 10;
  const FILE_KINDS = [
    [/^(?:png|jpe?g|gif|webp|avif|svg|bmp|ico|heic)$/, 'img'],
    [/^(?:mp4|webm|mov|m4v|mkv|mp3|wav|ogg|m4a|flac)$/, 'av'],
    [/^(?:md|mdx|markdown|txt|pdf|docx?|rtf|csv|tsv|xlsx?|pptx?|html?)$/, 'doc'],
  ];

  function b64bytes(s) {
    const bin = atob(s || '');
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  function resetFiles() {
    clearTimeout(files.timer);
    revokeFileURL();
    Object.assign(files, { list: [], found: [], q: '', dir: '', total: 0, partial: false, loaded: false, error: '', missing: false, busy: false, again: false, open: null, shown: null, sendNote: null });
    files.seq++;
    resetTree();
  }

  function filesSoon(ms) {
    clearTimeout(files.timer);
    files.timer = setTimeout(loadFiles, ms);
  }

  async function loadFiles() {
    clearTimeout(files.timer);
    if (files.busy) {
      files.again = true;
      return;
    }
    const seq = chat.seq;
    files.busy = true;
    const p = insp.panes && insp.panes.files;
    if (p) p.reload.disabled = true;
    try {
      do {
        files.again = false;
        const q = p ? p.q.value.trim() : files.q;
        const r = await api('GET', chatAPI('files' + (q ? '?' + new URLSearchParams({ q }) : '')));
        if (seq !== chat.seq) return;
        Object.assign(files, { list: r.files || [], found: r.found || [], q, dir: r.dir || '', partial: !!r.partial, loaded: true, error: '', missing: false });
        if (!q) files.total = files.list.length;
      } while (files.again);
    } catch (e) {
      if (seq !== chat.seq) return;
      Object.assign(files, { loaded: true, error: e.message, missing: e.status === 404 && !files.dir });
    } finally {
      if (seq === chat.seq) {
        files.busy = false;
        if (p) p.reload.disabled = false;
      }
    }
    renderChatHead();
    if (insp.open) {
      renderInspTabs();
      if (insp.tab === 'files') renderFiles();
    }
  }

  function renderFiles() {
    const p = insp.panes && insp.panes.files;
    if (!p) return;
    p.browse.hidden = !!files.open;
    p.view.hidden = !files.open;
    if (files.open) return;
    p.q.placeholder = files.dir ? `Search files in ${baseName(files.dir) || '/'}` : 'Search the files written';
    renderFilesMode(p);
    const sec = (text, n) => h('div', 'files-sec', text, n != null ? h('span', 'muted num', ` · ${n}`) : null);
    if (!files.loaded) return fill(p.list, h('p', 'empty-note', 'Loading…'));
    if (files.error) return fill(p.list, h('p', 'empty-note', files.missing ? 'This fleet cannot list files: update it.' : files.error));
    const asTree = !!files.dir && files.view === 'tree';
    // A tree read out whole each time a folder unfolds says too much.
    p.list.setAttribute('aria-live', asTree ? 'off' : 'polite');
    if (asTree) return renderTree(p.list, sec);
    const out = [];
    if (files.q) {
      if (files.list.length) out.push(sec('Written or changed by the agent', files.list.length), fileRows(files.list));
      if (files.found.length) out.push(sec('Elsewhere in the folder', files.found.length), fileRows(files.found));
      if (!files.list.length && !files.found.length) out.push(h('p', 'empty-note', `No file matches “${files.q}”.`));
    } else if (files.list.length) {
      out.push(sec('Written or changed since the session started', files.list.length), fileRows(files.list));
    } else {
      out.push(h('p', 'empty-note', h('strong', null, 'No file written or changed yet'), files.dir ? ['Search to find any file in ', h('span', 'mono', shortPath(files.dir)), '.'] : null));
    }
    if (files.partial) out.push(h('p', 'note-line', 'Not everything is listed: the folder is large.'));
    fill(p.list, out);
  }

  const fileExt = (name) => {
    const dot = name.lastIndexOf('.');
    return dot > 0 ? name.slice(dot + 1).toLowerCase() : '';
  };
  const fileKind = (name) => (FILE_KINDS.find(([re]) => re.test(fileExt(name))) || [])[1] || '';

  function fileBadge(name) {
    const kind = fileKind(name);
    return h('span', 'file-badge' + (kind ? ' ' + kind : ''), fileExt(name).slice(0, 4) || '—');
  }

  function fileRows(list) {
    return list.map((f) => {
      const name = baseName(f.path);
      const where = f.rel ? './' + f.rel.slice(0, -name.length) : f.path.slice(0, -name.length);
      return h('button', { type: 'button', class: 'file-row' + (f.gone ? ' gone' : ''), disabled: !!f.gone, title: f.path + (f.written ? '\nwritten by the agent' : ''), onclick: () => openFile(f) },
        fileBadge(name),
        h('div', 'grow', h('div', 'file-name', name), h('div', 'file-dir', shortPath(where) || './')),
        h('div', 'file-meta', f.gone ? 'deleted' : fmtSize(f.size), f.mtimeMs ? h('div', null, relTime(f.mtimeMs)) : null));
    });
  }

  // ---- files: the session's folder as a tree
  //
  // GET .../dir lists one folder, read when it is unfolded: its folders
  // first, then its files, each with its git status (M, A, D, R, U, I) and
  // a folder whether something inside changed; a chain of folders that
  // each hold only the next comes as one ("src/main/java"). With a search,
  // the tree shows the files that match, in their folders.

  const tree = {
    dirs: new Map(), // folder ('' the agent's) → {entries, partial, error, busy}
    open: new Set(), // the folders unfolded
    root: '', // the agent's folder, as the server names it
    missing: false, // the fleet has no dir route
    focus: '', // the row that takes the focus
    typed: '', // type-ahead: the letters typed lately
    typedAt: 0,
    timer: 0,
  };

  const GIT_TEXT = { M: 'modified', A: 'added', D: 'deleted', R: 'renamed', U: 'untracked', I: 'ignored by git' };

  function resetTree() {
    clearTimeout(tree.timer);
    Object.assign(tree, { dirs: new Map(), open: new Set(), root: '', missing: false, focus: '', typed: '' });
  }

  function setFilesView(v) {
    if (files.view === v) return;
    files.view = v;
    save('fleet.filesView', v);
    renderFiles();
  }

  function renderFilesMode(p) {
    p.mode.hidden = !files.dir || tree.missing;
    if (p.mode.hidden) return;
    const opt = (v, text, extra) => h('button', { type: 'button', 'aria-pressed': String(files.view === v), onclick: () => setFilesView(v) }, text, extra);
    fill(p.mode, opt('changed', 'Changed', files.total ? h('span', 'muted num', String(files.total)) : null), opt('tree', 'Folder'));
  }

  async function loadDir(key) {
    const seq = chat.seq;
    const d = tree.dirs.get(key) || {};
    tree.dirs.set(key, d);
    d.busy = true;
    try {
      const r = await api('GET', chatAPI('dir' + (key ? '?' + new URLSearchParams({ path: key }) : '')));
      if (seq !== chat.seq) return;
      Object.assign(d, { entries: r.entries || [], partial: !!r.partial, error: '' });
      if (!key) tree.root = r.path;
    } catch (e) {
      if (seq !== chat.seq) return;
      // A fleet without the route answers no JSON.
      if (!key && e.status === 404 && /^request failed/.test(e.message)) tree.missing = true;
      Object.assign(d, { error: e.message });
      if (key) tree.open.delete(key);
    } finally {
      if (seq === chat.seq) d.busy = false;
    }
    if (tree.missing) files.view = 'changed';
    if (insp.open && insp.tab === 'files') renderFiles();
  }

  // refreshTree reads the folders shown again; those gone are left out.
  function refreshTree() {
    clearTimeout(tree.timer);
    if (!tree.dirs.has('')) return;
    for (const key of tree.dirs.keys()) {
      if (key && !tree.open.has(key)) tree.dirs.delete(key);
      else if (!tree.dirs.get(key).busy) loadDir(key);
    }
  }

  function treeSoon(ms) {
    if (files.view !== 'tree' || !tree.dirs.has('')) return;
    clearTimeout(tree.timer);
    tree.timer = setTimeout(refreshTree, ms);
  }

  function toggleDir(e) {
    if (!e.dir || e.empty || e.gone) return;
    if (tree.open.has(e.path)) tree.open.delete(e.path);
    else {
      tree.open.add(e.path);
      if (!tree.dirs.has(e.path)) loadDir(e.path);
    }
    tree.focus = e.path;
    renderFiles();
  }

  function treeOpenFile(e) {
    if (e.gone) return;
    tree.focus = e.path;
    const rel = tree.root && e.path.startsWith(tree.root + '/') ? e.path.slice(tree.root.length + 1) : '';
    openFile({ path: e.path, rel, size: e.size || 0, mtimeMs: e.mtimeMs || 0 });
  }

  // treeRows are the rows to show: {e, depth, parent} for an entry, {note,
  // depth} for a line in its place.
  function treeRows() {
    const rows = [];
    const walk = (key, depth) => {
      const d = tree.dirs.get(key);
      if (!d || !d.entries) {
        rows.push({ note: d && d.error ? d.error : 'Loading…', depth });
        return;
      }
      if (!d.entries.length) rows.push({ note: 'Nothing in it', depth });
      for (const e of d.entries) {
        rows.push({ e, depth, parent: key, open: tree.open.has(e.path) });
        if (e.dir && tree.open.has(e.path)) walk(e.path, depth + 1);
      }
      if (d.partial) rows.push({ note: `Only the first ${d.entries.length} are listed.`, depth });
    };
    walk('', 0);
    return rows;
  }

  // matchRows are the rows of a search: the files found in the folder, in
  // their folders, all unfolded.
  function matchRows(list) {
    const top = { kids: new Map() };
    for (const f of list) {
      if (!f.rel) continue;
      const parts = f.rel.split('/');
      let n = top;
      parts.slice(0, -1).forEach((name, i) => {
        if (!n.kids.has(name + '/')) n.kids.set(name + '/', { name, dir: true, path: files.dir + '/' + parts.slice(0, i + 1).join('/'), kids: new Map() });
        n = n.kids.get(name + '/');
      });
      n.kids.set(parts.at(-1), { name: parts.at(-1), path: f.path, size: f.size, mtimeMs: f.mtimeMs, gone: f.gone, changed: f.written });
    }
    const rows = [];
    const walk = (n, depth, parent) => {
      const kids = [...n.kids.values()].sort((a, b) => (b.dir ? 1 : 0) - (a.dir ? 1 : 0) || a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }));
      for (let k of kids) {
        let name = k.name;
        while (k.dir && k.kids.size === 1 && [...k.kids.values()][0].dir) {
          k = [...k.kids.values()][0];
          name += '/' + k.name;
        }
        rows.push({ e: { ...k, name }, depth, parent, open: true, fixed: true });
        if (k.dir) walk(k, depth + 1, k.path);
      }
    };
    walk(top, 0, '');
    return rows;
  }

  function renderTree(list, sec) {
    const rows = [];
    const out = [];
    if (files.q) {
      const all = [...files.list, ...files.found];
      rows.push(...matchRows(all));
      const outside = files.list.filter((f) => !f.rel);
      if (!rows.length && !outside.length) out.push(h('p', 'empty-note', `No file matches “${files.q}”.`));
      if (outside.length) out.push(sec('Outside the folder', outside.length), fileRows(outside));
      if (files.partial) out.push(h('p', 'note-line', 'Not everything is listed: the folder is large.'));
    } else {
      if (!tree.dirs.has('')) loadDir('');
      rows.push(...treeRows());
    }
    const items = rows.filter((r) => r.e);
    if (!items.some((r) => r.e.path === tree.focus)) tree.focus = items.length ? items[0].e.path : '';
    const had = list.contains(document.activeElement) && document.activeElement.matches('.tree-row');
    const el = rows.length ? h('div', { class: 'tree', role: 'tree', 'aria-label': files.q ? 'Files that match' : `Files in ${baseName(files.dir) || '/'}`, onkeydown: (ev) => treeKey(ev, el, rows), onfocusin: treeFocus }, rows.map(treeRow)) : null;
    fill(list, el, out);
    if (had && el) {
      const row = el.querySelector(`.tree-row[data-path="${CSS.escape(tree.focus)}"]`);
      if (row) row.focus({ preventScroll: true });
    }
  }

  function treeRow(row) {
    // Set from script: the page's policy allows no style attribute.
    const deep = (el) => {
      el.style.setProperty('--d', row.depth);
      return el;
    };
    if (row.note) return deep(h('div', { class: 'tree-note', role: 'none' }, row.note));
    const e = row.e;
    const parts = e.name.split('/');
    const last = parts.pop();
    const kind = e.dir ? '' : fileKind(last);
    const said = [e.git ? GIT_TEXT[e.git] : '', e.changed ? (e.dir ? 'changes inside' : 'written by the agent') : '', e.link ? 'a link' : ''].filter(Boolean).join(', ');
    return deep(h('div', {
      class: 'tree-row' + (e.gone ? ' gone' : '') + (e.git === 'I' ? ' ignored' : ''),
      role: 'treeitem',
      tabindex: e.path === tree.focus ? '0' : '-1',
      'aria-level': String(row.depth + 1),
      'aria-expanded': e.dir && !e.empty && !e.gone ? String(row.open) : null,
      'aria-disabled': e.gone ? 'true' : null,
      'aria-description': said || null,
      'data-path': e.path,
      title: (e.gone ? e.path : shortPath(e.path)) + (said ? '\n' + said : '') + (!e.dir && !e.gone ? `\n${fmtSize(e.size || 0)}` : ''),
      onclick: () => {
        if (e.dir) {
          if (!row.fixed) toggleDir(e);
        } else treeOpenFile(e);
      },
    },
      e.dir && !e.empty && !e.gone ? icon('chevron-right', 'chev') : h('span', 'chev'),
      icon(e.dir ? 'folder' : 'file', 'ti' + (kind ? ' ' + kind : '')),
      h('span', 'tree-name', parts.length ? h('span', 'tree-pre', parts.join('/') + '/') : null, last),
      e.git && e.git !== 'I' ? h('span', { class: 'git g-' + e.git, 'aria-hidden': 'true' }, e.git) : e.changed ? h('span', { class: 'git-dot', 'aria-hidden': 'true' }) : null));
  }

  // treeFocus makes the row focused, by a tap or Tab, the one keys move from.
  function treeFocus(ev) {
    const row = ev.target.closest('.tree-row');
    if (!row || row.dataset.path === tree.focus) return;
    tree.focus = row.dataset.path;
    for (const n of ev.currentTarget.querySelectorAll('.tree-row')) n.tabIndex = n === row ? 0 : -1;
  }

  // treeKey moves through the tree from the keyboard: arrows, Home, End,
  // Enter or Space, and letters typed to jump to a name.
  function treeKey(ev, el, rows) {
    const items = rows.filter((r) => r.e);
    const at = Math.max(0, items.findIndex((r) => r.e.path === tree.focus));
    const r = items[at];
    if (!r) return;
    const go = (i) => {
      const to = items[Math.max(0, Math.min(items.length - 1, i))];
      tree.focus = to.e.path;
      for (const n of el.querySelectorAll('.tree-row')) n.tabIndex = n.dataset.path === tree.focus ? 0 : -1;
      const n = el.querySelector(`.tree-row[data-path="${CSS.escape(tree.focus)}"]`);
      if (n) {
        n.focus();
        n.scrollIntoView({ block: 'nearest' });
      }
    };
    const foldable = r.e.dir && !r.e.empty && !r.e.gone && !r.fixed;
    switch (ev.key) {
      case 'ArrowDown': go(at + 1); break;
      case 'ArrowUp': go(at - 1); break;
      case 'Home': go(0); break;
      case 'End': go(items.length - 1); break;
      case 'ArrowRight':
        if (foldable && !r.open) toggleDir(r.e);
        else if (r.e.dir && r.open && items[at + 1] && items[at + 1].parent === r.e.path) go(at + 1);
        break;
      case 'ArrowLeft':
        if (foldable && r.open) toggleDir(r.e);
        else if (r.parent) go(items.findIndex((x) => x.e.path === r.parent));
        break;
      case 'Enter':
      case ' ':
        if (r.e.dir) {
          if (foldable) toggleDir(r.e);
        } else treeOpenFile(r.e);
        break;
      default: {
        if (ev.key.length !== 1 || ev.ctrlKey || ev.metaKey || ev.altKey) return;
        const now = Date.now();
        tree.typed = (now - tree.typedAt < 700 ? tree.typed : '') + ev.key.toLowerCase();
        tree.typedAt = now;
        const from = tree.typed.length > 1 ? at : at + 1;
        for (let k = 0; k < items.length; k++) {
          const i = (from + k) % items.length;
          if (items[i].e.name.toLowerCase().startsWith(tree.typed)) {
            go(i);
            break;
          }
        }
      }
    }
    ev.preventDefault();
  }

  async function openFile(f) {
    const p = insp.panes && insp.panes.files;
    if (!p) return;
    const seq = ++files.seq;
    revokeFileURL();
    Object.assign(files, { open: f, shown: null, sendNote: null });
    renderFiles();
    renderFileView();
    try {
      const r = await api('GET', chatAPI('file?' + new URLSearchParams({ path: f.path })));
      if (seq !== files.seq) return;
      if (r.big) await linkFile(r);
      if (seq !== files.seq) return;
      files.shown = r;
    } catch (e) {
      if (seq !== files.seq) return;
      files.shown = { error: e.message };
    }
    renderFileView();
  }

  // linkFile adds the links to a file too big to load here: url to play or
  // open it, saveURL to save it, or why there are none.
  async function linkFile(r) {
    try {
      const l = await api('POST', '/api/links', { host: chat.host || '', agent: chat.id, path: r.path });
      // Its first byte tells whether they work: a machine with an older
      // fleet has no such route.
      const res = await fetch(l.url, { headers: { Range: 'bytes=0-0' }, cache: 'no-store', credentials: 'omit' });
      if (!res.ok) throw new Error(((await res.json().catch(() => null)) || {}).error || `request failed (${res.status})`);
      if (res.body) res.body.cancel().catch(() => {});
      Object.assign(r, { url: l.url, saveURL: l.download });
    } catch (e) {
      r.why = e.message;
    }
  }

  function closeFile() {
    files.seq++;
    revokeFileURL();
    Object.assign(files, { open: null, shown: null, sendNote: null });
    renderFiles();
  }

  function revokeFileURL() {
    // A player taken off the page would keep its stream open for a while.
    const av = insp.panes && insp.panes.files.view.querySelector('video, audio');
    if (av) {
      av.removeAttribute('src');
      av.load();
    }
    if (files.url) URL.revokeObjectURL(files.url);
    files.url = '';
  }

  function renderFileView() {
    const p = insp.panes && insp.panes.files;
    const f = files.open;
    if (!p || !f) return;
    const r = files.shown;
    const when = r && r.mtimeMs ? new Date(r.mtimeMs).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' }) : '';
    const sendBtn = h('button', { type: 'button', class: 'btn sm', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => sendMenu(ev.currentTarget) }, icon('send'), 'Send to');
    const off = !r || r.error || (r.big && !r.url) ? true : null;
    const view = iconBtn('external', 'Open in a new tab', openFileTab, { attrs: { disabled: off } });
    const dl = iconBtn('download', 'Download', downloadFile, { attrs: { disabled: off } });
    fill(p.view,
      h('div', 'file-view-h', iconBtn('chevron-left', 'Back to the files', closeFile),
        h('div', 'grow', h('div', 'insp-sub-title', baseName(f.path)), h('div', 'insp-sub-meta mono trunc', [r && !r.error ? fmtSize(r.size) : '', when, f.rel || shortPath(f.path)].filter(Boolean).join(' · '))),
        sendBtn, view, dl),
      files.sendNote ? h('p', { class: 'send-note', role: 'status' }, files.sendNote.text) : null,
      h('div', 'file-body', !r ? h('p', 'empty-note', 'Loading…') : r.error ? h('p', 'empty-note', r.error) : filePreview(r, baseName(r.path))));
  }

  // filePreview shows a file's content: an image, text (markdown rendered,
  // code highlighted with line numbers), a PDF, a video or a sound.
  function filePreview(r, name) {
    const type = (r.type || '').split(';')[0].trim().toLowerCase();
    if (r.big) return bigPreview(r, type, name);
    if (IMG_TYPE.test(type) && (!r.text || type === 'image/svg+xml')) {
      const src = `data:${type};base64,${r.data}`;
      return h('div', 'file-img', h('img', { src, alt: name, onclick: () => openImage(src) }));
    }
    // Before text: a PDF can be plain ASCII.
    if (type === 'application/pdf') {
      files.url ||= URL.createObjectURL(new Blob([b64bytes(r.data)], { type }));
      return h('iframe', { class: 'file-pdf', src: files.url, title: name });
    }
    if (r.text) {
      let text = new TextDecoder().decode(b64bytes(r.data));
      if (!text) return h('p', 'empty-note', 'The file is empty.');
      const cut = text.length > FILE_TEXT_MAX;
      if (cut) text = text.slice(0, FILE_TEXT_MAX);
      const more = cut ? h('p', 'note-line', 'The rest is not shown: download the file.') : null;
      if (/\.(?:md|mdx|markdown)$/i.test(name)) return [md(text), more];
      const lang = extLang(name);
      const numbered = text.replace(/\n$/, '').split('\n').map((l, i) => `${i + 1}\t${l}`).join('\n');
      return [codeView({ text: numbered, read: true, lang, tag: lang || 'text' }), more];
    }
    if (/^(?:video|audio)\//.test(type)) {
      files.url ||= URL.createObjectURL(new Blob([b64bytes(r.data)], { type }));
      return player(type, files.url);
    }
    return h('p', 'empty-note', `${type || 'A binary file'}: no preview here, download it to open it.`);
  }

  // bigPreview shows a file too big to load here: a video, a sound or an
  // image comes from its link as it is needed.
  function bigPreview(r, type, name) {
    if (!r.url) return h('p', 'empty-note', `${fmtSize(r.size)}: too large to open here${r.why ? ` (${r.why})` : ''}.`);
    if (!r.text && /^(?:video|audio)\//.test(type)) return player(type, r.url);
    if (!r.text && IMG_TYPE.test(type)) return h('div', 'file-img', h('img', { src: r.url, alt: name, onclick: () => openImage(r.url) }));
    return h('p', 'empty-note', `${fmtSize(r.size)}: too large to show here. Open it in a new tab or download it.`);
  }

  function player(type, src) {
    const video = type.startsWith('video/');
    const el = h(video ? 'video' : 'audio', { controls: true, playsinline: true, preload: 'metadata', src });
    el.addEventListener('error', () => {
      if (!el.error || !el.isConnected) return;
      const cannot = el.error.code === MediaError.MEDIA_ERR_SRC_NOT_SUPPORTED || el.error.code === MediaError.MEDIA_ERR_DECODE;
      el.replaceWith(h('p', 'empty-note', cannot ? `This browser cannot play this ${video ? 'video' : 'sound'}: download it to open it.` : 'Loading it broke off: go back and open it again.'));
    });
    return el;
  }

  // sendMenu offers the fleet's other machines to send the file shown to
  // (POST .../send): it lands in the uploads folder there.
  function sendMenu(anchor) {
    const f = files.open;
    if (!f) return;
    const targets = S.peers.filter((p) => !p.self && p.id && p.id !== chat.host);
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Send to another machine'));
      if (!targets.length) el.append(h('p', 'menu-note', S.peers.length ? 'No other machine is on the network.' : 'No other machine found yet.'));
      for (const p of targets) {
        const st = hostState(p.id);
        el.append(mi({ custom: h('span', MACHINE_STATE[st] ? MACHINE_STATE[st][0] : 'dot off'), label: p.name || p.host || p.id, sub: 'lands in its uploads folder', onSelect: () => {
          close();
          sendFileTo(p);
        } }));
      }
    }, { label: 'Send to', alignRight: true });
  }

  async function sendFileTo(p) {
    const f = files.open;
    if (!f) return;
    const seq = files.seq;
    const name = p.name || p.host || p.id;
    files.sendNote = { text: `Sending ${baseName(f.path)} to ${name}…` };
    renderFileView();
    try {
      const r = await api('POST', chatAPI('send'), { path: f.path, host: p.id });
      if (seq === files.seq) files.sendNote = { text: `Sent to ${r.name || name}: ${r.path}` };
    } catch (e) {
      if (seq === files.seq) files.sendNote = { text: `Sending to ${name} failed: ${e.message}`, kind: 'error' };
    }
    if (seq === files.seq) renderFileView();
  }

  // openFileTab shows the file in a tab of its own, in the browser's own
  // viewer (a PDF, an image, a video, text). Types that could run script
  // in the dashboard's origin (HTML, SVG, XML) open as plain text: a blob
  // URL shares the page's origin, and with it the fleet key.
  const TAB_SAFE = /^(?:application\/pdf|image\/(?:png|jpe?g|gif|webp|avif|bmp)|video\/.+|audio\/.+)$/;
  function openFileTab() {
    const r = files.shown;
    if (!r || r.error) return;
    if (r.big) {
      if (r.url) openOut(new URL(r.url, location.href).href);
      return;
    }
    const type = (r.type || '').split(';')[0].trim().toLowerCase();
    const as = TAB_SAFE.test(type) ? type : r.text ? 'text/plain;charset=utf-8' : 'application/octet-stream';
    const url = URL.createObjectURL(new Blob([b64bytes(r.data)], { type: as }));
    if (!window.open(url, '_blank')) toast('The browser blocked the new tab.', 'error');
    setTimeout(() => URL.revokeObjectURL(url), 60000);
  }

  // downloadFile saves the file shown. On iOS through the share sheet
  // (Save to Files, or an app that opens it): a download the page starts
  // never finishes in the app on the home screen.
  function downloadFile() {
    const r = files.shown;
    if (!r || r.error) return;
    const name = baseName(r.path);
    if (r.big) {
      // Too big for the share sheet: on iOS Safari downloads it.
      if (r.saveURL && IOS) openOut(new URL(r.saveURL, location.href).href);
      else if (r.saveURL) saveLink(r.saveURL, name);
      return;
    }
    const bytes = b64bytes(r.data);
    if (IOS && navigator.canShare) {
      const file = new File([bytes], name, { type: (r.type || '').split(';')[0].trim() || 'application/octet-stream' });
      if (navigator.canShare({ files: [file] })) {
        navigator.share({ files: [file] }).catch((e) => {
          if (e.name !== 'AbortError') toast(`Could not save ${name}: ${e.message}`, 'error');
        });
        return;
      }
    }
    const url = URL.createObjectURL(new Blob([bytes], { type: 'application/octet-stream' }));
    saveLink(url, name);
    setTimeout(() => URL.revokeObjectURL(url), 60000);
  }

  function saveLink(href, name) {
    const a = h('a', { href, download: name, hidden: true });
    document.body.append(a);
    a.click();
    a.remove();
  }

  // ---- the terminal: its screen, polled while the panel's terminal tab
  // or the chat's dialog card shows it

  const SCREEN_POLL_MS = 1500;
  const screen = { timer: 0, text: '', busy: false, login: null, loginSeq: 0 };

  // screenNeeded starts or stops the polling as the screen shows or not.
  function screenNeeded() {
    const needed = chat.open && chatLive() && (!!C.dlgPre || (insp.open && insp.tab === 'terminal' && !$('insp').hidden));
    if (needed && !screen.timer && !screen.busy) refreshScreen();
    if (!needed) stopScreen();
  }

  function stopScreen() {
    clearTimeout(screen.timer);
    screen.timer = 0;
  }

  async function refreshScreen() {
    stopScreen();
    if (!chat.open || !chatLive() || screen.busy) return;
    const seq = chat.seq;
    screen.busy = true;
    let text;
    let login = null;
    try {
      const r = await api('GET', chatAPI('screen'));
      text = (r && r.screen) || '';
      login = (r && r.login) || null;
    } catch (e) {
      text = e.message;
    }
    screen.busy = false;
    if (seq !== chat.seq) return;
    screen.text = text;
    screen.login = login;
    screen.loginSeq = seq;
    paintLogin();
    for (const pre of [C.dlgPre, insp.panes && insp.tab === 'terminal' ? insp.panes.terminal.pre : null]) {
      if (!pre || !pre.isConnected) continue;
      // Dialogs and the prompt are at the bottom: stay there, unless
      // scrolled up to read.
      const atBottom = !pre.textContent || pre.scrollHeight - pre.scrollTop - pre.clientHeight < 24;
      pre.textContent = text;
      if (atBottom) pre.scrollTop = pre.scrollHeight;
    }
    const needed = chatLive() && (!!C.dlgPre || (insp.open && insp.tab === 'terminal' && !$('insp').hidden));
    if (needed) screen.timer = setTimeout(refreshScreen, SCREEN_POLL_MS);
  }

  // ----------------------------------------------------------- new session
  //
  // Start a session: a folder on a machine, the agent CLI with its model
  // and effort, and a prompt, with images and videos. The machine, folder,
  // checkout and options sit above the prompt, the agent's pickers under
  // it. Other machines are reached through /api/hosts/.
  //
  // A folder starts in the most specific root around it, however it was
  // found (a recent session, a root, inside another root), so it always
  // gets the same agents and trust.

  const launch = {
    host: '', // server id; '' = this daemon
    loaded: null, // the host whose adapters and roots were loaded (null: none yet)
    adapters: null, // [{id, name, available, images, models, efforts}] of the machine
    roots: null, // roots of another machine (this one's are S.roots)
    workDir: '', // work folder of another machine (this one's is S.workDir)
    path: '', // chosen folder, absolute; '' = none yet
    want: null, // {path} or {root, sub} asked for before the machine's roots are known
    home: '', // the machine's home folder, as its listings say
    look: '', // folder the picker looks into; '' = recent folders and roots
    q: '', // the folder search
    dirs: new Map(), // path -> {path, entries, truncated, error}, entries null while listed
    adapter: '',
    adapterRoot: '', // host/root whose provider was restored
    gen: 0, // bumped for another machine: stale replies are dropped
    busy: false, // a start is in flight
    making: false, // a new folder is being made
    repos: null, // the machine's GitHub repositories: {loading, list, login, error}
    repoSearch: null, // a GitHub search: {q, loading, list, error}
    cloning: false, // a repository is being cloned
    error: '',
    asking: null, // {id, what}: the last start asked for, until its answer came
    again: false, // its answer got lost: it is being asked for again
    then: '', // what to show once started, if a shortcut says so
    iso: '', // checkout: '' auto, worktree, pinned (kept, see LAUNCH_OPTS)
    sandbox: '', // '' the server's default, docker, none (kept)
    thenPref: 'chat', // chat, screen, stay (kept)
    name: '',
    branch: '',
    images: [], // {data, url, name} to send with the prompt; no data yet while read
    videos: [], // uploaded to the machine for the prompt
    secrets: [], // {name, value} to share with the agent at start (see secretDialog)
  };

  const launchAPI = (path) => (launch.host ? `/api/hosts/${encodeURIComponent(launch.host)}/${path}` : '/api/' + path);
  const launchRoots = () => (launch.host ? launch.roots || [] : S.roots);
  // launchWork is where a new folder goes by default: the machine's work
  // folder, from its home as ~ (older daemons have none: ~).
  const launchWork = () => {
    const w = launch.host ? launch.workDir : S.workDir;
    return w ? tilde(w) : '~';
  };
  const inRoot = (r, sub) => (sub ? joinPath(r.path, sub) : r.path);
  const within = (path, dir) => path === dir || path.startsWith(joinPath(dir, ''));
  const parentOf = (p) => (p.lastIndexOf('/') > 0 ? p.slice(0, p.lastIndexOf('/')) : p.length > 1 ? '/' : '');

  // placeOf is where a session in path starts: {root, sub} of the most
  // specific root around it, or null outside every root.
  function placeOf(path) {
    let best = null;
    for (const r of launchRoots()) {
      if (path && within(path, r.path) && (!best || r.path.length > best.path.length)) best = r;
    }
    return best && { root: best, sub: path === best.path ? '' : path.slice(joinPath(best.path, '').length) };
  }

  const launchPlace = () => placeOf(launch.path);
  const launchRoot = () => (launchPlace() || {}).root;

  // tilde writes path from the machine's home as ~, for a path typed on.
  const tilde = (p) => (launch.home && within(p, launch.home) ? '~' + p.slice(launch.home.replace(/\/$/, '').length) : p);

  // launchFor sets up a new session in folder of machine host.
  function launchFor(host, folder) {
    if (launch.host !== host) {
      dropLaunchVideos('the videos went to the other machine: attach them again');
      launch.host = host;
      launch.loaded = null;
    }
    launch.want = folder ? { path: folder } : null;
    launch.path = folder && placeOf(folder) ? folder : launch.path;
    launch.look = '';
    launch.q = '';
  }

  // Checkout, sandbox and what to show once started, kept for the next
  // session.
  const LAUNCH_OPTS = 'fleet.launch.options';
  (() => {
    const o = load(LAUNCH_OPTS, {});
    if (['', 'worktree', 'pinned'].includes(o.iso)) launch.iso = o.iso;
    if (['', 'docker', 'none'].includes(o.sandbox)) launch.sandbox = o.sandbox;
    if (['chat', 'screen', 'stay'].includes(o.then)) launch.thenPref = o.then;
  })();
  const saveLaunchOptions = () => save(LAUNCH_OPTS, { iso: launch.iso, sandbox: launch.sandbox, then: launch.thenPref });

  // closeLaunch resets the composer after a start.
  function closeLaunch() {
    launch.images = [];
    launch.videos = dropVideos(launch.videos);
    launch.secrets = [];
    launch.name = '';
    launch.branch = '';
    if (N.ta) N.ta.value = '';
    save('fleet.launch.prompt', null);
  }

  function dropLaunchVideos(why) {
    if (!launch.videos.length) return;
    toast(why, 'warn');
    launch.videos = dropVideos(launch.videos);
  }

  // loadLaunchHost loads the adapters and roots of the chosen machine.
  async function loadLaunchHost() {
    const host = launch.host;
    const gen = ++launch.gen;
    launch.loaded = host;
    launch.adapters = null;
    launch.adapterRoot = '';
    launch.roots = null;
    launch.workDir = '';
    launch.home = '';
    launch.dirs = new Map();
    launch.look = '';
    launch.repos = null;
    launch.repoSearch = null;
    launch.error = '';
    renderLaunch();
    let err = '';
    const fail = (e) => {
      err = err || e.message;
      if (host && e.notJoined) setHostState(host, 'not_joined');
      return null;
    };
    const [ads, roots] = await Promise.all([
      api('GET', launchAPI('adapters')).then((r) => (r && r.adapters) || []).catch(fail),
      host ? api('GET', launchAPI('roots')).catch(fail) : null,
    ]);
    if (gen !== launch.gen) return;
    if (host && ads) setHostState(host, 'joined');
    launch.adapters = ads || [];
    launch.roots = host && roots ? roots.roots || [] : null;
    launch.workDir = (roots && roots.workDir) || '';
    launch.error = err;
    launchRootsChanged();
  }

  // launchRootsChanged lists the roots for the search, and chooses the
  // last folder a session started in if the chosen one is outside them.
  function launchRootsChanged() {
    if (launch.want && (!launch.host || launch.roots)) {
      const w = launch.want;
      if (w.path && placeOf(w.path)) launch.path = w.path;
      else if (w.root) {
        const r = launchRoots().find((x) => x.name === w.root);
        if (r) launch.path = inRoot(r, w.sub);
      }
      launch.want = null;
    }
    if (!launch.want && !launchPlace()) launch.path = launchRecent(1)[0] || '';
    if (launch.look && !placeOf(launch.look)) launch.look = '';
    listRoots();
    renderLaunch();
  }

  // listRoots lists every root for the search, two at a time: a browser
  // opens six connections to the daemon at most, and with dozens of roots
  // all else on the page would wait for them.
  const LIST_AT_ONCE = 2;
  let listing = null; // the listRoots under way: {gen, todo}

  function listRoots() {
    const todo = launchRoots().map((r) => r.path);
    if (listing && listing.gen === launch.gen) {
      listing.todo = todo;
      return;
    }
    const run = listing = { gen: launch.gen, todo };
    const work = async () => {
      while (run.todo.length && run.gen === launch.gen) await listDir(run.todo.shift());
    };
    Promise.all(Array.from({ length: LIST_AT_ONCE }, work)).then(() => {
      if (listing === run) listing = null;
    });
  }

  // listDir lists the subfolders of a folder into launch.dirs, once per
  // machine: the search looks through every listing.
  async function listDir(path) {
    if (!path || launch.dirs.has(path)) return;
    const gen = launch.gen;
    const d = { path, entries: null, truncated: false, error: '' };
    launch.dirs.set(path, d);
    try {
      const dir = await background(launch.host, launchAPI('fs?' + new URLSearchParams({ path })));
      d.entries = dir.entries || [];
      d.truncated = !!dir.truncated;
      if (dir.home && gen === launch.gen) launch.home = dir.home;
    } catch (e) {
      d.entries = [];
      d.error = e.message;
    }
    if (gen === launch.gen) renderLaunch();
  }

  // launchRecent is the folders sessions started in on the chosen machine,
  // newest first: the daemon keeps its last 200 sessions, so every browser
  // and phone sees the same ones.
  const LAUNCH_RECENT = 5;

  function launchRecent(max) {
    const agents = agentsOf(launch.host);
    const out = [];
    for (const a of [...agents.values()].sort((x, y) => y.createdAtMs - x.createdAtMs)) {
      if (a.isolation === 'clone' || !a.path || out.includes(a.path) || !placeOf(a.path)) continue; // a clone runs outside the root
      out.push(a.path);
      if (out.length === max) break;
    }
    return out;
  }

  function selectLaunchHost(id) {
    if (launch.host === id) return;
    dropLaunchVideos('the videos went to the other machine: attach them again');
    launch.host = id;
    launch.path = '';
    launch.want = null;
    launch.q = '';
    loadLaunchHost();
  }

  // Model and effort picks, per agent CLI, kept for the next session.
  const LAUNCH_PICKS = 'fleet.launch.models';
  const launchPicks = () => load(LAUNCH_PICKS, {}) || {};

  // launchPick returns the model and effort chosen for the chosen agent
  // CLI, as far as it still offers them: {ad, model, effort, efforts}.
  function launchPick() {
    const ad = (launch.adapters || []).find((a) => a.id === launch.adapter);
    // Daemons older than model choices send none.
    if (!ad || (!(ad.models || []).length && !(ad.efforts || []).length)) return null;
    const pick = launchPicks()[ad.id] || {};
    const model = (ad.models || []).find((m) => m.id === pick.model);
    const efforts = model ? (ad.efforts || []).filter((e) => model.efforts.includes(e.id)) : ad.efforts || [];
    const effort = efforts.find((e) => e.id === pick.effort);
    return { ad, model, effort, efforts };
  }

  function saveLaunchPick(model, effort) {
    const picks = launchPicks();
    picks[launch.adapter] = { model, effort };
    save(LAUNCH_PICKS, picks);
    renderLaunch();
  }

  // launchImages reports whether the chosen agent CLI takes images with its
  // first prompt (daemons older than that say nothing).
  function launchImages() {
    const ad = (launch.adapters || []).find((a) => a.id === launch.adapter);
    return !!(ad && ad.images);
  }

  // launchImagesProblem says why the images or videos cannot go with the
  // session.
  function launchImagesProblem() {
    const vp = imagesProblem(launch.images) || videosProblem(launch.videos);
    if (vp) return vp;
    if (!launch.images.length) return '';
    if (!launchImages()) return `${launch.adapter || 'This agent'} takes no images at start: remove them, or choose another agent.`;
    if (!N.ta || (!N.ta.value.trim() && !launch.videos.length)) return 'Images go with a prompt: write one.';
    return '';
  }

  async function addLaunchFiles(files) {
    if (launch.busy) return;
    const gen = launch.gen;
    const alive = () => gen === launch.gen && U.view !== 'chat';
    // An agent that takes no images at start gets them as files.
    const upload = (fs, all = !launchImages()) => addVideos(fs, launch.videos, launchAPI('uploads'), launch.host ? hostName(launch.host) : '', () => {
      if (alive()) renderLaunch();
    }, all);
    upload(files);
    if (launchImages()) await readImages(files, launch.images, alive, renderLaunch, (fs) => upload(fs, true));
  }

  // Last successfully used provider, per machine and root folder. Session
  // history supplies it on other browsers; local storage survives pruning.
  const LAUNCH_PROVIDERS = 'fleet.launch.providers';
  let launchProviders = {};
  try {
    const saved = JSON.parse(localStorage.getItem(LAUNCH_PROVIDERS));
    if (saved && typeof saved === 'object' && !Array.isArray(saved)) launchProviders = saved;
  } catch {
    // Storage can be disabled; keep the choices for this page instead.
  }

  const providerRootKey = (host, root) => JSON.stringify([host || (S.server && S.server.id) || '', root.path]);

  function lastRootProvider(host, root) {
    const saved = launchProviders[providerRootKey(host, root)];
    const agents = host ? (S.remote.get(host) || { agents: new Map() }).agents : S.agents;
    let latest = saved && typeof saved.adapter === 'string'
      ? { adapter: saved.adapter, usedAtMs: Number(saved.usedAtMs) || 0 } : null;
    for (const a of agents.values()) {
      if (a.root !== root.name || !a.adapter) continue;
      if (!latest || a.createdAtMs > latest.usedAtMs) latest = { adapter: a.adapter, usedAtMs: a.createdAtMs || 0 };
    }
    return latest ? latest.adapter : '';
  }

  function rememberRootProvider(host, root, adapter) {
    launchProviders[providerRootKey(host, root)] = { adapter, usedAtMs: Date.now() };
    try {
      localStorage.setItem(LAUNCH_PROVIDERS, JSON.stringify(launchProviders));
    } catch {
      // The in-memory choice still lasts for this page.
    }
  }

  // Restore when the root changes, then keep explicit choices while folder
  // listings render. Unavailable or disallowed providers fall back to
  // Claude Code, Codex or the first installed CLI.
  function pickAdapter(list) {
    if (!launch.adapters) return;
    const root = launchRoot();
    const key = root ? providerRootKey(launch.host, root) : '';
    if (key !== launch.adapterRoot) {
      launch.adapterRoot = key;
      launch.adapter = root ? lastRootProvider(launch.host, root) : '';
    }
    const ok = (id) => list.some((a) => a.id === id && a.available);
    if (ok(launch.adapter)) return;
    launch.adapter = ['claude', 'codex', 'gemini', 'agy', 'fx'].find(ok) || (list.find((a) => a.available) || {}).id || '';
  }

  function renderLaunch() {
    if (!N.root || !N.root.isConnected) return;
    const root = launchRoot();
    const notJoined = launch.host && hostState(launch.host) === 'not_joined';
    const allowed = (launch.adapters || []).filter((a) => !root || !root.adapters.length || root.adapters.includes(a.id));
    pickAdapter(allowed);
    paintContext(root);
    // agent, model, effort
    const ad = (launch.adapters || []).find((a) => a.id === launch.adapter);
    fill(N.agentBtn, launch.adapter ? logo(launch.adapter) : icon('bot'), h('span', 'lbl', ad ? ad.name || ad.id : !launch.adapters ? 'Loading…' : 'No agent'), icon('chevron-down', 'chev'));
    N.agentBtn.setAttribute('aria-label', 'Agent: ' + (ad ? ad.name || ad.id : 'none'));
    N.agentBtn.disabled = !launch.adapters;
    const p = launchPick();
    N.modelBtn.hidden = !p || !(p.ad.models || []).length;
    N.effortBtn.hidden = !p || !p.efforts.length;
    if (p) {
      fill(N.modelBtn, h('span', 'lbl', p.model ? p.model.label : 'Default model'), icon('chevron-down', 'chev'));
      N.modelBtn.setAttribute('aria-label', 'Model: ' + (p.model ? p.model.label : 'the CLI’s default'));
      N.modelBtn.title = N.modelBtn.getAttribute('aria-label');
      fill(N.effortBtn, effortBars(p.effort ? effortLevel(p.effort.id, p.ad.efforts) : 0), h('span', 'lbl', p.effort ? p.effort.label : 'Default effort'), icon('chevron-down', 'chev'));
      N.effortBtn.setAttribute('aria-label', 'Effort: ' + (p.effort ? p.effort.label : 'the CLI’s default'));
      N.effortBtn.title = N.effortBtn.getAttribute('aria-label'); // its name, when .tight shows only its bars
    }
    // A shell takes no prompt and no images: its terminal takes the typing.
    const shell = launch.adapter === 'shell';
    N.ta.disabled = shell;
    N.ta.placeholder = shell ? 'A shell takes no prompt: type into its terminal once it starts'
      : keyboard() ? `What should the agent do? · ${MOD}+Enter starts` : 'What should the agent do?';
    N.attach.disabled = launch.busy || shell;
    N.attach.title = launchImages() || !launch.adapter ? 'Attach images or files (or paste, or drop them)' : `Attach files (${launch.adapter} takes no images at start: they go as files)`;
    N.secret.disabled = launch.busy;
    N.more.disabled = N.attach.disabled && N.secret.disabled;
    syncMic(N.mic);
    N.secret.title = shell ? 'Share a secret, such as an API key: a file the shell finds in $FLEET_SECRETS'
      : `Share a secret, such as an API key: ${AGENT_NAMES[launch.adapter] || 'the agent'} gets it as a file, the chat only its name`;
    renderThumbs(N.thumbs, launch.images, launch.videos, launch.secrets);
    // what is in the way, or the keys
    const problem = launchImagesProblem();
    let say = '';
    let warn = true;
    if (notJoined) say = `${hostName(launch.host)} does not have this fleet’s key yet: see Devices to add it.`;
    else if (launch.error) say = launch.error;
    else if (launch.again) say = 'No answer yet, asking again…';
    else if (problem) say = problem;
    else if (launch.adapters && !launchRoots().length) say = `No folders on ${hostName(launch.host)} yet: make one from the folder button.`;
    else if (launch.adapters && !allowed.some((a) => a.available)) say = allowed.length ? 'No agent CLI here is installed.' : 'No agent CLI is allowed in this folder.';
    else {
      warn = false;
      say = keyboard() ? `${MOD}+Enter starts · ${MOD}+Shift+Enter starts and shows the terminal · ${MOD}+K folder · ${MAC ? '⌥' : 'Alt+'}1–9 agent` : '';
    }
    N.status.className = 'newv-hint' + (warn ? ' warn' : '');
    fill(N.status, say ? h('span', null, say) : null,
      !warn ? h('span', null, shell ? 'Start opens the shell’s terminal.' : 'Without a prompt the agent starts and waits for your first message.') : null);
    N.start.disabled = !root || !launch.adapter || launch.busy || notJoined || !!problem;
    const startLbl = launch.busy ? 'Starting…' : shell ? 'Open the shell' : 'Start the session';
    N.start.setAttribute('aria-label', startLbl);
    N.start.title = keyboard() ? `${startLbl} (${MOD}+Enter)` : startLbl;
    fill(N.start, launch.busy ? h('span', { class: 'spin', 'aria-hidden': 'true' }) : icon('arrow-up'));
    // recent folders
    const recent = launchRecent(LAUNCH_RECENT);
    fill(N.recent, recent.length ? [h('span', 'recent-l', 'Recent'), recent.map((p2) => h('button', {
      type: 'button', class: 'recent-chip', 'aria-pressed': String(p2 === launch.path), title: shortPath(p2),
      onclick: () => {
        launch.path = p2;
        renderLaunch();
        if (keyboard()) N.ta.focus();
      },
    }, icon('folder'), (launchRoots().find((r) => r.path === p2) || {}).name || baseName(p2)))] : null);
    if (MENU && MENU.repaint && MENU.o.label === 'Folder') MENU.repaint();
  }

  // paintContext draws the chips above the prompt: machine, folder,
  // checkout, options.
  function paintContext(root) {
    const items = [];
    const hosts = pickerHosts();
    if (hosts.length > 1 || launch.host) {
      const st = hostState(launch.host);
      items.push(h('button', { type: 'button', class: 'ctx-chip', 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-label': 'Machine: ' + hostName(launch.host), onclick: (ev) => launchMachineMenu(ev.currentTarget) },
        h('span', MACHINE_STATE[st][0]), hostName(launch.host), icon('chevron-down', 'chev')));
    }
    const row = launch.path ? folderRow(launch.path) : null;
    items.push(h('button', {
      type: 'button', id: 'ns-folder', class: 'ctx-chip' + (launch.path ? '' : ' empty'), 'aria-haspopup': 'dialog', 'aria-expanded': 'false',
      'aria-label': 'Folder: ' + (launch.path ? shortPath(launch.path) : 'none'), title: root ? `${launch.path} · root ${root.name}` : `Choose the folder to start in (${MOD}+K)`,
      onclick: (ev) => folderPicker(ev.currentTarget),
    }, icon('folder'), h('span', 'path', launch.path ? shortPath(launch.path) : !launch.adapters ? 'Loading…' : 'Choose a folder'),
    row && row.git ? h('span', 'tag', 'git') : null, icon('chevron-down', 'chev')));
    const iso = { '': 'Auto checkout', worktree: 'Own worktree', pinned: 'In the folder' }[launch.iso];
    items.push(h('button', { type: 'button', class: 'ctx-chip', 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-label': 'Checkout: ' + iso, onclick: (ev) => isoMenu(ev.currentTarget) }, icon('branch'), iso, icon('chevron-down', 'chev')));
    const set = [];
    if (launch.sandbox === 'docker') set.push('Docker');
    if (launch.sandbox === 'none') set.push('No sandbox');
    if (launch.thenPref === 'screen') set.push('then terminal');
    if (launch.thenPref === 'stay') set.push('then stay');
    if (launch.name) set.push(launch.name);
    if (launch.branch) set.push('⎇ ' + launch.branch);
    items.push(h('button', { type: 'button', class: 'ctx-chip' + (set.length ? ' set' : ''), 'aria-haspopup': 'dialog', 'aria-expanded': 'false', 'aria-label': 'Options' + (set.length ? ': ' + set.join(', ') : ''), onclick: (ev) => optionsPop(ev.currentTarget) },
      icon('sliders'), set.length ? set.join(' · ') : 'Options'));
    fill(N.ctx, items);
  }

  // folderRow describes the row of path: its name (a root's own name, or
  // the folder's), where it is, and whether it is a git repo (if not given,
  // as its parent's listing says).
  function folderRow(path, git) {
    const root = launchRoots().find((r) => r.path === path);
    const name = root ? root.name : baseName(path) || '/';
    if (git == null) {
      const d = launch.dirs.get(parentOf(path));
      git = d && d.entries && (d.entries.find((e) => e.name === baseName(path)) || {}).git;
    }
    return { path, name, git: !!git, where: shortPath(path) };
  }

  const LAUNCH_FOUND_MAX = 50;

  // launchRows is what the folder list shows, as plain data.
  function launchRows(notJoined) {
    const note = (text) => ({ note: text });
    if (notJoined) return [note('Not in this fleet yet')];
    if (!launch.adapters) return [note('Loading…')];
    const roots = launchRoots();
    const q = launch.q.trim().toLowerCase();
    if (!roots.length && !q) return [note('No folders on this machine yet: make one, or clone one from GitHub, below.')];
    if (q) return searchRows(q);
    const l = launch.look;
    if (l) {
      const d = launch.dirs.get(l);
      const rows = [{ ...folderRow(l), where: 'this folder', here: true }];
      if (!d || !d.entries) rows.push(note('Loading…'));
      else if (d.error) rows.push(note(d.error));
      else {
        for (const e of d.entries) rows.push({ ...folderRow(joinPath(l, e.name), e.git), where: '' });
        if (!d.entries.length) rows.push(note('No folders inside'));
        if (d.truncated) rows.push(note(`Only the first ${d.entries.length} folders are listed: search to find others`));
      }
      return rows;
    }
    // A folder is listed once: recent, else as a root.
    const recent = launchRecent(LAUNCH_RECENT);
    const rows = [];
    if (recent.length) rows.push({ head: 'Recent' }, ...recent.map((p) => folderRow(p)));
    const others = roots.filter((r) => !recent.includes(r.path)).map((r) => folderRow(r.path));
    others.sort((a, b) => a.name.localeCompare(b.name));
    if (others.length) rows.push({ head: `Folders on ${hostName(launch.host)}` }, ...others);
    return rows;
  }

  // searchRows finds folders whose name or path has every word of q:
  // folders of past sessions, roots, the folders in them and in every
  // folder looked into. A name that is nowhere can be made.
  function searchRows(q) {
    const words = q.split(/\s+/);
    const last = words[words.length - 1];
    const found = new Map();
    const named = new Map(launchRoots().map((r) => [r.path, r.name]));
    const addRow = (path, git, rank) => {
      if (found.has(path)) return;
      // The words first: most folders have them not, and the rest costs more.
      const name = (named.get(path) || baseName(path) || '/').toLowerCase();
      const text = name + ' ' + shortPath(path).toLowerCase();
      if (!words.every((w) => text.includes(w)) || !placeOf(path)) return;
      const row = folderRow(path, git);
      const score = name === last ? 0 : name.startsWith(last) ? 1 : name.includes(last) ? 2 : 3;
      found.set(path, { row, score, rank, depth: path.split('/').length });
    };
    const recent = launchRecent();
    recent.forEach((p, i) => addRow(p, null, i));
    for (const r of launchRoots()) addRow(r.path, null, recent.length);
    let listing = false;
    for (const d of launch.dirs.values()) {
      if (!d.entries) listing = true;
      else for (const e of d.entries) addRow(joinPath(d.path, e.name), e.git, recent.length);
    }
    const hits = [...found.values()].sort((a, b) => a.score - b.score || a.rank - b.rank || a.depth - b.depth || a.row.name.localeCompare(b.row.name));
    const rows = hits.slice(0, LAUNCH_FOUND_MAX).map((x) => x.row);
    if (hits.length > LAUNCH_FOUND_MAX) rows.push({ note: `${hits.length - LAUNCH_FOUND_MAX} more: type more to narrow them down` });
    if (listing) rows.push({ note: 'Still listing folders…' });
    else if (!hits.length) rows.push({ note: `No folder matches “${q}”: look inside one (›) to search its folders too` });
    const typed = launch.q.trim();
    // A GitHub link pasted in: clone it.
    const repo = /github\.com/i.test(typed) && ghRepoName(typed);
    if (repo) rows.unshift({ clone: repo });
    else if (words.length === 1 && !hits.some((x) => x.score === 0)) rows.push({ make: /^[~/]/.test(typed) ? typed : joinPath(launchWork(), typed) });
    return rows;
  }

  // ghRepoName is "owner/name" of a GitHub repository typed as such or as
  // a link to it (a page in it, an ssh address); '' for anything else.
  function ghRepoName(s) {
    s = s.trim();
    const m = s.match(/^(?:(?:https?|ssh):\/\/(?:[^@/\s]+@)?)?github\.com\/([^/\s]+)\/([^/\s?#]+)/i)
      || s.match(/^[\w.-]+@github\.com:([^/\s]+)\/([^/\s]+)$/i)
      || s.match(/^([^/\s]+)\/([^/\s]+)$/);
    if (!m) return '';
    const owner = m[1];
    const name = m[2].replace(/\.git$/i, '');
    if (!/^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$/.test(owner) || !/^[\w.-]+$/.test(name) || name === '.' || name === '..') return '';
    return owner + '/' + name;
  }

  // repoRows is what the GitHub list shows for the search q, as plain
  // data: the account's repositories that match, then a GitHub search.
  function repoRows(q) {
    const r = launch.repos;
    if (!r || r.loading) return [{ note: 'Asking GitHub…' }];
    if (r.error) return [{ note: r.error, err: true }];
    const words = q.toLowerCase().split(/\s+/).filter(Boolean);
    const typed = ghRepoName(q);
    const known = (name) => r.list.some((x) => x.fullName.toLowerCase() === name.toLowerCase());
    const mine = words.length ? r.list.filter((x) => {
      const text = (x.fullName + ' ' + (x.description || '')).toLowerCase();
      return words.every((w) => text.includes(w));
    }) : r.list;
    const rows = [];
    if (typed && !known(typed)) rows.push({ clone: typed });
    if (mine.length) rows.push({ head: r.login ? `Repositories of ${r.login}` : 'Your repositories' });
    rows.push(...mine.slice(0, LAUNCH_FOUND_MAX).map((x) => ({ repo: x })));
    if (mine.length > LAUNCH_FOUND_MAX) rows.push({ note: `${mine.length - LAUNCH_FOUND_MAX} more: type more to narrow them down` });
    if (!words.length) {
      if (!r.list.length) rows.push({ note: 'No repositories yet: search GitHub above, or paste owner/name' });
      return rows;
    }
    if (!mine.length && !typed) rows.push({ note: `None of your repositories match “${q.trim()}”` });
    const sr = launch.repoSearch;
    if (typed && /github\.com/i.test(q)) return rows; // a link: nothing to search for
    if (!sr || sr.q !== q.trim()) rows.push({ search: q.trim() });
    else if (sr.loading) rows.push({ note: 'Searching GitHub…' });
    else if (sr.error) rows.push({ note: sr.error, err: true });
    else {
      const more = sr.list.filter((x) => !mine.some((y) => y.fullName === x.fullName));
      rows.push({ head: 'On GitHub' }, ...more.map((x) => ({ repo: x })));
      if (!more.length) rows.push({ note: sr.list.length ? 'Nothing else on GitHub' : 'GitHub found nothing' });
    }
    return rows;
  }

  // reposError says why the machine cannot list repositories.
  const reposError = (e, host) => (e.status === 405 || (e.status === 404 && /^request failed/.test(e.message))
    ? `${hostName(host)} runs an older fleet: update it to clone from GitHub here.` : e.message);

  // loadRepos lists the chosen machine's GitHub repositories, once.
  async function loadRepos(paint, again) {
    if (launch.repos && !again && !launch.repos.error) return;
    const host = launch.host;
    const gen = launch.gen;
    launch.repos = { loading: true, list: [], login: '', error: '' };
    paint();
    let r = { loading: false, list: [], login: '', error: '' };
    try {
      const res = await api('GET', launchAPI('repos'));
      r = { loading: false, list: res.repos || [], login: res.login || '', error: '' };
    } catch (e) {
      r.error = reposError(e, host);
    }
    if (gen !== launch.gen) return;
    launch.repos = r;
    paint();
  }

  // searchRepos searches GitHub for q on the chosen machine.
  async function searchRepos(q, paint) {
    const host = launch.host;
    const gen = launch.gen;
    const sr = { q, loading: true, list: [], error: '' };
    launch.repoSearch = sr;
    paint();
    try {
      sr.list = (await api('GET', launchAPI('repos?' + new URLSearchParams({ q })))).repos || [];
    } catch (e) {
      sr.error = reposError(e, host);
    }
    sr.loading = false;
    if (gen === launch.gen && launch.repoSearch === sr) paint();
  }

  // The folder picker: recent folders and roots, the search, or the folders
  // in one folder. A click on a row chooses it, › looks inside; New folder
  // makes one, as a root.
  function folderPicker(anchor, o = {}) {
    let making = null; // the new folder's path while its form shows
    let note = null; // {text, err} under the form
    let gh = !!o.gh; // GitHub repositories show instead of folders
    let ghQ = ''; // their search
    let cloning = null; // {repo, path, trust} while its form shows
    openMenu(anchor, (el, close, menu) => {
      const input = h('input', { type: 'search', placeholder: keyboard() ? 'Search folders · ↓ to move · → to look inside' : 'Search folders', 'aria-label': 'Search folders', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', value: launch.q });
      const crumbs = h('nav', { class: 'crumbs', 'aria-label': 'Folder you look into' });
      const list = h('div', { role: 'listbox', 'aria-label': 'Folders' });
      const foot = h('div', 'folders-foot');
      const choose = (path) => {
        launch.path = path;
        launch.q = '';
        launch.look = '';
        close(false);
        renderLaunch();
        if (keyboard()) N.ta.focus();
      };
      const lookInto = (path) => {
        launch.look = path;
        launch.q = '';
        input.value = '';
        if (path) listDir(path);
        paint();
        if (keyboard()) input.focus();
      };
      // toGitHub switches to the GitHub repositories (on) or back.
      const toGitHub = (on, repo) => {
        gh = on;
        making = null;
        cloning = null;
        note = null;
        ghQ = '';
        input.value = on ? '' : launch.q;
        input.placeholder = on ? 'Search repositories, or paste owner/name or a link' : keyboard() ? 'Search folders · ↓ to move · → to look inside' : 'Search folders';
        input.setAttribute('aria-label', on ? 'Search GitHub repositories' : 'Search folders');
        list.setAttribute('aria-label', on ? 'GitHub repositories' : 'Folders');
        if (on) {
          loadRepos(paint);
          if (repo) openClone(repo);
        }
        paint();
        if (keyboard() && !repo) input.focus();
      };
      // openClone shows the clone form for repo ({fullName, canPush}),
      // or chooses the root of a clone the machine has.
      const openClone = (repo) => {
        making = null;
        note = null;
        const root = repo.localPath && launchRoots().find((r) => r.path === repo.localPath);
        if (root) return choose(root.path);
        cloning = {
          repo: repo.fullName, trust: !!repo.canPush, existing: !!repo.localPath,
          path: repo.localPath ? tilde(repo.localPath) : joinPath(launchWork(), repo.fullName.split('/')[1]),
        };
        paint();
      };
      const startClone = async (c) => {
        note = { text: c.existing ? 'Adding it…' : `Cloning ${c.repo}… a big repository can take a minute.` };
        cloning = c;
        paint();
        const root = await cloneRepo(c.repo, c.path, c.trust, (text) => {
          note = { text, err: true };
        });
        if (root) choose(root.path);
        else if (MENU === menu) paint();
      };
      const paint = () => {
        const notJoined = launch.host && hostState(launch.host) === 'not_joined';
        const focusedKey = list.contains(document.activeElement) ? document.activeElement.dataset.key : '';
        if (gh) return paintGitHub(notJoined, focusedKey);
        foot.hidden = false;
        crumbs.hidden = !launch.look || !!launch.q.trim();
        if (!crumbs.hidden) {
          const chain = [];
          for (let p = launch.look; p && placeOf(p); p = parentOf(p)) {
            chain.unshift(p);
            if (p === '/') break;
          }
          fill(crumbs, h('button', { type: 'button', onclick: () => lookInto('') }, 'All'),
            chain.map((p, i) => [' / ', p === launch.look ? h('span', { 'aria-current': 'location' }, i ? baseName(p) : shortPath(p)) : h('button', { type: 'button', onclick: () => lookInto(p) }, i ? baseName(p) : shortPath(p))]));
        }
        fill(list, launchRows(notJoined).map((row) => {
          if (row.head) return h('div', 'menu-l', row.head);
          if (row.note) return h('p', 'menu-note', row.note);
          if (row.make) {
            return mi({ icon: 'folder-plus', cls: 'make', label: `New folder ${row.make}`, sub: 'becomes a root, ready to start in', onSelect: () => {
              making = row.make;
              note = null;
              paint();
            } });
          }
          if (row.clone) return cloneItem(row.clone, () => toGitHub(true, { fullName: row.clone }));
          const chosen = row.path === launch.path;
          const b = h('button', { type: 'button', class: 'mi', role: 'option', 'aria-selected': String(chosen), 'data-key': row.path, title: shortPath(row.path), onclick: () => choose(row.path) },
            icon('folder'), h('span', 'grow', h('span', null, row.name), h('span', 'path', row.where)), row.git ? h('span', 'tag', 'git') : null, chosen ? icon('check', 'check') : null);
          return h('div', 'frow', b, row.here ? null : iconBtn('chevron-right', 'Look inside ' + row.name, () => lookInto(row.path), { cls: 'look', attrs: { tabindex: '-1' } }));
        }));
        if (focusedKey) [...list.querySelectorAll('[data-key]')].find((x) => x.dataset.key === focusedKey)?.focus();
        if (making != null) {
          const p = h('input', { class: 'input mono', value: making, placeholder: joinPath(launchWork(), 'new-project'), 'aria-label': 'New folder', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false' });
          const trust = h('input', { type: 'checkbox', checked: true });
          const create = async () => {
            const path = p.value.trim();
            if (launch.making || !path || /^~?\/*$/.test(path)) return p.focus();
            note = { text: 'Creating…' };
            making = path;
            paint();
            const root = await createFolder(path, trust.checked, (text) => {
              note = { text, err: true };
            });
            if (root) choose(root.path);
            else if (MENU === menu) paint();
          };
          p.addEventListener('keydown', (ev) => {
            if (ev.key === 'Enter') {
              ev.preventDefault();
              create();
            } else if (ev.key === 'Escape') {
              ev.preventDefault();
              ev.stopPropagation();
              making = null;
              paint();
            }
          });
          fill(foot, h('div', 'newfolder',
            h('div', 'row2', p, h('button', { type: 'button', class: 'btn primary sm', disabled: launch.making, onclick: create }, launch.making ? 'Creating…' : 'Create'),
              iconBtn('x', 'Cancel the new folder', () => { making = null; paint(); })),
            h('label', 'check-row', trust, h('span', null, h('strong', null, 'Trust it: '), 'agents skip the “Do you trust this folder?” prompt. Safe for a new, empty folder.')),
            note ? h('p', 'menu-note' + (note.err ? ' err' : ''), note.text) : h('p', 'menu-note', `Made on ${hostName(launch.host)}, added as a root, and chosen to start in.`)));
          if (!launch.making) setTimeout(() => p.focus());
        } else {
          fill(foot, mi({ icon: 'folder-plus', label: 'New folder', sub: 'becomes a root, ready to start in', onSelect: () => {
            making = joinPath(launch.look ? tilde(launch.look) : launchWork(), '');
            note = null;
            paint();
          } }), notJoined ? null : mi({ icon: 'download', label: 'Clone from GitHub', sub: 'one of your repositories, or any on GitHub', onSelect: () => toGitHub(true) }));
        }
      };
      const cloneItem = (name, onSelect) => mi({ icon: 'download', cls: 'make', label: `Clone ${name}`, sub: `from GitHub into ${joinPath(launchWork(), name.split('/')[1])}`, onSelect });
      // paintGitHub paints the GitHub repositories, and the clone form.
      const paintGitHub = (notJoined, focusedKey) => {
        crumbs.hidden = false;
        const r = launch.repos;
        fill(crumbs, h('button', { type: 'button', onclick: () => toGitHub(false) }, 'Folders'), ' / ',
          h('span', { 'aria-current': 'location' }, r && r.login ? `GitHub · ${r.login}` : 'GitHub'));
        const rows = notJoined ? [{ note: 'Not in this fleet yet' }] : repoRows(ghQ);
        fill(list, rows.map((row) => {
          if (row.head) return h('div', 'menu-l', row.head);
          if (row.note) return h('p', 'menu-note' + (row.err ? ' err' : ''), row.note,
            row.err && r && r.error ? [' ', h('button', { type: 'button', class: 'link-btn', onclick: () => loadRepos(paint, true) }, 'Try again')] : null);
          if (row.search) return mi({ icon: 'search', label: `Search GitHub for “${row.search}”`, sub: 'public repositories, and the private ones you can see', onSelect: () => searchRepos(row.search, paint) });
          if (row.clone) return cloneItem(row.clone, () => openClone({ fullName: row.clone }));
          const x = row.repo;
          const tags = [x.fork && 'fork', x.archived && 'archived', x.localPath && 'cloned'].filter(Boolean);
          const chosen = cloning && cloning.repo === x.fullName;
          return h('div', 'frow', h('button', {
            type: 'button', class: 'mi repo', role: 'option', 'aria-selected': String(!!chosen), 'data-key': x.fullName,
            title: x.localPath ? `${x.fullName}: cloned in ${shortPath(x.localPath)}` : x.fullName, onclick: () => openClone(x),
          }, h('span', { class: 'repo-i', title: x.private ? 'Private' : 'Public' }, icon(x.private ? 'lock' : 'branch')),
          h('span', 'grow', h('span', null, x.fullName), x.localPath ? h('span', 'path', shortPath(x.localPath)) : x.description ? h('span', 'path desc', x.description) : null),
          tags.map((t) => h('span', 'tag' + (t === 'cloned' ? ' ok' : ''), t)),
          x.pushedAtMs ? relTime(x.pushedAtMs, 'right') : null));
        }));
        if (focusedKey) [...list.querySelectorAll('[data-key]')].find((x) => x.dataset.key === focusedKey)?.focus();
        if (!cloning) {
          const ready = r && !r.loading && !r.error && !notJoined;
          fill(foot, ready ? h('p', 'menu-note', `Pick one to clone it into ${launchWork()} on ${hostName(launch.host)} with its GitHub CLI.`) : null);
          foot.hidden = !ready;
          return;
        }
        foot.hidden = false;
        const c = cloning;
        const p = h('input', { class: 'input mono', value: c.path, 'aria-label': 'Clone into', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false' });
        const trust = h('input', { type: 'checkbox', checked: c.trust });
        const go = () => {
          const path = p.value.trim();
          if (launch.cloning || !path || /^~?\/*$/.test(path)) return p.focus();
          startClone({ repo: c.repo, path, trust: trust.checked });
        };
        p.addEventListener('input', () => { c.path = p.value; });
        trust.addEventListener('change', () => { c.trust = trust.checked; });
        p.addEventListener('keydown', (ev) => {
          if (ev.key === 'Enter') {
            ev.preventDefault();
            go();
          } else if (ev.key === 'Escape') {
            ev.preventDefault();
            ev.stopPropagation();
            cloning = null;
            note = null;
            paint();
          }
        });
        fill(foot, h('div', 'newfolder',
          h('div', 'menu-l', c.existing ? `${c.repo} is cloned in` : `Clone ${c.repo} into`),
          h('div', 'row2', p, h('button', { type: 'button', class: 'btn primary sm', disabled: launch.cloning, onclick: go }, launch.cloning ? 'Cloning…' : c.existing ? 'Add' : 'Clone'),
            iconBtn('x', 'Cancel the clone', () => { cloning = null; note = null; paint(); }, { attrs: launch.cloning ? { disabled: '' } : {} })),
          h('label', 'check-row', trust, h('span', null, h('strong', null, 'Trust it: '), 'agents skip the “Do you trust this folder?” prompt, and the repository’s own hooks and settings run. Ticked for repositories you can push to.')),
          note ? h('p', 'menu-note' + (note.err ? ' err' : ''), note.text)
            : h('p', 'menu-note', c.existing ? 'Added as a root and chosen to start in.' : `Cloned on ${hostName(launch.host)} with its GitHub CLI, added as a root, and chosen to start in.`)));
        if (!launch.cloning) setTimeout(() => p.focus());
      };
      input.addEventListener('input', () => {
        if (gh) ghQ = input.value;
        else launch.q = input.value;
        paint();
      });
      input.addEventListener('keydown', (ev) => {
        const first = list.querySelector('[data-key], .mi');
        if (ev.key === 'ArrowDown' && first) {
          ev.preventDefault();
          first.focus();
        } else if (ev.key === 'Enter') {
          ev.preventDefault(); // with a search, choose the first match
          if ((gh ? ghQ : launch.q).trim() && first) first.click();
        } else if (ev.key === 'Backspace' && !input.value && gh) {
          ev.preventDefault();
          toGitHub(false);
        } else if (ev.key === 'Backspace' && !input.value && launch.look) {
          ev.preventDefault();
          const up = parentOf(launch.look);
          lookInto(up && placeOf(up) ? up : '');
        }
      });
      list.addEventListener('keydown', (ev) => {
        const b = ev.target.closest('[data-key]');
        if (!b || gh) return;
        if (ev.key === 'ArrowRight') {
          const look = b.parentElement.querySelector('.look');
          if (look) {
            ev.preventDefault();
            look.click();
          }
        } else if ((ev.key === 'ArrowLeft' || ev.key === 'Backspace') && launch.look) {
          ev.preventDefault();
          const up = parentOf(launch.look);
          lookInto(up && placeOf(up) ? up : '');
        }
      });
      el.append(h('div', 'folders', h('label', 'search', icon('search', 'i-sm'), input), crumbs, list, foot));
      menu.repaint = paint;
      if (gh) toGitHub(true);
      else paint();
      // The chosen folder in view.
      setTimeout(() => list.querySelector('[aria-selected="true"]')?.scrollIntoView({ block: 'center' }));
    }, { label: 'Folder', role: 'dialog', wide: true, focus: touch() ? null : 'input' });
  }

  // createFolder makes path on the chosen machine and adds it as a root
  // (its own root, so its agents and trust are its own). It returns the
  // root, or null after telling fail why.
  async function createFolder(path, trust, fail) {
    const host = launch.host;
    const gen = launch.gen;
    launch.making = true;
    let made = null;
    let root = null;
    try {
      made = await api('POST', launchAPI('fs'), { path });
      root = (await api('POST', launchAPI('roots'), { path: made.path, adapters: [], trust })).root;
    } catch (e) {
      fail(made ? `Made ${shortPath(made.path)}, but could not add it as a root: ${e.message}`
        : e.status === 405 ? `${hostName(host)} runs an older fleet: update it to make folders from here.` : e.message);
    }
    launch.making = false;
    if (gen !== launch.gen || !root) return null;
    rootMade(root, host);
    toast(`Made ${shortPath(root.path)}${host ? ' on ' + hostName(host) : ''}, a new root`);
    return root;
  }

  // rootMade lists a root just made on machine host (a new folder, a
  // clone) before the roots are sent again.
  function rootMade(root, host) {
    const roots = host ? launch.roots : S.roots;
    if (roots && !roots.some((r) => r.name === root.name)) {
      roots.push(root);
      if (!host) invalidate('roots');
    }
    const parent = parentOf(root.path);
    if (launch.dirs.has(parent)) {
      launch.dirs.delete(parent);
      listDir(parent);
    }
    listDir(root.path);
  }

  // cloneRepo clones repo ("owner/name") into path on the chosen machine
  // and makes it a root, or finds the clone there. It returns the root, or
  // null after telling fail why.
  async function cloneRepo(repo, path, trust, fail) {
    const host = launch.host;
    const gen = launch.gen;
    launch.cloning = true;
    let res = null;
    try {
      res = await api('POST', launchAPI('repos/clone'), { repo, path, trust, adapters: [] });
    } catch (e) {
      fail(reposError(e, host));
    }
    launch.cloning = false;
    if (gen !== launch.gen || !res) return null;
    const root = res.root;
    rootMade(root, host);
    for (const list of [launch.repos && launch.repos.list, launch.repoSearch && launch.repoSearch.list]) {
      for (const x of list || []) if (x.fullName.toLowerCase() === repo.toLowerCase()) x.localPath = root.path;
    }
    toast(res.existed ? `${repo} is in ${shortPath(root.path)}${host ? ' on ' + hostName(host) : ''}` : `Cloned ${repo} into ${shortPath(root.path)}${host ? ' on ' + hostName(host) : ''}`);
    return root;
  }

  function launchMachineMenu(anchor) {
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Machine'));
      for (const x of pickerHosts()) {
        const st = hostState(x.id);
        el.append(mi({
          custom: h('span', MACHINE_STATE[st][0]), label: x.name, sub: x.id ? MACHINE_STATE[st][1] : 'this machine',
          checked: launch.host === x.id, disabled: st === 'unreachable',
          onSelect: () => {
            close();
            selectLaunchHost(x.id);
          },
        }));
      }
    }, { label: 'Machine' });
  }

  function agentMenu(anchor) {
    const root = launchRoot();
    const list = launch.adapters || [];
    const usage = S.usage.get(launch.host || (S.server && S.server.id)) || [];
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Agent on ' + hostName(launch.host)));
      let n = 0;
      for (const a of list) {
        const allowed = !root || !root.adapters.length || root.adapters.includes(a.id);
        const u = usage.find((x) => x.id === a.id);
        const lim = u && u.limits && (u.limits.find((l) => /week/i.test(l.label)) || u.limits[0]);
        const full = u && u.limits && u.limits.find((l) => l.percent >= 100);
        const ok = a.available && allowed;
        if (ok) n++;
        el.append(mi({
          logo: a.id, label: a.name || a.id,
          sub: !a.available ? 'not installed' : !allowed ? `not allowed in ${root.name}` : full ? `${full.label} limit reached${full.resetsAtMs ? ' · resets ' + clock(full.resetsAtMs) : ''}` : u && u.plan ? u.plan : '',
          right: ok && lim ? usageMini(lim) : null,
          kbd: ok && keyboard() && n <= 9 ? (MAC ? '⌥' : 'Alt+') + n : null,
          checked: launch.adapter === a.id, disabled: !ok,
          onSelect: () => {
            close();
            launch.adapter = a.id;
            renderLaunch();
          },
        }));
      }
      if (!list.length) el.append(h('p', 'menu-note', launch.adapters ? 'No agent CLI on this machine.' : 'Loading…'));
    }, { label: 'Agent' });
  }

  // usageMini is plan limit l as a small bar and its percentage; named
  // puts the limit's name before it.
  function usageMini(l, named) {
    const pct = Math.max(0, Math.min(100, l.percent));
    const level = pct >= 90 ? ' full' : pct >= 70 ? ' warn' : '';
    const fillEl = h('span', 'meter-fill' + level);
    fillEl.style.width = Math.max(pct, 4) + '%';
    return h('span', { class: 'usage-mini' + level, title: named ? null : `${l.label}: ${Math.round(pct)}% used` },
      h('span', 'meter-bar', fillEl), named ? h('span', 'usage-l', l.label) : null, h('span', 'usage-v', `${Math.round(pct)}%`));
  }

  function launchModelMenu(anchor) {
    const p = launchPick();
    if (!p) return;
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', (p.ad.name || p.ad.id) + ' model'));
      el.append(mi({ label: 'Default', sub: 'the CLI’s own setting', checked: !p.model, onSelect: () => { close(); saveLaunchPick('', p.effort ? p.effort.id : ''); } }));
      for (const m of p.ad.models || []) {
        el.append(mi({ label: m.label, checked: !!p.model && p.model.id === m.id, onSelect: () => {
          close();
          saveLaunchPick(m.id, p.effort && m.efforts.includes(p.effort.id) ? p.effort.id : '');
        } }));
      }
      el.append(h('div', 'menu-sep'), h('p', 'menu-note', 'Kept for this agent’s next sessions.'));
    }, { label: 'Model' });
  }

  function launchEffortMenu(anchor) {
    const p = launchPick();
    if (!p) return;
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Effort'));
      el.append(mi({ label: 'Default', sub: 'the CLI’s own setting', checked: !p.effort, onSelect: () => { close(); saveLaunchPick(p.model ? p.model.id : '', ''); } }));
      for (const e of p.efforts) {
        el.append(mi({ custom: effortBars(effortLevel(e.id, p.ad.efforts)), label: e.label, checked: !!p.effort && p.effort.id === e.id, onSelect: () => {
          close();
          saveLaunchPick(p.model ? p.model.id : '', e.id);
        } }));
      }
    }, { label: 'Effort' });
  }

  function isoMenu(anchor) {
    openMenu(anchor, (el, close) => {
      el.append(h('div', 'menu-l', 'Checkout'));
      for (const [v, text, sub] of [['', 'Auto', 'An own worktree in git repositories, else the folder itself'], ['worktree', 'Own worktree', 'A git worktree on a branch of its own'], ['pinned', 'The folder itself', 'Works in the folder, next to you and other agents']]) {
        el.append(mi({ label: text, sub, checked: launch.iso === v, onSelect: () => {
          launch.iso = v;
          saveLaunchOptions();
          close();
          renderLaunch();
        } }));
      }
    }, { label: 'Checkout' });
  }

  function optionsPop(anchor) {
    openMenu(anchor, (el) => {
      const radios = (key, choices) => h('div', { class: 'radio-chips', role: 'radiogroup', 'aria-label': key === 'sandbox' ? 'Sandbox' : 'Then' }, choices.map(([v, text, title]) =>
        h('label', { title }, h('input', { type: 'radio', name: 'opt-' + key, value: v, checked: launch[key] === v, onchange: () => {
          launch[key] = v;
          saveLaunchOptions();
          renderLaunch();
        } }), text)));
      const field = (key, placeholder, max) => h('input', { class: 'input mono', value: launch[key], placeholder, maxlength: max, spellcheck: 'false', autocomplete: 'off', 'aria-label': key === 'name' ? 'Name' : 'Branch', oninput: (ev) => {
        launch[key] = ev.target.value.trim();
        paintContext(launchRoot());
      } });
      el.append(h('div', 'pop-pad',
        h('div', 'pop-title', 'Options'),
        h('div', 'opt-grid',
          h('span', 'field-l', 'Sandbox'), radios('sandbox', [['', 'Server default', 'the server’s [sandbox] setting'], ['docker', 'Docker', 'in a Docker container'], ['none', 'None', 'right on the machine']]),
          h('span', 'field-l', 'Then'), radios('thenPref', [['chat', 'Show chat', 'open the conversation'], ['screen', 'Show terminal', 'open the conversation and its terminal'], ['stay', 'Stay here', 'stay on this page']]),
          h('span', 'field-l', 'Name'), field('name', 'generated', 64),
          h('span', 'field-l', 'Branch'), field('branch', 'fleet/<name>', 200)),
        h('p', 'field-hint', 'Sandbox and Then are kept for the next session; name and branch only for this one.')));
    }, { label: 'Options', role: 'dialog', wide: true, focus: touch() ? null : 'input' });
  }

  // ---- the view

  const N = {}; // the new-session view's elements

  function renderNew() {
    if (!N.root || !N.root.isConnected) buildNew();
    if (launch.loaded !== launch.host) loadLaunchHost();
    else if (launch.want && (!launch.host || launch.roots)) launchRootsChanged();
    else renderLaunch();
  }

  function buildNew() {
    checkHosts();
    const lead = leadBtn();
    N.ta = h('textarea', { id: 'ns-prompt', rows: 4, spellcheck: 'true', 'aria-label': 'What should the agent do?', 'aria-autocomplete': 'list', placeholder: keyboard() ? `What should the agent do? · ${MOD}+Enter starts` : 'What should the agent do?' });
    N.ta.value = load('fleet.launch.prompt', '') || '';
    N.ctx = h('div', 'ctx');
    N.thumbs = h('div', 'attach-list');
    N.file = h('input', { type: 'file', multiple: true, hidden: true, tabindex: '-1', 'aria-hidden': 'true' });
    N.attach = h('button', { type: 'button', class: 'cpick icon-only not-phone', 'aria-label': 'Attach images or files', onclick: () => N.file.click() }, icon('clip'));
    N.secret = h('button', { type: 'button', class: 'cpick icon-only not-phone', 'aria-label': 'Share a secret', onclick: openLaunchSecret }, icon('key'));
    // Phones: attaching and a secret under one "+".
    N.more = moreBtn((close) => {
      const shell = launch.adapter === 'shell';
      const images = shell || launchImages() || !launch.adapter;
      return [
        mi({ icon: 'clip', label: images ? 'Attach images or files' : 'Attach files', sub: shell ? 'A shell takes no files at start' : images ? null : `${AGENT_NAMES[launch.adapter] || launch.adapter} takes no images at start: they go as files`, disabled: N.attach.disabled, onSelect: () => { close(); N.file.click(); } }),
        mi({ icon: 'key', label: 'Share a secret', sub: 'Such as an API key', disabled: N.secret.disabled, onSelect: () => { close(); openLaunchSecret(); } }),
      ];
    });
    N.agentBtn = h('button', { type: 'button', class: 'cpick agent', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => agentMenu(ev.currentTarget) });
    N.modelBtn = h('button', { type: 'button', class: 'cpick model', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => launchModelMenu(ev.currentTarget) });
    N.effortBtn = h('button', { type: 'button', class: 'cpick effort', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (ev) => launchEffortMenu(ev.currentTarget) });
    N.start = h('button', { type: 'submit', class: 'send start-btn', 'aria-label': 'Start the session' }, icon('arrow-up'));
    N.mic = micButton(N.ta, (text) => {
      save('fleet.launch.prompt', joinDraft(load('fleet.launch.prompt', '') || '', text));
      return 'the new session';
    }, () => launch.adapter !== 'shell');
    keyTap(N.start, () => {
      if (N.start.disabled) return false;
      N.start.click();
      N.ta.blur();
    });
    N.status = h('div', { class: 'newv-hint', role: 'status', 'aria-live': 'polite' });
    N.prog = sendBar();
    N.recent = h('div', 'recent');
    const form = h('form', { class: 'composer', novalidate: true, onsubmit: (ev) => startSession(ev) },
      N.ctx, N.prog.el, N.thumbs, N.ta, watchBar(h('div', 'ctoolbar', N.more, N.attach, N.secret, N.agentBtn, N.modelBtn, N.effortBtn, h('span', 'grow'), N.mic.el, N.start)), N.file);
    N.root = h('div', 'view',
      lead || small() ? h('div', 'topbar', lead, h('h1', null, 'New session')) : null,
      h('div', 'newv', h('div', 'newv-in',
        h('h1', { class: small() ? 'sr-only' : null }, 'Start a session'),
        h('p', { class: 'newv-sub' + (small() ? ' sr-only' : '') }, 'Pick where and with which agent, then say what to do.'),
        form, N.status, N.recent)));
    fill($('main'), N.root);
    const fit = () => {
      N.ta.style.height = 'auto';
      N.ta.style.height = Math.min(N.ta.scrollHeight + 2, viewHeight() * 0.4) + 'px';
    };
    N.ta.addEventListener('input', () => {
      fit();
      save('fleet.launch.prompt', N.ta.value || null);
      if (launch.images.length) renderLaunch(); // images need a prompt
    });
    wireAt(N.ta);
    N.ta.addEventListener('paste', (ev) => {
      const files = mediaFiles(ev.clipboardData);
      if (!files.length) return;
      ev.preventDefault();
      addLaunchFiles(files);
    });
    N.file.addEventListener('change', () => {
      addLaunchFiles(N.file.files);
      N.file.value = '';
    });
    N.thumbs.addEventListener('click', (ev) => {
      const b = ev.target.closest('button[data-image], button[data-video], button[data-secret]');
      if (!b || launch.busy) return;
      if (b.dataset.video) dropVideos(launch.videos.splice(Number(b.dataset.video), 1));
      else if (b.dataset.secret) launch.secrets.splice(Number(b.dataset.secret), 1);
      else launch.images.splice(Number(b.dataset.image), 1);
      renderLaunch();
      if (keyboard()) N.ta.focus();
    });
    form.addEventListener('dragover', (ev) => {
      if (ev.dataTransfer && [...ev.dataTransfer.types].includes('Files')) {
        ev.preventDefault();
        form.classList.add('drag');
      }
    });
    form.addEventListener('dragleave', () => form.classList.remove('drag'));
    form.addEventListener('drop', (ev) => {
      form.classList.remove('drag');
      if (!ev.dataTransfer || !ev.dataTransfer.files.length) return;
      ev.preventDefault();
      addLaunchFiles(ev.dataTransfer.files);
    });
    requestAnimationFrame(fit);
    if (keyboard()) setTimeout(() => N.ta.focus({ preventScroll: true }));
  }

  async function startSession(ev) {
    if (ev) ev.preventDefault();
    takeAtRoot();
    const place = launchPlace();
    if (!place || !launch.adapter || launch.busy || launchImagesProblem()) return;
    const host = launch.host;
    const adapter = launch.adapter;
    const then = launch.then || launch.thenPref || 'chat';
    launch.then = '';
    launch.busy = true;
    launch.error = '';
    renderLaunch();
    const pick = launchPick();
    const images = launch.images.map((im) => im.data);
    let agent;
    try {
      agent = await startAgent(host, launchAPI('agents'), {
        model: (pick && pick.model && pick.model.id) || '',
        effort: (pick && pick.effort && pick.effort.id) || '',
        adapter,
        root: place.root.name,
        path: place.sub,
        prompt: withVideos($('ns-prompt').value, launch.videos),
        name: (launch.name || '').trim(),
        branch: (launch.branch || '').trim(),
        isolation: launch.iso || '',
        sandbox: launch.sandbox || '',
        images,
        secrets: launch.secrets.map(({ name, value }) => ({ name, value })),
      });
    } catch (e) {
      launch.error = e.message;
      launch.busy = false;
      renderLaunch();
      return;
    }
    // It runs: nothing from here on may read as a start that failed.
    rememberRootProvider(host, place.root, adapter);
    launch.busy = false;
    closeLaunch();
    toast(`Started ${agent.name}${host ? ' on ' + hostName(host) : ''}`);
    if (host) {
      const rem = S.remote.get(host) || { agents: new Map(), fails: 0 };
      rem.agents.set(agent.id, agent);
      rem.tag = '';
      S.remote.set(host, rem);
      invalidate('agents');
    }
    if (then !== 'stay') openChat(host, agent.id, agent, { screen: then === 'screen' });
    else renderLaunch();
  }

  // startAgent asks machine host to start an agent and returns it. The
  // answer can get lost with the agent started: a phone that changes
  // networks or sleeps drops the connection. So each start has an id, and is
  // asked for again with it: the daemon then answers with the agent it
  // started already. The id stays for the next press of Start, unless
  // something else is to be started by then. An older daemon knows no ids
  // and would start another agent, so it is asked once.
  const START_WAITS = [500, 1000, 2000, 4000, 6000]; // before asking again

  async function startAgent(host, path, body) {
    const what = JSON.stringify([host, body]);
    if (!launch.asking || launch.asking.what !== what) {
      launch.asking = { id: Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join(''), what };
    }
    const once = !host || startsOnce.has(host);
    const n = body.images.length;
    const req = { ...body, request: launch.asking.id };
    try {
      for (let i = 0; ; i++) {
        let lost = '';
        try {
          if (n) N.prog.set(0, n);
          const r = n ? await apiUpload('POST', path, req, (frac) => N.prog.set(frac, n)) : await api('POST', path, req);
          if (r && r.agent) {
            launch.asking = null;
            return r.agent;
          }
          lost = 'the answer was cut off';
        } catch (e) {
          // 0: no answer; 502: none from host to the daemon in between.
          if (e.status !== 0 && !(host && e.status === 502)) {
            launch.asking = null;
            throw e;
          }
          lost = e.message;
        } finally {
          if (n) N.prog.set(null);
        }
        if (!once || i >= START_WAITS.length) {
          throw Error(`No answer (${lost}). The session may be running: ${once ? 'pressing Start again does not start it twice.' : 'look for it in the list before you start it again.'}`);
        }
        launch.again = true;
        renderLaunch();
        await new Promise((done) => setTimeout(done, START_WAITS[i]));
      }
    } finally {
      launch.again = false;
    }
  }

  // wireLaunch: anywhere in the new-session view, Ctrl/Cmd+Enter starts the
  // session (with Shift it shows the terminal too), Alt+1–9 chooses the
  // agent CLI. Ctrl/Cmd+K is the search (openPal), folders first here.
  function wireLaunch() {
    document.addEventListener('keydown', (ev) => {
      if (ev.isComposing || ev.defaultPrevented || !admin || !N.root || !N.root.isConnected) return;
      if (document.querySelector('dialog[open]')) return;
      if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey)) {
        ev.preventDefault();
        launch.then = ev.shiftKey ? 'screen' : '';
        startSession();
      } else if (ev.altKey && !ev.ctrlKey && !ev.metaKey && /^Digit[1-9]$/.test(ev.code)) {
        const root = launchRoot();
        const ok = (launch.adapters || []).filter((a) => a.available && (!root || !root.adapters.length || root.adapters.includes(a.id)));
        const a = ok[Number(ev.code.slice(5)) - 1];
        if (!a) return;
        ev.preventDefault();
        launch.adapter = a.id;
        renderLaunch();
      }
    });
  }

  // ---- @root in the prompt
  //
  // "@fl" in the new session's prompt lists the roots whose name has "fl":
  // the chosen machine's first, then the other machines'. Choosing one
  // (Enter, Tab, a tap, or a space after a root's whole name) starts the
  // session there and takes the @name out of the prompt. One still in the
  // prompt at Start is taken then, if the chosen machine has that root.

  const AT_MAX = 8;
  const at = { el: null, tok: null, items: [], sel: 0, off: -1, tried: new Set(), ac: null };

  // atToken is the @word at the caret in text: {start, end, q}, start at
  // the @, end after the word, q what is typed after the @ up to the caret;
  // null when the caret is in no @word.
  function atToken(text, caret) {
    const m = text.slice(0, caret).match(/(?:^|\s)@([^\s@]*)$/);
    if (!m) return null;
    const rest = text.slice(caret).match(/^[^\s@]*/)[0];
    return { start: caret - m[1].length - 1, end: caret + rest.length, q: m[1] };
  }

  // cutToken takes text[start, end) out, and a space next to it with it.
  function cutToken(text, start, end) {
    const before = text.slice(0, start);
    let after = text.slice(end);
    if (!before || /\s$/.test(before)) after = after.replace(/^[ \t]+/, '');
    return { text: before + after, caret: before.length };
  }

  // atMatches ranks the candidates ({host, own, root, used}) for q by
  // their names: q whole first, then names that start with it, then names
  // that have it (not paths: every root under a home folder would match
  // its user's name); the chosen machine's first among equals, then the
  // recently used (used: rank, Infinity for never), then by name.
  function atMatches(q, cands) {
    q = q.toLowerCase();
    const out = [];
    for (const c of cands) {
      const name = c.root.name.toLowerCase();
      const score = name === q ? 0 : name.startsWith(q) ? 1 : name.includes(q) ? 2 : -1;
      if (score >= 0) out.push({ ...c, score });
    }
    return out.sort((a, b) => a.score - b.score || Number(b.own) - Number(a.own) || a.used - b.used || a.root.name.localeCompare(b.root.name));
  }

  // atExact is the root whose whole name q is: the chosen machine's, else
  // the one other machine's that has it; null when none or several.
  function atExact(q, cands) {
    const hits = cands.filter((c) => c.root.name.toLowerCase() === q.toLowerCase());
    return hits.find((c) => c.own) || (hits.length === 1 ? hits[0] : null);
  }

  // atCandidates is every machine's roots, and asks each other machine
  // for its roots once while the list shows.
  function atCandidates() {
    const out = [];
    const recent = launchRecent();
    for (const r of launchRoots()) {
      const used = recent.findIndex((p) => (placeOf(p) || {}).root === r);
      out.push({ host: launch.host, own: true, root: r, used: used < 0 ? Infinity : used });
    }
    for (const m of pickerHosts()) {
      if (m.id === launch.host) continue;
      const st = hostState(m.id);
      if (!hostUp(st) && st !== 'checking') continue;
      const roots = m.id ? S.peerRoots.get(m.id) : S.roots;
      if (m.id && roots === undefined && !at.tried.has(m.id)) {
        at.tried.add(m.id);
        loadPeerRoots(m.id).then(() => paintAt());
      }
      for (const r of roots || []) out.push({ host: m.id, own: false, root: r, used: Infinity });
    }
    return out;
  }

  // paintAt shows the roots for the @word at the prompt's caret, or
  // closes the list when there is none.
  function paintAt() {
    const ta = N.ta;
    const live = ta && ta.isConnected && !ta.disabled && document.activeElement === ta && ta.selectionStart === ta.selectionEnd;
    const tok = live ? atToken(ta.value, ta.selectionStart) : null;
    if (!tok) at.off = -1;
    if (!tok || tok.start === at.off) return closeAt();
    const was = at.items[at.sel];
    const items = atMatches(tok.q, atCandidates()).slice(0, AT_MAX);
    if (!items.length) return closeAt();
    at.tok = tok;
    at.items = items;
    const kept = was ? items.findIndex((it) => it.host === was.host && it.root.path === was.root.path) : -1;
    at.sel = Math.max(0, kept);
    if (!at.el) openAt();
    fill(at.el, h('div', 'menu-l', 'Start in'), items.map((it, i) => h('div', {
      id: 'at-' + i, class: 'mi', role: 'option', 'aria-selected': String(i === at.sel), 'data-i': String(i), title: it.root.path,
    }, icon('folder'), h('span', 'grow', h('span', null, it.root.name), h('span', 'sub', shortPath(it.root.path))),
    it.own ? null : h('span', 'right', hostName(it.host)))));
    ta.setAttribute('aria-activedescendant', 'at-' + at.sel);
    placeAt();
  }

  function openAt() {
    at.el = h('div', { id: 'at-list', class: 'at-menu', role: 'listbox', 'aria-label': 'Folders to start in' });
    const pick = (target) => {
      const o = target.closest && target.closest('[data-i]');
      if (o) chooseAt(at.items[Number(o.dataset.i)]);
    };
    // The prompt keeps the focus, and with it the keyboard.
    at.el.addEventListener('mousedown', (ev) => ev.preventDefault());
    at.el.addEventListener('click', (ev) => pick(ev.target));
    keyTap(at.el, pick);
    $('layer').append(at.el);
    N.ta.setAttribute('aria-controls', 'at-list');
    at.ac = new AbortController();
    const o = { signal: at.ac.signal, passive: true };
    addEventListener('resize', placeAt, o);
    document.addEventListener('scroll', placeAt, { ...o, capture: true });
    if (window.visualViewport) {
      visualViewport.addEventListener('resize', placeAt, o);
      visualViewport.addEventListener('scroll', placeAt, o);
    }
  }

  function closeAt() {
    if (!at.el) return;
    at.el.remove();
    at.ac.abort();
    Object.assign(at, { el: null, tok: null, items: [], sel: 0, ac: null });
    at.tried.clear();
    if (N.ta) N.ta.removeAttribute('aria-activedescendant');
  }

  // placeAt puts the list under the prompt, or over it when the keyboard
  // leaves more room there.
  function placeAt() {
    const el = at.el;
    if (!el || !N.ta || !N.ta.isConnected) return;
    const box = (N.ta.closest('.composer') || N.ta).getBoundingClientRect();
    const r = N.ta.getBoundingClientRect();
    const vv = window.visualViewport;
    const top = vv ? vv.offsetTop : 0;
    const bottom = top + viewHeight();
    const below = bottom - r.bottom - 12;
    const above = r.top - top - 12;
    el.style.left = Math.max(8, box.left) + 'px';
    el.style.width = Math.min(box.width, 420) + 'px';
    el.style.maxHeight = '';
    const want = el.scrollHeight;
    if (below >= Math.min(want, 200) || below >= above) {
      el.style.maxHeight = Math.max(96, below) + 'px';
      el.style.top = r.bottom + 4 + 'px';
    } else {
      el.style.maxHeight = above + 'px';
      el.style.top = r.top - 4 - Math.min(want, above) + 'px';
    }
  }

  // chooseAt starts the session in the root of it and takes the @word
  // (tok, the one at the caret by default) out of the prompt.
  function chooseAt(it, tok = at.tok) {
    const ta = N.ta;
    if (!it || !tok || !ta) return;
    const cut = cutToken(ta.value, tok.start, tok.end);
    ta.value = cut.text;
    ta.setSelectionRange(cut.caret, cut.caret);
    closeAt();
    if (it.host === launch.host) {
      launch.path = it.root.path;
      launch.look = '';
      renderLaunch();
    } else {
      launchFor(it.host, it.root.path);
      renderNew();
    }
    ta.dispatchEvent(new Event('input')); // fits and keeps the prompt
  }

  // wireAt follows the caret in the prompt: the list, its keys, and a
  // space after a root's whole name.
  function wireAt(ta) {
    ta.addEventListener('input', (ev) => {
      const c = ta.selectionStart;
      if (ev.inputType === 'insertText' && /^\s$/.test(ev.data || '') && c === ta.selectionEnd) {
        const tok = atToken(ta.value, c - 1);
        const it = tok && tok.q && tok.end === c - 1 && atExact(tok.q, atCandidates());
        if (it) return chooseAt(it, { start: tok.start, end: c });
      }
      paintAt();
    });
    for (const type of ['click', 'keyup', 'focus']) ta.addEventListener(type, (ev) => {
      if (type !== 'keyup' || !['ArrowUp', 'ArrowDown', 'Enter', 'Tab', 'Escape'].includes(ev.key)) paintAt();
    });
    ta.addEventListener('blur', () => closeAt());
    ta.addEventListener('keydown', (ev) => {
      if (!at.el || ev.isComposing) return;
      const plain = !ev.shiftKey && !ev.altKey && !ev.ctrlKey && !ev.metaKey;
      if ((ev.key === 'ArrowDown' || ev.key === 'ArrowUp') && plain) {
        ev.preventDefault();
        const n = at.items.length;
        at.sel = (at.sel + (ev.key === 'ArrowDown' ? 1 : n - 1)) % n;
        for (const o of at.el.querySelectorAll('[data-i]')) o.setAttribute('aria-selected', String(Number(o.dataset.i) === at.sel));
        ta.setAttribute('aria-activedescendant', 'at-' + at.sel);
        $('at-' + at.sel)?.scrollIntoView({ block: 'nearest' });
      } else if ((ev.key === 'Enter' || ev.key === 'Tab') && plain) {
        ev.preventDefault();
        chooseAt(at.items[at.sel]);
      } else if (ev.key === 'Escape') {
        ev.preventDefault();
        ev.stopPropagation();
        at.off = at.tok.start;
        closeAt();
      }
    });
  }

  // takeAtRoot, at Start: the first @word in the prompt that is the whole
  // name of a root of the chosen machine chooses it and leaves the prompt.
  function takeAtRoot() {
    closeAt();
    const ta = N.ta;
    if (!ta || !ta.isConnected || ta.disabled) return;
    for (const m of ta.value.matchAll(/(^|\s)@([^\s@]+)(?=\s|$)/g)) {
      const r = launchRoots().find((x) => x.name.toLowerCase() === m[2].toLowerCase());
      if (!r) continue;
      const start = m.index + m[1].length;
      ta.value = cutToken(ta.value, start, start + 1 + m[2].length).text;
      save('fleet.launch.prompt', ta.value || null);
      launch.path = r.path;
      launch.look = '';
      return;
    }
  }

  // ------------------------------------------------------------- progress
  //
  // #/progress: how far work is, a card per piece of work with the gauges
  // its agents set (`fleet progress`, internal/board/progress.go). The
  // cards are kept with the board, so they come and go with its revision.

  const PG = {
    cards: null, // as read last, the newest first
    error: '',
    rev: -1, // the board's revision they were read at
    loading: false,
    again: false,
    timer: 0,
    armed: '', // the card whose removal waits for a second press
    disarm: 0,
  };

  const progressOp = (action, o) => boardOp({ progress: { action: 'BOARD_PROGRESS_ACTION_' + action, ...o } });
  const gaugeKind = (g) => (g.kind || '').replace('BOARD_GAUGE_KIND_', '').toLowerCase();
  // gaugeShare is how much of a bar, ring or steps is done, in percent.
  const gaugeShare = (g) => (g.total ? Math.min(100, (100 * (g.done || 0)) / g.total) : 0);
  const gaugeMeasures = (g) => ['bar', 'ring', 'steps'].includes(gaugeKind(g));
  // cardOver: everything it measures is complete.
  const cardOver = (c) => {
    const m = (c.gauges || []).filter(gaugeMeasures);
    return m.length > 0 && m.every((g) => gaugeShare(g) >= 100);
  };

  // renderProgressNav shows the links with the count of cards: on
  // desktops once a machine keeps a board, on phones once there is a card.
  function renderProgressNav() {
    const n = (S.board && S.board.progress) || 0;
    for (const id of ['progress-nav', 'progress-nav-phone']) {
      const el = $(id);
      if (!el) continue;
      el.hidden = id === 'progress-nav-phone' ? !n : !(S.board && S.board.keeperId);
      el.setAttribute('aria-current', U.view === 'progress' ? 'page' : 'false');
      el.title = 'Progress: ' + (n ? plural(n, 'card') : 'nothing shown');
      el.setAttribute('aria-label', el.title);
      el.querySelector('.nav-n').textContent = n ? String(n) : '';
    }
  }

  function progressChanged() {
    if (!S.board || (S.board.rev === PG.rev && !S.board.error === !PG.error)) return void renderProgress();
    if (PG.timer) return;
    PG.timer = setTimeout(() => {
      PG.timer = 0;
      if (U.view === 'progress') loadProgress();
    }, PG.rev < 0 ? 0 : BOARD_WAIT_MS);
  }

  async function loadProgress() {
    if (!admin || !S.board || !S.board.keeperId) return;
    if (PG.loading) {
      PG.again = true;
      return;
    }
    PG.loading = true;
    PG.again = false;
    const rev = S.board.rev;
    try {
      PG.cards = (await progressOp('LIST')).progress || [];
      PG.error = '';
    } catch (e) {
      PG.error = e.message;
    }
    PG.rev = rev;
    PG.loading = false;
    if (U.view !== 'progress') return;
    renderProgress();
    if (PG.again) loadProgress();
  }

  async function removeCards(names) {
    PG.armed = '';
    try {
      await progressOp('REMOVE', { names });
      PG.cards = (PG.cards || []).filter((c) => !names.includes(c.name));
    } catch (e) {
      toast(e.message, 'error');
    }
    if (U.view !== 'progress') return;
    renderProgress();
    loadProgress();
  }

  // removeBtn takes a card off with a second press: the first asks.
  function removeBtn(c) {
    const armed = PG.armed === c.name;
    return h('button', {
      type: 'button', class: armed ? 'btn sm danger' : 'icon-btn', 'data-focus': 'rm-' + c.name, title: armed ? null : 'Remove this card',
      'aria-label': armed ? `Remove ${c.name} now` : `Remove ${c.name}`,
      onclick: () => {
        clearTimeout(PG.disarm);
        if (armed) return void removeCards([c.name]);
        PG.armed = c.name;
        PG.disarm = setTimeout(() => {
          PG.armed = '';
          if (U.view === 'progress') renderProgress();
        }, 4000);
        renderProgress();
      },
    }, armed ? 'Remove?' : icon('trash'));
  }

  // GAUGE_TONES are the colors of a state by its first word; any other
  // stays neutral.
  const GAUGE_TONES = {
    ok: /^(ok|done|passed|passing|green|finished|complete|completed|merged|live|ready|deployed|online)$/,
    run: /^(running|working|building|testing|deploying|active|started)$/,
    warn: /^(warn|warning|blocked|stuck|slow|delayed|degraded|yellow|orange)$/,
    bad: /^(failed|failing|failure|error|broken|red|down)$/,
  };
  // gaugeTone is the class of a state's color, '' for none.
  const gaugeTone = (value) => {
    const word = (value.toLowerCase().match(/^[\p{L}\p{N}]+/u) || [''])[0];
    const tone = Object.keys(GAUGE_TONES).find((k) => GAUGE_TONES[k].test(word));
    return tone ? 'tone-' + tone : '';
  };

  function gaugeRing(share) {
    const s = document.createElementNS(SVGNS, 'svg');
    s.setAttribute('viewBox', '0 0 64 64');
    s.setAttribute('aria-hidden', 'true');
    for (const cls of ['pg-track', 'pg-arc']) {
      if (cls === 'pg-arc' && !share) continue;
      const c = document.createElementNS(SVGNS, 'circle');
      for (const [k, v] of Object.entries({ class: cls, cx: 32, cy: 32, r: 28, pathLength: 100 })) c.setAttribute(k, v);
      if (cls === 'pg-arc') c.setAttribute('stroke-dasharray', `${share} 100`);
      s.append(c);
    }
    return s;
  }

  function gaugeEl(g) {
    const kind = gaugeKind(g);
    const value = g.value || '';
    const share = gaugeShare(g);
    // Never 100 % before all of it is done.
    const pct = Math.floor(share) + '%';
    const over = gaugeMeasures(g) && share >= 100 ? ' over' : '';
    const cell = (cls, ...kids) => h('div', { class: `pg-g is-${cls}${over}`, role: 'listitem' }, kids);
    const lbl = h('span', 'pg-l', g.label);
    if (kind === 'ring') {
      return cell('ring', h('span', 'pg-ring', gaugeRing(share), h('strong', null, pct)), lbl,
        /^[\d.]+\s*%$/.test(value) ? null : h('span', 'pg-sub', value));
    }
    if (kind === 'number') return cell('number', h('strong', 'pg-num', value), lbl);
    const head = h('div', 'pg-line', lbl, h('span', 'pg-v', kind === 'state' ? h('i', { class: 'pg-dot ' + gaugeTone(value), 'aria-hidden': 'true' }) : null, value,
      kind === 'bar' && !/^[\d.]+\s*%/.test(value) ? h('span', 'pg-pct', pct) : null));
    if (kind === 'bar') {
      const fillEl = h('span', 'pg-fill');
      fillEl.style.width = share + '%';
      return cell('bar', head, h('span', { class: 'pg-bar', 'aria-hidden': 'true' }, fillEl));
    }
    if (kind === 'steps') {
      const done = g.done || 0;
      return cell('steps', head, h('span', { class: 'pg-steps', 'aria-hidden': 'true' },
        Array.from({ length: Math.min(20, g.total || 0) }, (_, i) => h('i', i + 1 <= done ? 'on' : null))));
    }
    return cell(kind === 'state' ? 'state ' + gaugeTone(value) : 'text', head);
  }

  function progressCard(c) {
    const by = c.updatedBy || c.author;
    return h('article', { class: 'pg-card' + (cardOver(c) ? ' over' : ''), 'aria-label': c.name },
      h('div', 'pg-h', h('h2', null, c.name), removeBtn(c)),
      c.note ? h('p', 'pg-note', c.note) : null,
      (c.gauges || []).length ? h('div', { class: 'pg-gs', role: 'list' }, c.gauges.map(gaugeEl)) : null,
      h('p', 'pg-by', boardWho(by), ' · ', relTime(Number(c.updatedAtMs), '', true)));
  }

  function renderProgress() {
    const main = $('main');
    if (!admin) return lockedView(main);
    const old = main.querySelector('.pg-page');
    const top = old ? old.scrollTop : 0;
    const f = focusState(main);
    const lead = leadBtn();
    const b = S.board;
    const kept = b && b.keeperId;
    const cards = kept && PG.cards;
    const over = (cards || []).filter(cardOver);
    const empty = (title, ...kids) => h('div', 'no-chat prv-empty', h('span', 'big-ic', icon('gauge', 'i-lg')), h('h2', null, title), kids);
    const why = kept && (b.error || PG.error);
    let body;
    if (!b) body = empty('Loading…');
    else if (!kept) {
      body = empty('Needs the board', h('p', null, 'Progress is kept with the fleet’s board, and no machine keeps one yet.'), h('a', { class: 'btn primary', href: '#/board' }, 'Set up the board'));
    } else if (!cards) body = why ? null : h('p', 'prv-none', 'Loading…');
    else if (!cards.length) {
      body = empty('Nothing to follow', h('p', null, 'Agents show here how far their work is. Ask one to keep its progress up to date, or try it:'),
        h('code', 'bd-code', 'fleet progress set "Shop release" Total=3/10'));
    } else body = h('div', 'pg-grid', cards.map(progressCard));
    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Progress')) : null,
      h('div', 'page pg-page', h('div', 'page-in',
        h('div', 'page-h',
          h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Progress'),
            h('p', 'page-sub', cards && cards.length ? `${plural(cards.length, 'card')}${over.length ? `, ${over.length} complete` : ''}` : 'How far the fleet’s work is')),
          over.length ? h('div', 'page-acts', h('button', { type: 'button', class: 'btn', 'data-focus': 'clear', onclick: (ev) => {
            teamBusy(ev.currentTarget, 'Removing…');
            removeCards(over.map((c) => c.name));
          } }, icon('check'), 'Remove complete')) : null),
        why ? h('p', 'tm-callout warn bd-why', why) : null,
        body))));
    main.querySelector('.pg-page').scrollTop = top;
    refocus(main, f);
  }

  // ----------------------------------------------------------------- tokens
  //
  // #/tokens: what the sessions of every machine used in a period, added up
  // by day, model and machine, and each session's share. Each daemon counts
  // its own (GET /api/tokens). The numbers are new tokens; those read again
  // from the prompt cache are many times as many and stand beside them.
  // Each daemon also says what they are worth at API list prices; a sum of
  // tokens carries that as usd.

  const TK_STALE_MS = 30000;
  const TK_PERIODS = [[1, 'Today'], [7, '7 days'], [30, '30 days'], [0, 'All']];
  const TK_TOP = 10; // sessions listed at first
  const TK_WEEKLY = 62; // more days than this are drawn as weeks
  const TK = {
    days: load('fleet.tokenDays', 7),
    got: new Map(), // `${days} ${machine}` -> {at, busy, r (TokenReport), error}
    all: false, // every session shows
    timer: 0,
  };
  if (!TK_PERIODS.some(([d]) => d === TK.days)) TK.days = 7;

  const newTokens = (t) => (t.input || 0) + (t.cacheWrite || 0) + (t.output || 0);
  const tokensSay = (t) => `${fmtTokens(newTokens(t))} new` + (t.cacheRead ? ` · ${fmtTokens(t.cacheRead)} cached` : '') +
    (t.usd ? ` · worth ${fmtUSD(t.usd)}` : '');

  // fmtUSD says an amount: $0.42, $12.40, $4,812.
  function fmtUSD(n) {
    if (!n) return '$0';
    if (n < 0.01) return '<$0.01';
    const digits = n < 100 ? 2 : 0;
    return '$' + n.toLocaleString('en-US', { minimumFractionDigits: digits, maximumFractionDigits: digits });
  }

  function addTokens(sum, t) {
    for (const k of ['input', 'cacheWrite', 'cacheRead', 'output', 'usd']) sum[k] = (sum[k] || 0) + (t[k] || 0);
    return sum;
  }

  // tokenSplit is what tokens t are made of, as a list; with usd, what
  // each kind is worth ({input, cacheWrite, cacheRead, output}), too.
  function tokenSplit(t, usd) {
    const row = (what, n, cls, title, worth) => [
      h('dt', { class: cls, title }, what),
      h('dd', { class: cls, title: (n || 0).toLocaleString() }, fmtTokens(n)),
      usd ? h('dd', { class: cls }, fmtUSD(worth)) : null,
    ];
    return h('dl', 'tk-split' + (usd ? ' priced' : ''),
      row('New tokens', newTokens(t), 'sum', 'Input, cache writes and output', usd && usd.input + usd.cacheWrite + usd.output),
      row('Input', t.input, 'part', 'Sent to the model, not cached', usd && usd.input),
      row('Written to the cache', t.cacheWrite, 'part', 'Sent to the model and kept in its prompt cache', usd && usd.cacheWrite),
      row('Output', t.output, 'part', 'What the model wrote, its thinking included', usd && usd.output),
      row('Read from the cache', t.cacheRead, 'sum', 'The conversation so far, read again with every reply', usd && usd.cacheRead),
      !usd && t.usd ? [h('dt', { class: 'sum', title: 'What these tokens cost at API list prices' }, 'Worth'), h('dd', 'sum', fmtUSD(t.usd))] : null);
  }

  const tokenHosts = () => machines().filter((m) => hostUp(m.state));

  function showTokens() {
    renderTokens();
    loadTokens();
  }

  // loadTokens asks the machines whose answer for the period is missing or
  // old, and again while the view shows.
  function loadTokens() {
    clearTimeout(TK.timer);
    if (!admin || U.view !== 'tokens') return;
    TK.timer = setTimeout(loadTokens, TK_STALE_MS);
    if (document.hidden) return;
    const days = TK.days;
    for (const { id } of tokenHosts()) {
      const key = `${days} ${id}`;
      const g = TK.got.get(key) || { at: 0, busy: false, r: null, error: '' };
      if (g.busy || Date.now() - g.at < TK_STALE_MS - 1000) continue;
      TK.got.set(key, g);
      g.busy = true;
      api('GET', (id ? `/api/hosts/${encodeURIComponent(id)}` : '/api') + '/tokens?days=' + days).then((r) => {
        g.r = r;
        g.error = '';
      }, (e) => {
        g.error = e.message;
        g.old = e.status === 404; // a daemon from before tokens were counted
        if (g.old) g.r = null;
      }).finally(() => {
        g.busy = false;
        g.at = Date.now();
        if (U.view === 'tokens' && TK.days === days) renderTokens();
      });
    }
  }

  const dayDate = (day) => {
    const [y, m, d] = day.split('-').map(Number);
    return new Date(y, m - 1, d);
  };
  const dayKey = (d) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;

  // tokenBars makes the chart's bars of byDay (day -> tokens): one per day
  // from the period's first to today, those without any too, or one per
  // week when they are many.
  function tokenBars(byDay, today, days) {
    const end = dayDate(today);
    const start = dayDate(days ? today : [...byDay.keys(), today].sort()[0]);
    if (days) start.setDate(start.getDate() - days + 1);
    const weekly = Math.round((end - start) / DAY) >= TK_WEEKLY;
    if (weekly) start.setDate(start.getDate() - ((start.getDay() + 6) % 7));
    const bars = [];
    for (const d = start; d <= end; d.setDate(d.getDate() + 1)) {
      if (!weekly || d.getDay() === 1) {
        bars.push({ label: (weekly ? 'Week of ' : WEEKDAY(d) + ', ') + MONTH_DAY(d), tick: MONTH_DAY(d), t: {} });
      }
      addTokens(bars[bars.length - 1].t, byDay.get(dayKey(d)) || {});
    }
    return bars;
  }

  // tokenChart draws bars; the one under the pointer (or the last touched)
  // is read out above, else the highest.
  function tokenChart(bars) {
    const top = bars.reduce((m, b) => (newTokens(b.t) > newTokens(m.t) ? b : m), bars[0]);
    const max = newTokens(top.t);
    const says = (b) => `${b.label}: ${newTokens(b.t) || b.t.usd ? tokensSay(b.t) : 'nothing'}`;
    const read = h('p', 'tk-read');
    const show = (b) => fill(read, b ? [h('strong', null, b.label), ' ', newTokens(b.t) || b.t.usd ? tokensSay(b.t) : 'nothing']
      : [h('strong', null, 'Most: ' + top.label), ' ', tokensSay(top.t)]);
    show(null);
    const cols = bars.map((b) => {
      const n = newTokens(b.t);
      const bar = h('span', 'tk-bar');
      bar.style.height = n ? `max(2px, ${(100 * n) / max}%)` : '0';
      const on = () => {
        plot.querySelector('.on')?.classList.remove('on');
        col.classList.add('on');
        show(b);
      };
      const col = h('span', { class: 'tk-col', onpointerenter: on, onpointerdown: on }, bar);
      return col;
    });
    const plot = h('div', {
      class: 'tk-plot' + (bars.length > 14 ? ' many' : ''), role: 'img', 'aria-label': 'New tokens over time. ' + bars.filter((b) => newTokens(b.t)).map(says).join('; '),
      onpointerleave: (ev) => {
        if (ev.pointerType !== 'mouse') return;
        plot.querySelector('.on')?.classList.remove('on');
        show(null);
      },
    }, cols);
    // Few bars have a label each, many the first, the middle and the last.
    const each = bars.length <= 7;
    const ticks = each ? bars : [bars[0], bars[Math.floor((bars.length - 1) / 2)], bars[bars.length - 1]];
    return h('div', 'tk-chart', read, plot,
      h('div', { class: 'tk-ticks' + (each ? ' each' : ''), 'aria-hidden': 'true' }, ticks.map((b) => h('span', null, b.tick))));
  }

  // tokenShares lists parts of the whole ({name, title, t}) as bars.
  function tokenShares(title, parts, whole) {
    return h('section', { class: 'tk-shares', 'aria-label': title }, h('h2', 'sec-title', title),
      parts.map((x) => {
        const n = newTokens(x.t);
        const pct = whole ? (100 * n) / whole : 0;
        const worth = x.unpriced ? ' · no price' : x.t.usd ? ' · ' + fmtUSD(x.t.usd) : '';
        return meter(x.name, pct, `${fmtTokens(n)} · ${pct > 0 && pct < 1 ? '<1' : Math.round(pct)}%${worth}`, Infinity, Infinity, `${x.title || x.name}: ${tokensSay(x.t)}`);
      }));
  }

  function tokenRow({ s, host }) {
    const a = findAgent(host, s.agent);
    const name = a ? label(a) : s.title || s.name;
    const facts = [
      tokenHosts().length > 1 ? hostName(host) : '',
      shortPath(s.path || ''),
      s.model,
    ].filter(Boolean).map((x) => h('span', 'trunc', x));
    if (s.gone) facts.push(h('span', null, 'deleted'));
    const inner = [
      h('span', 'prv-ic', logo(s.adapter)),
      h('span', 'bd-main', h('span', 'bd-title', name), h('span', 'prv-facts', facts, s.lastMs ? relTime(s.lastMs, '', true) : null)),
      h('span', 'tk-side',
        s.cost ? h('span', { class: 'tk-usd', title: 'Worth at API list prices' }, fmtUSD(s.cost)) : null,
        h('span', { class: 'tk-n', title: tokensSay(s.tokens) }, h('strong', null, fmtTokens(newTokens(s.tokens))),
          h('span', null, s.tokens.cacheRead ? `+ ${fmtTokens(s.tokens.cacheRead)} cached` : ''))),
    ];
    return h('li', 'bd-row', s.gone ? h('div', 'tk-gone', inner) : h('a', { href: chatHash(host, s.agent), 'data-focus': 'tk-' + agentKey(host, s.agent) }, inner));
  }

  function renderTokens() {
    const main = $('main');
    const page = main.querySelector('.page');
    const top = page ? page.scrollTop : 0;
    const focused = main.contains(document.activeElement) ? document.activeElement.dataset.focus : '';
    const lead = leadBtn();
    const hosts = tokenHosts();
    const got = hosts.map((m) => ({ m, g: TK.got.get(`${TK.days} ${m.id}`) || {} }));
    const have = got.filter((x) => x.g.r);

    const sum = {};
    const byDay = new Map();
    const byModel = new Map();
    const parts = [];
    let sessions = [];
    let count = 0;
    let today = '';
    const usd = { input: 0, cacheWrite: 0, cacheRead: 0, output: 0 };
    const unpriced = new Set();
    let pricesAt = 0;
    let priced = false;
    for (const { m, g: { r } } of have) {
      const own = {};
      if (r.cost) { // a daemon from before prices sends none
        priced = true;
        for (const k of Object.keys(usd)) usd[k] += r.cost[k] || 0;
        for (const x of r.unpriced || []) unpriced.add(x);
        pricesAt = Math.max(pricesAt, r.pricesAtMs || 0);
      }
      for (const d of r.byDay) {
        const t = { ...d.tokens, usd: d.cost };
        addTokens(own, t);
        byDay.set(d.day, addTokens(byDay.get(d.day) || {}, t));
      }
      addTokens(sum, own);
      parts.push({ name: m.name.replace(/\.local$/, ''), title: m.name, t: own });
      for (const x of r.byModel) {
        const key = x.adapter + ' ' + x.model;
        const cur = byModel.get(key) || { name: x.model.replace(/^claude-/, '') || 'unknown model', title: x.model || x.adapter, t: {} };
        addTokens(cur.t, { ...x.tokens, usd: x.cost });
        if ((r.unpriced || []).includes(x.model)) cur.unpriced = true;
        byModel.set(key, cur);
      }
      sessions.push(...r.sessions.map((s) => ({ s, host: m.id })));
      count += r.sessionCount;
      if (r.today > today) today = r.today;
    }
    const most = (x, y) => newTokens(y.t) - newTokens(x.t);
    sessions.sort((x, y) => newTokens(y.s.tokens) - newTokens(x.s.tokens));
    const listed = sessions.length;
    if (!TK.all) sessions = sessions.slice(0, TK_TOP);
    const whole = newTokens(sum);

    const notes = [];
    const counting = have.filter((x) => x.g.r.counting).map((x) => x.m.name);
    if (counting.length) notes.push(`Still counting older sessions on ${counting.join(', ')}: the numbers grow.`);
    const missing = got.filter((x) => x.g.error && !x.g.r);
    const old = missing.filter((x) => x.g.old).map((x) => x.m.name);
    if (old.length) notes.push(`Not included: ${old.join(', ')}. Update fleet there to count them.`);
    const failed = missing.filter((x) => !x.g.old).map((x) => `${x.m.name} (${x.g.error})`);
    if (failed.length) notes.push(`Could not ask ${failed.join(', ')}.`);
    const noPrices = have.filter((x) => !x.g.r.cost).map((x) => x.m.name);
    if (priced && noPrices.length) notes.push(`Not in the worth: ${noPrices.join(', ')}. Update fleet there to price them.`);
    if (unpriced.size) notes.push(`Not in the worth, no price known: ${[...unpriced].map((x) => x || 'unknown model').join(', ')}.`);
    const worth = usd.input + usd.cacheWrite + usd.cacheRead + usd.output;
    const waiting = got.some((x) => !x.g.r && !x.g.error);

    const seg = h('div', { class: 'seg', role: 'group', 'aria-label': 'Period' }, TK_PERIODS.map(([d, text]) => h('button', {
      type: 'button', 'aria-pressed': String(TK.days === d), 'data-focus': 'period-' + d,
      onclick: () => {
        TK.days = d;
        TK.all = false;
        save('fleet.tokenDays', d);
        showTokens();
      },
    }, text)));

    const noted = notes.map((n) => h('p', 'tk-note', n));
    let body;
    if (!have.length && waiting) body = h('p', 'prv-none', 'Loading…');
    else if (!whole) body = [have.length ? h('p', 'prv-none', TK.days === 1 ? 'No session used any today.' : 'No session used any in this time.') : null, noted];
    else {
      body = [
        h('section', { class: 'tk-sum', 'aria-label': 'In all' },
          h('div', 'tk-heroes',
            priced ? h('div', 'tk-hero', h('strong', null, fmtUSD(worth)), h('span', null, 'worth at API prices')) : null,
            h('div', 'tk-hero', h('strong', null, fmtTokens(whole)), h('span', null, 'new tokens in ', plural(count, 'session')))),
          tokenSplit(sum, priced ? usd : null)),
        noted,
        TK.days === 1 ? null : tokenChart(tokenBars(byDay, today, TK.days)),
        h('div', 'tk-cols',
          tokenShares('Models', [...byModel.values()].sort(most), whole),
          parts.length > 1 ? tokenShares('Machines', parts.sort(most), whole) : null),
        h('h2', 'sec-title', 'Sessions', h('span', 'muted', String(count))),
        h('ul', 'list-card prv-list', sessions.map(tokenRow)),
        listed > TK_TOP ? h('button', { type: 'button', class: 'link-btn tk-more', 'data-focus': 'more', onclick: () => {
          TK.all = !TK.all;
          renderTokens();
        } }, TK.all ? `Show the first ${TK_TOP}` : listed < count ? `Show the first ${listed}` : `Show all ${listed}`) : null,
        priced ? h('p', 'tk-note', 'Worth is what these tokens cost at API list prices, not what a plan costs. Prices are Vercel AI Gateway’s, read with the ai CLI',
          pricesAt ? ` on ${MONTH_DAY(new Date(pricesAt))}` : '', '. Surcharges for long prompts are not counted.') : null,
      ];
    }

    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Tokens')) : null,
      h('div', 'page', h('div', 'page-in tk',
        h('div', 'page-h',
          h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Tokens'),
            h('p', 'page-sub', 'What the sessions used, as their agents recorded it')),
          h('div', 'page-acts', seg)),
        body))));
    const p2 = main.querySelector('.page');
    if (p2) p2.scrollTop = top;
    if (focused) main.querySelector(`[data-focus="${CSS.escape(focused)}"]`)?.focus();
  }

  // ---------------------------------------------------------------- devices
  //
  // The fleet's machines (how each is doing, its agent CLIs and their plan
  // usage, its folders) and the apps paired with this one. The sidebar's
  // foot has each machine's dot, name and load; elsewhere a machine is a
  // dot with its name.

  const rootsUI = { q: new Map(), all: new Set(), confirm: '' }; // per machine: filter, all shown; root awaiting removal
  let renaming = null; // the id of the machine whose name is being edited ('' this one), or null
  let renameDraft = ''; // what is typed there: Devices renders again while one types
  const machOpen = load('fleet.machOpen', {}); // server id -> unfolded, where someone chose
  let joinCmd = '';
  let joinTimer = 0;

  function renderDevices() {
    const main = $('main');
    const page = main.querySelector('.page');
    const top = page ? page.scrollTop : 0;
    const focused = main.contains(document.activeElement) ? document.activeElement.dataset.focus : '';
    const ms = machines();
    const up = ms.filter((m) => hostUp(m.state)).length;
    const lead = leadBtn();
    const devs = [...S.devices].sort((x, y) => (y.connected ? 1 : 0) - (x.connected ? 1 : 0) || (x.name || '').localeCompare(y.name || ''));
    const view = h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Devices')) : null,
      h('div', 'page', h('div', 'page-in',
        h('div', 'page-h',
          h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Devices'),
            h('p', 'page-sub', `${up} of ${plural(ms.length, 'machine')} online` + (devs.length ? ` · ${devs.filter((d) => d.connected).length} of ${plural(devs.length, 'paired app')} online` : ''))),
          admin ? h('div', 'page-acts',
            h('a', { class: 'btn', href: '#/tokens' }, icon('chart'), 'Tokens'),
            h('button', { type: 'button', class: 'btn', onclick: openJoin }, icon('plus'), 'Add a machine')) : null),
        netmapSec(ms, devs),
        h('h2', 'sec-title', 'Machines', h('span', 'muted', String(ms.length))),
        ms.map(machineCard),
        h('h2', 'sec-title', 'Paired apps', devs.length ? h('span', 'muted', String(devs.length)) : null),
        devs.length ? h('div', 'list-card', devs.map((d) => h('div', 'app-row',
          h('span', 'mach-ic', icon(/ios|android/.test(d.platform) ? 'phone' : d.platform === 'macos' ? 'laptop' : 'terminal'), h('span', 'dot' + (d.connected ? '' : ' off'))),
          h('div', 'grow', h('div', 'app-name', d.name || d.id), h('div', 'app-sub', PLATFORM[d.platform] || d.platform || 'unknown')),
          d.connected ? h('span', 'app-state on', 'online') : h('span', 'app-state', ['seen ', relTime(d.lastSeenAtMs, '', true)])))) : null,
        h('p', 'hint-box', 'Native apps and the fleet CLI on other computers pair once with ', h('code', null, 'fleet pair'), '. This web app needs no pairing.'))));
    fill(main, view);
    const p2 = main.querySelector('.page');
    if (p2) p2.scrollTop = top;
    if (focused) {
      const el = main.querySelector(`[data-focus="${CSS.escape(focused)}"]`);
      if (el) {
        el.focus();
        if (el.setSelectionRange && el.value) el.setSelectionRange(el.value.length, el.value.length);
      }
    }
    for (const m of ms) if (m.state === 'joined' && admin && !S.peerRoots.has(m.id)) loadPeerRoots(m.id);
    if (admin && ms.some((m) => m.state === 'not_joined')) watchJoin();
  }

  // ------------------------------------------------------------ network map
  //
  // This machine in the middle, the other machines it sees and how it
  // reaches them, and the apps paired with it, drawn by Mermaid in a hidden
  // frame (netmap.js). It is this daemon's view: what the others see among
  // themselves it does not know.

  const netmap = { frame: null, ready: false, want: null, sent: '', done: null, error: '' };

  // netKind is the network an address is on: Tailscale's ranges, else local.
  const netKind = (a) => (/^100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\./.test(a) || /^fd7a:115c:a1e0:/i.test(a) ? 'Tailscale' : 'LAN');

  // mmText quotes s for a Mermaid label: names come from other machines, so
  // everything that could mean something to Mermaid is an entity code.
  const mmText = (s) => String(s).replace(/[^\p{L}\p{N} .:_+-]/gu, (c) => `#${c.codePointAt(0)};`);
  const mmLabel = (...lines) => `"${lines.filter(Boolean).map(mmText).join('<br/>')}"`;

  // themeColor is the CSS variable name as #rrggbb in the theme shown.
  function themeColor(name) {
    const el = h('span');
    el.style.color = `var(${name})`;
    document.body.append(el);
    const rgb = getComputedStyle(el).color.match(/[\d.]+/g) || [0, 0, 0];
    el.remove();
    return '#' + rgb.slice(0, 3).map((v) => Math.round(+v).toString(16).padStart(2, '0')).join('');
  }

  // netmapSource is the chart of machines ms and paired apps devs, and the
  // same in words for those who do not see it.
  function netmapSource(ms, devs) {
    const live = allAgents().filter((x) => !isFinished(x.a));
    const sessions = (m) => (hostUp(m.state) && (admin || m.state === 'self') ? plural(live.filter((x) => x.host === m.id).length, 'live session') : '');
    const self = ms.find((m) => m.state === 'self');
    // A phone has room for two columns: the network goes into the box, not
    // on the line, and the apps go beside the machines.
    const phone = small();
    const lines = ['flowchart LR', `  self[${mmLabel(self.name, 'this machine', sessions(self))}]:::self`];
    const words = [`This machine, ${self.name}.`];
    ms.filter((m) => m !== self).forEach((m, i) => {
      const addrs = (m.peer && m.peer.addrs) || [];
      // The network in use if the daemon knows it, else those it has addresses on.
      const via = { local: 'LAN', tailnet: 'Tailscale' }[m.peer && m.peer.via] || [...new Set(addrs.map(netKind))].sort().join(' + ') || 'network';
      const state = MACHINE_STATE[m.state][1];
      const cls = m.state === 'joined' ? 'up' : m.state === 'not_joined' ? 'warn' : m.state === 'unreachable' ? 'bad' : 'off';
      lines.push(`  m${i}[${mmLabel(m.name, addrs.find((a) => netKind(a) === 'LAN') || addrs[0], phone && via, sessions(m) || state)}]:::${cls}`);
      lines.push(`  self ${m.state === 'joined' ? '---' : '-.-'}${phone ? '' : `|${mmLabel(via)}|`} m${i}`);
      words.push(`${m.name}: ${state}, over ${via}.`);
    });
    if (devs.length) {
      lines.push(`  subgraph apps[${mmLabel('Paired apps')}]`);
      devs.forEach((d, i) => lines.push(`    a${i}(${mmLabel(d.name || d.id, PLATFORM[d.platform] || d.platform)}):::${d.connected ? 'up' : 'off'}`));
      lines.push('  end');
      devs.forEach((d, i) => {
        const line = d.connected ? '---' : '-.-';
        lines.push(phone ? `  self ${line} a${i}` : `  a${i} ${line} self`);
      });
      words.push(`Paired apps: ${devs.map((d) => `${d.name || d.id} (${d.connected ? 'online' : 'offline'})`).join(', ')}.`);
    }
    const c = Object.fromEntries(['bg', 'bg-surface', 'bg-raised', 'fg', 'fg-3', 'line', 'line-ctl', 'green', 'warn', 'red'].map((n) => [n, themeColor('--' + n)]));
    const style = (name, stroke, more = '') => lines.push(`  classDef ${name} fill:${c['bg-raised']},stroke:${stroke},color:${c.fg}${more}`);
    style('self', c.fg, ',stroke-width:2.5px');
    style('up', c.green, ',stroke-width:1.5px');
    style('warn', c.warn, ',stroke-width:1.5px');
    style('bad', c.red, ',stroke-width:1.5px');
    style('off', c['line-ctl'], ',stroke-dasharray:4 3');
    const config = {
      look: 'classic',
      flowchart: { wrappingWidth: 320, nodeSpacing: 16, rankSpacing: phone ? 30 : 90, padding: 10 },
      fontFamily: getComputedStyle(document.body).fontFamily,
      themeVariables: {
        fontSize: '14px', background: c.bg, primaryColor: c['bg-raised'], primaryTextColor: c.fg, primaryBorderColor: c['line-ctl'],
        lineColor: c['line-ctl'], textColor: c['fg-3'], edgeLabelBackground: c.bg, clusterBkg: c.bg, clusterBorder: c.line, titleColor: c['fg-3'],
      },
    };
    return { source: lines.join('\n'), config, words: words.join(' ') };
  }

  // drawNetmap asks the frame for the chart wanted, once it is there.
  function drawNetmap() {
    const { want, frame } = netmap;
    const key = want && JSON.stringify([want.source, want.config]);
    if (!netmap.ready || !want || netmap.sent === key) return;
    netmap.sent = key;
    frame.contentWindow.postMessage({ type: 'netmap', key, source: want.source, config: want.config }, location.origin);
  }

  // The frame's "ready" is told apart by its window. Its drawing is matched
  // by what was asked for instead: WebKit does not name the frame as the
  // source of a message it posts once Mermaid is done.
  addEventListener('message', (ev) => {
    if (!netmap.frame || ev.origin !== location.origin || !ev.data) return;
    if (ev.data.type === 'netmap-ready' && ev.source === netmap.frame.contentWindow) {
      netmap.ready = true;
      netmap.sent = '';
      return drawNetmap();
    }
    if (ev.data.type !== 'netmap' || ev.data.key !== netmap.sent) return;
    netmap.error = ev.data.error || '';
    if (!ev.data.error) netmap.done = ev.data;
    if (U.view === 'devices') renderDevices();
  });

  function netmapSec(ms, devs) {
    // Outside the view, which is built anew each time: moving a frame
    // reloads it. Off screen rather than hidden, so text can be measured.
    if (!netmap.frame) {
      netmap.frame = h('iframe', { class: 'netmap-frame', src: '/netmap.html', title: 'Network map renderer', 'aria-hidden': 'true', tabindex: '-1' });
      document.body.append(netmap.frame);
    }
    netmap.want = netmapSource(ms, devs);
    drawNetmap();
    let body = h('p', 'netmap-note', netmap.error ? `Could not draw the network: ${netmap.error}` : 'Drawing the network…');
    if (netmap.done && !netmap.error) {
      body = h('img', { src: netmap.done.url, width: netmap.done.width, height: netmap.done.height, alt: netmap.want.words });
    }
    return h('section', { class: 'netmap-sec', 'aria-label': 'Network' },
      h('h2', 'sec-title', 'Network', h('span', 'muted', 'as this machine sees it')),
      h('div', 'netmap', body),
      h('p', 'netmap-key', 'Solid line: in this fleet, or an app online. Dotted: not.'));
  }

  const PLATFORM = { macos: 'macOS', ios: 'iOS', ipados: 'iPadOS', linux: 'Linux', windows: 'Windows', android: 'Android' };

  // shortCPU drops trademarks, "CPU", core counts and the clock from a
  // CPU's name: "Intel(R) Core(TM) i7-7700K CPU @ 4.20GHz" is "Intel Core
  // i7-7700K".
  const shortCPU = (m) => (m || '').replace(/\((?:R|TM|C)\)/gi, '').replace(/@.*$/, '')
    .replace(/\b(?:CPU|Processor|\d+-Core)\b/gi, '').replace(/\s+/g, ' ').trim();

  // meter is a reading as a bar: amber from warn percent, red from full.
  // meter is a labelled bar; at, when its limit resets, goes under the
  // value on phones.
  function meter(text, pct, value, warn, full, title, at) {
    const level = pct >= full ? 'full' : pct >= warn ? 'warn' : '';
    const bar = h('span', 'meter-fill ' + level);
    bar.style.width = Math.max(1.5, Math.min(100, pct)) + '%';
    return h('div', { class: 'meter', title },
      h('span', 'meter-l', text),
      h('span', { class: 'meter-bar', role: 'img', 'aria-label': `${text}: ${value}` + (at ? `, resets ${at}` : '') }, bar),
      h('span', 'meter-v' + (level === 'full' ? ' full' : ''), value, at ? h('span', 'meter-at', h('span', 'meter-sep', ' · '), at) : null));
  }

  // USAGE_STALE_MS: usage or stats older than this are marked with when
  // they were read.
  const USAGE_STALE_MS = 10 * 60000;

  // machineStats is what a machine's closed card says: its live sessions,
  // the fullest plan limit of each agent CLI, and how loaded it is.
  function machineStats(live, s, usage) {
    const stat = (label, value, pct, warn, full, title) => h('span', { class: 'mstat' + (pct >= full ? ' full' : pct >= warn ? ' warn' : ''), title },
      h('span', 'mstat-l', label), h('strong', null, value));
    const share = (part, whole) => (whole > 0 ? (100 * part) / whole : 0);
    const out = [stat(live === 1 ? 'Session' : 'Sessions', String(live), 0, 1, 1)];
    for (const a of usage || []) {
      const top = (a.limits || []).reduce((x, l) => (!x || l.percent > x.percent ? l : x), null);
      if (top) out.push(stat(a.name || a.id, Math.round(top.percent) + '%', top.percent, 70, 90, `${top.label}: ${Math.round(top.percent)}% used` + (top.resetsAtMs ? `, resets ${new Date(top.resetsAtMs).toLocaleString()}` : '')));
    }
    if (!s) return out;
    if (s.cpus) {
      const busy = share(s.load[0], s.cpus);
      out.push(stat('Load', Math.round(busy) + '%', busy, 100, 150, `load ${s.load[0].toFixed(2)} on ${s.cpus} CPUs`));
    }
    if (s.memoryTotal) {
      const pct = share(s.memoryTotal - s.memoryAvailable, s.memoryTotal);
      out.push(stat('Memory', Math.round(pct) + '%', pct, 80, 90, `${fmtIEC(s.memoryAvailable)} of ${fmtIEC(s.memoryTotal)} available`));
    }
    // Swap only when it is nearly full: otherwise it says nothing.
    const swap = share(s.swapUsed, s.swapTotal);
    if (swap >= 80) out.push(stat('Swap', Math.round(swap) + '%', swap, 80, 90, `${fmtIEC(s.swapUsed)} used of ${fmtIEC(s.swapTotal)}`));
    const disks = (s.disks || []).map((d) => ({ d, pct: share(d.used, d.used + d.available) })).sort((x, y) => y.pct - x.pct);
    if (disks.length) out.push(stat('Disk', Math.round(disks[0].pct) + '%', disks[0].pct, 80, 90, `${disks[0].d.mount}: ${fmtIEC(disks[0].d.available)} free`));
    return out;
  }

  // machineCard is one machine of the list, which folds: closed it shows
  // machineStats, open everything else. Until someone chooses, the first
  // one is open, and any that waits to join.
  function machineCard(m, i) {
    const p = m.peer || {};
    const s = admin ? S.host.get(m.id === '' ? (S.server && S.server.id) : m.id) : null;
    const usage = admin ? S.usage.get(m.id === '' ? (S.server && S.server.id) : m.id) : null;
    const up = hostUp(m.state);
    const mac = s ? /mac/i.test(s.osName || '') : (S.server && m.state === 'self' && S.server.os === 'darwin');
    const addrs = (p.addrs || []).map((a) => hostPort(a, p.port));
    const spec = [];
    if (s) {
      spec.push(s.osName, shortCPU(s.cpuModel), s.cpus ? `${s.cpus} CPUs` : '', s.memoryTotal ? fmtIEC(s.memoryTotal) : '', s.bootedAtMs ? 'up ' + upFor(Date.now() - s.bootedAtMs) : '');
      if (s.readAtMs && Date.now() - s.readAtMs >= USAGE_STALE_MS) spec.push('as of ' + clock(s.readAtMs));
    } else if (m.state === 'self' && S.server) spec.push(`${S.server.os || '?'}/${S.server.arch || '?'}`);
    if (addrs.length) spec.push(addrs[0]);
    const url = !m.peer || p.self ? '' : peerURL(p);
    const live = allAgents().filter((x) => x.host === m.id && !isFinished(x.a)).length;
    const star = starred(m.id);
    const canLabel = admin && (m.id || m.state === 'self');
    const key = m.id || (S.server && S.server.id) || '';
    const open = machOpen[key] ?? (i === 0 || m.state === 'not_joined');
    const toggle = () => {
      machOpen[key] = !open;
      save('fleet.machOpen', machOpen);
      renderDevices();
    };
    // A click anywhere on the head folds, except on what does something itself.
    const head = h('div', { class: 'mach-h', onclick: (ev) => { if (!ev.target.closest('button, a, input, form')) toggle(); } },
      h('span', 'mach-ic', icon(mac ? 'laptop' : 'server'), h('span', MACHINE_STATE[m.state][0])),
      h('div', 'mach-id',
        renaming === m.id && canLabel ? renameForm(m) : h('div', 'mach-name',
          canLabel ? h('button', {
            type: 'button', class: 'mach-star' + (star ? ' on' : ''), 'aria-pressed': String(star),
            'aria-label': `Star ${m.name}`, title: star ? 'Starred: listed first. Unstar it' : 'Star it: starred machines are listed first',
            onclick: () => setLabel(m, { star: !star }),
          }, icon('star', star ? 'fill' : null)) : star ? icon('star', 'mach-star-ic fill') : null,
          h('span', 'mach-title', m.name),
          m.name !== m.own ? h('span', { class: 'muted mach-own', title: 'What the machine calls itself' }, m.own) : null,
          canLabel ? iconBtn('pencil', `Rename ${m.name}`, () => {
            renaming = m.id;
            renameDraft = labelOf(m.id).name || '';
            renderDevices();
          }, { cls: 'mach-rename', attrs: { 'data-focus': 'rename-btn-' + m.id } }) : null,
          m.state === 'self' ? h('span', 'chip ok', 'This machine') : null,
          m.state === 'self' && S.server && S.server.version ? h('span', 'chip plain mono', S.server.version) : null,
          !up && m.state !== 'self' ? h('span', 'mach-state ' + (m.state === 'not_joined' ? 'warn' : m.state === 'unreachable' ? 'bad' : ''), MACHINE_STATE[m.state][1]) : null),
        up ? h('div', 'mach-stats', machineStats(live, s, usage)) : null),
      h('div', 'mach-acts',
        admin && up ? h('button', { type: 'button', class: 'btn sm', onclick: () => newIn(m.id, '') }, icon('plus'), 'New session') : null),
      h('button', {
        type: 'button', class: 'icon-btn mach-fold', 'aria-expanded': String(open), 'data-focus': 'fold-' + key,
        'aria-label': `Details of ${m.name}`, title: open ? 'Fold away' : 'Show everything', onclick: toggle,
      }, icon('chevron-down')));
    const out = [head];
    const cls = 'mach' + (up ? '' : m.state === 'not_joined' ? ' warn' : ' off') + (open ? '' : ' shut');
    if (!open) return h('section', { class: cls, 'aria-label': m.name }, out);
    if (m.state === 'not_joined' && admin) {
      out.push(h('div', 'mach-note', h('div', 'join-box',
        h('p', null, 'This machine does not have the fleet key yet. Run this on it once (it starts fleet there if needed):'),
        codeBox(joinCmd || 'loading…', !joinCmd),
        h('p', 'field-hint', 'This page notices by itself. Machines with the same key manage each other, so share it like a password.'))));
      loadJoin();
    } else if (m.state === 'unreachable') {
      out.push(h('p', 'mach-note', 'Seen on the network, but its dashboard does not answer.'));
    } else if (m.state === 'nodash') {
      out.push(h('p', 'mach-note', 'It does not advertise a web dashboard (an older version, or web is off or loopback only), so it cannot be managed from here.'));
    } else if (m.state === 'checking') {
      out.push(h('p', 'mach-note', 'Checking whether it shares the fleet key…'));
    }
    if (up && admin && (s || usage)) out.push(h('div', 'mach-body', healthSec(s), agentsSec(usage)));
    if (up && live) {
      out.push(h('div', 'mach-foot',
        h('span', null, plural(live, 'live session')),
        h('button', { type: 'button', class: 'link-btn', onclick: () => {
          U.groupBy = 'machine';
          save('fleet.groupBy', 'machine');
          renderSideList();
          if (small()) go('#/');
          else toast('The sessions are grouped by machine now');
        } }, 'Show them')));
    }
    if (up && admin) out.push(rootsSec(m), updateSec(m), pullSec(m));
    // What the machine is, and the way to its own dashboard: asked for least.
    if (spec.some(Boolean) || url) {
      out.push(h('div', 'mach-foot',
        h('div', 'mach-spec grow', spec.filter(Boolean).map((t) => h('span', null, t))),
        url ? h('a', { class: 'btn ghost sm', href: url, target: '_blank', rel: 'noopener noreferrer', title: `Open the dashboard of ${m.name}` }, 'Its dashboard', icon('external', 'i-xs')) : null));
    }
    return h('section', { class: cls, 'aria-label': m.name }, out);
  }

  // renameForm edits what the dashboard calls machine m: Enter or Save
  // keeps it, Esc or Cancel leaves it, an empty name is its own again.
  function renameForm(m) {
    const done = (focusBtn) => {
      renaming = null;
      renderDevices();
      if (focusBtn) $('main').querySelector(`[data-focus="${CSS.escape('rename-btn-' + m.id)}"]`)?.focus();
    };
    const input = h('input', {
      type: 'text', class: 'input mach-name-in', value: renameDraft, placeholder: m.own, maxlength: '64',
      'aria-label': `Name for ${m.own}`, 'data-focus': 'rename-' + m.id, autocomplete: 'off', spellcheck: 'false',
      oninput: (ev) => { renameDraft = ev.target.value; },
      onkeydown: (ev) => {
        if (ev.key === 'Escape') {
          ev.preventDefault();
          done(true);
        }
      },
    });
    const form = h('form', { class: 'mach-rename-form', onsubmit: async (ev) => {
      ev.preventDefault();
      const name = input.value.trim().replace(/\s+/g, ' ');
      if (name === (labelOf(m.id).name || '')) return done(true);
      for (const el of form.elements) el.disabled = true;
      const ok = await setLabel(m, { name: name === m.own ? '' : name });
      if (ok) done(true);
      else for (const el of form.elements) el.disabled = false;
    } },
    input,
    h('button', { type: 'submit', class: 'btn primary sm' }, 'Save'),
    h('button', { type: 'button', class: 'btn ghost sm', onclick: () => done(true) }, 'Cancel'),
    h('span', 'field-hint mach-rename-hint', `Only this dashboard uses it. Empty: “${m.own}” again.`));
    setTimeout(() => {
      if (document.activeElement !== input && input.isConnected) {
        input.focus();
        input.select();
      }
    });
    return form;
  }

  // newerRelease: whether release a (v1.2.3) is newer than release b.
  // Development builds are never newer.
  function newerRelease(a, b) {
    const re = /^v(\d+)\.(\d+)\.(\d+)$/;
    const x = re.exec(a || ''), y = re.exec(b || '');
    if (!x || !y) return false;
    for (let i = 1; i <= 3; i++) if (+x[i] !== +y[i]) return +x[i] > +y[i];
    return false;
  }

  // updateSec: whether the machine's daemon updates itself, and what it
  // found. Turning it off, or updating now, asks the daemon.
  function updateSec(m) {
    const id = m.id === '' ? (S.server && S.server.id) : m.id;
    const u = S.update.get(id);
    if (!u) return null;
    const newer = !u.installed && newerRelease(u.latest, u.version);
    const sub = u.installed ? `${u.installed} is installed. fleet restarts on it once no agent is working; the sessions keep running.`
      : newer && u.error ? `${u.latest} is out, but the update failed: ${u.error}`
        : newer ? `${u.latest} is out (this is ${u.version}).`
          : u.unsupported ? `Not on this machine: ${u.unsupported}.`
            : u.error ? `${u.version}. Could not check for updates: ${u.error}`
              : u.latest ? `${u.version} is the newest release.`
                : u.auto ? `${u.version}. Checks for new releases every 6 hours.`
                  : `${u.version}. New releases are not installed.`;
    const sw = h('input', {
      type: 'checkbox', class: 'switch', checked: u.auto, 'aria-label': 'Automatic updates on ' + m.name,
      onchange: (ev) => postUpdate(m, id, { auto: ev.target.checked }, ev.target),
    });
    const now = u.unsupported || u.installed ? null
      : newer ? h('button', { type: 'button', class: 'btn sm', onclick: (ev) => postUpdate(m, id, { install: true }, ev.currentTarget) }, icon('refresh'), 'Update now')
        : h('button', { type: 'button', class: 'btn ghost sm', onclick: (ev) => postUpdate(m, id, { check: true }, ev.currentTarget) }, 'Check now');
    return h('div', 'mach-upd',
      h('label', 'set-row grow', h('div', 'grow', h('div', null, 'Automatic updates'), h('div', 'sub', sub)), sw), now);
  }

  // machineAPI is the start of the admin routes of machine id.
  const machineAPI = (id) => (id === (S.server && S.server.id) ? '/api/' : `/api/hosts/${encodeURIComponent(id)}/`);

  // pullSec: whether sessions starting on the machine are asked to pull
  // first when their branch is behind. Older daemons have no such setting.
  function pullSec(m) {
    const id = m.id === '' ? (S.server && S.server.id) : m.id;
    if (!id) return null;
    if (!S.settings.has(id)) loadSettings(id);
    const s = S.settings.get(id);
    if (!s) return null;
    const sw = h('input', {
      type: 'checkbox', class: 'switch', checked: s.pullOnStart, 'aria-label': 'Pull before a session starts on ' + m.name,
      onchange: async (ev) => {
        ev.target.disabled = true;
        try {
          S.settings.set(id, await api('PUT', machineAPI(id) + 'settings', { pullOnStart: ev.target.checked }));
        } catch (e) {
          toast(`Could not change the setting of ${m.name}: ${e.message}`, 'error');
        }
        renderDevices();
      },
    });
    return h('div', 'mach-upd',
      h('label', 'set-row grow', h('div', 'grow', h('div', null, 'Pull before starting'),
        h('div', 'sub', s.pullOnStart ? 'If a branch is behind its remote, a new session is asked to pull first.' : 'New sessions start on the commits the folder has.')), sw));
  }

  async function loadSettings(id) {
    S.settings.set(id, S.settings.get(id) || null); // asked: once per view of it
    try {
      S.settings.set(id, await background(id === (S.server && S.server.id) ? '' : id, machineAPI(id) + 'settings'));
    } catch (e) {
      if (e.status !== 404 && !S.settings.get(id)) S.settings.delete(id);
      return;
    }
    if (U.view === 'devices') renderDevices();
  }

  async function postUpdate(m, id, body, el) {
    el.disabled = true;
    if (body.install || body.check) el.lastChild.textContent = body.install ? 'Updating…' : 'Checking…';
    try {
      const r = await api('POST', machineAPI(id) + 'update', body);
      S.update.set(id, r.update);
      if ((body.install || body.check) && r.update.error) toast(`Could not ${body.install ? 'update' : 'check'} ${m.name}: ${r.update.error}`, 'error');
      else if (body.install && r.update.installed) toast(`${m.name} restarts on ${r.update.installed} once no agent is working`);
    } catch (e) {
      toast(`Could not change the updates of ${m.name}: ${e.message}`, 'error');
    }
    renderDevices();
  }

  function healthSec(s) {
    if (!s) return h('div', 'mach-sec', h('h3', 'sec-h', 'Health'), h('p', 'ag-none', 'Not read yet.'));
    const share = (part, whole) => (whole > 0 ? (100 * part) / whole : 0);
    const busy = share(s.load[0], s.cpus);
    const used = s.memoryTotal - s.memoryAvailable;
    return h('div', 'mach-sec',
      h('h3', 'sec-h', 'Health'),
      meter('Load', busy, s.load[0].toFixed(2), 100, 150, `load ${s.load.map((l) => l.toFixed(2)).join(' · ')} over 1, 5 and 15 minutes, on ${s.cpus} CPUs (${Math.round(busy)}% busy)`),
      s.memoryTotal ? meter('Memory', share(used, s.memoryTotal), Math.round(share(used, s.memoryTotal)) + '%', 80, 90, `${fmtIEC(used)} used of ${fmtIEC(s.memoryTotal)}, ${fmtIEC(s.memoryAvailable)} available`) : null,
      s.swapTotal ? meter('Swap', share(s.swapUsed, s.swapTotal), Math.round(share(s.swapUsed, s.swapTotal)) + '%', 80, 90, `${fmtIEC(s.swapUsed)} used of ${fmtIEC(s.swapTotal)}`) : null,
      (s.disks || []).map((d) => {
        const pct = share(d.used, d.used + d.available); // as df counts it: of what users may fill
        return meter('Disk ' + (d.mount === '/' ? '/' : baseName(d.mount)), pct, Math.round(pct) + '%', 80, 90, `${d.mount}: ${fmtIEC(d.used)} used of ${fmtIEC(d.total)}, ${fmtIEC(d.available)} free`);
      }),
      linkRow(s.link));
  }

  const fmtMbit = (bps) => (bps < 10e6 ? (bps / 1e6).toFixed(1) : String(Math.round(bps / 1e6)));

  // linkRow is the machine's internet connection as it was last tested.
  function linkRow(l) {
    if (!l) return null;
    const way = (arrow, says, bps) => [h('span', { 'aria-hidden': 'true' }, arrow + ' '), h('span', 'sr-only', says + ' '), h('strong', null, fmtMbit(bps)), ' '];
    return h('div', { class: 'meter net', title: `Internet: ${fmtMbit(l.downBps)} Mbit/s down, ${fmtMbit(l.upBps)} Mbit/s up, tested ${new Date(l.testedAtMs).toLocaleString()} against speed.cloudflare.com` },
      h('span', 'meter-l', 'Network'),
      h('span', 'meter-net', way('↓', 'down', l.downBps), way('↑', 'up', l.upBps), 'Mbit/s'),
      h('span', 'meter-v', clock(l.testedAtMs)));
  }

  function agentsSec(list) {
    if (!list) return h('div', 'mach-sec', h('h3', 'sec-h', 'Agents and plan usage'), h('p', 'ag-none', 'Not read yet.'));
    return h('div', 'mach-sec',
      h('h3', 'sec-h', 'Agents and plan usage'),
      list.map((a) => h('div', 'ag',
        h('div', 'ag-h', logo(a.id), a.name || a.id, a.version ? h('span', 'muted', a.version) : null, a.plan ? h('span', 'chip', a.plan) : null),
        a.account ? h('div', { class: 'ag-acct', title: 'Signed in as ' + a.account.email + (a.account.org ? ' (' + a.account.org + ')' : '') },
          h('span', 'trunc', a.account.email), a.account.org ? h('span', 'muted', a.account.org) : null) : null,
        !a.available ? h('p', 'ag-none', a.reason || 'Not installed')
          : a.limits && a.limits.length ? [a.limits.map((l) => meter(l.label, l.percent, `${Math.round(l.percent)}%`, 70, 90,
            `${l.label}: ${Math.round(l.percent)}% used` + (l.resetsAtMs ? `, resets ${new Date(l.resetsAtMs).toLocaleString()}` : ''), l.resetsAtMs ? clock(l.resetsAtMs) : '')),
          a.asOfMs && Date.now() - a.asOfMs >= USAGE_STALE_MS ? h('p', 'ag-none', 'as of ' + clock(a.asOfMs)) : null]
            : a.noUsage ? (a.account ? null : h('p', 'ag-none', 'Account unknown'))
              : h('p', 'ag-none', a.error ? 'Usage unknown: ' + a.error : 'No plan limits'))));
  }

  function rootsSec(m) {
    const roots = m.id ? S.peerRoots.get(m.id) : S.roots;
    const box = h('div', 'roots');
    const add = h('button', { type: 'button', class: 'btn sm', onclick: () => openRootPicker(m.id) }, icon('folder-plus'), 'Add folder');
    if (!roots) {
      box.append(h('div', 'roots-h', h('h3', 'sec-h', 'Folders'), add), h('p', 'roots-loading', 'Loading…'));
      return box;
    }
    const q = (rootsUI.q.get(m.id) || '').toLowerCase();
    const words = q.split(/\s+/).filter(Boolean);
    const many = roots.length > 6;
    const found = roots.filter((r) => words.every((w) => (r.name + ' ' + shortPath(r.path)).toLowerCase().includes(w)));
    const all = rootsUI.all.has(m.id);
    const shown = q || all || !many ? found : found.slice(0, 6);
    const filter = many ? h('label', 'search', icon('search', 'i-sm'), h('input', {
      type: 'search', placeholder: 'Filter folders', 'aria-label': 'Filter folders on ' + m.name, value: rootsUI.q.get(m.id) || '', 'data-focus': 'roots-q-' + m.id,
      oninput: (ev) => {
        rootsUI.q.set(m.id, ev.target.value);
        renderDevices();
      },
    })) : null;
    box.append(h('div', 'roots-h', h('h3', 'sec-h', `Folders · ${roots.length}`), filter, add), workRow(m));
    if (!roots.length) box.append(h('p', 'roots-loading', 'No folders yet: agents can only start inside one.'));
    for (const r of shown) box.append(rootRow(m, r));
    if (q && !found.length) box.append(h('p', 'roots-loading', `No folder matches “${q}”.`));
    if (many && !q) box.append(h('button', { type: 'button', class: 'roots-more', 'aria-expanded': String(all), onclick: () => {
      if (all) rootsUI.all.delete(m.id);
      else rootsUI.all.add(m.id);
      renderDevices();
    } }, all ? 'Show fewer' : `Show all ${roots.length} folders`));
    return box;
  }

  // workRow is the machine's work folder, where folder pickers open and
  // new folders go. Older daemons have none.
  function workRow(m) {
    const work = m.id ? S.peerWork.get(m.id) : S.workDir;
    if (!work) return null;
    return h('div', 'root-row work-row',
      h('div', 'root-main',
        h('div', 'root-name', h('span', 'trunc', 'Work folder'), h('span', 'muted', 'pickers open here, new folders go here')),
        h('div', { class: 'root-path', title: work }, shortPath(work))),
      h('div', 'root-acts', h('button', { type: 'button', class: 'btn ghost sm', 'aria-label': 'Change the work folder of ' + m.name, onclick: () => openRootPicker(m.id, null, true) }, 'Change')));
  }

  function rootRow(m, r) {
    const key = m.id + '\0' + r.name;
    const confirming = rootsUI.confirm === key;
    return h('div', 'root-row',
      h('div', 'root-main',
        h('div', 'root-name', h('span', 'trunc', r.name),
          folderGroup(m.id, r.path) ? groupTag(folderGroup(m.id, r.path)) : null,
          r.trust ? h('span', { class: 'trust', title: 'Agents skip the “Do you trust this folder?” prompt' }, 'trusted') : null,
          r.adapters && r.adapters.length ? h('span', 'muted mono', r.adapters.join(' · ')) : null),
        h('div', { class: 'root-path', title: r.path }, shortPath(r.path))),
      confirming
        ? h('div', 'root-confirm', h('span', null, 'Remove? Running agents keep going.'),
          h('button', { type: 'button', class: 'btn sm', 'data-focus': 'keep-' + key, onclick: () => { rootsUI.confirm = ''; renderDevices(); } }, 'Keep'),
          h('button', { type: 'button', class: 'btn danger sm', 'data-focus': 'remove-' + key, onclick: () => removeRoot(m.id, r.name) }, 'Remove'))
        : h('div', 'root-acts',
          iconBtn('plus', `New session in ${r.name}`, () => newIn(m.id, r.path)),
          iconBtn('layers', `Put ${r.name} in a folder group`, (ev) => folderGroupMenu(ev.currentTarget, m.id, r.path, r.name), { attrs: { 'aria-haspopup': 'menu', 'aria-expanded': 'false' } }),
          iconBtn('pencil', `Edit ${r.name}`, () => openRootPicker(m.id, r)),
          iconBtn('trash', `Remove ${r.name}`, () => {
            rootsUI.confirm = key;
            renderDevices();
            setTimeout(() => $('main').querySelector(`[data-focus="${CSS.escape('remove-' + key)}"]`)?.focus());
          })));
  }

  async function loadPeerRoots(id) {
    if (!id) return;
    S.peerRoots.set(id, null);
    try {
      const r = await api('GET', `/api/hosts/${encodeURIComponent(id)}/roots`);
      S.peerRoots.set(id, (r && r.roots) || []);
      S.peerWork.set(id, (r && r.workDir) || '');
    } catch {
      S.peerRoots.delete(id);
      return;
    }
    if (U.view === 'devices') renderDevices();
  }

  async function removeRoot(host, name) {
    rootsUI.confirm = '';
    try {
      await api('DELETE', (host ? `/api/hosts/${encodeURIComponent(host)}/` : '/api/') + 'roots/' + encodeURIComponent(name));
      toast(`Removed the folder ${name}`);
      if (host) loadPeerRoots(host);
    } catch (e) {
      toast(`Could not remove ${name}: ${e.message}`, 'error');
    }
    if (U.view === 'devices') renderDevices();
  }

  // codeBox is a command to copy.
  function codeBox(text, disabled) {
    const code = h('code', null, text);
    return h('div', 'codebox', code, h('button', { type: 'button', class: 'btn ghost sm', disabled, onclick: (ev) => copyText(code.textContent, ev.currentTarget) }, 'Copy'));
  }

  async function loadJoin() {
    if (joinCmd || !admin) return joinCmd;
    try {
      const r = await api('GET', '/api/join');
      joinCmd = (r && r.command) || '';
    } catch {
      return '';
    }
    if (U.view === 'devices') renderDevices();
    if (dialogShows('join')) openJoin();
    return joinCmd;
  }

  // watchJoin asks the machines without the fleet key again every few
  // seconds while Devices shows them, and loads one once it joined.
  function watchJoin() {
    if (joinTimer) return;
    joinTimer = setTimeout(async () => {
      joinTimer = 0;
      if (U.view !== 'devices' || !admin) return;
      for (const m of machines()) {
        if (m.state !== 'not_joined') continue;
        if (await checkHost(m.id) === 'joined') toast(`${m.name} joined the fleet`);
      }
      if (U.view === 'devices' && machines().some((m) => m.state === 'not_joined')) watchJoin();
    }, 3000);
  }

  function openJoin() {
    loadJoin();
    let shown = false;
    const masked = () => joinCmd.replace(/(--join\s+)(\S+)/, (all, a, k) => a + '•'.repeat(Math.min(24, k.length)));
    const code = h('code', null, joinCmd ? masked() : 'loading…');
    const install = 'curl -fsSL https://raw.githubusercontent.com/floscom/fleet/main/install.sh | sh';
    openDialog({
      id: 'join',
      title: 'Add a machine',
      sub: 'Machines with the same fleet key find each other on the network and over Tailscale, and show up here.',
      body: h('ol', 'steps-list',
        h('li', null, h('div', null, 'Install fleet on it:'), codeBox(install)),
        h('li', null, h('div', null, 'Start it with this fleet’s key, and the folders agents may use:'),
          h('div', 'codebox', code,
            iconBtn('eye', 'Show the key', () => {
              shown = !shown;
              code.textContent = joinCmd ? (shown ? joinCmd : masked()) : 'loading…';
            }),
            h('button', { type: 'button', class: 'btn ghost sm', disabled: !joinCmd, onclick: (ev) => copyText(joinCmd + ' --root ~/code', ev.currentTarget) }, 'Copy'))),
        h('li', null, 'It appears on this page within a few seconds. The key works like a password: share it only with your machines.')),
      foot: [h('button', { type: 'button', class: 'btn primary', onclick: closeDialog }, 'Done')],
    });
  }

  // ------------------------------------------------------------------ teams
  //
  // Teams (docs/TEAMS.md): skills shared with other people's fleets through
  // a hub. A team lives on the daemon it was joined on, so this view talks
  // to /api/teams here only, and asks again every TEAM_POLL_MS while it
  // shows.

  const TEAM_POLL_MS = 20000;
  const TM = { teams: null, error: '', off: '', loading: false, timer: 0 };

  const teamAPI = (t, path) => '/api/teams/' + encodeURIComponent(t.id) + (path ? '/' + path : '');

  // hubHost is the host of a hub's address, for display.
  function hubHost(url) {
    try {
      return new URL(url).host;
    } catch {
      return url || '';
    }
  }

  const longDate = (ms) => new Date(ms).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' });

  async function loadTeams() {
    clearTimeout(TM.timer);
    TM.timer = 0;
    if (!admin || U.view !== 'teams' || TM.loading) return;
    TM.loading = true;
    try {
      const r = await api('GET', '/api/teams');
      TM.teams = (r && r.teams) || [];
      TM.error = TM.off = '';
    } catch (e) {
      if (e.status === 404) TM.off = e.message;
      else TM.error = e.message;
    }
    TM.loading = false;
    if (U.view !== 'teams') return;
    // A repaint would take an open menu's button away, or a dialog's team.
    if (!MENU && !$('dlg').open) renderTeams();
    if (!document.hidden) TM.timer = setTimeout(loadTeams, TEAM_POLL_MS);
  }

  function setTeam(v) {
    if (!v || !TM.teams) return;
    const i = TM.teams.findIndex((t) => t.id === v.id);
    if (i >= 0) TM.teams[i] = v;
    else TM.teams.push(v);
  }

  // teamBusy shows that btn works on it (a spinner, and text unless it is
  // an icon button) and returns what puts it back.
  function teamBusy(btn, text) {
    const kids = [...btn.childNodes];
    btn.disabled = true;
    btn.setAttribute('aria-busy', 'true');
    btn.replaceChildren(h('span', 'spin'), btn.classList.contains('icon-btn') ? '' : text);
    return () => {
      btn.replaceChildren(...kids);
      btn.disabled = false;
      btn.removeAttribute('aria-busy');
    };
  }

  // teamOp asks the daemon for a change to team t: o.path (POST, or
  // o.method) with o.body; o.btn shows it is busy with o.text. Success
  // toasts o.ok, failure what o.fail could not do.
  async function teamOp(t, o) {
    const undo = o.btn && o.btn.isConnected ? teamBusy(o.btn, o.text || 'Working…') : null;
    try {
      const r = await api(o.method || 'POST', teamAPI(t, o.path), o.body);
      setTeam(r && r.team);
    } catch (e) {
      if (undo) undo();
      toast(`Could not ${o.fail}: ${e.message}`, 'error');
      return false;
    }
    if (o.ok) toast(o.ok);
    if (U.view === 'teams') renderTeams();
    return true;
  }

  function renderTeams() {
    const main = $('main');
    if (!admin) return lockedView(main);
    if (TM.teams === null && !TM.off && !TM.error) loadTeams();
    const page = main.querySelector('.page');
    const top = page ? page.scrollTop : 0;
    const focused = main.contains(document.activeElement) ? document.activeElement.dataset.focus : '';
    const lead = leadBtn();
    const teams = TM.teams || [];
    const acts = (primary) => [
      h('button', { type: 'button', class: 'btn' + (primary ? ' primary' : ''), 'data-focus': 'team-join', onclick: openJoinTeam }, 'Join a team'),
      h('button', { type: 'button', class: 'btn', 'data-focus': 'team-create', onclick: openCreateTeam }, icon('plus'), 'Create a team'),
    ];
    let body;
    if (TM.off) {
      body = h('div', 'no-chat tm-empty', h('span', 'big-ic', icon('users', 'i-lg')), h('h2', null, 'No teams on this machine'), h('p', null, TM.off + '.'));
    } else if (TM.teams === null) {
      body = TM.error
        ? h('div', 'no-chat tm-empty', h('h2', null, 'Could not load the teams'), h('p', null, TM.error),
          h('button', { type: 'button', class: 'btn', onclick: () => { TM.error = ''; loadTeams(); } }, icon('refresh'), 'Try again'))
        : h('p', 'tm-loading', 'Loading…');
    } else if (!teams.length) {
      body = h('div', 'no-chat tm-empty',
        h('span', 'big-ic', icon('users', 'i-lg')),
        h('h2', null, 'Share skills with other people'),
        h('p', null, 'A team passes the skills each member chooses to publish between several people’s fleets, end to end encrypted through a hub.'),
        h('div', 'tm-empty-acts', acts(true)));
    } else {
      body = [TM.error ? h('p', 'tm-stale', `Could not refresh: ${TM.error}`) : null, teams.map(teamCard)];
    }
    fill(main, h('div', 'view',
      lead ? h('div', 'topbar', lead, h('h1', null, 'Teams')) : null,
      h('div', 'page', h('div', 'page-in',
        h('div', 'page-h',
          h('div', null, h('h1', { class: lead ? 'sr-only' : null }, 'Teams'),
            h('p', 'page-sub', teams.length ? `${plural(teams.length, 'team')} · only what you publish leaves this fleet` : 'Skills shared with other people’s fleets')),
          teams.length ? h('div', 'page-acts', acts(false)) : null),
        body))));
    const p2 = main.querySelector('.page');
    if (p2) p2.scrollTop = top;
    if (focused) main.querySelector(`[data-focus="${CSS.escape(focused)}"]`)?.focus();
  }

  const TEAM_STATE = {
    ok: ['dot', ''],
    waiting: ['dot warn', 'waiting for an admin’s fleet'],
    offline: ['dot bad', 'hub offline'],
    removed: ['dot off', 'removed'],
  };

  function teamCard(t) {
    const st = TEAM_STATE[t.status] || TEAM_STATE.offline;
    const joined = t.status === 'ok' || t.status === 'offline';
    const notes = {
      waiting: 'You joined. An admin’s fleet adds this one by itself the next time it is online; the team’s skills show here then.',
      offline: `The hub does not answer${t.error ? ` (${t.error})` : ''}. This is the last state seen; fleet keeps trying.`,
      removed: 'An admin removed this fleet from the team. The skills installed from it stay and no longer update.',
    };
    const out = [h('div', 'mach-h',
      h('span', 'mach-ic', icon('users'), h('span', st[0])),
      h('div', 'mach-id',
        h('div', 'mach-name', h('span', 'trunc', t.name), t.admin ? h('span', 'chip ok', 'Admin') : null,
          st[1] ? h('span', 'mach-state ' + (t.status === 'waiting' ? 'warn' : t.status === 'offline' ? 'bad' : ''), st[1]) : null),
        h('div', 'mach-spec',
          h('span', { class: 'mono', title: t.hub }, hubHost(t.hub)),
          joined ? h('span', null, plural(t.members.length, 'member')) : null,
          h('span', null, t.syncedAtMs ? ['synced ', relTime(t.syncedAtMs, '', true)] : 'not synced yet'))),
      h('div', 'mach-acts',
        t.status === 'removed' ? null : iconBtn('refresh', `Sync ${t.name} now`, (ev) => teamOp(t, { btn: ev.currentTarget, path: 'sync', fail: `sync ${t.name}` }), { attrs: { 'data-focus': 'sync-' + t.id } })))];
    if (notes[t.status]) out.push(h('p', 'mach-note', notes[t.status]));
    if (joined) out.push(teamSkillsSec(t), teamPublishedSec(t), teamMembersSec(t));
    out.push(h('div', 'mach-foot',
      h('span', 'grow', 'You are ', h('strong', null, t.me.name || 'unnamed'), ' here'),
      h('button', { type: 'button', class: 'link-btn danger', 'data-focus': 'leave-' + t.id, onclick: () => confirmLeaveTeam(t) }, t.status === 'removed' ? 'Forget this team' : 'Leave team')));
    return h('section', { class: 'mach' + (t.status === 'removed' ? ' off' : ''), 'aria-label': t.name }, out);
  }

  // ---- the team's skills, by publisher

  function teamSkillsSec(t) {
    const theirs = t.skills.filter((s) => !s.mine);
    const box = h('div', 'tm-sec', h('div', 'tm-sec-h', h('h3', 'sec-h', 'Skills from the team', theirs.length ? h('span', 'n', String(theirs.length)) : null)));
    if (!theirs.length) {
      box.append(h('p', 'tm-none', t.members.length > 1 ? 'Nobody else has published a skill yet.' : 'Nobody else is in the team yet: invite someone to share skills with.'));
      return box;
    }
    const groups = new Map();
    for (const s of theirs) {
      if (!groups.has(s.owner)) groups.set(s.owner, []);
      groups.get(s.owner).push(s);
    }
    for (const list of groups.values()) {
      const owner = list[0].ownerName;
      const left = list.every((s) => s.publisherLeft);
      box.append(h('div', 'tm-grp',
        h('span', 'tm-grp-name trunc', owner),
        h('span', 'muted', left ? 'left the team' : plural(list.length, 'skill')),
        left || t.status !== 'ok' ? null : allBtn(t, owner, 'btn ghost sm')));
      for (const s of list) box.append(teamSkillRow(t, s));
    }
    return box;
  }

  // allBtn subscribes to everything member owner publishes, now and later,
  // or stops it.
  function allBtn(t, owner, cls) {
    const all = t.subscriptions.includes(owner + '/*');
    return h('button', {
      type: 'button', class: cls, 'data-focus': `all-${t.id}-${owner}`,
      title: all ? `Stop taking new skills from ${owner}` : `Take every skill ${owner} publishes, now and later`,
      onclick: (ev) => subscribeAll(t, owner, !all, ev.currentTarget),
    }, all ? 'Unsubscribe from all' : 'Subscribe to all');
  }

  function subscribeAll(t, owner, on, btn) {
    return teamOp(t, {
      btn, text: on ? 'Subscribing…' : 'Unsubscribing…', path: on ? 'subscribe' : 'unsubscribe', body: { ref: owner + '/*' },
      ok: on ? `Subscribed to everything from ${owner}, new skills included` : `No longer subscribed to everything from ${owner}`,
      fail: on ? `subscribe to ${owner}’s skills` : `unsubscribe from ${owner}’s skills`,
    });
  }

  function teamSkillRow(t, s) {
    const renamed = s.installed && s.installed !== s.name;
    const chips = [
      s.installed ? h('span', 'chip ok', icon('check'), renamed ? `Installed as ${s.installed}` : 'Installed') : null,
      s.subscribed && !s.installed && !s.problem ? h('span', 'chip', 'Installing…') : null,
      s.pinned ? h('span', { class: 'chip', title: 'Updates wait until you apply them' }, icon('pin'), 'Pinned') : null,
      s.pending ? h('span', 'chip warn', 'Update waiting') : null,
      s.forked ? h('span', { class: 'chip', title: 'Changed here: your own skill now, it no longer updates' }, `Forked as ${s.forked}`) : null,
      s.publisherLeft ? h('span', { class: 'chip', title: 'Kept as it is: it no longer updates' }, 'Publisher left') : null,
      s.dropped && !s.forked ? h('span', { class: 'chip plain', title: 'Unsubscribed or deleted here: not installed until you subscribe again' }, 'Removed here') : null,
      s.problem ? h('span', 'chip bad', 'Cannot install') : null,
    ];
    const meta = [fmtSize(s.size)];
    if (s.files) meta.push(plural(s.files, 'file'));
    const acts = [];
    if (s.pending) {
      acts.push(h('button', { type: 'button', class: 'btn sm', 'data-focus': 'diff-' + s.bundle, onclick: () => openTeamDiff(t, s) }, 'View diff'));
    }
    if (!s.subscribed && !s.publisherLeft && !s.mine && t.status === 'ok') {
      acts.push(h('button', {
        type: 'button', class: 'btn sm', 'data-focus': 'sub-' + s.bundle,
        onclick: (ev) => teamOp(t, { btn: ev.currentTarget, text: 'Subscribing…', path: 'subscribe', body: { ref: s.ref }, ok: `Subscribed to ${s.name}`, fail: `subscribe to ${s.name}` }),
      }, 'Subscribe'));
    }
    if (s.subscribed || s.installed) {
      acts.push(iconBtn('more', `More for ${s.name}`, (ev) => teamSkillMenu(ev.currentTarget, t, s), { attrs: { 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'data-focus': 'more-' + s.bundle } }));
    }
    return h('div', 'tm-row',
      h('div', 'tm-main',
        h('div', 'tm-name', h('span', 'tm-title', s.name), chips),
        s.description ? h('p', { class: 'tm-desc', title: s.description }, s.description) : null,
        h('div', 'tm-meta', meta.map((m) => h('span', null, m)), s.changedMs ? h('span', null, 'changed ', relTime(s.changedMs, '', true)) : null,
          s.pending ? h('span', null, 'update from ', relTime(s.pending.changedMs, '', true)) : null),
        s.problem ? h('p', 'tm-err', s.problem) : null),
      acts.length ? h('div', 'tm-acts', acts) : null);
  }

  function teamSkillMenu(anchor, t, s) {
    openMenu(anchor, (el, close) => {
      const op = (o) => {
        close();
        teamOp(t, { btn: anchor, ...o });
      };
      if (s.pending) el.append(mi({ icon: 'eye', label: 'View diff', sub: 'What the waiting update changes', onSelect: () => { close(); openTeamDiff(t, s); } }));
      if (s.installed && !s.publisherLeft) {
        el.append(s.pinned
          ? mi({ icon: 'pin', label: 'Unpin', sub: s.pending ? 'Takes the waiting update now, and later ones' : 'Takes updates again', onSelect: () => op({ path: 'pin', body: { ref: s.ref, pin: false }, ok: `${s.name} takes updates again`, fail: `unpin ${s.name}` }) })
          : mi({ icon: 'pin', label: 'Pin', sub: 'Holds updates until you apply them', onSelect: () => op({ path: 'pin', body: { ref: s.ref, pin: true }, ok: `Pinned ${s.name}`, fail: `pin ${s.name}` }) }));
      }
      el.append(mi({ icon: 'x', label: 'Unsubscribe', sub: 'Removes it from your fleet', danger: true, onSelect: () => op({ path: 'unsubscribe', body: { ref: s.ref }, ok: `Unsubscribed from ${s.name}`, fail: `unsubscribe from ${s.name}` }) }));
    }, { label: s.name, alignRight: true });
  }

  // ---- the user's own skills, published

  const PUBLISH_STATE = {
    published: ['chip ok', 'Published'],
    changing: ['chip', 'Sending the change'],
    pending: ['chip warn', 'Not uploaded yet'],
    error: ['chip bad', 'Failed'],
  };

  function teamPublishedSec(t) {
    const info = new Map(t.skills.filter((s) => s.mine).map((s) => [s.name, s]));
    const box = h('div', 'tm-sec', h('div', 'tm-sec-h',
      h('h3', 'sec-h', 'Your published skills', t.published.length ? h('span', 'n', String(t.published.length)) : null),
      t.status === 'ok' ? h('button', { type: 'button', class: 'btn sm', 'data-focus': 'publish-' + t.id, onclick: () => openPublish(t) }, icon('plus'), 'Publish') : null));
    if (!t.published.length) {
      box.append(h('p', 'tm-none', 'Nothing yet. Your skills stay in this fleet until you publish one.'));
      return box;
    }
    for (const p of t.published) {
      const s = info.get(p.skill);
      const st = PUBLISH_STATE[p.status] || PUBLISH_STATE.error;
      box.append(h('div', 'tm-row',
        h('div', 'tm-main',
          h('div', 'tm-name', h('span', 'tm-title', p.skill), h('span', st[0], st[1])),
          s && s.description ? h('p', { class: 'tm-desc', title: s.description }, s.description) : null,
          h('div', 'tm-meta', s ? h('span', null, fmtSize(s.size)) : null, p.changedMs ? h('span', null, 'sent ', relTime(p.changedMs, '', true)) : null),
          p.error ? h('p', 'tm-err', p.error) : null),
        h('div', 'tm-acts', h('button', { type: 'button', class: 'btn ghost sm', 'data-focus': 'unpub-' + p.skill, onclick: () => confirmUnpublish(t, p.skill) }, 'Unpublish'))));
    }
    return box;
  }

  async function openPublish(t) {
    const list = h('div', { class: 'tm-pick', role: 'radiogroup', 'aria-label': 'Your skills' }, h('p', 'tm-none', 'Loading your skills…'));
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const pub = h('button', { type: 'button', class: 'btn primary', disabled: true }, 'Publish');
    let busy = false;
    openDialog({
      id: 'team-publish',
      title: `Publish to ${t.name}`,
      sub: 'Members can subscribe to it, and every later change you make goes to them too, until you unpublish it.',
      body: [list, status],
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), pub],
      canClose: () => !busy,
    });
    let own;
    try {
      own = ((await api('GET', '/api/own-skills')) || {}).skills || [];
    } catch (e) {
      fill(list, h('p', 'tm-err', `Could not list your skills: ${e.message}`));
      return;
    }
    if (!dialogShows('team-publish')) return;
    const done = new Set(t.published.map((p) => p.skill));
    const free = own.filter((s) => !done.has(s.name));
    if (!free.length) {
      fill(list, h('p', 'tm-none', own.length ? 'All your skills are published here already.' : ['No skills of your own yet. Add a skill folder with ', h('code', 'mono', 'fleet skill add <folder>'), '.']));
      return;
    }
    fill(list, free.map((s, i) => h('label', 'tm-opt',
      h('input', { type: 'radio', name: 'team-skill', value: s.name, checked: i === 0 }),
      h('span', 'grow', h('span', 'tm-title', s.name), s.description ? h('span', 'tm-desc', s.description) : null,
        h('span', 'tm-meta', h('span', null, fmtSize(s.size)), h('span', null, 'changed ', relTime(s.changedMs, '', true)))))));
    pub.disabled = false;
    pub.onclick = async () => {
      const name = list.querySelector('input:checked')?.value;
      if (!name || busy) return;
      busy = true;
      const undo = teamBusy(pub, 'Publishing…');
      try {
        const r = await api('POST', teamAPI(t, 'publish'), { skill: name });
        setTeam(r && r.team);
      } catch (e) {
        busy = false;
        undo();
        status.className = 'dlg-status err';
        status.textContent = e.message;
        return;
      }
      busy = false;
      closeDialog();
      toast(`Published ${name} to ${t.name}`);
      if (U.view === 'teams') renderTeams();
    };
  }

  // confirmTeam asks before a change that is hard to take back: o.label
  // on the button (danger), o.run doing it. A failure stays in the dialog.
  function confirmTeam(o) {
    let busy = false;
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const yes = h('button', { type: 'button', class: 'btn danger', disabled: !!o.blocked, onclick: async () => {
      if (busy) return;
      busy = true;
      const undo = teamBusy(yes, o.busy);
      try {
        await o.run();
      } catch (e) {
        busy = false;
        undo();
        status.className = 'dlg-status err';
        status.textContent = e.message;
        return;
      }
      busy = false;
      closeDialog();
      if (o.ok) toast(o.ok);
      if (U.view === 'teams') renderTeams();
    } }, o.label);
    openDialog({
      id: 'team-confirm', title: o.title, sub: o.sub,
      body: [o.body || null, status],
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), yes],
      focus: o.blocked ? null : yes,
      canClose: () => !busy,
    });
  }

  function confirmUnpublish(t, skill) {
    confirmTeam({
      title: `Unpublish ${skill}?`,
      sub: `It leaves ${t.name}, and members who installed it lose it. Your own copy stays.`,
      label: 'Unpublish', busy: 'Unpublishing…', ok: `Unpublished ${skill}`,
      run: async () => setTeam((await api('POST', teamAPI(t, 'unpublish'), { skill })).team),
    });
  }

  // ---- members

  function teamMembersSec(t) {
    const box = h('div', 'tm-sec', h('div', 'tm-sec-h',
      h('h3', 'sec-h', 'Members', h('span', 'n', String(t.members.length))),
      t.admin && t.status === 'ok' ? h('button', { type: 'button', class: 'btn sm', 'data-focus': 'invite-' + t.id, onclick: () => openInvite(t) }, icon('plus'), 'Invite') : null));
    if (t.admin && t.invites.length) {
      const last = Math.max(...t.invites.map((i) => i.expiresMs));
      box.append(h('p', 'tm-none', `${plural(t.invites.length, 'open invite')}, good until ${longDate(last)}. This fleet adds whoever joins with one, while it is online.`));
    }
    for (const m of t.members) {
      const menu = !m.me && t.status === 'ok';
      box.append(h('div', 'tm-row tm-member',
        h('span', { class: 'tm-av', 'aria-hidden': 'true' }, (m.name || '?').slice(0, 1).toUpperCase()),
        h('div', 'tm-main', h('div', 'tm-name', h('span', 'tm-title', m.name || m.id.slice(0, 8)),
          m.me ? h('span', 'chip plain', 'You') : null, m.admin ? h('span', 'chip ok', 'Admin') : null)),
        menu ? h('div', 'tm-acts', iconBtn('more', `More for ${m.name}`, (ev) => memberMenu(ev.currentTarget, t, m), { attrs: { 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'data-focus': 'mem-' + m.id } })) : null));
    }
    return box;
  }

  function memberMenu(anchor, t, m) {
    openMenu(anchor, (el, close) => {
      const all = t.subscriptions.includes(m.name + '/*');
      el.append(mi({ icon: 'download', label: all ? 'Unsubscribe from all' : `Subscribe to all from ${m.name}`, sub: all ? 'Stops taking new skills from them' : 'Everything they publish, now and later', onSelect: () => {
        close();
        subscribeAll(t, m.name, !all, anchor);
      } }));
      if (!t.admin) return;
      el.append(mi({ icon: 'key', label: m.admin ? 'Remove admin' : 'Make admin', sub: m.admin ? 'They can no longer invite or remove members' : 'They can invite and remove members', onSelect: () => {
        close();
        teamOp(t, { btn: anchor, path: `members/${encodeURIComponent(m.id)}/admin`, body: { admin: !m.admin }, ok: m.admin ? `${m.name} is no longer an admin` : `${m.name} is an admin now`, fail: `change ${m.name}’s role` });
      } }));
      el.append(h('div', 'menu-sep'));
      el.append(mi({ icon: 'trash', label: 'Remove from team', danger: true, onSelect: () => {
        close();
        confirmTeam({
          title: `Remove ${m.name} from ${t.name}?`,
          sub: 'Their fleet gets no new team key, and the skills they published leave the team. They can only come back with a new invite.',
          label: 'Remove', busy: 'Removing…', ok: `Removed ${m.name}`,
          run: async () => setTeam((await api('DELETE', teamAPI(t, `members/${encodeURIComponent(m.id)}`))).team),
        });
      } }));
    }, { label: m.name, alignRight: true });
  }

  function openInvite(t) {
    let busy = false;
    let ttl = '7d';
    const seg = h('div', { class: 'seg', role: 'group', 'aria-label': 'Good for' });
    const opts = [['1d', '1 day'], ['7d', '7 days'], ['30d', '30 days']];
    for (const [v, text] of opts) {
      seg.append(h('button', { type: 'button', 'aria-pressed': String(v === ttl), onclick: () => {
        ttl = v;
        seg.querySelectorAll('button').forEach((b, i) => b.setAttribute('aria-pressed', String(opts[i][0] === v)));
      } }, text));
    }
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const body = h('div', 'tm-form', h('div', 'set-row', h('div', 'grow', h('div', null, 'Good for'), h('div', 'sub', 'The link works once, for one person.')), seg), status);
    const make = h('button', { type: 'button', class: 'btn primary', onclick: async () => {
      if (busy) return;
      busy = true;
      const undo = teamBusy(make, 'Creating…');
      let r;
      try {
        r = await api('POST', teamAPI(t, 'invites'), { ttl });
      } catch (e) {
        busy = false;
        undo();
        status.className = 'dlg-status err';
        status.textContent = e.message;
        return;
      }
      busy = false;
      setTeam(r.team);
      fill(body,
        h('div', 'field', h('span', 'field-l', 'Invite link'), codeBox(r.invite)),
        h('p', 'field-hint', `Works once, until ${longDate(r.expiresMs)}.`),
        h('p', 'tm-callout', 'Send it to them directly, in a chat or mail you trust, not through the hub: whoever has it can join. This fleet adds them when they join, so keep it online until then.'));
      fill($('dlg').querySelector('.dlg-f'), h('button', { type: 'button', class: 'btn primary', onclick: closeDialog }, 'Done'));
      if (U.view === 'teams') renderTeams();
    } }, 'Create link');
    openDialog({
      id: 'team-invite',
      title: `Invite someone to ${t.name}`,
      sub: 'They paste the link into Teams on their own fleet’s dashboard, or run fleet team join with it.',
      body,
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), make],
      focus: make,
      canClose: () => !busy,
    });
  }

  function confirmLeaveTeam(t) {
    const gone = t.status === 'removed' || t.status === 'waiting';
    const admins = t.members.filter((m) => m.admin).length;
    const last = !gone && t.admin && admins === 1 && t.members.length > 1;
    confirmTeam({
      title: gone ? `Forget ${t.name}?` : `Leave ${t.name}?`,
      sub: gone ? 'This fleet stops waiting for it. Skills installed from it stay.'
        : 'Skills installed from it stay and no longer update. The skills you published leave the team. Coming back takes a new invite.',
      body: last ? h('p', 'tm-callout warn', 'You are its only admin, and the last admin cannot leave. Make someone else an admin first (Members, the … beside a name).') : null,
      blocked: last,
      label: gone ? 'Forget' : 'Leave', busy: gone ? 'Forgetting…' : 'Leaving…', ok: gone ? `Forgot ${t.name}` : `Left ${t.name}`,
      run: async () => {
        await api('POST', teamAPI(t, 'leave'));
        TM.teams = (TM.teams || []).filter((x) => x.id !== t.id);
      },
    });
  }

  // ---- joining and creating

  // teamForm opens a dialog with fields (label, input, hint) that submit
  // with Enter: send gets their values and returns the new team.
  function teamForm(o) {
    let busy = false;
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const form = h('form', { class: 'tm-form', id: 'team-form', novalidate: true },
      o.fields.map((f) => h('label', 'field', h('span', 'field-l', f.label), f.input, f.hint ? h('span', 'field-hint', f.hint) : null)), status);
    const submit = h('button', { type: 'submit', class: 'btn primary', form: 'team-form' }, o.label);
    form.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      if (busy) return;
      const missing = o.fields.find((f) => f.required && !f.input.value.trim());
      if (missing) {
        status.className = 'dlg-status err';
        status.textContent = `${missing.label} is needed.`;
        missing.input.focus();
        return;
      }
      busy = true;
      const undo = teamBusy(submit, o.busy);
      status.className = 'dlg-status';
      status.textContent = '';
      let v;
      try {
        v = await o.send();
      } catch (e) {
        busy = false;
        undo();
        status.className = 'dlg-status err';
        status.textContent = e.message;
        return;
      }
      busy = false;
      if (TM.teams) setTeam(v);
      else TM.teams = [v];
      closeDialog();
      toast(o.ok(v));
      if (U.view === 'teams') renderTeams();
      else go('#/teams');
    });
    openDialog({
      id: 'team-form', title: o.title, sub: o.sub, body: form,
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), submit],
      focus: touch() ? null : o.fields[0].input,
      canClose: () => !busy,
    });
  }

  // myTeamName is the name this fleet goes by in its teams, to start from.
  const myTeamName = () => ((TM.teams || []).find((t) => t.me && t.me.name) || { me: {} }).me.name || '';

  const teamInput = (attrs) => h('input', { class: 'input', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', ...attrs });

  function nameField() {
    return { label: 'Your name', input: teamInput({ value: myTeamName(), maxlength: 64, autocapitalize: 'words', placeholder: 'e.g. Florian' }), hint: 'How the others see you. Your machines and their names stay private.', required: true };
  }

  function openJoinTeam() {
    const invite = h('textarea', { class: 'input mono', rows: 3, autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', placeholder: 'fleet-team:…' });
    invite.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter' && !ev.shiftKey) {
        ev.preventDefault();
        invite.form.requestSubmit();
      }
    });
    const me = nameField();
    teamForm({
      title: 'Join a team',
      sub: 'Paste the invite link an admin of the team sent you.',
      fields: [{ label: 'Invite link', input: invite, required: true }, me],
      label: 'Join', busy: 'Joining…',
      send: async () => (await api('POST', '/api/teams/join', { invite: invite.value.trim(), me: me.input.value.trim() })).team,
      ok: (v) => (v.status === 'waiting' ? `Joined ${v.name}: an admin’s fleet adds you shortly` : `Joined ${v.name}`),
    });
  }

  function openCreateTeam() {
    const hub = { label: 'Hub address', input: teamInput({ type: 'url', inputmode: 'url', placeholder: 'https://hub.example.com' }), hint: 'A server running fleet hub. It only ever sees encrypted data.', required: true };
    const code = { label: 'Creation code', input: teamInput({ class: 'input mono' }), hint: 'From whoever runs the hub (fleet hub code). Leave it empty on an open hub.' };
    const name = { label: 'Team name', input: teamInput({ maxlength: 64, autocapitalize: 'words', placeholder: 'e.g. codeline' }), required: true };
    const me = nameField();
    teamForm({
      title: 'Create a team',
      sub: 'You become its admin: you invite the others and decide who stays.',
      fields: [hub, code, name, me],
      label: 'Create', busy: 'Creating…',
      send: async () => (await api('POST', '/api/teams', { hub: hub.input.value.trim(), code: code.input.value.trim(), name: name.input.value.trim(), me: me.input.value.trim() })).team,
      ok: (v) => `Created ${v.name}`,
    });
  }

  // ---- a pinned skill's waiting update

  const FILE_STATE = { added: ['chip ok', 'Added'], removed: ['chip bad', 'Removed'], changed: ['chip', 'Changed'] };

  async function openTeamDiff(t, s) {
    let busy = false;
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' }, 'Loading the changes…');
    const body = h('div', 'tm-diff', status);
    const apply = h('button', { type: 'button', class: 'btn primary', disabled: true }, 'Apply update');
    openDialog({
      id: 'team-diff', wide: true,
      title: `Update to ${s.name}`,
      sub: `From ${s.ownerName}. ${s.name} is pinned, so the update waits until you apply it.`,
      body,
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Close'), apply],
      canClose: () => !busy,
    });
    let d;
    try {
      d = (await api('GET', teamAPI(t, 'diff/' + encodeURIComponent(s.bundle)))).diff;
    } catch (e) {
      status.className = 'dlg-status err';
      status.textContent = `Could not load the changes: ${e.message}`;
      return;
    }
    if (!dialogShows('team-diff')) return;
    status.textContent = '';
    fill(body,
      h('p', 'tm-when', 'Installed: ', h('strong', null, longDate(d.fromMs)), h('span', 'muted', ' → '), 'update: ', h('strong', null, longDate(d.toMs))),
      d.files.length ? h('ul', { class: 'tm-files', 'aria-label': 'Files' }, d.files.map((f) => h('li', null,
        h('span', (FILE_STATE[f.status] || FILE_STATE.changed)[0], (FILE_STATE[f.status] || FILE_STATE.changed)[1]),
        h('span', 'mono trunc', f.path), f.binary ? h('span', 'muted', 'binary or large, not shown') : null))) : null,
      d.text ? codeView({ text: d.text, lang: 'diff', label: 'Changes' }) : h('p', 'tm-none', 'No changes to text files.'),
      d.truncated ? h('p', 'field-hint', 'The diff stops here; applying takes all of the update.') : null,
      status);
    apply.disabled = false;
    apply.onclick = async () => {
      if (busy) return;
      busy = true;
      const undo = teamBusy(apply, 'Applying…');
      try {
        setTeam((await api('POST', teamAPI(t, 'apply'), { bundle: s.bundle })).team);
      } catch (e) {
        busy = false;
        undo();
        status.className = 'dlg-status err';
        status.textContent = e.message;
        return;
      }
      busy = false;
      closeDialog();
      toast(`Updated ${s.installed || s.name}; it stays pinned`);
      if (U.view === 'teams') renderTeams();
    };
  }

  // ---- adding or editing a folder (a root): a folder browser over GET
  // .../fs on the machine, then its name, the agents allowed and trust.

  const picker = { host: '', dir: null, seq: 0, loading: false, error: '', busy: false, editing: null, work: false, making: false, adapters: null, roots: null, hidden: false, filter: '', newName: null, els: null };

  const pickerAPI = (path) => (picker.host ? `/api/hosts/${encodeURIComponent(picker.host)}/${path}` : '/api/' + path);
  const pickerRoots = () => (picker.host ? picker.roots || [] : S.roots);
  const rootAt = (path) => pickerRoots().find((r) => r.path === path);

  function rootAround(path) {
    let best = null;
    for (const r of pickerRoots()) {
      const inside = path === r.path || path.startsWith(r.path.endsWith('/') ? r.path : r.path + '/');
      if (inside && (!best || r.path.length > best.path.length)) best = r;
    }
    return best;
  }

  // openRootPicker adds a root on host, edits root, or, with work, chooses
  // the machine's work folder.
  function openRootPicker(host, root, work) {
    if (!admin) return;
    Object.assign(picker, { host: host || '', dir: null, loading: false, error: '', busy: false, editing: root || null, work: !!work, making: false, adapters: null, roots: null, filter: '', newName: null });
    picker.seq++;
    const name = h('input', { class: 'input mono', value: root ? root.name : '', maxlength: 64, autocomplete: 'off', spellcheck: 'false', 'aria-label': 'Name' });
    const trust = h('input', { type: 'checkbox', checked: !!(root && root.trust) });
    const path = h('input', { class: 'input mono', placeholder: '/path/to/folder', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', 'aria-label': 'Folder path' });
    const filter = h('input', { type: 'search', placeholder: 'Filter folders', 'aria-label': 'Filter folders', autocomplete: 'off', spellcheck: 'false' });
    const hidden = h('input', { type: 'checkbox', checked: picker.hidden });
    const crumbs = h('nav', { class: 'crumbs', 'aria-label': 'Current folder' });
    const list = h('div', { class: 'pick-list', role: 'listbox', 'aria-label': 'Folders' });
    const newRow = h('div');
    const places = h('span', 'pr-places');
    const agents = h('div', 'radio-chips');
    const status = h('p', { class: 'dlg-status', role: 'status', 'aria-live': 'polite' });
    const save2 = h('button', { type: 'button', class: 'btn primary', onclick: () => saveRoot() }, root ? 'Save' : 'Add as root');
    picker.els = { name, trust, path, filter, hidden, crumbs, list, newRow, places, agents, status, save: save2 };
    path.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        goToTyped();
      }
    });
    filter.addEventListener('input', () => {
      picker.filter = filter.value.trim().toLowerCase();
      paintPickerList();
    });
    filter.addEventListener('keydown', (ev) => {
      const first = list.querySelector('.mi');
      if (ev.key === 'ArrowDown' && first) {
        ev.preventDefault();
        first.focus();
      } else if (ev.key === 'Enter') {
        ev.preventDefault();
        if (filter.value.trim() && first) first.click();
      } else if (ev.key === 'Backspace' && !filter.value && picker.dir && picker.dir.parent) {
        ev.preventDefault();
        browse(picker.dir.parent);
      }
    });
    list.addEventListener('keydown', (ev) => {
      const items = [...list.querySelectorAll('.mi')];
      const i = items.indexOf(document.activeElement);
      if (ev.key === 'ArrowDown' && i + 1 < items.length) {
        ev.preventDefault();
        items[i + 1].focus();
      } else if (ev.key === 'ArrowUp') {
        ev.preventDefault();
        (i > 0 ? items[i - 1] : filter).focus();
      }
    });
    hidden.addEventListener('change', () => {
      picker.hidden = hidden.checked;
      browse(picker.dir ? picker.dir.path : '');
    });
    openDialog({
      id: 'root',
      wide: true,
      title: work ? 'Work folder' : root ? `Edit ${root.name}` : 'Add a folder',
      sub: work ? `Where the projects live on ${hostName(picker.host)}: folder pickers open here and new folders go here. Agents still start only inside the folders added.`
        : `Agents can start anywhere inside it. A folder on ${hostName(picker.host)}.`,
      body: [
        h('div', 'pop-row', h('label', 'search grow', icon('folder', 'i-sm'), path), h('button', { type: 'button', class: 'btn sm', onclick: goToTyped }, 'Go')),
        h('div', 'pop-row', crumbs, h('span', 'grow'),
          h('button', { type: 'button', class: 'btn ghost sm', onclick: () => { picker.newName = ''; paintNewRow(); } }, icon('folder-plus'), 'New folder'),
          places,
          h('label', 'pr-acts', hidden, 'hidden')),
        newRow,
        h('label', 'search', icon('search', 'i-sm'), filter),
        list,
        work ? null : h('div', 'opt-grid',
          h('span', 'field-l', 'Name'), name,
          h('span', 'field-l', 'Agents'), h('div', null, agents, h('span', 'field-hint', 'None ticked: all of them'))),
        work ? null : h('label', 'check-row warn', trust, h('span', null, h('strong', null, 'Trust this folder. '), 'Agents started here skip Claude Code’s and Codex’s “Do you trust this folder?” prompt, so its own hooks, MCP servers and settings run. Only for code you trust.')),
        status,
      ],
      foot: [h('button', { type: 'button', class: 'btn', onclick: closeDialog }, 'Cancel'), save2],
      focus: touch() ? null : filter,
      canClose: () => !picker.busy,
      onClose: () => {
        picker.seq++;
        picker.els = null;
      },
    });
    browse(root ? root.path : '');
    loadPickerAdapters();
    if (picker.host) loadPickerRoots();
    paintPickerAgents();
  }

  async function browse(path) {
    const seq = ++picker.seq;
    picker.loading = true;
    paintPicker();
    const q = new URLSearchParams();
    if (path) q.set('path', path);
    if (picker.hidden) q.set('hidden', '1');
    let dir = null;
    let err = '';
    try {
      dir = await api('GET', pickerAPI('fs?' + q));
    } catch (e) {
      err = e.message;
      if (picker.host && e.notJoined) setHostState(picker.host, 'not_joined');
    }
    if (seq !== picker.seq || !picker.els) return;
    picker.loading = false;
    picker.error = err;
    if (dir) {
      const moved = !picker.dir || picker.dir.path !== dir.path;
      picker.dir = dir;
      picker.els.path.value = dir.path;
      if (moved) {
        picker.filter = '';
        picker.els.filter.value = '';
        picker.els.list.scrollTop = 0;
      }
    }
    paintPicker();
  }

  function goToTyped() {
    let p = picker.els.path.value.trim();
    if (!p) return;
    if (p === '~' || p.startsWith('~/')) p = ((picker.dir && picker.dir.home) || '') + p.slice(1);
    browse(p);
  }

  async function loadPickerAdapters() {
    const host = picker.host;
    let list = [];
    try {
      const r = await api('GET', pickerAPI('adapters'));
      list = (r && r.adapters) || [];
    } catch {
      // not joined or unreachable: the folder list says so
    }
    if (host !== picker.host || !picker.els) return;
    picker.adapters = list;
    paintPickerAgents();
  }

  async function loadPickerRoots() {
    const host = picker.host;
    try {
      const r = await api('GET', pickerAPI('roots'));
      if (host !== picker.host) return;
      picker.roots = (r && r.roots) || [];
      paintPicker();
    } catch {
      // browse reports it
    }
  }

  function paintPickerAgents() {
    const els = picker.els;
    if (!els) return;
    const was = new Set([...els.agents.querySelectorAll('input:checked')].map((i) => i.value));
    const chosen = was.size ? was : new Set((picker.editing && picker.editing.adapters) || []);
    const list = [...(picker.adapters || [])];
    for (const id of chosen) if (!list.some((a) => a.id === id)) list.push({ id, name: id, available: false });
    fill(els.agents, !picker.adapters ? h('span', 'field-hint', 'Loading…') : list.map((a) =>
      h('label', { title: a.available ? a.name : `${a.name}: not installed here` }, h('input', { type: 'checkbox', value: a.id, checked: chosen.has(a.id) }), a.name || a.id, a.available ? '' : ' · n/a')));
  }

  function paintPicker() {
    const els = picker.els;
    if (!els) return;
    const dir = picker.dir;
    // the crumbs
    const parts = dir ? dir.path.split('/').filter(Boolean) : [];
    fill(els.crumbs, dir ? [h('button', { type: 'button', onclick: () => browse('/') }, '/'),
      parts.map((p, i) => [i ? ' / ' : '', i === parts.length - 1 ? h('span', { 'aria-current': 'location' }, p) : h('button', { type: 'button', onclick: () => browse('/' + parts.slice(0, i + 1).join('/')) }, p)])] : null);
    paintPickerList();
    paintNewRow();
    // the work folder (where an empty path opens) and the home
    const work = dir && dir.work && dir.work !== dir.home ? dir.work : '';
    fill(els.places,
      work ? h('button', { type: 'button', class: 'btn ghost sm', title: 'The work folder: ' + shortPath(work), onclick: () => browse('') }, icon('folder'), baseName(work)) : null,
      h('button', { type: 'button', class: 'btn ghost sm', onclick: () => browse(dir && dir.home ? dir.home : '') }, '~ home'));
    if (picker.work) {
      const st = els.status;
      st.className = 'dlg-status' + (picker.error ? ' err' : '');
      if (picker.error) fill(st, picker.error);
      else if (!dir) fill(st, 'Loading…');
      else fill(st, dir.path === dir.work ? 'This is the work folder now' : ['Uses ', h('span', 'mono', shortPath(dir.path))]);
      els.save.disabled = !dir || picker.loading || picker.busy || (picker.host && hostState(picker.host) === 'not_joined');
      els.save.textContent = picker.busy ? 'Saving…' : 'Use this folder';
      return;
    }
    // what Add does, or what is in the way
    const existing = dir && rootAt(dir.path);
    const conflict = existing && (!picker.editing || existing.name !== picker.editing.name);
    const notJoined = picker.host && hostState(picker.host) === 'not_joined';
    const st = els.status;
    st.className = 'dlg-status';
    if (notJoined) fill(st, `${hostName(picker.host)} does not have this fleet’s key yet.`);
    else if (picker.error) {
      st.className = 'dlg-status err';
      fill(st, picker.error, dir ? ` · still in ${shortPath(dir.path)}` : '');
    } else if (!dir) fill(st, 'Loading…');
    else if (conflict) fill(st, `This folder is already the root “${existing.name}”.`);
    else {
      const around = rootAround(dir.path);
      fill(st, picker.editing ? 'Saves ' : 'Adds ', h('span', 'mono', shortPath(dir.path)), around && around !== existing ? ` · inside the root “${around.name}”, where agents can already start` : '');
    }
    els.name.placeholder = picker.editing ? picker.editing.name : dir ? baseName(dir.path) || 'root' : '';
    els.save.disabled = !dir || picker.loading || picker.busy || !!conflict || notJoined;
    els.save.textContent = picker.editing ? (picker.busy ? 'Saving…' : 'Save') : picker.busy ? 'Adding…' : 'Add as root';
  }

  function paintPickerList() {
    const els = picker.els;
    const dir = picker.dir;
    if (!els) return;
    if (!dir) return fill(els.list, h('p', 'menu-note', picker.loading ? 'Loading…' : picker.error || 'Nothing to show.'));
    const f = picker.filter;
    const shown = f ? dir.entries.filter((e) => e.name.toLowerCase().includes(f)) : dir.entries;
    const items = [];
    if (dir.parent && !f) items.push(mi({ icon: 'chevron-left', label: '..', sub: 'the folder above', onSelect: () => browse(dir.parent) }));
    for (const e of shown) {
      const path = joinPath(dir.path, e.name);
      const r = rootAt(path);
      items.push(mi({ icon: 'folder', label: e.name, right: [e.git ? h('span', 'tag', 'git') : null, r ? h('span', 'trust', 'root: ' + r.name) : null], onSelect: () => browse(path) }));
    }
    if (!shown.length) items.push(h('p', 'menu-note', f ? `No folder matches “${f}”.` : 'No folders here.'));
    if (dir.truncated) items.push(h('p', 'menu-note', `Only the first ${dir.entries.length} folders are listed: filter or type a path.`));
    fill(els.list, items);
  }

  function paintNewRow() {
    const els = picker.els;
    if (!els) return;
    if (picker.newName == null) return fill(els.newRow);
    const input = h('input', { class: 'input mono', placeholder: 'name of the new folder', value: picker.newName, autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', 'aria-label': 'Name of the new folder' });
    const make = async () => {
      const n = input.value.trim();
      const dir = picker.dir;
      if (picker.making || !dir || !n || n.startsWith('/')) return input.focus();
      const host = picker.host;
      picker.making = true;
      try {
        const made = await api('POST', pickerAPI('fs'), { path: joinPath(dir.path, n) });
        if (host === picker.host && picker.els) {
          picker.newName = null;
          picker.els.trust.checked = true;
          browse(made.path);
        }
      } catch (e) {
        picker.error = e.status === 405 ? `${hostName(host)} runs an older fleet: update it to make folders from here` : e.message;
        paintPicker();
      }
      picker.making = false;
    };
    input.addEventListener('input', () => {
      picker.newName = input.value;
    });
    input.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        make();
      } else if (ev.key === 'Escape') {
        ev.preventDefault();
        ev.stopPropagation();
        picker.newName = null;
        paintNewRow();
      }
    });
    fill(els.newRow, h('div', 'pop-row', h('label', 'search grow', icon('folder-plus', 'i-sm'), input),
      h('button', { type: 'button', class: 'btn sm primary', onclick: make }, 'Create'),
      iconBtn('x', 'Cancel the new folder', () => { picker.newName = null; paintNewRow(); })));
    setTimeout(() => input.focus());
  }

  async function saveRoot() {
    const els = picker.els;
    const dir = picker.dir;
    const editing = picker.editing;
    if (picker.work) return saveWorkDir();
    const existing = dir && rootAt(dir.path);
    if (!els || !dir || picker.loading || picker.busy || (existing && (!editing || existing.name !== editing.name))) return;
    const name = els.name.value.trim();
    if (/[/\\]/.test(name)) {
      picker.error = 'A root’s name cannot contain / or \\';
      paintPicker();
      return;
    }
    const adapters = [...els.agents.querySelectorAll('input:checked')].map((i) => i.value);
    const host = picker.host;
    picker.busy = true;
    picker.error = '';
    paintPicker();
    try {
      const r = await api(editing ? 'PUT' : 'POST', pickerAPI('roots' + (editing ? '/' + encodeURIComponent(editing.name) : '')), { path: dir.path, name, adapters, trust: els.trust.checked });
      toast(`${editing ? 'Saved' : 'Added'} ${r.root.name}${host ? ' on ' + hostName(host) : ''} → ${shortPath(r.root.path)}`);
      picker.busy = false;
      closeDialog();
      if (host) loadPeerRoots(host);
      return;
    } catch (e) {
      picker.error = e.message;
    }
    picker.busy = false;
    paintPicker();
  }

  // saveWorkDir makes the folder the picker is in the machine's work
  // folder; the home goes back to none.
  async function saveWorkDir() {
    const dir = picker.dir;
    if (!picker.els || !dir || picker.loading || picker.busy) return;
    const host = picker.host;
    picker.busy = true;
    picker.error = '';
    paintPicker();
    try {
      const r = await api('PUT', pickerAPI('workdir'), { path: dir.path === dir.home ? '' : dir.path });
      toast(`The work folder${host ? ' of ' + hostName(host) : ''} is ${shortPath(r.workDir)}`);
      picker.busy = false;
      closeDialog();
      if (host) loadPeerRoots(host);
      return;
    } catch (e) {
      picker.error = e.status === 404 || e.status === 405 ? `${hostName(host)} runs an older fleet: update it to set its work folder` : e.message;
    }
    picker.busy = false;
    paintPicker();
  }

  // ------------------------------------------------------------------ polls
  //
  // With the admin token: the agents of every other fleet that holds this
  // fleet's key (every 4 s), the workflow runs going on everywhere (3 s),
  // and how each machine and its agent CLIs' plans are doing (a minute), all
  // while the page is visible.

  const REMOTE_POLL_MS = 4000;
  const REMOTE_RETRY_ROUNDS = 5; // not joined or unreachable: ask every 5th round
  const REMOTE_MAX_FAILS = 3; // rounds a failing fleet keeps its agents listed
  const remoteBusy = new Set(); // machines that have not answered yet
  let remoteTimer = 0;
  let remoteRound = 0;

  function scheduleRemote(delay) {
    clearTimeout(remoteTimer);
    if (admin && !PANE) remoteTimer = setTimeout(pollRemote, delay);
  }

  // pollRemote asks every machine on its own: one that takes seconds to
  // answer holds up neither the others' news nor their next round.
  function pollRemote() {
    if (!admin) return;
    scheduleRemote(REMOTE_POLL_MS);
    if (document.hidden) return;
    const round = remoteRound++;
    const hosts = pickerHosts().filter((x) => x.id);
    let gone = false;
    for (const id of [...S.remote.keys()]) {
      if (!hosts.some((x) => x.id === id)) gone = S.remote.delete(id) || gone;
    }
    if (gone) invalidate('agents');
    for (const { id } of hosts) {
      const st = hostStates.get(id);
      if ((st === 'not_joined' || st === 'unreachable') && round % REMOTE_RETRY_ROUNDS) continue;
      if (!remoteBusy.has(id)) askRemote(id);
    }
  }

  async function askRemote(id) {
    remoteBusy.add(id);
    const seen = { tag: (S.remote.get(id) || {}).tag };
    let changed = false;
    try {
      const r = await background(id, `/api/hosts/${encodeURIComponent(id)}/agents`, seen);
      if (!admin) return;
      setHostState(id, 'joined');
      if (r !== UNCHANGED) changed = applyRemote(id, (r && r.agents) || [], seen.tag);
      else if (S.remote.has(id)) S.remote.get(id).fails = 0;
    } catch (e) {
      if (e.notJoined) setHostState(id, 'not_joined');
      else if (e.status === 502 || e.status === 404) setHostState(id, 'unreachable');
      const r = S.remote.get(id);
      if (r && ++r.fails >= REMOTE_MAX_FAILS) changed = S.remote.delete(id);
    } finally {
      remoteBusy.delete(id);
    }
    if (changed) invalidate('agents');
  }

  // applyRemote stores the agent list of fleet host and reports whether it
  // changed. tag is the list's ETag, for the next poll.
  function applyRemote(host, list, tag) {
    const prev = S.remote.get(host);
    const next = new Map(list.map((a) => [a.id, a]));
    S.remote.set(host, { agents: next, fails: 0, tag });
    let changed = !prev || prev.agents.size !== next.size;
    for (const a of next.values()) {
      const old = prev && prev.agents.get(a.id);
      if (!old || !same(old, a)) {
        changed = true;
        chatAgent(host, a);
      } else next.set(a.id, old); // as it was: what is kept about it holds (searchText)
    }
    return changed;
  }

  const WF_POLL_MS = 3000;
  const wfBusy = new Set(); // machines that have not answered yet
  let wfTimer = 0;

  function scheduleWorkflows(delay) {
    clearTimeout(wfTimer);
    if (admin && !PANE) wfTimer = setTimeout(pollWorkflows, delay);
  }

  // pollWorkflows asks this fleet and every joined one, each on its own,
  // for the runs going on.
  function pollWorkflows() {
    if (!admin) return;
    scheduleWorkflows(WF_POLL_MS);
    if (document.hidden) return;
    const hosts = ['', ...pickerHosts().filter((x) => x.id && hostStates.get(x.id) === 'joined').map((x) => x.id)];
    for (const host of new Set([...S.workflows.keys()].map((k) => splitKey(k).host))) {
      if (!hosts.includes(host)) takeWorkflows(host, new Map());
    }
    for (const host of hosts) if (!wfBusy.has(host)) askWorkflows(host);
  }

  async function askWorkflows(host) {
    wfBusy.add(host);
    let r = null;
    try {
      r = await background(host, host ? `/api/hosts/${encodeURIComponent(host)}/workflows` : '/api/workflows');
    } catch (e) {
      if (e.status !== 404) return; // 404: a fleet without workflows
    } finally {
      wfBusy.delete(host);
    }
    if (!admin) return;
    const next = new Map();
    for (const { agent, run } of (r && r.workflows) || []) {
      const k = agentKey(host, agent);
      if (!next.has(k)) next.set(k, []);
      next.get(k).push({
        id: run.id, name: run.name, status: run.status, phase: run.phase,
        phases: run.phases.map((p) => p.title), counts: run.counts,
        bars: run.agents.map((a) => a.status), startedMs: run.startedMs, endedMs: run.endedMs,
      });
    }
    takeWorkflows(host, next);
  }

  // takeWorkflows makes next (agent key -> its runs) the runs of host. The
  // list keeps what it needs to draw them.
  function takeWorkflows(host, next) {
    let changed = false;
    for (const k of [...S.workflows.keys()]) {
      if (splitKey(k).host === host && !next.has(k)) changed = S.workflows.delete(k);
    }
    for (const [k, runs] of next) {
      if (same(S.workflows.get(k), runs)) continue;
      S.workflows.set(k, runs);
      changed = true;
    }
    if (changed) invalidate('agents');
  }

  const USAGE_POLL_MS = 60000;
  let usageTimer = 0;
  let usageBusy = false;
  let usageAt = 0;

  function scheduleUsage(delay) {
    clearTimeout(usageTimer);
    if (admin && !PANE) usageTimer = setTimeout(pollUsage, delay);
  }

  async function pollUsage() {
    if (!admin || usageBusy || document.hidden) return;
    usageBusy = true;
    usageAt = Date.now();
    const self = S.server && S.server.id;
    const ids = S.peers.filter((p) => p.id).map((p) => p.id);
    if (self && !ids.includes(self)) ids.push(self);
    for (const m of [S.usage, S.host, S.update, S.settings]) for (const id of [...m.keys()]) if (!ids.includes(id)) m.delete(id);
    await Promise.all(ids.map((id) => {
      const ask = (what) => (id === self ? background('', '/api/' + what) : background(id, `/api/hosts/${encodeURIComponent(id)}/${what}`));
      // Not joined: nothing to show. Unreachable: keep the last answer.
      return Promise.all([
        ask('usage').then((r) => S.usage.set(id, (r && r.agents) || []), (e) => {
          if (e.notJoined || !S.usage.has(id)) S.usage.set(id, null);
        }),
        ask('host').then((r) => S.host.set(id, (r && r.host) || null), (e) => {
          if (e.notJoined || e.status === 404 || !S.host.has(id)) S.host.set(id, null);
        }),
        // A daemon older than updates answers 404: no Updates row.
        ask('update').then((r) => S.update.set(id, (r && r.update) || null), (e) => {
          if (e.notJoined || e.status === 404 || !S.update.has(id)) S.update.set(id, null);
        }),
      ]);
    }));
    usageBusy = false;
    renderSideFoot();
    if (U.view === 'devices') {
      for (const id of S.settings.keys()) loadSettings(id);
      renderDevices();
    }
    if (chat.open && C.comp) C.comp.update();
    repaintUsage();
    if (split.pane) split.pane.usage();
    scheduleUsage(USAGE_POLL_MS);
  }

  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    scheduleRemote(0);
    scheduleWorkflows(0);
    if (Date.now() - usageAt >= USAGE_POLL_MS) scheduleUsage(0);
    if (U.view === 'teams') loadTeams();
    if (U.view === 'tokens') loadTokens();
  });

  // ----------------------------------------------------------- renders
  //
  // Changes are drawn once per animation frame, by what they touch.

  const dirty = new Set();
  let rafPending = false;
  let coordShown = '[]'; // the coordinators drawn last
  const RENDER = {
    agents: () => {
      meet();
      renderSideList();
      renderPRNav();
      renderPermNav();
      if (U.view === 'prs') renderPullsSoon();
      else if (U.view === 'permissions') renderPermsSoon();
      else if (U.view === 'devices') renderDevices();
      else if (U.view === 'new' || (U.view === 'home' && !small())) renderLaunch();
    },
    board: () => {
      renderBoardNav();
      renderProgressNav();
      // Its coordinators are marked in the list and in their chat.
      const co = JSON.stringify((S.board && S.board.coordinators) || []);
      if (co !== coordShown) {
        coordShown = co;
        renderSideList();
        if (U.view === 'chat') renderChatHead();
      }
      if (U.view === 'board') boardChanged();
      else if (U.view === 'progress') progressChanged();
    },
    peers: () => {
      renderSideFoot();
      if (U.view === 'devices') renderDevices();
      else if (U.view === 'tokens') loadTokens();
      else if (U.view === 'new' || (U.view === 'home' && !small())) renderLaunch();
    },
    labels: () => {
      RENDER.peers();
      renderSideList();
    },
    groups: () => {
      renderSideList();
      if (U.view === 'devices') renderDevices();
    },
    roots: () => {
      if (U.view === 'devices') renderDevices();
      if (!launch.host && launch.loaded === '') launchRootsChanged();
    },
    devices: () => {
      if (U.view === 'devices') renderDevices();
    },
    server: () => {
      repaintSettings();
      renderSideFoot();
    },
  };

  function invalidate(...parts) {
    if (PANE) return PANE.invalidate(...parts);
    updateTitle();
    snapshotSoon();
    for (const p of parts) dirty.add(p);
    if (rafPending) return;
    rafPending = true;
    requestAnimationFrame(() => {
      rafPending = false;
      const now = [...dirty];
      dirty.clear();
      for (const p of now) RENDER[p]();
    });
  }

  // ------------------------------------------------------------ messages

  const peerKey = (p) => p.id || p.name + '@' + p.host;

  // resetState starts over for a new connection's snapshot. What shows
  // stays meanwhile, no blank list on a reconnect or when the page opens
  // with what it showed last (restoreSnapshot): the snapshot replaces the
  // rest and drops the agents it lacks.
  function resetState() {
    S.unseen = new Set(S.agents.keys());
    S.snapshotDone = false;
    S.peersSeen = false;
  }

  function handle(msg) {
    switch (msg.type) {
      case 'hello':
        resetState();
        S.server = msg.server || null;
        invalidate('server', 'agents', 'peers', 'devices', 'roots');
        // The daemon may have restarted, or the token been rotated.
        checkSession(linkToken);
        linkToken = false;
        break;
      case 'devices':
        S.devices = msg.devices || [];
        invalidate('devices');
        break;
      case 'peers': {
        const next = msg.peers || [];
        // Lists before the server's first network browse (complete=false)
        // hold only this daemon: only a complete one tells new fleets.
        if (S.peersSeen) {
          const old = new Set(S.peers.map(peerKey));
          for (const p of next) if (!p.self && !old.has(peerKey(p))) toast(`A new machine on the network: ${p.name || p.host}`);
        }
        if (msg.complete) S.peersSeen = true;
        S.peers = next;
        invalidate('peers');
        if (admin) {
          checkHosts();
          if (next.some((p) => p.id && !S.usage.has(p.id))) scheduleUsage(0);
        }
        break;
      }
      case 'labels':
        S.labels = msg.labels || {};
        invalidate('labels');
        break;
      case 'groups':
        S.groups = msg.groups || [];
        invalidate('groups');
        break;
      case 'board':
        S.board = msg.board || null;
        invalidate('board');
        break;
      case 'roots':
        S.roots = msg.roots || [];
        S.workDir = msg.workDir || '';
        invalidate('roots');
        break;
      case 'agent': {
        const a = msg.agent;
        if (!a || !a.id) break;
        S.agents.set(a.id, a);
        if (S.unseen) S.unseen.delete(a.id);
        invalidate('agents');
        chatAgent('', a);
        break;
      }
      case 'agentRemoved':
        S.agents.delete(msg.id);
        invalidate('agents');
        break;
      case 'ping':
        break; // the daemon is there (heardAt)
      case 'snapshotDone':
        for (const id of S.unseen || []) S.agents.delete(id);
        S.unseen = null;
        S.snapshotDone = true;
        invalidate('agents');
        tryOpenPending();
        if (U.view === 'chat' && admin) renderMain();
        break;
      default:
        // unknown message types are ignored for forward compatibility
    }
  }

  // ---------------------------------------------------------------- socket

  let backoff = 500;
  const BACKOFF_MAX = 3000;
  // The daemon sends a "ping" when it has been quiet for PING_MS. A socket
  // that hears nothing for longer is dead without the browser knowing, as a
  // phone's is after sleeping or changing networks, and is replaced.
  const PING_MS = 15000;
  const STALE_MS = 2 * PING_MS + 5000;
  // A page in front does not wait for that: quiet for QUIET_MS, it asks
  // (probe) and gives the daemon PROBE_MS to answer.
  const QUIET_MS = 8000;
  const PROBE_MS = 2500;
  // A connection attempt that hangs (host asleep, network just changed) is
  // given up after this, not after the browser's own TCP timeout. The first
  // one soon, as what it sent before the network was back is lost; then
  // later and later, for a link so slow that it needs the time.
  const OPEN_TIMEOUTS_MS = [3000, 5000, 10000, 15000];
  let tries = 0; // attempts that hung since the last open socket
  let triedAt = 0; // when the latest attempt began
  let heardAt = 0;
  let heard = 0; // messages so far: an answer to a probe is one more
  let probeTimer = 0;
  let everLive = false;
  // The banner waits this long: a page opening, or coming back to the
  // front, mostly connects before, with what it showed still there.
  const CONN_GRACE_MS = 1500;
  let ws = null;
  let reconnectTimer = 0;
  let connTimer = 0;

  function setConn(state) {
    S.online = state === 'live';
    const el = $('conn');
    if (S.online) {
      clearTimeout(connTimer);
      connTimer = 0;
      el.hidden = true;
      S.connShown = false;
    } else {
      fill(el, h('span', 'spin'), state === 'reconnecting' ? 'Connection lost · reconnecting…' : 'Connecting…');
      if (el.hidden && !connTimer) {
        connTimer = setTimeout(() => {
          connTimer = 0;
          el.hidden = false;
          S.connShown = true;
          applyShell();
        }, CONN_GRACE_MS);
      }
    }
    applyShell();
  }

  function connect() {
    const url = (location.protocol === 'https:' ? 'wss' : 'ws') + '://' + location.host + '/ws';
    clearTimeout(reconnectTimer);
    try {
      ws = new WebSocket(url);
    } catch {
      ws = null;
      scheduleReconnect();
      return;
    }
    const sock = ws;
    triedAt = Date.now();
    const openTimer = setTimeout(() => {
      if (ws !== sock || sock.readyState !== WebSocket.CONNECTING) return;
      tries++;
      drop(sock);
    }, OPEN_TIMEOUTS_MS[Math.min(tries, OPEN_TIMEOUTS_MS.length - 1)]);
    sock.onopen = () => {
      clearTimeout(openTimer);
      if (ws !== sock) return;
      heardAt = Date.now();
      backoff = 500;
      tries = 0;
      setConn('live');
      if (everLive) relink();
      everLive = true;
      checkShell();
    };
    sock.onmessage = (ev) => {
      if (ws !== sock) return;
      heardAt = Date.now();
      heard++;
      if (typeof ev.data !== 'string') return;
      let msg;
      try {
        msg = JSON.parse(ev.data);
      } catch {
        return;
      }
      if (msg && typeof msg.type === 'string') handle(msg);
    };
    sock.onclose = () => {
      sock.onclose = null;
      clearTimeout(openTimer);
      if (ws !== sock) return;
      ws = null;
      scheduleReconnect();
    };
    sock.onerror = () => {
      // onclose follows and handles the reconnect
    };
  }

  function scheduleReconnect() {
    setConn('reconnecting');
    const wait = backoff;
    backoff = Math.min(BACKOFF_MAX, backoff * 2);
    clearTimeout(reconnectTimer);
    reconnectTimer = setTimeout(connect, wait);
  }

  // drop gives up on sock, which hangs or went silent, and connects again
  // at once.
  function drop(sock) {
    if (ws !== sock) return;
    ws = null;
    sock.onclose = null;
    try {
      sock.close();
    } catch {
      // closing anyway
    }
    setConn('reconnecting');
    backoff = 500;
    connect();
  }

  // probe asks the daemon for a sign of life and replaces the socket when
  // none comes: one that died on the way looks open to the browser.
  function probe() {
    const sock = ws;
    const before = heard;
    clearTimeout(probeTimer);
    try {
      sock.send('ping');
    } catch {
      // no answer then
    }
    probeTimer = setTimeout(() => {
      probeTimer = 0;
      if (ws === sock && sock.readyState === WebSocket.OPEN && heard === before) drop(sock);
    }, PROBE_MS);
  }

  // checkSocket replaces an open socket that has heard nothing, not even a
  // ping, for STALE_MS, and probes one that is quiet while the page shows.
  function checkSocket() {
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    const quiet = Date.now() - heardAt;
    if (quiet > STALE_MS) drop(ws);
    else if (quiet > QUIET_MS && !document.hidden && !probeTimer) probe();
  }

  // reconnectNow tries again at once when the page comes back to the front
  // or the network changes: a phone drops the socket of an app in the
  // background, and the backoff may have grown meanwhile. An open socket may
  // have died seconds after its last message: it is asked, however recent
  // that was. An attempt under way may have been sent into the old network:
  // it starts over, unless it only just began (these events come together).
  function reconnectNow() {
    if (document.hidden) return;
    if (ws && ws.readyState === WebSocket.OPEN) {
      if (Date.now() - heardAt > STALE_MS) drop(ws);
      else probe();
      return;
    }
    if (ws && Date.now() - triedAt < 1000) return;
    tries = 0;
    if (ws) return drop(ws);
    backoff = 500;
    connect();
  }

  // What died with the socket did so for the other requests too: a GET
  // under way then (a conversation's wait for news, a poll) may hang for
  // minutes, and one that failed waits before it asks again. relink, on a
  // new socket, asks anew for the GETs under way, and ends those waits
  // (retryIn).
  const gets = new Set(); // GETs under way: {ac, again}
  const waits = new Set();
  const POOL = 6; // connections a browser keeps to a server over HTTP/1.1
  const POOL_MS = 2000;

  function relink() {
    for (const g of gets) {
      g.again = true;
      g.ac.abort();
    }
    // The browser's idle connections may be dead too, and it would send the
    // next requests into them. A small request on each, ahead of those,
    // finds out: one without an answer is given up, its connection with it.
    for (let i = 0; i < POOL && !PANE; i++) {
      const ac = new AbortController();
      const t = setTimeout(() => ac.abort(), POOL_MS);
      fetch('/api/hello', { cache: 'no-store', credentials: 'omit', signal: ac.signal })
        .then((res) => res.text())
        .catch(() => {})
        .then(() => clearTimeout(t));
    }
    for (const end of [...waits]) end();
    if (split.pane) split.pane.relink();
    scheduleRemote(0);
    scheduleWorkflows(0);
  }

  function retryIn(ms) {
    return new Promise((resolve) => {
      const end = () => {
        clearTimeout(t);
        waits.delete(end);
        resolve();
      };
      const t = setTimeout(end, ms);
      waits.add(end);
    });
  }

  // ------------------------------------------------------------------ admin
  //
  // Changing the fleet needs the admin token that `fleet web` prints as a
  // link (http://host:7421/#token=...), or that the unlock dialog gets for
  // the fleet key. It is kept in localStorage, which is per origin (port
  // included, unlike cookies), and sent as a Bearer header. The fragment
  // never reaches the server and is removed from the address bar right away.

  const TOKEN_KEY = 'fleet.adminToken';
  let memToken = ''; // fallback when storage is unavailable
  let admin = false;
  let linkToken = false; // a token just came from a link; the next hello checks it

  function getToken() {
    if (PANE) return PANE.getToken();
    try {
      return localStorage.getItem(TOKEN_KEY) || memToken;
    } catch {
      return memToken;
    }
  }

  function setToken(t) {
    memToken = t;
    try {
      if (t) localStorage.setItem(TOKEN_KEY, t);
      else localStorage.removeItem(TOKEN_KEY);
    } catch {
      // storage disabled: memToken lasts until the tab closes
    }
  }

  // takeLinkToken stores a token from the URL fragment and strips it.
  function takeLinkToken() {
    const m = /(?:^#|&)token=([0-9A-Za-z]+)/.exec(location.hash);
    if (!m) return false;
    setToken(m[1]);
    history.replaceState(null, '', location.pathname + location.search);
    return true;
  }

  class APIError extends Error {
    constructor(status, message, notJoined) {
      super(message);
      this.status = status;
      this.notJoined = !!notJoined; // another machine without this fleet's key
    }
  }

  // api calls the admin API and returns the decoded JSON reply (null for
  // 204). Failures throw an APIError carrying the server's message. A Blob
  // body goes as it is, any other as JSON. With seen, the {tag} of an
  // earlier reply, it returns UNCHANGED if the reply is still that one, and
  // else leaves the new reply's tag in it.
  const UNCHANGED = Symbol('unchanged');

  async function api(method, path, body, seen) {
    const headers = {};
    const token = getToken();
    if (token) headers.Authorization = 'Bearer ' + token;
    if (seen && seen.tag) headers['If-None-Match'] = seen.tag;
    const init = { method, headers, cache: 'no-store', credentials: 'omit' };
    if (body instanceof Blob) {
      headers['Content-Type'] = body.type || 'application/octet-stream';
      init.body = body;
    } else if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(body);
    }
    let res;
    let data;
    for (let again = true; again; ) {
      again = false;
      data = null;
      const get = method === 'GET' ? { ac: new AbortController(), again: false } : null;
      if (get) {
        gets.add(get);
        init.signal = get.ac.signal;
      }
      try {
        res = await fetch(path, init);
        if (res.status !== 204 && res.status !== 304) {
          data = await res.json().catch(() => null); // null: not JSON
        }
      } catch {
        if (!get || !get.again) throw new APIError(0, 'cannot reach the daemon');
      } finally {
        gets.delete(get);
      }
      again = !!get && get.again; // given up by relink
    }
    if (res.status === 304) return UNCHANGED;
    if (seen) seen.tag = res.headers.get('ETag') || '';
    if (res.status === 401) lostAdmin();
    if (!res.ok) throw new APIError(res.status, (data && data.error) || `request failed (${res.status})`, data && data.notJoined);
    return data;
  }

  // background is api for a GET the page makes on its own, to machine host
  // ('' for this one). Over plain HTTP a browser opens six connections to
  // the daemon at most, and an open conversation holds one for its news:
  // with a few machines, some of them slow, polls would take the rest and a
  // click wait seconds for its turn. So only BG_MAX run at once, BG_EACH of
  // them per machine, the others in the order they came. HTTPS (tailscale
  // serve) speaks HTTP/2, which shares one connection.
  const BG_MAX = location.protocol === 'https:' ? 16 : 3;
  const BG_EACH = location.protocol === 'https:' ? 4 : 1;
  const bg = { todo: [], n: 0, busy: new Map() }; // busy: machine -> its requests under way

  function background(host, path, seen) {
    return new Promise((resolve) => {
      bg.todo.push({ host, path, seen, resolve });
      nextBackground();
    });
  }

  function nextBackground() {
    while (bg.n < BG_MAX) {
      const i = bg.todo.findIndex((x) => (bg.busy.get(x.host) || 0) < BG_EACH);
      if (i < 0) return;
      const [x] = bg.todo.splice(i, 1);
      const count = (d) => {
        bg.n += d;
        bg.busy.set(x.host, (bg.busy.get(x.host) || 0) + d);
      };
      count(1);
      const reply = api('GET', x.path, undefined, x.seen);
      x.resolve(reply);
      reply.catch(() => {}).then(() => {
        count(-1);
        nextBackground();
      });
    }
  }

  // apiUpload is api for a body that takes a while to go up (images in it),
  // over XHR for its progress: progress gets the share sent, 0 to 1 (1 once
  // all is sent and the reply is awaited).
  function apiUpload(method, path, body, progress) {
    return new Promise((resolve, reject) => {
      const xhr = new XMLHttpRequest();
      xhr.open(method, path);
      const token = getToken();
      if (token) xhr.setRequestHeader('Authorization', 'Bearer ' + token);
      xhr.setRequestHeader('Content-Type', 'application/json');
      xhr.upload.onprogress = (ev) => {
        if (ev.lengthComputable && ev.total) progress(Math.min(1, ev.loaded / ev.total));
      };
      xhr.upload.onload = () => progress(1);
      xhr.onload = () => {
        let data = null;
        try {
          data = JSON.parse(xhr.responseText);
        } catch {
          // not JSON
        }
        if (xhr.status === 401) lostAdmin();
        if (xhr.status >= 200 && xhr.status < 300) resolve(data);
        else reject(new APIError(xhr.status, (data && data.error) || `request failed (${xhr.status})`, data && data.notJoined));
      };
      xhr.onerror = () => reject(new APIError(0, 'cannot reach the daemon'));
      xhr.send(JSON.stringify(body));
    });
  }

  function setAdmin(on) {
    if (admin === on) return;
    admin = on;
    if (!on) {
      leaveChat();
      closeMenu(false);
      dropCaches();
      S.remote.clear();
      S.workflows.clear();
      S.usage.clear();
      S.host.clear();
      S.update.clear();
      S.settings.clear();
      S.peerRoots.clear();
      S.peerWork.clear();
      stopDictation(true);
      speech.hosts.clear();
    } else if (dialogShows('unlock')) closeDialog();
    syncPush();
    tryOpenPending();
    scheduleRemote(0);
    scheduleWorkflows(0);
    scheduleUsage(0);
    if (on) checkHosts();
    syncSplit();
    renderSideList();
    renderMain();
    repaintSettings();
  }

  // lostAdmin handles a rejected token (rotated, or from another server).
  function lostAdmin() {
    if (PANE) return PANE.lostAdmin();
    const had = admin;
    setToken('');
    setAdmin(false);
    if (had) toast('Admin access ended: unlock again with the fleet key, or run `fleet web` on the server', 'warn');
  }

  // checkSession asks whether our token is (still) valid. fromLink is set
  // when it just came from a `fleet web` link.
  async function checkSession(fromLink) {
    if (!getToken()) {
      setAdmin(false);
      return;
    }
    let s;
    try {
      s = await api('GET', '/api/session');
    } catch {
      return; // daemon unreachable: keep the token, the next hello retries
    }
    if (s && s.admin) {
      setSpeech('', !!s.speech);
      setAdmin(true);
      if (fromLink) toast('This browser can now manage the fleet');
      return;
    }
    setToken('');
    setAdmin(false);
    toast(fromLink
      ? 'This admin link is no longer valid: run `fleet web` again'
      : 'The saved admin token is no longer valid: unlock again with the fleet key', 'warn');
  }

  function signOut() {
    // The api call takes the token before it goes.
    if (push.on) stopPush();
    setToken('');
    setAdmin(false);
    toast('Signed out: this browser can only look now');
  }

  // ------------------------------------------------------------------- push
  //
  // Notifications when an agent needs input, finishes or fails (push.go).
  // Browsers offer push to secure contexts only, and iOS only to the web app
  // added to the Home Screen, so Settings says what is missing instead of
  // failing. Subscribing needs the admin token; the service worker (sw.js)
  // shows the notifications.

  const PUSH_OK = window.isSecureContext && 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
  const push = { key: '', on: false, busy: false, reg: null, endpoint: '' };
  let openPending = ''; // an agent to show once it is known: a tapped notification

  function pushHint() {
    if (!window.isSecureContext) return `Notifications need HTTPS: open this page over https (e.g. tailscale serve), not http://${location.host}.`;
    if (IOS && !navigator.standalone) return 'On iPhone, add this page to the Home Screen (Share › Add to Home Screen) and open it from there.';
    return 'This browser does not support push notifications.';
  }

  // b64url decodes base64url into bytes.
  function b64url(str) {
    const bin = atob(str.replace(/-/g, '+').replace(/_/g, '/') + '==='.slice((str.length + 3) % 4));
    return Uint8Array.from(bin, (c) => c.charCodeAt(0));
  }

  // sameKey reports whether sub was made for the daemon's VAPID key.
  function sameKey(sub, key) {
    const k = sub.options && sub.options.applicationServerKey;
    if (!k) return true; // not exposed: assume it is ours
    const a = new Uint8Array(k);
    const b = b64url(key);
    return a.length === b.length && a.every((x, i) => x === b[i]);
  }

  // syncPush registers the service worker and checks this browser's
  // subscription with the daemon: one the daemon lost is sent again, one
  // made for another key is dropped.
  async function syncPush() {
    if (!PUSH_OK || !admin) return repaintSettings();
    try {
      await navigator.serviceWorker.register('/sw.js');
      push.reg = await navigator.serviceWorker.ready;
      const sub = await push.reg.pushManager.getSubscription();
      const r = await api('GET', '/api/push' + (sub ? '?endpoint=' + encodeURIComponent(sub.endpoint) : ''));
      push.key = r.key;
      push.on = false;
      if (sub && sameKey(sub, r.key) && Notification.permission === 'granted') {
        if (!r.subscribed) await api('POST', '/api/push/subscribe', sub.toJSON());
        Object.assign(push, { on: true, endpoint: sub.endpoint });
      } else if (sub) {
        await sub.unsubscribe();
      }
    } catch {
      // e.g. 404: notifications are off on this daemon
    }
    repaintSettings();
  }

  async function toggleNotify() {
    if (!PUSH_OK) return toast(pushHint(), 'warn');
    if (push.busy) return;
    push.busy = true;
    repaintSettings();
    try {
      if (push.on) {
        await stopPush();
        toast('Notifications off on this device');
      } else {
        if (!push.reg || !push.key) throw new Error('not ready yet, try again in a moment');
        // Straight from the click: Safari asks for permission only from a
        // user gesture.
        const sub = await push.reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64url(push.key) });
        await api('POST', '/api/push/subscribe', sub.toJSON());
        Object.assign(push, { on: true, endpoint: sub.endpoint });
        try {
          await api('POST', '/api/push/test', { endpoint: sub.endpoint });
        } catch (e) {
          // The push service refused this subscription: the daemon dropped it.
          if (e.status === 410) await stopPush();
          throw e;
        }
        toast('Notifications on: a test notification is on its way');
      }
    } catch (e) {
      if (window.Notification && Notification.permission === 'denied') toast('Notifications are blocked for this site in the browser or system settings', 'warn');
      else toast(`Notifications: ${e.message}`, 'error');
    }
    push.busy = false;
    repaintSettings();
  }

  async function testPush() {
    if (!push.on) return;
    try {
      await api('POST', '/api/push/test', { endpoint: push.endpoint });
      toast('A test notification is on its way');
    } catch (e) {
      if (e.status === 410) await stopPush();
      toast(`Notifications: ${e.message}`, 'error');
      repaintSettings();
    }
  }

  // stopPush ends this browser's subscription here and at the push service.
  async function stopPush() {
    const endpoint = push.endpoint;
    push.on = false;
    push.endpoint = '';
    if (endpoint) await api('POST', '/api/push/unsubscribe', { endpoint }).catch(() => {});
    const sub = push.reg && (await push.reg.pushManager.getSubscription());
    if (sub) await sub.unsubscribe();
  }

  // openFromPush shows the agent of a tapped notification once the agent
  // list and admin rights are in.
  function openFromPush(id) {
    openPending = id || '';
    tryOpenPending();
  }

  function tryOpenPending() {
    if (!openPending || !admin) return;
    const a = S.agents.get(openPending);
    if (!a && !S.snapshotDone) return;
    openPending = '';
    if (a) openChat('', a.id, a);
  }

  function wirePush() {
    const id = new URLSearchParams(location.search).get('agent');
    if (id) {
      history.replaceState(null, '', location.pathname + location.hash);
      openFromPush(id);
    }
    if (!PUSH_OK) return;
    navigator.serviceWorker.addEventListener('message', (ev) => {
      if (ev.data && ev.data.type === 'openAgent') openFromPush(ev.data.agent);
      else if (ev.data && ev.data.type === 'openBoard') go('#/board/' + ev.data.board);
    });
  }

  // ------------------------------------------------------------- the cache
  //
  // The page opens with what it showed last, like an app: the agents,
  // machines and roots (restoreSnapshot), and the conversations opened
  // lately (feedMem; Cache Storage across reloads), shown at once and
  // brought up to date as the daemon answers: a conversation asks for what
  // came after the copy only (see feedLoop). sw.js keeps the transcript
  // images. Signing out drops the conversations and images.

  const SNAP_KEY = 'fleet.snapshot';
  const SNAP_V = 1;
  let snapTimer = 0;

  function restoreSnapshot() {
    const s = load(SNAP_KEY, null);
    if (!s || s.v !== SNAP_V) return;
    S.server = s.server || null;
    S.devices = s.devices || [];
    S.peers = s.peers || [];
    S.roots = s.roots || [];
    S.workDir = s.workDir || '';
    S.labels = s.labels || {};
    S.groups = s.groups || [];
    for (const a of s.agents || []) if (a && a.id) S.agents.set(a.id, a);
    if (!getToken()) return;
    for (const [host, list] of Object.entries(s.remote || {})) {
      S.remote.set(host, { agents: new Map(list.filter((a) => a && a.id).map((a) => [a.id, a])), fails: 0 });
    }
  }

  // saveSnapshot keeps what the last complete snapshot and the news since
  // made of the lists.
  function saveSnapshot() {
    clearTimeout(snapTimer);
    snapTimer = 0;
    if (!S.snapshotDone || PANE) return;
    const remote = {};
    for (const [host, r] of S.remote) remote[host] = [...r.agents.values()];
    save(SNAP_KEY, { v: SNAP_V, server: S.server, devices: S.devices, peers: S.peers, roots: S.roots, workDir: S.workDir, labels: S.labels, groups: S.groups, agents: [...S.agents.values()], remote });
  }

  function snapshotSoon() {
    if (!snapTimer) snapTimer = setTimeout(saveSnapshot, 2000);
  }

  const FEED_KEEP = 40; // conversations kept
  const FEED_MAX = 600; // entries a kept one grows to with news, else it is fetched anew next time
  const FEEDS = 'fleet-feeds';
  const CACHES_OK = window.isSecureContext && 'caches' in window;
  const feedMem = new Map(); // agent key -> {file, start, end, entries, model, dirty}, the latest used last
  const feedWarm = new Map(); // agent key -> Promise of the copy warmFeed fetches
  const feedURL = (key) => '/feeds/' + encodeURIComponent(key);

  // keepFeed takes reply r of the conversation of agent key into its copy:
  // the latest entries (first, or a reset), else the news.
  function keepFeed(key, r, first) {
    let m = feedMem.get(key);
    if (first || r.reset) m = { file: r.file || '', start: r.start || 0, end: r.end || 0, entries: [...(r.entries || [])], model: r.model || null };
    else if (!m || m.file !== (r.file || '')) return;
    else if (r.entries && r.entries.length) {
      if (m.entries.length + r.entries.length > FEED_MAX) {
        feedMem.delete(key);
        return;
      }
      m.entries.push(...r.entries);
      m.end = r.end || m.end;
      if (r.model) m.model = r.model;
    } else return;
    m.dirty = true;
    feedMem.delete(key);
    feedMem.set(key, m);
    while (feedMem.size > FEED_KEEP) feedMem.delete(feedMem.keys().next().value);
    if (first || r.reset) storeFeed(key);
  }

  // storeFeed writes the copy of agent key's conversation to Cache Storage,
  // dropping the oldest beyond FEED_KEEP (keys come in the order put).
  async function storeFeed(key) {
    const m = feedMem.get(key);
    if (!CACHES_OK || !m || !m.dirty) return;
    m.dirty = false;
    try {
      const c = await caches.open(FEEDS);
      await c.put(feedURL(key), new Response(JSON.stringify(m), { headers: { 'Content-Type': 'application/json' } }));
      const keys = await c.keys();
      for (const k of keys.slice(0, Math.max(0, keys.length - FEED_KEEP))) await c.delete(k);
    } catch {
      // storage full or blocked: the copy lasts this page
    }
  }

  async function readFeed(key) {
    if (!CACHES_OK) return null;
    try {
      const res = await caches.match(feedURL(key), { cacheName: FEEDS });
      const m = res && (await res.json());
      if (!m || !Array.isArray(m.entries)) return null;
      if (!feedMem.has(key)) feedMem.set(key, m);
      return m;
    } catch {
      return null;
    }
  }

  // feedCopy is the copy of agent key's conversation, if there is one: at
  // once from memory, else what warmFeed is fetching, else Cache Storage.
  function feedCopy(key) {
    return feedMem.get(key) || feedWarm.get(key) || readFeed(key);
  }

  // warmFeed fetches a conversation about to open (a session row pressed or
  // pointed at), unless a copy is there already.
  function warmFeed(key) {
    if (!admin || feedMem.has(key) || feedWarm.has(key)) return;
    const { host, id } = splitKey(key);
    const base = host ? `/api/hosts/${encodeURIComponent(host)}/agents/` : '/api/agents/';
    const p = api('GET', base + encodeURIComponent(id) + '/chat').then((r) => {
      keepFeed(key, r, true);
      return feedMem.get(key) || null;
    }, () => null);
    feedWarm.set(key, p);
    p.then(() => feedWarm.delete(key));
  }

  function storeAll() {
    if (snapTimer) saveSnapshot();
    for (const key of feedMem.keys()) storeFeed(key);
  }

  function dropCaches() {
    feedMem.clear();
    if (!CACHES_OK) return;
    for (const name of [FEEDS, 'fleet-img', 'fleet-thumb', 'fleet-share']) caches.delete(name).catch(() => {});
  }

  // The app's badge counts the sessions that need you; sw.js sets it from
  // the daemon's count when a notification comes.
  let badgeShown = -1;
  function setBadge(n) {
    if (n === badgeShown || !navigator.setAppBadge) return;
    badgeShown = n;
    (n ? navigator.setAppBadge(n) : navigator.clearAppBadge()).catch(() => {});
  }

  // clearNotices closes the notifications about agent id, once its
  // session shows.
  function clearNotices(id) {
    if (!SHELL_OK || document.hidden || !id) return;
    navigator.serviceWorker.getRegistration()
      .then((reg) => (reg ? reg.getNotifications() : []))
      .then((list) => {
        for (const n of list) if (n.data && n.data.agent === id) n.close();
      })
      .catch(() => {});
  }

  // takeShare opens a new session with what another app shared with fleet
  // (sw.js keeps it): the text as the prompt, images and other files attached.
  let sharing = false;
  async function takeShare() {
    if (!CACHES_OK || sharing) return;
    sharing = true;
    let text = '';
    const files = [];
    try {
      const c = await caches.open('fleet-share');
      for (const req of await c.keys()) {
        const res = await c.match(req);
        if (!res) continue;
        if (new URL(req.url).pathname === '/share/text') text = (await res.text()).trim();
        else files.push(new File([await res.blob()], decodeURIComponent(res.headers.get('X-Name') || '') || 'shared', { type: res.headers.get('Content-Type') || '' }));
      }
      await caches.delete('fleet-share');
    } catch {
      // nothing to take
    }
    if (text || files.length) {
      go('#/new');
      const ready = () => admin && U.view === 'new' && N.ta && N.ta.isConnected && launch.loaded === launch.host && !!launch.adapters && !!launch.adapter;
      for (let t = 0; !ready() && t < 100; t++) await sleep(100);
      if (ready()) {
        if (text) {
          N.ta.value = N.ta.value.trim() ? N.ta.value.trimEnd() + '\n\n' + text : text;
          N.ta.dispatchEvent(new Event('input'));
        }
        if (files.length) addLaunchFiles(files);
        if (keyboard()) N.ta.focus();
      } else toast('Could not take what was shared: unlock this browser first', 'warn');
    }
    sharing = false;
  }

  // ------------------------------------------------------------ app shell
  //
  // The service worker (sw.js) keeps the page's files, so it opens without
  // waiting for the daemon. A daemon with other files hands out a new
  // worker, looked for when the socket connects again (a restart) and when
  // the page comes back into view. Once it takes over, the page loads anew:
  // at once if it just opened, else the next time it is hidden.

  const SHELL_OK = window.isSecureContext && 'serviceWorker' in navigator;
  const OPENED = Date.now();
  let shellChecked = 0;

  function wireShell() {
    if (!SHELL_OK) return;
    const had = !!navigator.serviceWorker.controller;
    navigator.serviceWorker.register('/sw.js').catch(() => {});
    navigator.serviceWorker.addEventListener('controllerchange', () => {
      if (!had) return; // the first worker: the page is current
      if (Date.now() - OPENED < 8000) return location.reload();
      addEventListener('visibilitychange', () => {
        if (document.hidden) location.reload();
      });
    });
    addEventListener('visibilitychange', () => {
      if (!document.hidden) checkShell();
    });
  }

  // wireLaunchQueue takes the launches of the installed app while it is
  // open (manifest launch_handler: focus-existing): a shortcut, a share.
  // The first one is the launch that opened the page, taken already.
  function wireLaunchQueue() {
    if (!('launchQueue' in window)) return;
    window.launchQueue.setConsumer((p) => {
      if (!p.targetURL || p.targetURL === LAUNCH_URL) return;
      const u = new URL(p.targetURL);
      const agent = u.searchParams.get('agent');
      if (u.searchParams.has('share')) takeShare();
      else if (agent) openFromPush(agent);
      else if (u.hash && u.hash !== location.hash) location.hash = u.hash;
    });
  }

  // checkShell asks for a newer service worker, once a minute at most.
  function checkShell() {
    if (!SHELL_OK || Date.now() - shellChecked < 60000) return;
    shellChecked = Date.now();
    navigator.serviceWorker.getRegistration().then((reg) => reg?.update()).catch(() => {});
  }

  // ------------------------------------------------------------- split view
  //
  // Two sessions side by side: Ctrl/Cmd+click on a session (anywhere it is a
  // link) opens it on the right, beside whatever the page shows; with Shift
  // it opens in a window of its own. The right half is this same page in a
  // frame (?pane): a chat has one of everything (its feed, its message box,
  // its panel), and a frame gives it a second of each. It has no socket and
  // no polls: it shares this page's data through window.fleetPane, and what
  // is not about its session (the search, other views, toasts) happens here.
  // The split is kept for the tab, so a reload shows it again.

  const SPLIT_AT = 900; // px: a narrower window has no room for two
  const SPLIT_MIN = 360; // px of each side
  const SPLIT_KEY = 'fleet.split';
  const split = {
    key: '', // agent key of the session on the right, '' without a split
    left: load('fleet.splitLeft', 50), // % of the room that the left side has
    frame: null,
    pane: null, // the page in the frame: {key, open, focus, chatAgent, usage}
    focus: false, // the user just opened it: it takes the keyboard
  };
  const splitOn = () => !PANE && !!split.key && admin && innerWidth >= SPLIT_AT;
  // splitShows: session key shows on the right, so it counts as looked at.
  const splitShows = (key) => split.key === key && splitOn();
  // cramped: the chat has half a window at most, or a phone.
  const cramped = () => small() || !!PANE || splitOn();

  function setSplit(key) {
    if (PANE || split.key === key) return;
    split.key = key;
    try {
      if (key) sessionStorage.setItem(SPLIT_KEY, key);
      else sessionStorage.removeItem(SPLIT_KEY);
    } catch {
      // storage blocked: a reload forgets the split
    }
    syncSplit();
  }

  // openSplit shows session key on the right.
  function openSplit(key) {
    if (PANE) return PANE.openSplit(key);
    if (!admin) return;
    if (innerWidth < SPLIT_AT) return openWindow(key);
    if (U.view === 'chat' && U.key === key) {
      toast('That session is open on the left already');
      return;
    }
    split.focus = true; // once the frame is ready
    setSplit(key);
    if (split.pane) {
      split.focus = false;
      split.pane.focus();
    }
    renderSideList();
  }

  // openWindow shows session key in a window of its own. noopener: the
  // window stands on its own, and starts without this tab's split.
  function openWindow(key) {
    const w = Math.min(1040, (screen.availWidth || 1040) - 60);
    const ht = Math.min(920, (screen.availHeight || 920) - 60);
    window.open('/?solo' + keyHash(key), '_blank', `popup,noopener,width=${w},height=${ht}`);
  }

  // closeSplit ends the split; the left side takes the keyboard back.
  function closeSplit() {
    setSplit('');
    renderSideList();
    if (U.view === 'chat' && keyboard() && C.comp) C.comp.ta.focus({ preventScroll: true });
  }

  // syncSplit lays the page out for the split, and makes, moves on or
  // removes its frame. In a window too narrow for it the frame is hidden,
  // not removed: it may hold a message being written.
  function syncSplit() {
    if (PANE) return;
    const on = splitOn();
    const box = $('split');
    const was = !box.hidden;
    $('app').classList.toggle('split-on', on);
    box.hidden = !on;
    if (!split.key || !admin) {
      if (split.frame) split.frame.remove();
      split.frame = split.pane = null;
    } else if (!split.frame) {
      if (!on) return;
      split.frame = h('iframe', { class: 'split-frame', title: 'The session on the right', src: '/?pane' + keyHash(split.key) });
      fill(box, splitBar(), split.frame);
    } else if (split.pane && split.pane.key() !== split.key) split.pane.open(split.key);
    sizeSplit();
    if (was === on) return;
    renderSideList();
    if (chat.open) {
      renderChatHead();
      renderInsp();
      if (C.comp) C.comp.update();
    }
  }

  function sizeSplit() {
    const app = $('app');
    app.style.setProperty('--split-l', split.left + 'fr');
    app.style.setProperty('--split-r', 100 - split.left + 'fr');
    const bar = $('split').querySelector('.split-bar');
    if (bar) bar.setAttribute('aria-valuenow', String(Math.round(split.left)));
  }

  // splitBar is the line between the two: dragged, or moved with the arrow
  // keys; a double click makes them even.
  function splitBar() {
    const room = () => {
      const l = $('main').getBoundingClientRect();
      return { x: l.left, w: $('split').getBoundingClientRect().right - l.left };
    };
    const move = (px, w) => {
      const min = Math.min(50, (100 * SPLIT_MIN) / w);
      split.left = Math.round(10 * Math.max(min, Math.min(100 - min, (100 * px) / w))) / 10;
      sizeSplit();
    };
    const keep = () => save('fleet.splitLeft', split.left);
    const bar = h('div', {
      class: 'split-bar', role: 'separator', tabindex: '0', 'aria-orientation': 'vertical', 'aria-label': 'Width of the two sessions', title: 'Drag to resize, double-click for halves',
      'aria-valuemin': '0', 'aria-valuemax': '100',
      onpointerdown: (ev) => {
        if (ev.button) return;
        ev.preventDefault();
        bar.setPointerCapture(ev.pointerId);
        // The frame would take the pointer from the drag.
        $('app').classList.add('split-drag');
      },
      onpointermove: (ev) => {
        if (!bar.hasPointerCapture(ev.pointerId)) return;
        const { x, w } = room();
        move(ev.clientX - x, w);
      },
      onlostpointercapture: () => {
        $('app').classList.remove('split-drag');
        keep();
      },
      ondblclick: () => {
        split.left = 50;
        sizeSplit();
        keep();
      },
      onkeydown: (ev) => {
        const d = { ArrowLeft: -2, ArrowRight: 2 }[ev.key];
        if (!d) return;
        ev.preventDefault();
        const { w } = room();
        move(((split.left + d) * w) / 100, w);
        keep();
      },
    });
    return bar;
  }

  // modKey: the key that means "open elsewhere" and the like is held.
  const modKey = (ev) => (MAC ? ev.metaKey : ev.ctrlKey);

  // wireSplit takes the clicks on links to sessions that ask for a split or
  // a window, and in a pane the plain ones too: they move it on without an
  // entry in the page's history.
  function wireSplit() {
    document.addEventListener('click', (ev) => {
      if (ev.defaultPrevented || ev.button || ev.altKey) return;
      const link = ev.target.closest && ev.target.closest('a[href^="#/s/"]');
      if (!link || (!modKey(ev) && !PANE)) return;
      let key = '';
      try {
        key = decodeURIComponent(link.getAttribute('href').slice(4));
      } catch {}
      if (!key || !admin) return;
      ev.preventDefault();
      if (!modKey(ev)) go(keyHash(key));
      else if (ev.shiftKey) openWindow(key);
      else openSplit(key);
    });
    // Shift+click would select the text up to it, too.
    document.addEventListener('mousedown', (ev) => {
      if (modKey(ev) && ev.shiftKey && ev.target.closest && ev.target.closest('a[href^="#/s/"]')) ev.preventDefault();
    });
    if (PANE || SOLO) return;
    try {
      split.key = sessionStorage.getItem(SPLIT_KEY) || '';
    } catch {}
  }

  // fleetPane is what the page in the frame gets from this one.
  if (!PANE) {
    window.fleetPane = {
      S, hostStates, markSeen, invalidate, go, newIn, boardFilter, toast, openSplit, getToken, lostAdmin, pageKey, lockZoom,
      speech: () => speech.hosts,
      ready: (p) => {
        split.pane = p;
        if (p.key() !== split.key) p.open(split.key);
        if (split.focus) p.focus();
        split.focus = false;
      },
      // The pane moved on to session key by a link in it.
      shows: (key) => {
        if (!key || key === split.key) return;
        if (U.view === 'chat' && U.key === key) return closeSplit();
        split.key = key;
        try {
          sessionStorage.setItem(SPLIT_KEY, key);
        } catch {}
        renderSideList();
      },
      close: closeSplit,
      // The session on the right goes to the left, the left one to the right.
      swap: () => split.key && go(keyHash(split.key)),
    };
  }

  // bootPane starts the page in the frame.
  function bootPane() {
    document.documentElement.classList.add('pane');
    wideRules();
    admin = true;
    route();
    PANE.ready({
      key: () => U.key,
      open: (key) => go(keyHash(key)),
      focus: () => {
        window.focus();
        if (C.comp) C.comp.ta.focus({ preventScroll: true });
        else $('main').focus({ preventScroll: true });
      },
      chatAgent,
      usage: () => {
        if (chat.open && C.comp) C.comp.update();
        repaintUsage();
      },
      mics: paintMics,
      relink,
    });
  }

  // wideRules drops the stylesheet's phone layout: a pane may be as narrow
  // as a phone, but it is a part of a desktop's window.
  function wideRules() {
    for (const sheet of document.styleSheets) {
      let rules;
      try {
        rules = sheet.cssRules;
      } catch {
        continue; // a browser extension's
      }
      for (const r of rules) {
        if (!(r instanceof CSSMediaRule)) continue;
        const m = r.media.mediaText;
        if (m.includes('max-width: 639px')) r.media.mediaText = 'not all';
        else if (m.includes('min-width: 640px')) r.media.mediaText = m.replace('min-width: 640px', 'min-width: 1px');
      }
    }
  }

  // -------------------------------------------------------------- the search
  //
  // Ctrl/Cmd+K, in every view: sessions of all machines (running, snoozed
  // and archived), folders to start one in, and the other views, by any of
  // the words that describe them (searchText). Enter opens, Ctrl/Cmd+Enter
  // opens a session on the right, with Shift in a window. Without a search
  // it lists what needs you, then what moved last. In the New session view
  // the folders come first: choosing one is what it is for there.

  const PAL_SESSIONS = 30; // sessions listed at most
  const PAL_FOLDERS = 8;
  const pal = { q: '', items: [], sel: 0, folders: null, input: null, list: null };

  const palOpen = () => $('pal').open;
  const inNew = () => U.view === 'new' || (U.view === 'home' && !small());

  // palActions are the views and what else is not a session or a folder.
  function palActions() {
    const out = [
      { icon: 'plus', label: 'New session', kbd: 'N', words: 'start run agent', run: () => go('#/new') },
      { icon: 'pr', label: 'Pull requests', words: 'prs merge github', run: () => go('#/prs') },
      { icon: 'checklist', label: 'Board', words: 'tasks projects threads assign', run: () => go('#/board') },
      { icon: 'gauge', label: 'Progress', words: 'status gauges how far coordinator', run: () => go('#/progress') },
      { icon: 'shield', label: 'Permissions', words: 'allow deny requests', run: () => go('#/permissions') },
      { icon: 'chart', label: 'Tokens', words: 'usage used cost models sessions overview', run: () => go('#/tokens') },
      { icon: 'server', label: 'Devices', words: 'machines folders roots network map hosts', run: () => go('#/devices') },
      { icon: 'users', label: 'Teams', words: 'skills share', run: () => go('#/teams') },
      { icon: 'settings', label: 'Settings', words: 'theme notifications shortcuts sign out', run: openSettings },
    ];
    if (inNew()) out.shift();
    return out.map((x) => ({ ...x, kind: 'act', id: 'act ' + x.label, text: x.label.toLowerCase(), hay: (x.label + ' ' + x.words).toLowerCase() }));
  }

  // palFolders lists the folders a session can start in: those of past
  // sessions, the latest first, then every machine's roots; in the New
  // session view also the folders its picker has listed.
  function palFolders() {
    const out = new Map();
    const rootsOf = (host) => (host ? S.peerRoots.get(host) : S.roots);
    const named = new Map();
    for (const host of ['', ...S.peerRoots.keys()]) for (const r of rootsOf(host) || []) named.set(host + ' ' + r.path, r.name);
    const put = (host, path, at) => {
      const id = host + ' ' + path;
      const had = out.get(id);
      if (had) {
        had.at = Math.max(had.at, at);
        return;
      }
      const name = named.get(id) || baseName(path) || '/';
      out.set(id, { kind: 'folder', id: 'dir ' + id, host, path, at, name, text: name.toLowerCase(), hay: [name, shortPath(path), hostName(host)].join('\n').toLowerCase() });
    };
    for (const { a, host } of allAgents()) {
      if (!a.path || a.isolation === 'clone') continue; // a clone runs outside the roots
      if (out.has(host + ' ' + a.path)) {
        put(host, a.path, a.createdAtMs || 0);
        continue;
      }
      const roots = rootsOf(host);
      if (!roots || roots.some((r) => within(a.path, r.path))) put(host, a.path, a.createdAtMs || 0);
    }
    for (const host of ['', ...S.peerRoots.keys()]) for (const r of rootsOf(host) || []) put(host, r.path, 0);
    if (inNew()) for (const d of launch.dirs.values()) for (const e of d.entries || []) put(launch.host, joinPath(d.path, e.name), 0);
    return [...out.values()].sort((x, y) => y.at - x.at);
  }

  // palScore says how well text (what it is called) and hay (all there is
  // about it) fit the words: the lower the better, -1 not at all. A name
  // that starts with a word beats one with a word that does, then one that
  // has it inside, then a match elsewhere.
  function palScore(text, hay, words) {
    let s = 0;
    for (const w of words) {
      if (!hay.includes(w)) return -1;
      s += text.startsWith(w) ? 0 : (' ' + text).includes(' ' + w) ? 1 : text.includes(w) ? 2 : 4;
    }
    return s / words.length;
  }

  // palFind is what the search lists for q: sections of items, each with
  // the score of its best one.
  function palFind(q) {
    const words = q.toLowerCase().split(/\s+/).filter(Boolean);
    const recent = (x, y) => (y.a.updatedAtMs || 0) - (x.a.updatedAtMs || 0);
    const ses = ({ a, host }) => ({ kind: 'session', id: agentKey(host, a.id), a, host });
    const out = [];
    const sec = (title, items, best) => items.length && out.push({ title, items, best });
    if (!pal.folders) pal.folders = palFolders();
    const start = inNew();
    const picker = { kind: 'act', id: 'act picker', icon: 'folder', label: 'Browse, make or clone a folder…', run: () => folderPicker($('ns-folder')) };
    if (!words.length) {
      const live = allAgents().filter((x) => !isFinished(x.a) && !isSnoozed(x.a) && !(U.view === 'chat' && U.key === agentKey(x.host, x.a.id)));
      const attn = live.filter(attention).sort(recent);
      if (start) sec('Start in', [...pal.folders.filter((f) => f.at).slice(0, 5), picker], 0);
      sec('Attention needed', attn.slice(0, PAL_SESSIONS).map(ses), 0);
      sec('Recent', live.filter((x) => !attn.includes(x)).sort(recent).slice(0, 12).map(ses), 0);
      sec('Go to', palActions(), 0);
      return out;
    }
    const hits = [];
    for (const x of allAgents()) {
      const t = searchText(x);
      let s = palScore(t.title, t.hay, words);
      if (s < 0) continue;
      // Between equals the running ones, then the latest.
      if (isFinished(x.a)) s += 1.5;
      hits.push({ a: x.a, host: x.host, s });
    }
    hits.sort((x, y) => x.s - y.s || recent(x, y));
    const near = (list) => {
      const l = [];
      for (const f of list) {
        const s = palScore(f.text, f.hay, words);
        if (s >= 0) l.push({ f, s: f.text === words.join(' ') ? -1 : s });
      }
      return l.sort((x, y) => x.s - y.s || (y.f.at || 0) - (x.f.at || 0) || (x.f.path || '').length - (y.f.path || '').length);
    };
    const dirs = near(pal.folders);
    const acts = near(palActions());
    const more = hits.length - PAL_SESSIONS;
    if (hits.length) sec(more > 0 ? `Sessions · ${more} more, type on to narrow them down` : 'Sessions', hits.slice(0, PAL_SESSIONS).map(ses), hits[0].s);
    const folders = dirs.slice(0, PAL_FOLDERS).map((x) => x.f);
    if (start) folders.push(picker);
    if (dirs.length || start) sec('Start a session in', folders, !dirs.length ? 99 : start ? -2 : dirs[0].s + 0.5);
    if (acts.length) sec('Go to', acts.map((x) => x.f), acts[0].s + 0.25);
    return out.sort((x, y) => x.best - y.best);
  }

  // palRow draws item i.
  function palRow(it, i) {
    let lead = null;
    let main = null;
    let end = null;
    if (it.kind === 'session') {
      const { a, host } = it;
      const why = attention(it);
      const k = stateKey(a);
      const state = isFinished(a) ? ['archived', ''] : isSnoozed(a) ? [`snoozed until ${clock(a.snoozedUntilMs)}`, '']
        : why ? [ATTENTION[why], why === 'input' ? 't-needs_input' : why === 'limit' || why === 'queue' ? 't-limit' : 't-reply']
          : k === 'working' || k === 'starting' ? [KEY_LABEL[k], 't-working'] : null;
      lead = avatar(a, host);
      main = [h('span', 'pal-name', label(a)),
        h('span', 'pal-sub', state ? h('span', state[1], state[0]) : null, h('span', null, baseName(folderOf(a))), pickerHosts().length > 1 ? h('span', null, hostName(host)) : null)];
      end = relTime(a.updatedAtMs, 'right');
    } else if (it.kind === 'folder') {
      lead = h('span', 'pal-ic', icon('folder'));
      main = [h('span', 'pal-name', it.name),
        h('span', 'pal-sub', h('span', 'mono', shortPath(it.path)), pickerHosts().length > 1 ? h('span', null, hostName(it.host)) : null)];
    } else {
      lead = h('span', 'pal-ic', icon(it.icon));
      main = [h('span', 'pal-name', it.label)];
      if (it.kbd && keyboard()) end = h('kbd', null, it.kbd);
    }
    return h('div', {
      class: 'pal-row' + (it.kind === 'session' && isFinished(it.a) ? ' done' : ''), role: 'option', id: 'pal-' + i, 'data-i': i, 'aria-selected': 'false',
    }, lead, h('span', 'pal-main', main), end);
  }

  function paintPal() {
    const secs = palFind(pal.q);
    pal.items = secs.flatMap((s) => s.items);
    pal.sel = Math.min(pal.sel, Math.max(0, pal.items.length - 1));
    let i = 0;
    fill(pal.list, secs.length ? secs.map((s) => h('div', { role: 'group', 'aria-label': s.title }, h('div', { class: 'pal-l', 'aria-hidden': 'true' }, s.title), s.items.map((it) => palRow(it, i++))))
      : h('p', 'pal-none', `Nothing matches “${pal.q.trim()}”.`));
    palSelect(pal.sel, true);
  }

  function palSelect(i, scroll) {
    pal.list.querySelector('[aria-selected="true"]')?.setAttribute('aria-selected', 'false');
    pal.sel = i;
    const row = $('pal-' + i);
    if (!row) return pal.input.removeAttribute('aria-activedescendant');
    row.setAttribute('aria-selected', 'true');
    pal.input.setAttribute('aria-activedescendant', row.id);
    $('pal').classList.toggle('on-session', pal.items[i].kind === 'session');
    if (!scroll) return;
    if (i === 0) pal.list.scrollTop = 0;
    else row.scrollIntoView({ block: 'nearest' });
  }

  // palPick opens item it: how is '' (here), 'split' or 'window'.
  function palPick(it, how) {
    if (!it) return;
    closePal();
    if (it.kind === 'folder') newIn(it.host, it.path);
    else if (it.kind === 'act') it.run();
    else if (how === 'split') openSplit(it.id);
    else if (how === 'window') openWindow(it.id);
    else openChat(it.host, it.a.id, it.a);
  }

  const palHow = (ev) => (!modKey(ev) ? '' : ev.shiftKey ? 'window' : 'split');

  function openPal() {
    if (!admin) return;
    closeMenu(false);
    Object.assign(pal, { q: '', sel: 0, folders: null });
    pal.input.value = '';
    // The other machines' folders, asked for once a page.
    for (const x of pickerHosts()) {
      if (!x.id || hostStates.get(x.id) !== 'joined' || S.peerRoots.has(x.id)) continue;
      loadPeerRoots(x.id).then(() => {
        if (!palOpen()) return;
        pal.folders = null;
        paintPal();
      });
    }
    $('pal').showModal();
    pal.input.focus();
    paintPal();
  }

  function closePal() {
    $('pal').close();
  }

  function wirePal() {
    const dlg = $('pal');
    pal.input = h('input', {
      type: 'text', placeholder: 'Search sessions, folders and views', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false',
      role: 'combobox', 'aria-expanded': 'true', 'aria-controls': 'pal-list', 'aria-autocomplete': 'list', 'aria-label': 'Search sessions, folders and views',
    });
    pal.list = h('div', { id: 'pal-list', class: 'pal-list', role: 'listbox', 'aria-label': 'Results' });
    const key = (text, ...ks) => h('span', null, ks.map((k) => h('kbd', null, k)), text);
    fill(dlg, h('div', 'pal-q', icon('search'), pal.input), pal.list,
      h('div', { class: 'pal-foot', 'aria-hidden': 'true' }, key('open', '↵'), h('span', 'of-session', key('split view', MOD, '↵'), key('new window', MOD, '⇧', '↵')), key('close', 'Esc')));
    let frame = 0;
    pal.input.addEventListener('input', () => {
      pal.q = pal.input.value;
      pal.sel = 0;
      if (!frame) frame = requestAnimationFrame(() => {
        frame = 0;
        paintPal();
      });
    });
    dlg.addEventListener('keydown', (ev) => {
      if (ev.isComposing) return;
      const n = pal.items.length;
      const to = { ArrowDown: pal.sel + 1, ArrowUp: pal.sel - 1, PageDown: Math.min(n - 1, pal.sel + 8), PageUp: Math.max(0, pal.sel - 8) }[ev.key];
      if (to !== undefined && n) {
        ev.preventDefault();
        palSelect((to + n) % n, true);
      } else if (ev.key === 'Enter') {
        ev.preventDefault();
        // Typed and entered within one frame: what is listed is older.
        if (frame) {
          cancelAnimationFrame(frame);
          frame = 0;
          paintPal();
        }
        palPick(pal.items[pal.sel], palHow(ev));
      } else if (ev.key.toLowerCase() === 'k' && modKey(ev) && !ev.shiftKey && !ev.altKey) {
        ev.preventDefault();
        closePal();
      }
    });
    const rowOf = (ev) => {
      const row = ev.target.closest('.pal-row');
      return row ? Number(row.dataset.i) : -1;
    };
    // Moved, not merely under the pointer as the list changes.
    pal.list.addEventListener('pointermove', (ev) => {
      const i = rowOf(ev);
      if (i >= 0 && i !== pal.sel) palSelect(i);
    });
    pal.list.addEventListener('click', (ev) => {
      const i = rowOf(ev);
      if (i >= 0) palPick(pal.items[i], palHow(ev));
    });
    wireBackdrop(dlg, closePal, () => true);
  }

  // ------------------------------------------------------------------- keys
  //
  // N starts a session and / searches the list, outside text fields.
  // Ctrl/Cmd+K searches everything, and Ctrl+1–9 opens the live sessions in
  // the list's order, also from the message box. In a session Alt+A asks to
  // archive it, Ctrl+C (with nothing selected) interrupts the agent's turn
  // as in its terminal. Esc goes back in the panel or closes it, closes the
  // drawer, and on phones goes back.

  // pageKey takes the keys that are the whole page's, not a session's: a
  // pane hands them to the page around it. It reports whether ev was one.
  function pageKey(ev) {
    if (!admin) return false;
    const typing = ev.target.closest && ev.target.closest('input, textarea, select, [contenteditable]');
    if (ev.key.toLowerCase() === 'k' && modKey(ev) && !ev.altKey && !ev.shiftKey) {
      ev.preventDefault();
      openPal();
      return true;
    }
    if (ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.shiftKey && /^[1-9]$/.test(ev.key)) {
      const row = document.querySelectorAll('#side-list .grp:not(.archived, .snoozed) .row')[Number(ev.key) - 1];
      if (!row) return false;
      ev.preventDefault();
      if (U.key !== row.dataset.key || U.view !== 'chat') go(keyHash(row.dataset.key));
      return true;
    }
    if (typing || ev.ctrlKey || ev.metaKey || ev.altKey) return false;
    if (ev.key === 'n' || ev.key === 'N') {
      ev.preventDefault();
      go('#/new');
      return true;
    }
    if (ev.key !== '/') return false;
    ev.preventDefault();
    if (small() && U.view !== 'home') go('#/');
    else if (narrow()) toggleSide(true);
    else if (U.sideOff) toggleSide(true);
    setTimeout(() => $('side-q').focus(), small() ? 300 : 0);
    return true;
  }

  function wireKeys() {
    document.addEventListener('keydown', (ev) => {
      if (ev.defaultPrevented || ev.isComposing || document.querySelector('dialog[open]')) return;
      // The search opens over a menu; the other keys are the menu's.
      if (MENU && !(ev.key.toLowerCase() === 'k' && modKey(ev))) return;
      const t = ev.target;
      const typing = t.closest && t.closest('input, textarea, select, [contenteditable]');
      if (ev.key === 'Escape') {
        if (insp.open && U.view === 'chat') {
          ev.preventDefault();
          // Out of a workflow agent's conversation or a file first.
          if (insp.tab === 'workflow' && wf.sub) return closeSub();
          if (insp.tab === 'files' && files.open) return closeFile();
          return closeInsp();
        }
        if (U.drawer) {
          ev.preventDefault();
          return toggleSide(false);
        }
        if (typing && t.id === 'side-q') return t.blur();
        if (small() && U.view !== 'home' && !typing) go('#/');
        return;
      }
      if (!admin || (PANE || window.fleetPane).pageKey(ev)) return;
      if (U.view === 'chat' && ev.altKey && !ev.ctrlKey && !ev.metaKey && !ev.shiftKey && ev.code === 'KeyA') {
        ev.preventDefault();
        if (chat.agent) confirmEnd(chat.host, chat.agent);
        return;
      }
      if (U.view === 'chat' && ev.ctrlKey && !ev.altKey && !ev.metaKey && !ev.shiftKey && ev.key.toLowerCase() === 'c' && chatBusy()) {
        if ((t.selectionStart ?? 0) !== (t.selectionEnd ?? 0) || String(getSelection())) return;
        ev.preventDefault();
        interruptChat();
      }
    });
  }

  // --------------------------------------------------------------- gestures
  //
  // Phones: a session or a view swiped to the right goes back to the list,
  // the panel swiped to the right goes back to the chat. The swipe starts
  // anywhere but in a text field or a box scrolled sideways, which the
  // finger scrolls back instead. The screen follows the finger, the list
  // under a session with it; let go past a third of the width, or flicked,
  // it slides out and only then goes back, else it slides back in.

  const SLIDE_MS = 260;
  const standalone = () => !!navigator.standalone || matchMedia('(display-mode: standalone)').matches; // .main, .insp and .side transitions on phones

  function wireGestures() {
    for (const el of [$('main'), $('insp')]) {
      const under = el === $('main') ? $('side') : null;
      let g = null; // {id, x0, y0, dx, on, t, v, w}
      const scrolledLeft = (n) => {
        for (; n && n !== el; n = n.parentElement) if (n.scrollLeft > 0) return true;
        return false;
      };
      const place = (x, w) => {
        el.style.transform = x == null ? '' : `translateX(${x}px)`;
        // The list comes in from 22% to the left, as the screen goes.
        if (under) under.style.transform = x == null ? '' : `translateX(${-22 * (1 - x / w)}%)`;
      };
      const animate = (on) => {
        el.style.transition = on ? '' : 'none';
        if (under) under.style.transition = on ? '' : 'none';
      };
      el.addEventListener('touchstart', (ev) => {
        if (g && g.on) return; // a second finger: the first one leads
        g = null;
        if (!small() || ev.touches.length !== 1 || el.dataset.leaving) return;
        if (el === $('main') && U.view === 'home') return;
        if (ev.target.closest('input, textarea, select, [contenteditable], .keys, .ctoolbar') || scrolledLeft(ev.target)) return;
        const t = ev.touches[0];
        // In the browser the edge swipe is its own back: not twice.
        if (t.clientX < 24 && !standalone()) return;
        g = { id: t.identifier, x0: t.clientX, y0: t.clientY, dx: 0, on: false, t: ev.timeStamp, v: 0, w: el.offsetWidth || innerWidth };
      }, { passive: true });
      el.addEventListener('touchmove', (ev) => {
        const t = g && [...ev.touches].find((x) => x.identifier === g.id);
        if (!t) return;
        const dx = t.clientX - g.x0;
        const dy = t.clientY - g.y0;
        if (!g.on) {
          // Up, down or left: not this gesture. The page may scroll already.
          if (Math.abs(dy) > 10 || dx < -10 || !ev.cancelable) return (g = null);
          if (dx < 12 || dx < 2 * Math.abs(dy)) return;
          g.on = true;
          g.x0 += 12; // from here on, no jump by the slop
          animate(false);
        }
        ev.preventDefault();
        const x = Math.max(0, t.clientX - g.x0);
        const dt = ev.timeStamp - g.t;
        if (dt > 0) g.v = 0.6 * g.v + 0.4 * ((x - g.dx) / dt); // px/ms
        g.t = ev.timeStamp;
        g.dx = x;
        place(x, g.w);
      }, { passive: false });
      const end = (ev) => {
        const s = g;
        if (ev.touches.length) return; // fingers still down
        g = null;
        if (!s || !s.on) return;
        const flick = Math.abs(s.v) > 0.45;
        const back = ev.type === 'touchend' && (flick ? s.v > 0 && s.dx > 24 : s.dx > s.w / 3);
        animate(true);
        if (!back) return place(null);
        // Out first; going back now would hide the panel or empty the
        // screen while it still slides.
        place(s.w, s.w);
        el.dataset.leaving = '1';
        setTimeout(() => {
          if (el === $('insp')) closeInsp();
          else go('#/');
          // The page's own rules now put it where it is: no jump.
          animate(false);
          place(null);
          requestAnimationFrame(() => requestAnimationFrame(() => animate(true)));
          delete el.dataset.leaving;
        }, SLIDE_MS);
      };
      el.addEventListener('touchend', end);
      el.addEventListener('touchcancel', end);
    }
  }

  // --------------------------------------------------------------- haptics
  //
  // Touch feedback. Safari has no navigator.vibrate, but it ticks the Taptic
  // Engine when the user toggles a switch checkbox (<input switch>), also
  // through its label. Since iOS 26.5 a label.click() from script no longer
  // does, only a real tap: so on iOS each control gets a clear label over it
  // with a hidden switch inside (see app.css), the way
  // github.com/tijnjh/ios-haptics does. The tap lands on the label and
  // bubbles to the control's handlers as before, but the label's default
  // action (toggling the switch) displaces the control's own: links and
  // submit buttons get theirs back below. Elsewhere navigator.vibrate
  // stands in.

  const TAPPABLE = 'button, a[href], summary, select, input[type="checkbox"], input[type="radio"]';
  const TYPING = 'textarea, input:not([type="checkbox"]):not([type="radio"])';
  const HAPTIC_HOST = 'button, a[href], summary';

  // keyTap: while a text field has the focus (the on-screen keyboard
  // shows), iOS can spend a tap on a control on closing the keyboard, with
  // no click: the page moves under the finger as it goes. So a tap that
  // starts and ends on el then acts on its touchend, before any of that:
  // fn(target) runs, and unless it returns false the touch's default
  // (the mouse events, the click, the focus moving) is prevented.
  function keyTap(el, fn) {
    let t0 = null;
    el.addEventListener('touchstart', (ev) => {
      const a = document.activeElement;
      t0 = ev.touches.length === 1 && a && a.matches(TYPING) ? { x: ev.touches[0].clientX, y: ev.touches[0].clientY } : null;
    }, { passive: true });
    el.addEventListener('touchmove', (ev) => {
      const t = ev.touches[0];
      if (t0 && Math.hypot(t.clientX - t0.x, t.clientY - t0.y) > 10) t0 = null;
    }, { passive: true });
    el.addEventListener('touchcancel', () => (t0 = null));
    el.addEventListener('touchend', (ev) => {
      const s = t0;
      t0 = null;
      const t = ev.changedTouches[0];
      if (!s || ev.touches.length || !t) return;
      const r = el.getBoundingClientRect();
      if (t.clientX < r.left || t.clientX > r.right || t.clientY < r.top || t.clientY > r.bottom) return;
      if (fn(ev.target) !== false) ev.preventDefault();
    }, { passive: false });
  }

  function addHaptic(el) {
    for (const c of el.children) if (c.hasAttribute('data-haptic')) return;
    const sw = h('input', { type: 'checkbox', switch: true, tabindex: '-1' });
    // The label passes its click on to the switch: keep that copy from
    // reaching the control's handlers a second time.
    sw.addEventListener('click', (ev) => ev.stopPropagation());
    const lab = h('label', { 'data-haptic': true, 'aria-hidden': 'true' }, sw);
    el.setAttribute('data-haptic-host', '');
    // First, so that controls nested in el paint over its label.
    el.prepend(lab);
  }

  function wireHaptics() {
    const scan = (root) => {
      if (root.matches(HAPTIC_HOST)) addHaptic(root);
      for (const el of root.querySelectorAll(HAPTIC_HOST)) addHaptic(el);
    };
    scan(document.body);
    // New controls, and controls whose content (label too) was replaced.
    new MutationObserver((recs) => {
      for (const r of recs) {
        if (r.target.matches && r.target.matches(HAPTIC_HOST)) addHaptic(r.target);
        for (const n of r.addedNodes) if (n.nodeType === Node.ELEMENT_NODE) scan(n);
      }
    }).observe(document.body, { childList: true, subtree: true });
    // Whether the control's own default still runs differs between engines,
    // so see after the click what it did and do the rest. A link cannot
    // tell, so it loses its href for the click and is followed here.
    let submits = 0;
    document.addEventListener('submit', () => submits++, true);
    let linkTo = null;
    window.addEventListener('click', (ev) => {
      const lab = ev.target;
      linkTo = null;
      if (!(lab instanceof HTMLLabelElement) || !lab.hasAttribute('data-haptic')) return;
      const el = lab.parentElement;
      if (el.matches('a[href]')) {
        linkTo = el.getAttribute('href');
        el.removeAttribute('href');
        const href = linkTo;
        setTimeout(() => el.setAttribute('href', href));
        return;
      }
      const details = el.matches('summary') && el.parentElement.matches('details') && el.parentElement;
      const open = details && details.open;
      const n = submits;
      setTimeout(() => {
        if (ev.defaultPrevented) return;
        if (details) {
          if (details.open === open) details.open = !open;
        } else if (el.matches('button') && el.type === 'submit' && el.form && submits === n) {
          el.form.requestSubmit(el);
        }
      });
    }, true);
    // On window, so after the page's handlers: a prevented default stays so.
    // Still in the tap, so a new tab is no popup.
    window.addEventListener('click', (ev) => {
      const href = linkTo;
      linkTo = null;
      if (href == null || ev.defaultPrevented) return;
      if (ev.target.parentElement.target === '_blank') openOut(href);
      else location.assign(href);
    });
  }

  // ------------------------------------------------------------- keyboard
  //
  // Phones: the screens fill the part of the page the on-screen keyboard
  // leaves (--vvh, from the top of what shows, --vvt), so the message box
  // sits on the keyboard and the header stays; iOS pans the page instead of
  // making it shorter. While the keyboard shows, the bottom safe area (the
  // home indicator, under the keyboard now) is no gap (.kb).

  function wireViewport() {
    const vv = window.visualViewport;
    if (!vv) return;
    const root = document.documentElement;
    let tall = 0; // the most height seen at this width: without a keyboard
    let width = 0;
    const fit = () => {
      if (innerWidth !== width) {
        width = innerWidth;
        tall = 0;
      }
      tall = Math.max(tall, vv.height);
      root.style.setProperty('--vvh', Math.round(vv.height) + 'px');
      root.style.setProperty('--vvt', Math.round(vv.offsetTop) + 'px');
      const t = document.activeElement;
      root.classList.toggle('kb', touch() && !!t && t.matches(TYPING) && vv.height < tall - 120);
    };
    vv.addEventListener('resize', fit);
    vv.addEventListener('scroll', fit);
    document.addEventListener('focusin', fit);
    document.addEventListener('focusout', () => setTimeout(fit, 50));
    fit();
  }

  // lockZoom takes the pinch zoom from the page on iPads (.no-zoom).
  // Switching apps with four or five fingers starts as a pinch on the page:
  // iPadOS takes the gesture over but leaves the zoom it made, and from then
  // on works out a new one at every resize, also those in the background.
  // An image open full size still zooms, and so does a zoomed page: out
  // again. A split view zooms as one, so its page decides for both halves.
  function lockZoom() {
    if (!IPAD || !window.visualViewport) return;
    if (PANE) return PANE.lockZoom();
    const docs = [document, split.frame && split.frame.contentDocument].filter(Boolean);
    const free = visualViewport.scale > 1.01 || docs.some((d) => d.getElementById('viewer')?.open);
    for (const d of docs) d.documentElement.classList.toggle('no-zoom', !free);
  }

  function wireZoom() {
    if (!IPAD || !window.visualViewport) return;
    if (!PANE) visualViewport.addEventListener('resize', lockZoom);
    lockZoom();
  }

  // openOut opens href in a new tab. Installed on the home screen, iOS
  // would show it in a sheet over the app: Safari takes it instead. Only
  // https: iOS knows no x-safari-http, plain http stays in the sheet.
  function openOut(href) {
    if (IOS && standalone() && /^https:/i.test(href)) location.assign('x-safari-' + href);
    else window.open(href, '_blank', 'noopener,noreferrer');
  }

  function wireTouch() {
    // Without a touch listener iOS Safari skips :active.
    document.addEventListener('touchstart', () => {}, { passive: true });
    if (IOS) return wireHaptics();
    if (!navigator.vibrate) return;
    let last = 0;
    document.addEventListener('click', (ev) => {
      if (ev.target.closest(TYPING)) return;
      const el = ev.target.closest(TAPPABLE);
      if (!el || el.matches(':disabled') || matchMedia('(pointer: fine)').matches) return;
      // A label click comes back as a click on its input: one tick for both.
      const now = Date.now();
      if (now - last < 80) return;
      last = now;
      navigator.vibrate(8);
    }, true);
  }

  // ------------------------------------------------------------------ boot

  // tick keeps times fresh: elapsed ones every second, "4m ago" ones too
  // (they change once a minute at most).
  function tick() {
    if (Date.now() >= nextWake) {
      nextWake = Infinity;
      invalidate('agents');
      if (chat.agent && !isSnoozed(chat.agent)) renderBanners();
    }
    for (const el of document.querySelectorAll('[data-since]')) {
      const t = dur(Date.now() - Number(el.dataset.since));
      if (el.textContent !== t) el.textContent = t;
    }
    for (const el of document.querySelectorAll('time[data-ts]')) {
      const ts = Number(el.dataset.ts);
      const t = el.dataset.long ? ago(ts) : rel(ts);
      if (el.textContent !== t) el.textContent = t;
    }
  }

  const LAUNCH_URL = location.href;
  const SHARED = new URLSearchParams(location.search).has('share');
  linkToken = takeLinkToken();
  setTheme(theme());
  if (!PANE) {
    restoreSnapshot();
    buildSide();
  }
  if ($('toasts').showPopover) {
    $('toasts').popover = 'manual';
    $('toasts').showPopover();
  }
  wireMenus();
  wireDialog();
  wireViewer();
  wireSplit();
  wireKeys();
  wireTouch();
  wireViewport();
  wireZoom();
  if (!PANE) {
    wireSwipe();
    wireWarm();
    wireLaunch();
    wirePal();
    wirePush();
    wireShell();
    wireGestures();
  }
  $('side-scrim').addEventListener('click', () => toggleSide(false));
  addEventListener('hashchange', () => {
    // A `fleet web` link opened in a tab that already shows the page.
    if (takeLinkToken()) {
      checkSession(true);
      return;
    }
    route();
  });
  // Another window signed in or out, showed a session, or changed the theme.
  addEventListener('storage', (ev) => {
    if (ev.key === 'fleet.theme' || ev.key === null) setTheme(theme());
    if (PANE) return;
    if (ev.key === TOKEN_KEY || ev.key === null) checkSession(false);
    if (ev.key === 'fleet.seen') takeSeen(ev.newValue);
  });
  addEventListener('resize', syncSplit);
  matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => setTheme(theme()));
  // Crossing a layout's width: the views draw their bars anew.
  let layout = `${small()}${narrow()}`;
  addEventListener('resize', () => {
    const now = `${small()}${narrow()}`;
    if (now === layout) return;
    layout = now;
    U.drawer = false;
    paintThemeColor();
    N.root = null;
    applyShell();
    renderSideList();
    if (U.view === 'chat') {
      renderChatHead();
      renderInsp();
    } else renderMain();
  });
  // Back to the front: connect again at once, and keep what shows for the
  // next start when going to the back (an app in the back may be ended).
  addEventListener('visibilitychange', () => {
    if (document.hidden) return storeAll();
    if (!PANE) reconnectNow();
    if (U.view === 'chat') clearNotices(chat.id);
    if (U.view === 'prs') autoRefreshPulls();
  });
  addEventListener('pagehide', storeAll);
  setInterval(tick, 1000);
  if (PANE) return bootPane();
  addEventListener('online', reconnectNow);
  // Chromium tells of a change of network, Wi-Fi to mobile, without 'online'.
  navigator.connection?.addEventListener?.('change', reconnectNow);
  wireLaunchQueue();
  setInterval(checkSocket, 3000);
  setConn('connecting');
  route();
  // A saved token is taken as good until the daemon says otherwise, so the
  // page opens unlocked (checkSession asks on the socket's hello).
  if (getToken()) setAdmin(true);
  connect();
  if (SHARED) {
    history.replaceState(null, '', location.pathname + location.hash);
    takeShare();
  }
})();
