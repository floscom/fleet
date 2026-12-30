// Run with: node --test internal/web/search_test.cjs
// Exercise the dashboard's search ranking and attention rules without
// booting its DOM.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const vm = require('node:vm');

const app = readFileSync(join(__dirname, 'static/app.js'), 'utf8');
// fn cuts one of the app's functions (or a const) out of its source.
const fn = (head) => {
  const from = app.indexOf(`\n  ${head}`);
  assert.ok(from >= 0, head + ' is gone from app.js');
  const line = app.indexOf('\n', from + 1);
  if (app.slice(from, line).endsWith(';')) return app.slice(from, line);
  return app.slice(from, app.indexOf('\n  }', from) + 4);
};

function dashboard() {
  const context = vm.createContext({
    Date, S: { server: {}, peers: [], labels: {}, groups: [], workflows: new Map(), board: null }, unread: new Set(),
    hostName: (id) => (id ? 'studio' : 'zerox'), groupOf: () => null,
  });
  const code = ["const isFinished", "const isSnoozed", "const agentKey", "const baseName", "const folderOf", "function modelName(", "const TEXTS",
    "function searchText(", "function matches(", "function attention(", "const boardHost", "function coordinates(", "function palScore("].map(fn).join('\n');
  vm.runInContext(code + '\nconst isUnread = (host, a) => a.state === "idle" && unread.has(agentKey(host, a.id));', context);
  const run = (js, vars) => vm.runInContext(js, Object.assign(context, vars));
  return {
    context,
    why: (a, host = '') => run('attention({ a, host })', { a, host }),
    leads: (a, host = '') => run('coordinates({ a, host })', { a, host }),
    finds: (a, words, host = '') => run('matches({ a, host }, words)', { a, host, words }),
    score: (a, words) => run('(() => { const t = searchText({ a, host: "" }); return palScore(t.title, t.hay, words); })()', { a, words }),
  };
}

test('attention: what goes no further without a person', () => {
  const d = dashboard();
  const later = Date.now() + 3600e3;
  assert.equal(d.why({ id: '1', state: 'needs_input' }), 'input');
  assert.equal(d.why({ id: '1', state: 'working' }), '');
  assert.equal(d.why({ id: '1', state: 'exited' }), '');
  assert.equal(d.why({ id: '1', state: 'idle', usageLimit: { resumeAtMs: later } }), '', 'resumes by itself');
  assert.equal(d.why({ id: '1', state: 'idle', usageLimit: { autoResume: false } }), 'limit');
  assert.equal(d.why({ id: '1', state: 'idle', queue: [{}], queuePaused: true }), 'queue');
  assert.equal(d.why({ id: '1', state: 'idle' }), '', 'read already');
  d.context.unread.add('1');
  assert.equal(d.why({ id: '1', state: 'idle' }), 'reply');
  d.context.S.workflows.set('1', [{ status: 'running' }]);
  assert.equal(d.why({ id: '1', state: 'idle' }), '', 'its workflow goes on');
});

test('attention: not while snoozed, and again after', () => {
  const d = dashboard();
  assert.equal(d.why({ id: '1', state: 'needs_input', snoozedUntilMs: Date.now() + 60e3 }), '');
  assert.equal(d.why({ id: '1', state: 'needs_input', snoozedUntilMs: Date.now() - 1 }), 'input');
});

test('coordinators: running sessions that made tasks others do, by machine', () => {
  const d = dashboard();
  assert.equal(d.leads({ id: '1', state: 'idle' }), null, 'no board yet');
  d.context.S.server = { id: 'here' };
  d.context.S.board = { coordinators: [{ machineId: 'here', agentId: '1', open: 2, finished: 1 }, { machineId: 'far', agentId: '2', open: 1, finished: 0 }] };
  assert.equal(d.leads({ id: '1', state: 'idle' }).open, 2);
  assert.equal(d.leads({ id: '1', state: 'exited' }), null, 'ended');
  assert.equal(d.leads({ id: '1', state: 'idle' }, 'far'), null, 'the same id on another machine');
  assert.equal(d.leads({ id: '2', state: 'idle' }, 'far').open, 1);
});

test('search: every word, anywhere in what describes a session', () => {
  const d = dashboard();
  const a = { id: 'ab12cd', name: 'claude-web-1', title: 'Fix the login page', path: '/code/web', branch: 'fleet/claude-web-1', task: { key: 'KLX-7', title: 'Login broken' }, pullRequests: [{ number: 42, title: 'Login' }] };
  for (const words of [['login'], ['page', 'fix'], ['web'], ['klx-7'], ['#42'], ['zerox'], ['ab12']]) assert.ok(d.finds(a, words), words.join(' '));
  assert.ok(!d.finds(a, ['login', 'studio']));
  assert.ok(d.finds({ ...a }, ['login', 'studio'], 'peer'), 'by the name of its machine');
});

test('board: the filter by project and machine', () => {
  const context = vm.createContext({});
  vm.runInContext(['function boardAt(', 'function boardShown('].map(fn).join('\n'), context);
  const shown = (th, project, at) => vm.runInContext('boardShown(th, project, at)', Object.assign(context, { th, project, at }));
  const on = (machineId) => ({ machineId });
  const shop = { project: 'shop', task: { holder: on('m1'), assignee: on('m2') } };
  assert.ok(shown(shop, '', ''));
  assert.ok(shown(shop, 'shop', 'm1'), 'where it is worked on');
  assert.ok(!shown(shop, 'shop', 'm2'), 'not where it was kept for');
  assert.ok(!shown(shop, 'site', 'm1'));
  assert.ok(shown({ project: 'shop/checkout', task: {} }, 'shop', ''), 'a project has those below it');
  assert.ok(!shown({ project: 'shopping', task: {} }, 'shop', ''));
  assert.ok(shown({ project: 'shop', task: { assignee: on('m2') } }, '', 'm2'), 'kept for it');
  assert.ok(shown({ project: 'shop', task: {} }, '', 'none'), 'anyone\'s');
  assert.ok(!shown(shop, '', 'none'));
  assert.ok(shown({ project: 'shop', author: on('m1') }, '', 'm1'), 'a thread, where it was started');
});

test('search: names come before what only mentions the word', () => {
  const d = dashboard();
  const score = (title, extra) => d.score({ id: 'x', title, ...extra }, ['deploy']);
  const ranks = [score('Deploy the site'), score('Fix deploy'), score('Redeployment'), score('Site', { note: 'deploy later' })];
  assert.deepEqual(ranks, [...ranks].sort((x, y) => x - y));
  assert.equal(new Set(ranks).size, 4);
  assert.equal(score('Something else'), -1);
});

test('models: short on the row, found by a search', () => {
  const d = dashboard();
  const name = (m) => d.context.modelName(m);
  assert.equal(name('claude-opus-5-5'), 'Opus 5.5');
  assert.equal(name('claude-opus-5-5[1m]'), 'Opus 5.5');
  assert.equal(name('claude-haiku-5-5-20261001'), 'Haiku 5.5');
  assert.equal(name('claude-opus-4-20250514'), 'Opus 4');
  assert.equal(name('us.anthropic.claude-sonnet-5-6-v1:0'), 'Sonnet 5.6');
  assert.equal(name('Opus 5.5 (1M context)'), 'Opus 5.5');
  assert.equal(name('opus'), 'Opus');
  assert.equal(name('gpt-6-luna'), 'gpt-6-luna');
  assert.equal(name(undefined), '');
  assert.ok(d.finds({ id: '1', model: 'claude-opus-5-5' }, ['opus 5.5']));
  assert.ok(!d.finds({ id: '2', model: 'claude-sonnet-5-6' }, ['opus']));
});
