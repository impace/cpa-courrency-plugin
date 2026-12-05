const CPAProviders = (() => {
  'use strict';
  const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);
  const text = value => typeof value === 'string' ? value.trim() : '';
  const own = (value, key) => Object.prototype.hasOwnProperty.call(value, key);
  async function read(request, providersAPI, managementBase, runtimeAccounts) {
    if (!Array.isArray(runtimeAccounts) || runtimeAccounts.some(account => !object(account) || !text(account.id) || !text(account.auth_index)))
      throw new Error('运行时账号索引格式不正确。');
    const byIndex = new Map();
    for (const account of runtimeAccounts) {
      const index = text(account.auth_index), id = text(account.id);
      if (!byIndex.has(index)) byIndex.set(index, new Set());
      byIndex.get(index).add(id);
    }
    let host;
    try { host = await request(providersAPI); }
    catch (error) {
      if (error.status !== 404) throw error;
      host = await request(managementBase + '/config');
    }
    if (!object(host)) throw new Error('AI 提供商配置格式不正确。');
    const labels = {gemini: 'Gemini', interactions: 'Interactions API', codex: 'Codex',
      meta: 'Muse (Meta)', xai: 'xAI', claude: 'Claude', vertex: 'Vertex', 'openai-compatibility': 'OpenAI 兼容'};
    const legacy = {'gemini-api-key': 'gemini', 'interactions-api-key': 'interactions', 'codex-api-key': 'codex',
      'meta-api-key': 'meta', 'xai-api-key': 'xai', 'claude-api-key': 'claude', 'vertex-api-key': 'vertex',
      'openai-compatibility': 'openai-compatibility'};
    const grouped = object(host['api-keys']);
    const families = grouped ? Object.entries(host['api-keys']) : [];
    if (!grouped) {
      for (const [field, family] of Object.entries(legacy)) {
        if (!Array.isArray(host[field]) || !host[field].length) continue;
        const response = await request(managementBase + '/' + field);
        if (!object(response) || !Array.isArray(response[field])) throw new Error('AI 提供商列表格式不正确。');
        families.push([family, response[field]]);
      }
    }
    const result = [], warnings = [], occurrences = new Map();
    for (const [family, groups] of families) {
      if (!Array.isArray(groups)) throw new Error('AI 提供商连接列表格式不正确。');
      for (const [groupIndex, group] of groups.entries()) {
        if (!object(group)) throw new Error('AI 提供商连接格式不正确。');
        const name = text(group.name) || '连接 #' + (groupIndex + 1);
        const identity = JSON.stringify([family, name]);
        const ordinal = (occurrences.get(identity) || 0) + 1;
        occurrences.set(identity, ordinal);
        const key = 'connection:' + JSON.stringify([family, name, ordinal]);
        const label = (own(labels, family) ? labels[family] : family) + ' · ' + name + (ordinal > 1 ? ' #' + ordinal : '');
        const keys = grouped ? group.keys : family === 'openai-compatibility' ? group['api-key-entries'] : [group];
        if (keys != null && !Array.isArray(keys)) throw new Error('AI 提供商密钥列表格式不正确。');
        const indexedKeys = keys?.length ? keys : family === 'openai-compatibility' ? [group] : [];
        const accounts = [];
        let unmatched = 0;
        for (const [keyIndex, entry] of indexedKeys.entries()) {
          if (!object(entry)) throw new Error('AI 提供商密钥索引格式不正确。');
          const index = text(entry.auth_index) || text(entry['auth-index']);
          const ids = byIndex.get(index);
          if (!ids || ids.size !== 1) { unmatched++; continue; }
          const id = ids.values().next().value;
          accounts.push({id, label: '密钥 #' + (keyIndex + 1) + ' [' + id + ']',
            disabled: group.disabled === true || entry.disabled === true});
        }
        if (unmatched) warnings.push(label + '：' + unmatched + ' 个密钥未能唯一匹配运行时账号');
        result.push({key, label, accounts, disabled: group.disabled === true});
      }
    }
    // Persist only presentation metadata in the caller's page memory. Host API
    // keys, headers and URLs must not escape this read or enter browser storage.
    return {connections: result, warning: warnings.length ? warnings.join('；') + '。请刷新或检查宿主加载状态；不会猜测认证 ID。' : ''};
  }
  return {read};
})();
