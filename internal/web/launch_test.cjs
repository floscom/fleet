// Run with: node --test internal/web/launch_test.cjs
// Exercise the dashboard's actual launcher helpers without booting its DOM.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const vm = require('node:vm');

const app = readFileSync(join(__dirname, 'static/app.js'), 'utf8');
const places = app.slice(app.indexOf('  const within ='), app.indexOf('  // tilde writes'));
const providers = app.slice(app.indexOf("  const LAUNCH_PROVIDERS ="), app.indexOf('  function renderLaunch()'));
const start = app.slice(app.indexOf('  async function startSession('), app.indexOf('  function wireLaunch()'));
const adapters = [{ id: 'claude', available: true }, { id: 'codex', available: true }, { id: 'shell', available: true }];

function dashboard(storage = new Map(), storageBlocked = false) {
  const roots = [{ name: 'one', path: '/code/one' }, { name: 'two', path: '/code/two' }];
  const launch = { host: '', path: '/code/one', adapter: '', adapterRoot: '', adapters, images: [], secrets: [] };
  const S = { server: { id: 'local' }, agents: new Map(), remote: new Map() };
  const context = vm.createContext({
    S, launch, Date, root: roots[0],
    launchRoots: () => roots,
    joinPath: (dir, name) => (dir.endsWith('/') ? dir : dir + '/') + name,
    localStorage: {
      getItem: (key) => { if (storageBlocked) throw Error('blocked'); return storage.get(key) || null; },
      setItem: (key, value) => { if (storageBlocked) throw Error('blocked'); storage.set(key, value); },
    },
    $: () => ({ value: '' }), checkedValue: () => '', launchImagesProblem: () => '',
    renderLaunch: () => {}, launchPick: () => null, launchAPI: () => '/api/agents',
    closeLaunch: () => {}, toast: () => {}, hostName: () => '', openChat: () => {}, invalidate: () => {},
    withVideos: (prompt) => prompt, takeAtRoot: () => {},
    crypto, startsOnce: new Set(), setTimeout: (f) => setImmediate(f), N: { prog: { set: () => {} } },
    api: async () => ({ agent: { id: 'new', name: 'new' } }),
  });
  vm.runInContext(places + '\n' + providers + '\n' + start, context);
  const pick = (list = adapters) => { context.list = list; vm.runInContext('pickAdapter(list)', context); return launch.adapter; };
  const remember = (host, root, adapter) => {
    Object.assign(context, { rememberedHost: host, rememberedRoot: root, rememberedAdapter: adapter });
    vm.runInContext('rememberRootProvider(rememberedHost, rememberedRoot, rememberedAdapter)', context);
  };
  return { context, roots, launch, S, pick, remember };
}

test('restores different providers per root, including after a page reload', () => {
  const storage = new Map();
  const d = dashboard(storage);
  d.remember('', d.roots[0], 'codex');
  d.remember('', d.roots[1], 'shell');
  assert.equal(d.pick(), 'codex');
  d.launch.path = '/code/two';
  assert.equal(d.pick(), 'shell');
  d.launch.path = '/code/one';
  assert.equal(d.pick(), 'codex');
  assert.equal(dashboard(storage).pick(), 'codex');
});

test('uses each machine independently, even with identical root paths', () => {
  const d = dashboard();
  d.remember('', d.roots[0], 'codex');
  d.remember('remote', d.roots[0], 'shell');
  assert.equal(d.pick(), 'codex');
  d.launch.host = 'remote';
  assert.equal(d.pick(), 'shell');
});

test('explicit choices survive rerenders and changes of subfolder', () => {
  const d = dashboard();
  d.remember('', d.roots[0], 'codex');
  assert.equal(d.pick(), 'codex');
  d.launch.adapter = 'shell';
  d.launch.path = '/code/one/nested';
  assert.equal(d.pick(), 'shell');
  d.launch.adapterRoot = ''; // opening the dialog again restores the last launch
  assert.equal(d.pick(), 'codex');
});

test('falls back when remembered provider is unavailable or disallowed', () => {
  const d = dashboard();
  d.remember('', d.roots[0], 'codex');
  assert.equal(d.pick([{ id: 'claude', available: true }, { id: 'codex', available: false }]), 'claude');
  d.launch.adapterRoot = '';
  assert.equal(d.pick([{ id: 'shell', available: true }]), 'shell');
  assert.equal(d.pick([{ id: 'shell', available: false }]), '');
});

test('restores the latest local and remote session history on a fresh browser', () => {
  const d = dashboard();
  d.S.agents.set('old', { root: 'one', adapter: 'claude', createdAtMs: 10 });
  d.S.agents.set('new', { root: 'one', adapter: 'codex', createdAtMs: 20 });
  d.S.agents.set('other', { root: 'two', adapter: 'shell', createdAtMs: 30 });
  assert.equal(d.pick(), 'codex');
  d.S.remote.set('remote', { agents: new Map([['r', { root: 'one', adapter: 'shell', createdAtMs: 40 }]]) });
  d.launch.host = 'remote';
  assert.equal(d.pick(), 'shell');
});

test('newer session history wins over storage; older history does not', () => {
  const d = dashboard();
  d.remember('', d.roots[0], 'codex');
  d.S.agents.set('old', { root: 'one', adapter: 'shell', createdAtMs: 10 });
  assert.equal(d.pick(), 'codex');
  d.S.agents.set('new', { root: 'one', adapter: 'claude', createdAtMs: Date.now() + 1000 });
  d.launch.adapterRoot = '';
  assert.equal(d.pick(), 'claude');
});

test('disabled or malformed storage does not prevent launching', () => {
  for (const value of ['invalid json', '[]', 'null', '123']) {
    assert.equal(dashboard(new Map([['fleet.launch.providers', value]])).pick(), 'claude');
  }
  const d = dashboard(new Map(), true);
  d.remember('', d.roots[0], 'codex');
  assert.equal(d.pick(), 'codex');
});

test('waiting for adapters does not consume the root preference', () => {
  const d = dashboard();
  d.remember('', d.roots[0], 'codex');
  d.launch.adapters = null;
  assert.equal(d.pick([]), '');
  assert.equal(d.launch.adapterRoot, '');
  d.launch.adapters = adapters;
  assert.equal(d.pick(), 'codex');
});

test('successful launches remember the submitted root/provider even if the UI changes in flight', async () => {
  const storage = new Map();
  const d = dashboard(storage);
  d.pick();
  d.launch.adapter = 'codex';
  d.launch.then = 'stay';
  let resolve;
  d.context.api = () => new Promise((r) => { resolve = r; });
  const pending = vm.runInContext('startSession({ preventDefault() {} })', d.context);
  d.launch.path = '/code/two';
  d.launch.adapter = 'shell';
  resolve({ agent: { id: 'new', name: 'new' } });
  await pending;
  assert.equal(dashboard(storage).pick(), 'codex');
  d.launch.adapterRoot = '';
  assert.equal(d.pick(), 'claude');
});

test('failed launches keep the previous successful preference', async () => {
  const storage = new Map();
  const d = dashboard(storage);
  d.remember('', d.roots[0], 'codex');
  d.pick();
  d.launch.adapter = 'claude';
  d.context.api = async () => { throw Error('start failed'); };
  await vm.runInContext('startSession({ preventDefault() {} })', d.context);
  assert.equal(dashboard(storage).pick(), 'codex');
});

const lost = (status = 0) => Object.assign(Error('cannot reach the daemon'), { status });
const press = (d) => vm.runInContext('startSession({ preventDefault() {} })', d.context);

// answers makes the daemon answer each request in turn: an error is thrown,
// anything else returned; the last one stays. It returns the requests' ids.
function answers(d, ...list) {
  const ids = [];
  d.context.api = async (method, path, body) => {
    ids.push(body.request);
    const a = list.length > 1 ? list.shift() : list[0];
    if (a instanceof Error) throw a;
    return a;
  };
  return ids;
}

test('a start whose answer got lost is asked for again with the same id', async () => {
  const d = dashboard();
  d.pick();
  const ids = answers(d, lost(), null, { agent: { id: 'new', name: 'new' } });
  const said = [];
  d.context.toast = (s) => said.push(s);
  await press(d);
  assert.equal(ids.length, 3);
  assert.match(ids[0], /^[0-9a-f]{32}$/);
  assert.deepEqual(new Set(ids).size, 1);
  assert.deepEqual(said, ['Started new']);
  assert.equal(d.launch.error, '');
  assert.equal(d.launch.busy, false);
  assert.equal(d.launch.again, false);
  await press(d); // the next start is another one
  assert.notEqual(ids[3], ids[0]);
});

test('without any answer, Start keeps the id until something else is to be started', async () => {
  const d = dashboard();
  d.pick();
  const ids = answers(d, lost());
  await press(d);
  assert.equal(ids.length, 6);
  assert.match(d.launch.error, /may be running/);
  assert.equal(d.launch.busy, false);
  await press(d);
  assert.equal(new Set(ids).size, 1);
  d.launch.path = '/code/two';
  await press(d);
  assert.equal(new Set(ids).size, 2);
});

test('a refused start is not asked for again', async () => {
  const d = dashboard();
  d.pick();
  const ids = answers(d, Object.assign(Error('unknown root'), { status: 404 }));
  await press(d);
  assert.equal(ids.length, 1);
  assert.equal(d.launch.error, 'unknown root');
  await press(d);
  assert.notEqual(ids[1], ids[0]);
});

test('a machine that knows no start ids is asked once', async () => {
  const d = dashboard();
  d.launch.host = 'remote';
  d.pick();
  const ids = answers(d, lost(502));
  await press(d);
  assert.equal(ids.length, 1);
  assert.match(d.launch.error, /look for it in the list/);
  d.context.startsOnce.add('remote');
  await press(d);
  assert.equal(ids.length, 7);
});

test('an error after the start does not read as a failed one', async () => {
  const d = dashboard();
  d.pick();
  d.context.openChat = () => { throw Error('boom'); };
  await assert.rejects(press(d), /boom/);
  assert.equal(d.launch.error, '');
  assert.equal(d.launch.busy, false);
});

test('a folder starts in the most specific root around it, however it was found', async () => {
  const d = dashboard();
  d.roots.push({ name: 'code', path: '/code' }, { name: 'top', path: '/' });
  const place = (path) => {
    d.context.asked = path;
    const p = vm.runInContext('placeOf(asked)', d.context);
    return p && [p.root.name, p.sub];
  };
  assert.deepEqual(place('/code/one'), ['one', '']);
  assert.deepEqual(place('/code/one/a/b'), ['one', 'a/b']);
  assert.deepEqual(place('/code/onesie'), ['code', 'onesie']);
  assert.deepEqual(place('/code'), ['code', '']);
  assert.deepEqual(place('/etc'), ['top', 'etc']);
  assert.deepEqual(place('/'), ['top', '']);
  d.roots.pop();
  assert.equal(place('/etc'), null);
  assert.equal(place(''), null);

  let sent;
  d.context.api = async (method, path, body) => { sent = body; return { agent: { id: 'new', name: 'new' } }; };
  d.launch.path = '/code/two/sub';
  d.launch.adapter = 'shell';
  d.launch.then = 'stay';
  d.launch.secrets = [{ name: 'CF_TOKEN', value: 'abc' }];
  await vm.runInContext('startSession({ preventDefault() {} })', d.context);
  assert.equal(sent.root, 'two');
  assert.equal(sent.path, 'sub');
  assert.deepEqual(JSON.parse(JSON.stringify(sent.secrets)), [{ name: 'CF_TOKEN', value: 'abc' }]);
});

test('a GitHub repository is read from its name or a link to it', () => {
  const src = app.slice(app.indexOf('  function ghRepoName('), app.indexOf('  // repoRows is'));
  const ctx = vm.createContext({});
  vm.runInContext(src + '\nthis.ghRepoName = ghRepoName;', ctx);
  const cases = {
    'octo/app': 'octo/app',
    ' octo/app.git ': 'octo/app',
    'https://github.com/octo/app': 'octo/app',
    'https://github.com/Octo/my.app/tree/main/src': 'Octo/my.app',
    'github.com/octo/app/pull/7': 'octo/app',
    'git@github.com:octo/app.git': 'octo/app',
    'ssh://git@github.com/octo/app.git': 'octo/app',
    'https://github.com/octo/app?tab=readme': 'octo/app',
    '': '', app: '', 'octo/app/x': '', '-o/app': '', 'octo/..': '',
    'https://gitlab.com/octo/app': '', 'https://github.com/octo': '', '~/src/app': '',
  };
  for (const [input, want] of Object.entries(cases)) assert.equal(ctx.ghRepoName(input), want, input);
});

test('an @word in the prompt picks a root, and leaves the prompt', () => {
  const src = app.slice(app.indexOf('  const AT_MAX ='), app.indexOf('  // atCandidates is every'));
  const ctx = vm.createContext({});
  vm.runInContext(src + '\nObject.assign(this, { atToken, cutToken, atMatches, atExact });', ctx);
  const tok = (s) => {
    const caret = s.indexOf('|');
    const t = ctx.atToken(s.replace('|', ''), caret);
    return t && [t.start, t.end, t.q];
  };
  assert.deepEqual(tok('@fl|'), [0, 3, 'fl']);
  assert.deepEqual(tok('@|'), [0, 1, '']);
  assert.deepEqual(tok('fix it in @fle|et now'), [10, 16, 'fle']);
  assert.deepEqual(tok('line\n@fleet|'), [5, 11, 'fleet']);
  assert.equal(tok('mail me@fleet|'), null);
  assert.equal(tok('@fleet |'), null);
  assert.equal(tok('@@fleet|'), null);

  const cut = (s, start, end) => { const c = ctx.cutToken(s, start, end); return [c.text, c.caret]; };
  assert.deepEqual(cut('@fleet fix the bug', 0, 6), ['fix the bug', 0]);
  assert.deepEqual(cut('fix @fleet the bug', 4, 10), ['fix the bug', 4]);
  assert.deepEqual(cut('fix it in @fleet', 10, 16), ['fix it in ', 10]);
  assert.deepEqual(cut('@fleet ', 0, 7), ['', 0]);

  const c = (name, path, host = '', own = true, used = Infinity) => ({ host, own, used, root: { name, path } });
  const cands = [
    c('fleet-web', '/code/fleet-web'), c('myfleet', '/code/myfleet'), c('rome', '/src/fleetwork/rome'),
    c('fleet', '/srv/fleet', 'mini', false), c('fleet', '/code/fleet'), c('flow', '/code/flow', '', true, 0),
  ];
  const names = (q) => Array.from(ctx.atMatches(q, cands), (x) => x.root.name + (x.own ? '' : '@' + x.host));
  assert.deepEqual(names('fleet'), ['fleet', 'fleet@mini', 'fleet-web', 'myfleet']);
  assert.deepEqual(names('FL'), ['flow', 'fleet', 'fleet-web', 'fleet@mini', 'myfleet']);
  assert.deepEqual(names('rom'), ['rome']);
  assert.deepEqual(names('work'), []); // in a path only
  assert.deepEqual(names('zz'), []);
  assert.equal(names('').length, cands.length);
  assert.equal(names('')[0], 'flow'); // used last

  assert.equal(ctx.atExact('Fleet', cands).host, '');
  assert.equal(ctx.atExact('fleet', cands.filter((x) => x.own === false)).host, 'mini');
  assert.equal(ctx.atExact('fleet', [c('fleet', '/a', 'one', false), c('fleet', '/b', 'two', false)]), null);
  assert.equal(ctx.atExact('flee', cands), null);
});
