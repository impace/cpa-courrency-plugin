'use strict';
const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const vm = require('node:vm');
const authSource = readFileSync(join(__dirname, '..', 'management_auth.js'), 'utf8');
const html = readFileSync(join(__dirname, '..', 'usage.html'), 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace('/* CPA_MANAGEMENT_AUTH */', authSource)
  .replace('/* CPA_MANAGEMENT_PROVIDERS */', readFileSync(join(__dirname, '..', 'management_providers.js'), 'utf8'))
  .replace('/* CPA_MANAGEMENT_DIAGNOSTICS */', readFileSync(join(__dirname, '..', 'management_diagnostics.js'), 'utf8'));
const key = 'cpa-account-concurrency-impace.management-key';
const addressKey = 'cpa-account-concurrency-impace.management-address';
const legacyKey = 'cpa-account-concurrency.management-key';
const storage = map => ({getItem: key => map.get(key), setItem: (key, value) => map.set(key, value), removeItem: key => map.delete(key)});
const settle = () => new Promise(resolve => setImmediate(resolve));

test('session by default, explicit persistence, legacy removal and clearing both stores', () => {
  const session = new Map(), persistent = new Map([[legacyKey, 'legacy-test-key']]);
  const context = {sessionStorage: storage(session), localStorage: storage(persistent)};
  vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', context);
  assert.equal(persistent.has(legacyKey), false);
  assert.equal(context.auth.read(), '');
  context.auth.save('session-test-key', false);
  assert.equal(session.get(key), 'session-test-key');
  assert.equal(persistent.has(key), false);
  const refreshed = {...context};
  vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', refreshed);
  assert.equal(refreshed.auth.read(), 'session-test-key');
  context.auth.save('remembered-test-key', true);
  assert.equal(session.has(key), false);
  assert.equal(persistent.get(key), 'remembered-test-key');
  assert.equal(context.auth.remembered(), true);
  context.auth.save('session-again', false);
  assert.equal(persistent.has(key), false);
  context.auth.clear();
  assert.equal(session.has(key), false);
  assert.equal(persistent.has(key), false);
  assert.equal(context.auth.read(), '');
});

test('disabled storage falls back to page memory without claiming persistence', () => {
  const context = {};
  vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', context);
  assert.match(context.auth.save('memory-test-key', false), /内存/);
  assert.equal(context.auth.read(), 'memory-test-key');
  context.auth.clear();
  assert.equal(context.auth.read(), '');
});

test('leaving discards the in-memory key without deleting the selected storage', () => {
  for (const remember of [false, true]) {
    const session = new Map(), persistent = new Map(), events = new Map();
    const context = {sessionStorage: storage(session), localStorage: storage(persistent),
      addEventListener(name, callback) { events.set(name, callback); }};
    vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', context);
    context.auth.save('synthetic-key', remember);
    events.get('pagehide')?.();
    assert.equal(context.auth.read(), '');
    assert.equal(context.auth.remembered(), false);
    assert.equal((remember ? persistent : session).get(key), 'synthetic-key');
  }
});

test('CPA addresses stay paired with their keys across storage choices, page changes and clearing', () => {
  const session = new Map(), persistent = new Map(), events = new Map();
  const context = {sessionStorage: storage(session), localStorage: storage(persistent), URL,
    location: {pathname: '/cpamp/v0/resource/plugins/cpa-account-concurrency-impace/ui'},
    addEventListener(name, callback) { events.set(name, callback); }};
  const load = () => {
    const page = {...context};
    vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', page);
    context.auth = page.auth;
  };
  load();
  assert.equal(context.auth.url('/v0/management/auth-files'), '/cpamp/v0/management/auth-files');
  for (const remember of [false, true, false]) {
    const base = remember ? 'https://cpa.example:8443/proxy' : 'http://cpa.example:8317/cpa';
    context.auth.save('paired-test-key', remember, base + '/management.html');
    const selected = remember ? persistent : session, other = remember ? session : persistent;
    assert.equal(selected.get(addressKey), base);
    assert.equal(selected.get(key), 'paired-test-key');
    assert.equal(other.size, 0);
    load();
    assert.equal(context.auth.address(), base);
    assert.equal(context.auth.read(), 'paired-test-key');
    assert.equal(context.auth.remembered(), remember);
    assert.equal(context.auth.url('/v8/management/config'), base + '/v8/management/config');
    events.get('pagehide')();
    assert.equal(context.auth.address(), '');
    assert.equal(context.auth.read(), '');
    assert.equal(selected.get(addressKey), base);
    load();
  }
  context.auth.clear();
  assert.equal(context.auth.address(), '');
  assert.equal(session.size, 0);
  assert.equal(persistent.size, 0);
});

test('a legacy session key never inherits a different persistent CPA address', () => {
  const session = new Map([[key, 'session-key']]);
  const persistent = new Map([[key, 'other-key'], [addressKey, 'http://other-cpa.example:8317']]);
  const context = {sessionStorage: storage(session), localStorage: storage(persistent), URL};
  vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', context);
  assert.equal(context.auth.read(), 'session-key');
  assert.equal(context.auth.address(), '');
  assert.equal(context.auth.url('/v0/management/auth-files'), '/v0/management/auth-files');
});

test('CPA address validation preserves the current connection and memory fallback supports another port', () => {
  const context = {URL};
  vm.runInNewContext(authSource + '\nglobalThis.auth = CPAAuth;', context);
  assert.match(context.auth.save('memory-key', false, 'http://cpa.example:8317/'), /内存/);
  assert.equal(context.auth.url('/v0/management/auth-files'), 'http://cpa.example:8317/v0/management/auth-files');
  for (const base of ['not a URL', 'javascript:alert(1)', 'https://user:pass@cpa.example', 'https://cpa.example/?key=secret', 'https://cpa.example/#secret']) {
    assert.throws(() => context.auth.save('replacement-key', false, base), /CPA 服务地址必须/);
    assert.equal(context.auth.read(), 'memory-key');
    assert.equal(context.auth.address(), 'http://cpa.example:8317');
  }
});

class Element {
  constructor() { this.children = []; this.listeners = {}; this.value = ''; this.textContent = ''; this.checked = false; }
  append(child) { this.children.push(child); }
  replaceChildren() { this.children = []; }
  set innerHTML(value) { assert.equal(value, ''); this.children = []; }
  addEventListener(type, callback) { this.listeners[type] = callback; }
  click() { if (this.onclick) this.onclick({preventDefault() {}}); }
}

async function usage(options = {}) {
  const elements = Object.fromEntries([...html.matchAll(/\bid="([^"]+)"/g)].map(match => [match[1], new Element()]));
  const session = new Map(options.noKey ? [] : [[key, 'usage-test-key']]), persistent = new Map();
  if (!options.noKey && options.apiBase) session.set(addressKey, options.apiBase);
  const calls = [], timers = new Map(), events = new Map(), downloads = [], revoked = [];
  let nextTimer = 0, time = 0, reloaded = false;
  const context = {
    location: {pathname: (options.prefix || '') + '/v0/resource/plugins/cpa-account-concurrency/ui', reload() { reloaded = true; }},
    addEventListener(name, callback) { const handlers = events.get(name) || []; handlers.push(callback); events.set(name, handlers); },
    document: {getElementById: id => elements[id], createElement: () => new Element()},
    sessionStorage: storage(session), localStorage: storage(persistent), AbortController, Blob,
    URL: Object.assign(class extends URL {}, {createObjectURL(blob) { downloads.push(blob); return 'blob:synthetic-diagnostics'; }, revokeObjectURL(url) { revoked.push(url); }}),
    setTimeout(callback, delay) { const id = ++nextTimer; timers.set(id, {callback, at: time + delay}); return id; },
    clearTimeout(id) { timers.delete(id); },
    fetch(path, init) { return new Promise((resolve, reject) => { calls.push({path, init, resolve, reject}); }); },
  };
  vm.runInNewContext(source, context);
  await settle();
  return {
    elements, calls, session, persistent, downloads, revoked,
    get reloaded() { return reloaded; },
    async event(name, value = {}) { for (const handler of events.get(name) || []) handler(value); await settle(); },
    async click(id) { (elements[id].listeners.click || elements[id].onclick)({preventDefault() {}}); await settle(); },
    async toggle(id, open) { elements[id].open = open; elements[id].listeners.toggle(); await settle(); },
    async advance(delta) {
      time += delta;
      const due = [...timers].filter(([, value]) => value.at <= time);
      for (const [id, entry] of due) { if (timers.delete(id)) entry.callback(); }
      await settle();
    },
  };
}
const response = (status = 200) => ({ok: status === 200, status, json: async () => ({authority_state: 'available', summary: {total: {in_flight: 3, limit: 8}}, accounts: [{label: '<img src=x>', in_flight: 3, limit: 8, warm_flight: 0, reserved: 0}]})});

test('slow polling stays serial and bounds requests with an abort timeout', async () => {
  const app = await usage();
  assert.equal(app.calls.length, 1);
  assert.equal(app.calls[0].init.redirect, 'error');
  assert.ok(app.calls[0].init.signal);
  await app.advance(5000);
  await app.click('refresh');
  assert.equal(app.calls.length, 1);
  await app.advance(5000);
  assert.equal(app.calls[0].init.signal.aborted, true);
  app.calls[0].reject(new Error('aborted'));
  await settle();
  await app.advance(5000);
  assert.equal(app.calls.length, 2);
});

test('leaving for authentication settings invalidates old responses and stops polling', async () => {
  const app = await usage();
  await app.event('pagehide');
  assert.equal(app.calls[0].init.signal.aborted, true);
  app.calls[0].resolve(response());
  await settle();
  assert.equal(app.elements['summary-total'].textContent, '--');
  assert.equal(app.elements.accounts.children.length, 0);
  assert.equal(app.session.has(key), true);
  await app.advance(60000);
  assert.equal(app.calls.length, 1);
  app.session.delete(key); // The configuration page clears authentication.
  await app.event('pageshow', {persisted: true});
  assert.equal(app.reloaded, true);
});

test('usage without a key directs authentication to the configuration page', async () => {
  const app = await usage({noKey: true});
  assert.equal(app.calls.length, 0);
  assert.match(app.elements.state.textContent, /账号并发配置.*管理认证/);
  assert.match(html, /href="account-limits#management-auth"/);
  assert.equal(app.elements['auth-link'].hidden, false);
  assert.equal(app.elements['management-key'], undefined);
});

test('usage requests retain the reverse proxy prefix', async () => {
  const app = await usage({prefix: '/cpa'});
  assert.equal(app.calls[0].path, '/cpa/v0/management/plugins/cpa-account-concurrency-impace/usage');
});

test('authentication failure pauses polling; rendered labels stay plain text', async () => {
  const failed = await usage();
  failed.calls[0].resolve(response(401));
  await settle();
  await failed.advance(60000);
  assert.equal(failed.calls.length, 1);
  assert.match(failed.elements.state.textContent, /已暂停自动刷新/);
  assert.equal(failed.elements['auth-link'].hidden, false);
  const app = await usage();
  app.calls[0].resolve(response());
  await settle();
  assert.equal(app.elements['summary-total'].textContent, '3 / 8');
  assert.equal(app.elements['auth-link'].hidden, true);
  assert.equal(app.elements.accounts.children[0].children[0].textContent, '<img src=x>');
  await app.advance(5000);
  assert.equal(app.calls.length, 2);
});

const jsonResponse = payload => ({ok: true, status: 200, json: async () => structuredClone(payload)});
const diagnosticStatus = (overrides = {}) => ({enabled: false, total_events: 0, stored_events: 0,
  overwritten_events: 0, scheduler_events: 0, focus_present_events: 0, focus_absent_events: 0,
  focus_selected_events: 0, ...overrides});
async function diagnosticPage(options = {}) {
  const app = await usage(options);
  app.calls[0].resolve(jsonResponse({authority_state: 'available',
    accounts: [{auth_id: 'limited', label: '<img src=x onerror=bad()>', limit: 5, in_flight: 0, warm_flight: 0, reserved: 0}]}));
  await settle();
  app.elements['diagnostics-focus'].value = 'limited';
  return app;
}

test('diagnostics are opt-in and authenticated, preserve proxy prefixes, export JSON and clear memory', async () => {
  const app = await diagnosticPage({prefix: '/cpa'});
  assert.equal(app.calls.length, 1, 'closed diagnostics must not add requests');
  assert.equal(app.elements['diagnostics-focus'].children[0].textContent, '<img src=x onerror=bad()> · 上限 5');
  await app.toggle('diagnostics-panel', true);
  assert.equal(app.calls[1].path, '/cpa/v0/management/plugins/cpa-account-concurrency-impace/scheduler-diagnostics');
  app.calls[1].resolve(jsonResponse(diagnosticStatus())); await settle();
  await app.click('diagnostics-start');
  assert.equal(app.calls[2].init.method, 'POST');
  assert.equal(app.calls[2].init.headers['Content-Type'], 'application/json');
  assert.equal(app.calls[2].init.headers['X-Management-Key'], 'usage-test-key');
  assert.equal(app.calls[2].init.redirect, 'error');
  assert.deepEqual(JSON.parse(app.calls[2].init.body), {action: 'start', focus_auth_id: 'limited'});
  await app.click('diagnostics-start'); assert.equal(app.calls.length, 3, 'duplicate start was not serialized');
  const captured = diagnosticStatus({enabled: true, scheduler_policy: 'priority_aware_mixed_round_robin_v1', started_at: '2026-12-04T12:00:00Z',
    focus: {account_ref: 'account_anonymous', limit: 5}, total_events: 12, stored_events: 12,
    scheduler_events: 6, focus_present_events: 5, focus_absent_events: 1, focus_selected_events: 2});
  app.calls[2].resolve(jsonResponse(captured)); await settle();
  assert.equal(app.elements['diagnostics-focus'].disabled, true);
  assert.match(app.elements['diagnostics-status'].textContent, /目标在候选池 5 次、不在 1 次/);
  assert.match(app.elements['diagnostics-status'].textContent, /保留宿主优先级，同组混合池轮询/);
  await app.click('diagnostics-stop');
  assert.deepEqual(JSON.parse(app.calls[3].init.body), {action: 'stop'});
  app.calls[3].resolve(jsonResponse({...captured, enabled: false, stop_reason: 'manual'})); await settle();
  await app.click('diagnostics-export');
  assert.ok(app.calls[4].path.endsWith('/scheduler-diagnostics/export'));
  const exported = {...captured, enabled: false, events: [{phase: 'scheduler', selected_ref: 'account_other'}]};
  app.calls[4].resolve(jsonResponse(exported)); await settle();
  assert.equal(app.downloads.length, 1);
  assert.deepEqual(JSON.parse(await app.downloads[0].text()), exported);
  assert.deepEqual(app.revoked, ['blob:synthetic-diagnostics']);
  await app.click('diagnostics-clear');
  assert.deepEqual(JSON.parse(app.calls[5].init.body), {action: 'clear'});
  app.calls[5].resolve(jsonResponse(diagnosticStatus())); await settle();
  assert.equal(app.elements['diagnostics-export'].disabled, true);
  assert.doesNotMatch(JSON.stringify([...app.session, ...app.persistent]), /events|anonymous|selected_ref/);
});

test('auth-file and unmatched configured IDs remain selectable diagnostic targets', async () => {
  const app = await usage();
  app.calls[0].resolve(jsonResponse({authority_state: 'available', accounts: [
    {auth_id: 'file-id', label: 'oauth.json', availability: 'available', limit: 2},
    {auth_id: 'missing-id', label: 'missing-id', availability: 'unmatched', limit: 3},
  ]}));
  await settle();
  const select = app.elements['diagnostics-focus'];
  assert.deepEqual(select.children.map(option => option.value), ['file-id', 'missing-id']);
  for (const id of ['file-id', 'missing-id']) {
    select.value = id;
    select.listeners.change();
    assert.equal(app.elements['diagnostics-start'].disabled, false);
    await app.click('diagnostics-start');
    const action = app.calls.at(-1);
    assert.deepEqual(JSON.parse(action.init.body), {action: 'start', focus_auth_id: id});
    action.resolve(jsonResponse(diagnosticStatus()));
    await settle();
  }
});

test('diagnostics missing authentication never sends an action; 401 pauses diagnostic polling', async () => {
  const missing = await usage({noKey: true});
  await missing.toggle('diagnostics-panel', true);
  assert.equal(missing.calls.length, 0);
  assert.equal(missing.elements['diagnostics-start'].disabled, true);
  assert.match(missing.elements['diagnostics-status'].textContent, /管理认证/);
  const app = await diagnosticPage();
  await app.toggle('diagnostics-panel', true);
  app.calls[1].resolve({ok: false, status: 401}); await settle();
  await app.advance(6000);
  assert.equal(app.calls.filter(c => c.path.includes('scheduler-diagnostics')).length, 1);
  assert.match(app.elements['diagnostics-status'].textContent, /管理认证失败/);
});

test('leaving aborts diagnostic writes and prevents a late reply from restoring capture state', async () => {
  const app = await diagnosticPage();
  await app.click('diagnostics-start');
  const action = app.calls[1];
  await app.event('pagehide');
  assert.equal(action.init.signal.aborted, true);
  action.resolve(jsonResponse(diagnosticStatus({enabled: true, started_at: 'late'}))); await settle();
  assert.doesNotMatch(app.elements['diagnostics-status'].textContent, /诊断正在记录/);
  assert.equal(app.elements['diagnostics-focus'].children.length, 0);
});

test('diagnostic failures do not echo arbitrary error text or retry a start action', async () => {
  const app = await diagnosticPage();
  await app.click('diagnostics-start');
  app.calls[1].reject(new Error('Bearer synthetic-secret-in-error')); await settle();
  assert.doesNotMatch(app.elements['diagnostics-status'].textContent, /synthetic-secret/);
  await app.advance(20000);
  assert.equal(app.calls.filter(c => c.init.method === 'POST').length, 1);
});

test('diagnostic refresh times out, remains serial, and status counts report overwritten records', async () => {
  const app = await diagnosticPage();
  await app.toggle('diagnostics-panel', true);
  const request = app.calls[1];
  await app.click('diagnostics-refresh');
  assert.equal(app.calls.length, 2);
  await app.advance(10000);
  assert.equal(request.init.signal.aborted, true);
  request.reject(new Error('aborted')); await settle();
  assert.match(app.elements['diagnostics-status'].textContent, /超时.*尚未确认/);
  await app.click('diagnostics-refresh');
  app.calls.at(-1).resolve(jsonResponse(diagnosticStatus({stop_reason: 'expired', total_events: 300, stored_events: 256, overwritten_events: 44})));
  await settle();
  assert.match(app.elements['diagnostics-status'].textContent, /自动停止.*保留 256 条，覆盖 44 条/);
});

const providerSnapshot = () => ({authority_state: 'available', stale: false,
  summary: {total: {in_flight: 1, limit: 5}, warm_reserved: {in_flight: 0, reserved: 0}},
  accounts: [
    {auth_id: 'runtime-A', auth_index: 'idx-a', label: 'runtime-A', availability: 'unknown', in_flight: 1, limit: 2, warm_flight: 0, reserved: 0},
    {auth_id: 'runtime-B', auth_index: 'idx-b', label: 'runtime-B', availability: 'unknown', in_flight: 0, limit: 3, warm_flight: 0, reserved: 0},
  ]});
const providerConfig = name => ({'api-keys': {codex: [{name: name || 'xingchi',
  'base-url': 'https://example.invalid/?token=dummy-url-secret', headers: {Authorization: 'dummy-header-secret'},
  keys: [{auth_index: 'idx-a', 'api-key': 'dummy-upstream-secret'}, {auth_index: 'idx-b'}]}]}});

test('provider usage shows idle keys and real counters before connection names load, then caches names across polls', async () => {
  const app = await usage({prefix: '/cpa'});
  app.calls[0].resolve(jsonResponse(providerSnapshot())); await settle();
  assert.equal(app.elements['summary-total'].textContent, '1 / 5');
  assert.equal(app.elements.accounts.children.length, 2);
  assert.equal(app.elements.accounts.children[1].children[1].textContent, '0 / 3');
  assert.equal(app.calls[1].path, '/cpa/v8/management/config');
  assert.equal(app.calls[1].init.credentials, 'same-origin');
  assert.equal(app.calls[1].init.redirect, 'error');
  app.calls[1].resolve(jsonResponse(providerConfig())); await settle();
  assert.match(app.elements.accounts.children[0].children[0].textContent, /Codex · xingchi · 密钥 #1 \[runtime-A\]/);
  assert.equal(app.elements.accounts.children[0].children[0].children[0].textContent, '可用状态未核实');
  assert.match(app.elements.accounts.children[1].children[0].textContent, /密钥 #2/);
  await app.advance(5000);
  assert.equal(app.calls.length, 3);
  const next = providerSnapshot(); next.summary.total.in_flight = 0; next.accounts[0].in_flight = 0;
  app.calls[2].resolve(jsonResponse(next)); await settle();
  assert.equal(app.calls.length, 3, 'name configuration was fetched on every counter poll');
  assert.equal(app.elements['summary-total'].textContent, '0 / 5');
  assert.equal(app.elements.accounts.children.length, 2);
  assert.doesNotMatch(JSON.stringify([...app.session, ...app.persistent]), /dummy-upstream|dummy-header|dummy-url/);
});

test('provider-name failures retain counters and manual refresh retries names without losing account rows', async () => {
  const app = await usage();
  app.calls[0].resolve(jsonResponse(providerSnapshot())); await settle();
  app.calls[1].resolve({ok: false, status: 503}); await settle();
  assert.equal(app.elements['summary-total'].textContent, '1 / 5');
  assert.equal(app.elements.accounts.children.length, 2);
  assert.match(app.elements['provider-note'].textContent, /保留运行时账号标识和本地用量/);
  await app.click('refresh');
  app.calls[2].resolve(jsonResponse(providerSnapshot())); await settle();
  assert.equal(app.calls[3].path, '/v8/management/config');
  app.calls[3].resolve(jsonResponse(providerConfig())); await settle();
  assert.equal(app.elements['provider-note'].textContent, '');
  assert.match(app.elements.accounts.children[0].children[0].textContent, /xingchi/);
});

test('metadata warnings and unavailable accounts never hide valid local counters', async () => {
  const app = await usage();
  const data = providerSnapshot();
  data.metadata_warning = '账号名称或可用状态未能完整核实';
  delete data.accounts[0].auth_index; delete data.accounts[1].auth_index;
  data.accounts[0].availability = 'disabled'; data.accounts[1].availability = 'unmatched';
  app.calls[0].resolve(jsonResponse(data)); await settle();
  assert.equal(app.elements['summary-total'].textContent, '1 / 5');
  assert.equal(app.elements.accounts.children.length, 2);
  assert.equal(app.elements.accounts.children[0].children[0].children[0].textContent, '已停用；仍显示本地占用');
  assert.equal(app.elements.accounts.children[1].children[0].children[0].textContent, '宿主未列出；保留本地计数');
  assert.match(app.elements.state.textContent, /未能完整核实/);
  assert.equal(app.calls.length, 1);
});

test('counter-service failure displays unavailable values instead of a successful zero summary', async () => {
  const app = await usage();
  app.calls[0].resolve(jsonResponse({authority_state: 'unavailable', stale: true, error: 'counter unavailable'}));
  await settle();
  assert.equal(app.elements['summary-total'].textContent, '--');
  assert.equal(app.elements['summary-warm'].textContent, '--');
  assert.equal(app.elements.accounts.children.length, 0);
  assert.match(app.elements.state.textContent, /不可用/);
});

test('leaving during provider-name loading cancels the shared request and prevents late account data restoration', async () => {
  for (const reply of [jsonResponse(providerConfig()), {ok: false, status: 404}]) {
    const app = await usage({apiBase: 'http://cpa.example:8317/cpa'});
    app.calls[0].resolve(jsonResponse(providerSnapshot())); await settle();
    assert.equal(app.calls.length, 2);
    await app.event('pagehide');
    assert.equal(app.calls[1].init.signal.aborted, true);
    app.calls[1].resolve(reply); await settle();
    assert.equal(app.elements.accounts.children.length, 0);
    assert.equal(app.elements['summary-total'].textContent, '--');
    await app.advance(60000);
    assert.equal(app.calls.length, 2, 'a departed page started a fallback request with its old key');
  }
});

test('provider connection names are rendered as text and never stored with upstream secrets', async () => {
  const app = await usage();
  app.calls[0].resolve(jsonResponse(providerSnapshot())); await settle();
  app.calls[1].resolve(jsonResponse(providerConfig('<img src=x onerror=alert(1)>'))); await settle();
  const cell = app.elements.accounts.children[0].children[0];
  assert.match(cell.textContent, /<img src=x onerror=alert\(1\)>/);
  assert.equal(cell.children.length, 1);
  const visible = JSON.stringify(Object.values(app.elements));
  assert.doesNotMatch(visible, /dummy-upstream|dummy-header|dummy-url/);
  assert.doesNotMatch(JSON.stringify([...app.session, ...app.persistent]), /dummy-upstream|dummy-header|dummy-url/);
  assert.ok(app.calls.every(call => call.init.method === 'GET' && !call.init.body));
});

test('usage, provider names and diagnostic actions use the saved CPA port instead of the CPAMP page prefix', async () => {
  const apiBase = 'http://cpa.example:8317/cpa';
  const app = await usage({apiBase, prefix: '/cpamp'});
  assert.equal(app.calls[0].path, apiBase + '/v0/management/plugins/cpa-account-concurrency-impace/usage');
  app.calls[0].resolve(jsonResponse(providerSnapshot())); await settle();
  assert.equal(app.calls[1].path, apiBase + '/v8/management/config');
  app.calls[1].resolve(jsonResponse(providerConfig())); await settle();
  assert.equal(app.elements['summary-total'].textContent, '1 / 5');
  await app.toggle('diagnostics-panel', true);
  const diagnosticsAPI = apiBase + '/v0/management/plugins/cpa-account-concurrency-impace/scheduler-diagnostics';
  assert.equal(app.calls.at(-1).path, diagnosticsAPI);
  app.calls.at(-1).resolve(jsonResponse(diagnosticStatus())); await settle();
  app.elements['diagnostics-focus'].value = 'runtime-A';
  await app.click('diagnostics-start');
  assert.equal(app.calls.at(-1).path, diagnosticsAPI);
  assert.equal(app.calls.at(-1).init.method, 'POST');
  app.calls.at(-1).resolve(jsonResponse(diagnosticStatus({enabled: true, started_at: '2026-12-05T00:00:00Z', stored_events: 1})));
  await settle();
  await app.click('diagnostics-export');
  assert.equal(app.calls.at(-1).path, diagnosticsAPI + '/export');
  app.calls.at(-1).resolve(jsonResponse(diagnosticStatus({stored_events: 1}))); await settle();
  assert.equal(app.downloads.length, 1);
  for (const call of app.calls) {
    assert.ok(call.path.startsWith(apiBase + '/'));
    assert.equal(call.init.headers['X-Management-Key'], 'usage-test-key');
    assert.equal(call.init.credentials, 'same-origin');
    assert.equal(call.init.redirect, 'error');
  }
});
