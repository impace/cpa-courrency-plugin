'use strict';

// Exercise the real embedded script with a small DOM and CPA API double.
// No browser package, network access, or real management key is required.
const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const vm = require('node:vm');
const html = readFileSync(join(__dirname, '..', 'account_limits.html'), 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace('/* CPA_MANAGEMENT_AUTH */', readFileSync(join(__dirname, '..', 'management_auth.js'), 'utf8'))
  .replace('/* CPA_MANAGEMENT_PROVIDERS */', readFileSync(join(__dirname, '..', 'management_providers.js'), 'utf8'));
const configAPI = '/v0/management/plugins/cpa-account-concurrency-impace/config';
const runtimeAPI = '/v0/management/plugins/cpa-account-concurrency-impace/runtime-config';
const runtimeAccountsAPI = '/v0/management/plugins/cpa-account-concurrency-impace/runtime-accounts';
const providersAPI = '/v8/management/config';
const authAPI = '/v0/management/auth-files';
const storageKey = 'cpa-account-concurrency-impace.management-key';
const addressKey = 'cpa-account-concurrency-impace.management-address';

class Element {
  constructor(tag = '') { this.tag = tag; this.children = []; this.listeners = {}; this._value = ''; this.disabled = false; this.textContent = ''; }
  get value() { return this.tag === 'select' && !this.children.some(child => child.value === this._value) ? '' : this._value; }
  set value(value) { this._value = String(value); }
  append(child) { this.children.push(child); }
  replaceChildren() { this.children = []; }
  addEventListener(name, callback) { this.listeners[name] = callback; }
  querySelectorAll(tag) { return this.children.flatMap(child => [...(child.tag === tag ? [child] : []), ...child.querySelectorAll(tag)]); }
  focus() {}
}
const settle = () => new Promise(resolve => setImmediate(resolve));

async function editor(options = {}) {
  const elements = Object.fromEntries([...html.matchAll(/<(\w+)\b[^>]*\bid="([^"]+)"/g)].map(match => [match[2], new Element(match[1])]));
  const storage = new Map(options.noKey ? [] : [[storageKey, 'test-management-key']]);
  if (!options.noKey && options.apiBase) storage.set(addressKey, options.apiBase);
  const persistent = new Map();
  const server = {config: structuredClone(options.config || {}), files: options.files || [{id: 'runtime-A', name: '显示文件名.json'}],
    runtimeAccounts: structuredClone(options.runtimeAccounts || []), providers: structuredClone(options.providers || {'api-keys': {}})};
  const prefix = options.prefix || '';
  const apiBase = options.apiBase || prefix;
  const pluginID = options.pluginID || 'cpa-account-concurrency-impace';
  const configPath = apiBase + '/v0/management/plugins/' + pluginID + '/config';
  const runtimePath = apiBase + runtimeAPI, authPath = apiBase + authAPI;
  const runtimeAccountsPath = apiBase + runtimeAccountsAPI, providersPath = apiBase + providersAPI;
  const calls = [], pageEvents = new Map();
  let reloaded = false;
  const fetch = async (path, init) => {
    calls.push({path, ...init});
    assert.equal(init.headers['X-Management-Key'], 'test-management-key');
    assert.equal(init.credentials, 'same-origin');
    assert.equal(init.redirect, 'error');
    assert.ok(!path.includes('test-management-key'));
    const legacy = options.legacyResponses || {};
    if (![configPath, runtimePath, authPath, runtimeAccountsPath, providersPath, ...Object.keys(legacy).map(path => apiBase + path)].includes(path)) return {status: 404, ok: false};
    if (options.failPath === path) return {status: options.failStatus || 401, ok: false};
    if (init.method === 'PATCH') {
      assert.equal(path, configPath);
      if (options.patchError) throw new Error('simulated connection loss');
      Object.assign(server.config, JSON.parse(init.body));
      if (options.badReadback) server.config.account_limits = {};
      return {status: 200, ok: true};
    }
    const runtime = {plugin_id: 'cpa-account-concurrency-impace', ready: true, enabled: server.config.enabled !== false,
      warm_reserved_slots: server.config.warm_reserved_slots ?? 0, account_limits: options.runtimeStale ? {} : server.config.account_limits};
    const payload = path === configPath ? server.config : path === runtimePath ? runtime : path === authPath ? {files: server.files} :
      path === runtimeAccountsPath ? {accounts: server.runtimeAccounts} : path === providersPath ? server.providers : legacy[path.slice(apiBase.length)];
    return {status: 200, ok: true, json: async () => structuredClone(payload)};
  };
  vm.runInNewContext(source, {
    location: {pathname: prefix + '/v0/resource/plugins/' + pluginID + '/account-limits', reload() { reloaded = true; }},
    addEventListener(name, callback) { const handlers = pageEvents.get(name) || []; handlers.push(callback); pageEvents.set(name, handlers); },
    document: {getElementById: id => elements[id], createElement: tag => new Element(tag)},
    sessionStorage: {getItem: key => storage.get(key), setItem: (key, value) => storage.set(key, value), removeItem: key => storage.delete(key)},
    localStorage: {getItem: key => persistent.get(key), setItem: (key, value) => persistent.set(key, value), removeItem: key => persistent.delete(key)},
    fetch, AbortSignal, URL,
  });
  await settle();
  return {
    elements, server, calls, storage, persistent,
    get reloaded() { return reloaded; },
    async pageEvent(name, event = {}) { for (const handler of pageEvents.get(name) || []) handler(event); await settle(); },
    async event(id, name = 'click') { elements[id].listeners[name]({preventDefault() {}}); await settle(); },
    async choose(id) { elements['auth-id'].value = id; await this.event('auth-id', 'change'); },
    async rowAction(id) {
      const row = elements.overrides.children.find(row => row.children[0].textContent.includes(id));
      assert.ok(row, 'configured account row is missing: ' + id);
      row.children[3].children[0].listeners.click({preventDefault() {}});
      await settle();
    },
  };
}

test('missing key disables editing without making CPA requests', async () => {
  const app = await editor({noKey: true});
  assert.equal(app.calls.length, 0);
  assert.equal(app.elements.editor.disabled, true);
  assert.match(app.elements.status.textContent, /管理密钥/);
});

test('configuration history restoration reloads cleared or replaced authentication', async () => {
  for (const replacement of [null, 'replacement-test-key']) {
    const app = await editor();
    await app.pageEvent('pageshow', {persisted: false});
    assert.equal(app.reloaded, false);
    await app.pageEvent('pagehide');
    assert.equal(app.elements['management-key'].value, '');
    if (replacement === null) app.storage.delete(storageKey);
    else app.storage.set(storageKey, replacement);
    const callsBeforeRestore = app.calls.length;
    await app.pageEvent('pageshow', {persisted: true});
    assert.equal(app.reloaded, true);
    assert.equal(app.calls.length, callsBeforeRestore, 'old page reused its cached key');
    assert.equal(app.storage.get(storageKey), replacement ?? undefined);
  }
});

test('configuration reads and writes follow the host resource ID and reverse proxy prefix', async () => {
  for (const pluginID of ['cpa-account-concurrency', 'cpa-account-concurrency-impace']) {
    for (const prefix of ['', '/cpa']) {
      const app = await editor({pluginID, prefix});
      assert.equal(app.elements.editor.disabled, false);
      await app.event('refresh');
      await app.choose('runtime-A');
      app.elements.limit.value = '6';
      await app.event('limit-form', 'submit');
      assert.equal(app.server.config.account_limits['runtime-A'], 6);
      const writes = app.calls.filter(call => call.method === 'PATCH');
      assert.equal(writes.length, 1);
      assert.equal(writes[0].path, prefix + '/v0/management/plugins/' + pluginID + '/config');
      assert.match(app.elements.status.textContent, /运行中配置已核对一致/);
    }
  }
});

test('connecting from CPAMP directs all reads, saves and refreshes to the entered CPA address', async () => {
  const apiBase = 'http://cpa.example:8317/cpa';
  const app = await editor({noKey: true, apiBase, prefix: '/cpamp', pluginID: 'cpa-account-concurrency'});
  assert.equal(app.calls.length, 0);
  app.elements['management-address'].value = apiBase + '/v0/management/';
  app.elements['management-key'].value = 'test-management-key';
  app.elements['remember-key'].checked = true;
  await app.event('key-form', 'submit');
  assert.equal(app.elements.editor.disabled, false);
  assert.equal(app.elements['management-address'].value, apiBase);
  assert.equal(app.persistent.get(addressKey), apiBase);
  assert.equal(app.persistent.get(storageKey), 'test-management-key');
  assert.equal(app.storage.size, 0);
  for (const path of [authAPI, runtimeAPI, runtimeAccountsAPI, providersAPI])
    assert.ok(app.calls.some(call => call.path === apiBase + path));
  await app.choose('runtime-A');
  app.elements.limit.value = '6';
  await app.event('limit-form', 'submit');
  const write = app.calls.find(call => call.method === 'PATCH');
  assert.equal(write.path, apiBase + '/v0/management/plugins/cpa-account-concurrency/config');
  assert.deepEqual(JSON.parse(write.body), {account_limits: {'runtime-A': 6}});
  await app.event('refresh');
  assert.match(app.elements.status.textContent, /运行中配置已核对一致/);
  assert.ok(app.calls.every(call => call.path.startsWith(apiBase + '/')));
  const count = app.calls.length;
  await app.event('clear-key');
  assert.equal(app.calls.length, count);
  assert.equal(app.persistent.size, 0);
  assert.equal(app.elements['management-address'].value, '');
  assert.equal(app.elements.editor.disabled, true);
});

test('a stored CPA address is restored and invalid address edits never send credentials or replace it', async () => {
  const apiBase = 'https://cpa.example:8443/proxy';
  const app = await editor({apiBase, prefix: '/cpamp'});
  assert.equal(app.elements['management-address'].value, apiBase);
  assert.equal(app.elements.editor.disabled, false);
  const count = app.calls.length;
  for (const address of ['cpa.example:8317', '//cpa.example:8317', 'file:///tmp/config', 'http://user:pass@cpa.example']) {
    app.elements['management-address'].value = address;
    await app.event('key-form', 'submit');
    assert.match(app.elements.status.textContent, /CPA 服务地址必须/);
    assert.equal(app.calls.length, count);
    assert.equal(app.storage.get(addressKey), apiBase);
    assert.equal(app.storage.get(storageKey), 'test-management-key');
  }
  await app.event('refresh');
  assert.ok(app.calls.every(call => call.path.startsWith(apiBase + '/')));
});

test('404 identifies the failed endpoint and keeps editing disabled', async () => {
  for (const [failPath, description] of [[configAPI, /插件配置/], [authAPI, /认证账号列表/]]) {
    const app = await editor({failPath, failStatus: 404});
    assert.equal(app.elements.editor.disabled, true);
    assert.match(app.elements.status.textContent, /HTTP 404/);
    assert.match(app.elements.status.textContent, description);
    assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
  }
});

test('missing, empty and null policies all leave unlisted accounts unlimited', async () => {
  for (const config of [{}, {account_limits: {}}, {account_limits: null}, {max_concurrency: 6, account_limits: {}}]) {
    const app = await editor({config});
    await app.choose('runtime-A');
    assert.equal(app.elements.limit.value, '');
    assert.match(app.elements.defaults.textContent, /未配置账号不限制/);
    assert.match(app.elements.empty.textContent, /暂无已配置账号/);
    assert.equal(app.elements['reset-limit'].disabled, true);
    assert.equal(app.calls.filter(call => call.method !== 'GET').length, 0);
  }
});

test('selection saves the runtime ID and merges the latest overrides only', async () => {
  const app = await editor({config: {enabled: true, priority: 100, account_limits: {missing: 4}}});
  assert.ok(!app.elements['auth-id'].children.some(option => option.value === 'missing'));
  assert.match(app.elements.overrides.children[0].children[0].textContent, /missing.*当前账号列表未匹配.*限制已保留/);
  await app.choose('runtime-A');
  app.elements.limit.value = '6';
  app.server.config.account_limits.external = 3;
  await app.event('limit-form', 'submit');
  const writes = app.calls.filter(call => call.method === 'PATCH');
  assert.equal(writes.length, 1);
  assert.deepEqual(JSON.parse(writes[0].body), {account_limits: {missing: 4, external: 3, 'runtime-A': 6}});
  assert.equal(app.server.config.enabled, true);
  assert.equal(app.server.config.priority, 100);
  assert.equal(app.server.config.account_limits['显示文件名.json'], undefined);
  assert.match(app.elements.status.textContent, /已保存并回读确认/);
});

test('removing the last limit leaves the account unlimited', async () => {
  const app = await editor({config: {max_concurrency: 3, account_limits: {'runtime-A': 6}}});
  await app.choose('runtime-A');
  await app.event('reset-limit');
  assert.deepEqual(app.server.config.account_limits, {});
  assert.equal(app.elements.limit.value, '');
  assert.match(app.elements.status.textContent, /已移除此账号限制/);
});

test('saved configuration is distinguished from the active runtime configuration', async () => {
  const app = await editor({runtimeStale: true});
  await app.choose('runtime-A');
  app.elements.limit.value = '6';
  await app.event('limit-form', 'submit');
  assert.match(app.elements.status.textContent, /配置已保存并回读确认/);
  assert.match(app.elements.status.textContent, /运行中配置尚未确认/);
  assert.doesNotMatch(app.elements.status.textContent, /运行中配置已核对一致/);
  app.server.config.account_limits = {};
  await app.event('refresh');
  assert.match(app.elements.status.textContent, /运行中配置已核对一致/);
});

test('invalid or reserved-only limits never write configuration', async () => {
  const app = await editor({config: {max_concurrency: 3, warm_reserved_slots: 1}});
  await app.choose('runtime-A');
  for (const value of ['', '0', '-1', '1', '1.5', '9007199254740992']) {
    app.elements.limit.value = value;
    await app.event('limit-form', 'submit');
    assert.match(app.elements.status.textContent, /正整数/);
  }
  assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
});

test('auth or configuration failures keep the editor disabled', async () => {
  for (const failPath of [configAPI, authAPI]) {
    const app = await editor({failPath});
    assert.equal(app.elements.editor.disabled, true);
    assert.match(app.elements.status.textContent, /管理认证失败/);
    assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
  }
});

test('unconfirmed writes require a refresh instead of reporting success', async () => {
  for (const options of [{patchError: true}, {badReadback: true}]) {
    const app = await editor({config: {account_limits: {'runtime-A': 3}}, ...options});
    await app.choose('runtime-A');
    app.elements.limit.value = '6';
    await app.event('limit-form', 'submit');
    assert.equal(app.elements.editor.disabled, true);
    assert.ok(app.elements.overrides.querySelectorAll('button').every(button => button.disabled));
    assert.match(app.elements.status.textContent, /保存结果未确认/);
    assert.doesNotMatch(app.elements.status.textContent, /已保存并回读确认/);
  }
});

test('special account IDs remain plain keys and file names remain plain text', async () => {
  const label = '<img src=x onerror=alert(1)>.json';
  const app = await editor({files: [{id: '__proto__', name: label}, {name: 'disk-only.json', disabled: true}]});
  assert.equal(app.elements['auth-id'].children.find(option => option.value === '__proto__').textContent, '认证文件 · ' + label + ' [__proto__]');
  assert.ok(app.elements['auth-id'].children.some(option => option.value === 'disk-only.json' && option.textContent.includes('已停用')));
  await app.choose('__proto__');
  app.elements.limit.value = '4';
  await app.event('limit-form', 'submit');
  assert.equal(Object.hasOwn(app.server.config.account_limits, '__proto__'), true);
  assert.equal(app.server.config.account_limits.__proto__, 4);
  assert.equal({}.polluted, undefined);
});

test('clearing the management key clears account data and disables editing', async () => {
  const app = await editor({config: {account_limits: {'runtime-A': 6}}});
  await app.event('clear-key');
  assert.equal(app.storage.has(storageKey), false);
  assert.equal(app.elements['auth-id'].children.length, 0);
  assert.equal(app.elements['provider-filter'].children.length, 0);
  assert.equal(app.elements.overrides.children.length, 0);
  assert.equal(app.elements.editor.disabled, true);
});

const connectionKey = (family, name, occurrence = 1) => 'connection:' + JSON.stringify([family, name, occurrence]);
const providerFixture = () => ({
  runtimeAccounts: [{id: 'codex-A', auth_index: 'idx-a', provider: 'codex'}, {id: 'codex-B', auth_index: 'idx-b', provider: 'codex'},
    {id: 'claude-C', auth_index: 'idx-c', provider: 'claude'}],
  providers: {'api-keys': {
    codex: [{name: 'chatflowsai-claude-responses', 'base-url': 'https://example.invalid/v1', keys: [{auth_index: 'idx-a', 'api-key': 'dummy-upstream-A'}]},
      {name: 'xingchi', keys: [{'auth-index': 'idx-b', 'api-key': 'dummy-upstream-B'}]}],
    claude: [{name: 'xingchi', keys: [{auth_index: 'idx-c'}]}],
  }},
});

test('AI provider connections come from the host providers page, independently of auth-file provider metadata', async () => {
  const app = await editor({
    ...providerFixture(), config: {account_limits: {'codex-A': 2, 'codex-B': 4, missing: 6}},
    files: [{id: 'oauth', name: 'oauth.json', provider: 'codex', type: 'not-a-connection'}],
  });
  const providers = app.elements['provider-filter'];
  assert.deepEqual(providers.children.map(option => option.value).sort(), ['', 'auth-files', 'unmatched',
    connectionKey('codex', 'chatflowsai-claude-responses'), connectionKey('codex', 'xingchi'), connectionKey('claude', 'xingchi')].sort());
  assert.ok(app.elements['auth-id'].children.find(option => option.value === 'codex-A').textContent.startsWith('Codex · chatflowsai-claude-responses · '));
  assert.equal(app.elements.overrides.children.find(row => row.children[0].textContent.includes('codex-A')).children[1].textContent, 'Codex · chatflowsai-claude-responses');
  providers.value = connectionKey('codex', 'xingchi');
  const requestsBefore = app.calls.length;
  await app.event('provider-filter', 'change');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['', 'codex-B']);
  assert.equal(app.elements.overrides.children.length, 1);
  assert.match(app.elements.empty.textContent, /1 \/ 3/);
  assert.equal(app.calls.length, requestsBefore);
  providers.value = '';
  await app.event('provider-filter', 'change');
  assert.equal(app.elements.overrides.children.length, 3);
});

test('filtered saves use runtime IDs rather than connection names or auth indexes and retain every other limit', async () => {
  const app = await editor({
    ...providerFixture(), config: {priority: 100, account_limits: {'codex-A': 2, 'codex-B': 4, missing: 6}},
  });
  app.elements['provider-filter'].value = connectionKey('codex', 'chatflowsai-claude-responses');
  await app.event('provider-filter', 'change');
  await app.choose('codex-A');
  app.elements.limit.value = '8';
  await app.event('limit-form', 'submit');
  const writes = app.calls.filter(call => call.method === 'PATCH');
  assert.equal(writes.length, 1);
  assert.deepEqual(JSON.parse(writes[0].body), {account_limits: {'codex-A': 8, 'codex-B': 4, missing: 6}});
  assert.equal(app.elements['provider-filter'].value, connectionKey('codex', 'chatflowsai-claude-responses'));
  assert.equal(app.server.config.priority, 100);
  await app.event('reset-limit');
  assert.deepEqual(app.server.config.account_limits, {'codex-B': 4, missing: 6});
  assert.match(app.elements.empty.textContent, /当前筛选暂无已配置账号/);
});

test('auth files and unmatched saved accounts remain separate from AI provider connections', async () => {
  const app = await editor({
    config: {account_limits: {missing: 5}},
    files: [{id: 'legacy', name: 'old.json', provider: '  ', type: ' gemini '}, {id: 'no-provider', name: 'codex-account.json', provider: 7, type: null}],
  });
  assert.ok(!app.elements['provider-filter'].children.some(option => option.value.includes('gemini')));
  app.elements['provider-filter'].value = 'unmatched';
  await app.event('provider-filter', 'change');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['']);
  assert.equal(app.elements.overrides.children[0].children[1].textContent, '未关联 AI 提供商');
  assert.equal(app.elements.overrides.children[0].children[3].children[0].textContent, '移除限制');
  assert.match(html, /更换 API Key 可能改变运行时认证 ID，原限制不会自动转移/);
});

test('changing providers clears hidden selections and retains drafts for accounts that remain visible', async () => {
  const app = await editor(providerFixture());
  await app.choose('codex-A');
  app.elements.limit.value = '7';
  app.elements['provider-filter'].value = connectionKey('codex', 'chatflowsai-claude-responses');
  await app.event('provider-filter', 'change');
  assert.equal(app.elements['auth-id'].value, 'codex-A');
  assert.equal(app.elements.limit.value, '7');
  app.elements['provider-filter'].value = connectionKey('codex', 'xingchi');
  await app.event('provider-filter', 'change');
  assert.equal(app.elements['auth-id'].value, '');
  assert.equal(app.elements.limit.value, '');
  await app.event('limit-form', 'submit');
  assert.match(app.elements.status.textContent, /请先选择/);
  assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
});

test('refresh retains valid provider filters and resets providers removed from the latest metadata', async () => {
  const app = await editor({...providerFixture(), files: []});
  app.elements['provider-filter'].value = connectionKey('codex', 'chatflowsai-claude-responses');
  await app.event('provider-filter', 'change');
  await app.event('refresh');
  assert.equal(app.elements['provider-filter'].value, connectionKey('codex', 'chatflowsai-claude-responses'));
  app.server.providers['api-keys'].codex.shift();
  await app.event('refresh');
  assert.equal(app.elements['provider-filter'].value, '');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value).sort(), ['', 'claude-C', 'codex-B']);
});

test('connection names stay plain text and collide with neither auth-file buckets nor duplicate names', async () => {
  const provider = '<img src=x onerror=alert(1)>';
  const app = await editor({
    config: {account_limits: {special: 2, literal: 3, missing: 4}}, files: [],
    runtimeAccounts: [{id: 'special', auth_index: 'special'}, {id: 'literal', auth_index: 'literal'}],
    providers: {'api-keys': {codex: [{name: provider, keys: [{auth_index: 'special'}]}, {name: 'unmatched', keys: [{auth_index: 'literal'}]},
      {name: 'unmatched', keys: []}]}},
  });
  assert.equal(app.elements['provider-filter'].children.find(option => option.value === connectionKey('codex', provider)).textContent, 'Codex · ' + provider);
  assert.ok(app.elements['provider-filter'].children.some(option => option.value === connectionKey('codex', 'unmatched')));
  assert.ok(app.elements['provider-filter'].children.some(option => option.value === connectionKey('codex', 'unmatched', 2)));
  assert.ok(app.elements['provider-filter'].children.some(option => option.value === 'unmatched'));
  app.elements['provider-filter'].value = connectionKey('codex', provider);
  await app.event('provider-filter', 'change');
  assert.equal(app.elements.overrides.children[0].children[1].textContent, 'Codex · ' + provider);
  assert.equal(app.elements.overrides.children[0].children[1].children.length, 0);
  assert.equal(app.elements.overrides.children[0].children[0].children[0].textContent, '提供商：Codex · ' + provider);
});

test('multiple keys in one connection keep independent runtime limits without exposing upstream secrets', async () => {
  const fixture = providerFixture();
  fixture.providers['api-keys'].codex[0].keys.push({auth_index: 'idx-b', 'api-key': 'dummy-upstream-B'});
  fixture.providers['api-keys'].codex.splice(1);
  const app = await editor({...fixture, config: {account_limits: {'codex-A': 2, 'codex-B': 4}}});
  app.elements['provider-filter'].value = connectionKey('codex', 'chatflowsai-claude-responses');
  await app.event('provider-filter', 'change');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['', 'codex-A', 'codex-B']);
  await app.choose('codex-B'); app.elements.limit.value = '9';
  await app.event('limit-form', 'submit');
  assert.deepEqual(app.server.config.account_limits, {'codex-A': 2, 'codex-B': 9});
  const rendered = JSON.stringify(Object.values(app.elements).map(element => ({text: element.textContent, value: element.value,
    children: element.children.map(child => ({text: child.textContent, value: child.value}))})));
  assert.doesNotMatch(rendered, /dummy-upstream|https:\/\/example/);
  assert.doesNotMatch(JSON.stringify(app.calls), /dummy-upstream|https:\/\/example/);
  assert.equal(app.storage.size, 1);
});

test('missing or ambiguous runtime mappings never create selectable guessed auth IDs', async () => {
  const fixture = providerFixture();
  fixture.runtimeAccounts.push({id: 'different-runtime', auth_index: 'idx-a'});
  fixture.providers['api-keys'].codex[0].keys.push({auth_index: 'not-loaded'});
  const app = await editor({...fixture, config: {account_limits: {'codex-A': 2}}});
  app.elements['provider-filter'].value = connectionKey('codex', 'chatflowsai-claude-responses');
  await app.event('provider-filter', 'change');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['']);
  assert.match(app.elements['provider-status'].textContent, /2 个密钥未能唯一匹配/);
  app.elements['provider-filter'].value = 'unmatched'; await app.event('provider-filter', 'change');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['']);
  assert.match(app.elements.overrides.children[0].children[0].textContent, /codex-A.*未匹配/);
  assert.equal(app.server.config.account_limits['codex-A'], 2);
  assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
});

test('disabled and empty connections stay visible while unavailable provider APIs preserve auth-file editing', async () => {
  const fixture = providerFixture();
  fixture.providers['api-keys'].codex.push({name: 'disabled-connection', disabled: true, keys: []});
  const app = await editor(fixture);
  const disabled = app.elements['provider-filter'].children.find(option => option.value === connectionKey('codex', 'disabled-connection'));
  assert.match(disabled.textContent, /已停用/);
  for (const failPath of [providersAPI, runtimeAccountsAPI]) {
    const fallback = await editor({failPath, failStatus: 503, config: {account_limits: {missing: 3}}});
    assert.equal(fallback.elements.editor.disabled, false);
    assert.match(fallback.elements['provider-status'].textContent, /AI 提供商暂不可用/);
    await fallback.choose('runtime-A'); fallback.elements.limit.value = '5';
    await fallback.event('limit-form', 'submit');
    assert.deepEqual(fallback.server.config.account_limits, {missing: 3, 'runtime-A': 5});
  }
});

test('legacy provider endpoints supply injected indexes without using the legacy auth-file provider field', async () => {
  const app = await editor({failPath: providersAPI, failStatus: 404, files: [],
    runtimeAccounts: [{id: 'real-runtime', auth_index: 'idx-legacy'}],
    legacyResponses: {
      '/v0/management/config': {'openai-compatibility': [{name: 'legacy-connection'}]},
      '/v0/management/openai-compatibility': {'openai-compatibility': [{name: 'legacy-connection',
        'api-key-entries': [{'auth-index': 'idx-legacy'}]}]},
    }});
  assert.equal(app.elements['provider-status'].textContent, '');
  app.elements['provider-filter'].value = connectionKey('openai-compatibility', 'legacy-connection');
  await app.event('provider-filter', 'change');
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['', 'real-runtime']);
});

test('removing an unmatched limit targets its row and preserves the selected current account and other settings', async () => {
  const app = await editor({config: {enabled: true, priority: 100, account_limits: {missing: 5, 'runtime-A': 3}}});
  await app.choose('runtime-A');
  app.server.config.account_limits.external = 7;
  await app.rowAction('missing');
  assert.deepEqual(app.server.config.account_limits, {'runtime-A': 3, external: 7});
  assert.equal(app.server.config.priority, 100);
  assert.equal(app.server.config.enabled, true);
  assert.equal(app.elements['auth-id'].value, 'runtime-A');
  assert.ok(!app.elements.overrides.children.some(row => row.children[0].textContent.includes('missing')));
  assert.match(app.elements.status.textContent, /已保存并回读确认.*已移除此账号限制/);
  const writes = app.calls.filter(call => call.method === 'PATCH');
  assert.equal(writes.length, 1);
  assert.deepEqual(JSON.parse(writes[0].body), {account_limits: {'runtime-A': 3, external: 7}});
});

test('replacing a provider key never transfers its old limit and removing the last unmatched row clears its filter', async () => {
  const app = await editor({...providerFixture(), files: [], config: {account_limits: {'codex-A': 5}}});
  app.server.runtimeAccounts[0] = {id: 'codex-replacement', auth_index: 'idx-replacement', provider: 'codex'};
  app.server.providers['api-keys'].codex[0].keys = [{auth_index: 'idx-replacement'}];
  await app.event('refresh');
  assert.ok(!app.elements['auth-id'].children.some(option => option.value === 'codex-A'));
  assert.ok(app.elements['auth-id'].children.some(option => option.value === 'codex-replacement'));
  await app.choose('codex-replacement');
  assert.equal(app.elements.limit.value, '');
  assert.deepEqual(app.server.config.account_limits, {'codex-A': 5});
  assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
  app.elements['provider-filter'].value = 'unmatched';
  await app.event('provider-filter', 'change');
  await app.rowAction('codex-A');
  assert.deepEqual(app.server.config.account_limits, {});
  assert.ok(!app.elements['provider-filter'].children.some(option => option.value === 'unmatched'));
  assert.equal(app.elements['provider-filter'].value, '');
  assert.ok(app.elements['auth-id'].children.some(option => option.value === 'codex-replacement'));
});

test('an unmatched account that reappears becomes selectable and editable with its retained limit', async () => {
  const app = await editor({files: [], config: {account_limits: {'runtime-returned': 5}}});
  assert.deepEqual(app.elements['auth-id'].children.map(option => option.value), ['']);
  app.server.files = [{id: 'runtime-returned', name: 'returned.json'}];
  await app.event('refresh');
  await app.rowAction('runtime-returned');
  assert.equal(app.elements['auth-id'].value, 'runtime-returned');
  assert.equal(app.elements.limit.value, '5');
  assert.equal(app.elements.overrides.children[0].children[3].children[0].textContent, '编辑');
  assert.doesNotMatch(app.elements.overrides.children[0].children[0].textContent, /未匹配/);
  assert.equal(app.calls.filter(call => call.method === 'PATCH').length, 0);
});
