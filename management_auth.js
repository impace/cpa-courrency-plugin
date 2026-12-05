// 两个页面共用认证存储。默认按标签页保存，长期保存必须由用户主动选择。
const CPAAuth = (() => {
  const key = 'cpa-account-concurrency-impace.management-key';
  const legacy = 'cpa-account-concurrency.management-key';
  let memory = '', remembered = false, migrationWarning = '';
  function storage(name) { try { return globalThis[name]; } catch (_) { return null; } }
  const session = storage('sessionStorage'), local = storage('localStorage');
  if (!session || !local) migrationWarning = '部分浏览器存储不可用，无法核对旧版密钥残留；如曾保存过请清理站点数据。';
  for (const store of [session, local]) {
    try { if (store) store.removeItem(legacy); }
    catch (_) { migrationWarning = '旧版密钥无法自动清除，请在浏览器站点数据中清除。'; }
  }
  try { memory = session?.getItem(key) || ''; } catch (_) {}
  if (!memory) {
    try { memory = local?.getItem(key) || ''; remembered = !!memory; } catch (_) {}
  }
  // BFCache retains JavaScript memory. Storage is kept according to the user's
  // choice, but a departed page must not retain an authenticated memory copy.
  globalThis.addEventListener?.('pagehide', () => { memory = ''; remembered = false; });
  function remove() {
    // 若持久化存储被禁止访问，不声称已成功清除其中的历史数据。
    let failed = false;
    for (const store of [session, local]) {
      try { if (store) store.removeItem(key); } catch (_) { failed = true; }
    }
    if (failed) throw new Error('浏览器存储清理失败');
  }
  return {
    read: () => memory,
    remembered: () => remembered,
    warning: () => migrationWarning,
    save(value, remember) {
      remove();
      memory = value; remembered = false;
      const store = remember ? local : session;
      if (!store) return '密钥仅在当前页面内存中使用，刷新后需重新输入。';
      try { store.setItem(key, value); remembered = !!remember; }
      catch (_) { return '浏览器无法保存密钥，仅在当前页面内存中使用。'; }
      return remember ? '已按你的选择长期记住密钥。' : '密钥仅按当前标签页保存，刷新可继续使用。';
    },
    clear() { memory = ''; remembered = false; remove(); },
  };
})();
