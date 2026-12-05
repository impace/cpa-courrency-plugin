// 两个页面共用连接存储。地址与密钥一起保存，长期保存必须由用户主动选择。
const CPAAuth = (() => {
  const key = 'cpa-account-concurrency-impace.management-key';
  const addressKey = 'cpa-account-concurrency-impace.management-address';
  const legacy = 'cpa-account-concurrency.management-key';
  const resource = globalThis.location?.pathname?.match(/^(.*?)\/v0\/resource\/plugins\/[^/]+\//);
  const prefix = resource ? resource[1] : '';
  let memory = '', address = '', remembered = false, migrationWarning = '';
  function normalizeAddress(value) {
    value = value.trim();
    if (!value) return '';
    let url;
    try { url = new URL(value); } catch (_) {}
    if (!url || !['http:', 'https:'].includes(url.protocol) || url.username || url.password || url.search || url.hash)
      throw new Error('CPA 服务地址必须是完整的 http:// 或 https:// 地址，可包含端口和路径前缀，请勿包含账号、密码、查询参数或片段。');
    const path = url.pathname.replace(/\/+$/, '').replace(/\/(?:management\.html|v[08]\/management)$/, '').replace(/\/+$/, '');
    return url.origin + path;
  }
  function storage(name) { try { return globalThis[name]; } catch (_) { return null; } }
  const session = storage('sessionStorage'), local = storage('localStorage');
  if (!session || !local) migrationWarning = '部分浏览器存储不可用，无法核对旧版密钥残留；如曾保存过请清理站点数据。';
  for (const store of [session, local]) {
    try { if (store) store.removeItem(legacy); }
    catch (_) { migrationWarning = '旧版密钥无法自动清除，请在浏览器站点数据中清除。'; }
  }
  function restore(store, persistent) {
    try {
      const value = store?.getItem(key) || '';
      if (!value) return false;
      const base = normalizeAddress(store.getItem(addressKey) || '');
      memory = value; address = base; remembered = persistent;
      return true;
    } catch (_) { return false; }
  }
  if (!restore(session, false)) restore(local, true);
  // BFCache retains JavaScript memory. Storage is kept according to the user's
  // choice, but a departed page must not retain an authenticated memory copy.
  globalThis.addEventListener?.('pagehide', () => { memory = ''; address = ''; remembered = false; });
  function remove() {
    // 若持久化存储被禁止访问，不声称已成功清除其中的历史数据。
    let failed = false;
    for (const store of [session, local]) {
      for (const name of [key, addressKey]) {
        try { if (store) store.removeItem(name); } catch (_) { failed = true; }
      }
    }
    if (failed) throw new Error('浏览器存储清理失败');
  }
  return {
    read: () => memory,
    address: () => address,
    url: path => (address || prefix) + path,
    remembered: () => remembered,
    warning: () => migrationWarning,
    save(value, remember, base = '') {
      const normalized = normalizeAddress(base);
      remove();
      memory = value; address = normalized; remembered = false;
      const store = remember ? local : session;
      if (!store) return '地址和密钥仅在当前页面内存中使用，刷新后需重新输入。';
      try {
        if (address) store.setItem(addressKey, address);
        store.setItem(key, value); remembered = !!remember;
      }
      catch (_) { return '浏览器无法保存连接，地址和密钥仅在当前页面内存中使用。'; }
      return remember ? '已按你的选择长期记住地址和密钥。' : '地址和密钥仅按当前标签页保存，刷新可继续使用。';
    },
    clear() { memory = ''; address = ''; remembered = false; remove(); },
  };
})();
