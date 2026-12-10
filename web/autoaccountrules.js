// 新對話的同代理自動選帳戶；舊遠端主機不接受這個擴充。
const supported = new Set(['Claude', 'Codex', 'Antigravity', 'Grok']);

export function autoAccountSupported(hub, localBridge) {
  return !hub && localBridge === true;
}

export function autoAccountNewTitle(local, header) {
  if (!local || (header && (header.replica || header.deviceId))) return '在這個窗格開新對話（Ctrl+N）';
  if (!header || !header.provider) return '選代理種類，自動挑帳戶開新對話（Ctrl+N）';
  return '沿用目前代理種類，自動挑帳戶開新對話（Ctrl+N）';
}

/** 只列有已登入本機帳戶的代理種類；實際額度與模型由後端再次核對。 */
export function autoAccountProviders(accounts, providers) {
  const ready = new Set((accounts || []).filter((a) => a && !a.remoteOnly && a.status === 'ready' && supported.has(a.provider)).map((a) => a.provider));
  const list = [], seen = new Set();
  for (const p of providers || []) {
    if (p && ready.has(p.key) && !seen.has(p.key)) { list.push({ key: p.key, name: p.name || p.key }); seen.add(p.key); }
  }
  for (const key of ready) if (!seen.has(key)) list.push({ key, name: key });
  return list;
}
