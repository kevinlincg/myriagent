// 側欄艦隊視圖與縮放規則（純函式，不碰 DOM）：
// 1. 帳戶名稱清理（移除舊版「（本機）」後綴）與真實電腦名稱解析
// 2. 依電腦分組建立艦隊切換列（rail）與電腦艙體（decks），計算每台電腦的執行中、等待與今日 token 合計
// 3. 帳戶／對話分隔比例限制與預設展開規則

const isObj = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
const str = (v) => (typeof v === 'string' && v.trim() ? v.trim() : '');
const num = (v) => (typeof v === 'number' && Number.isFinite(v) && v >= 0 ? v : 0);

export const SPLIT_MIN = 0.18;
export const SPLIT_MAX = 0.86;
export const SPLIT_DEFAULT = 0.48;

/** 每台電腦的預設識別色（依配對順序循環，與代理色系區隔） */
const MACHINE_PALETTE = ['#38BDF8', '#34D399', '#A78BFA', '#F472B6', '#FBBF24', '#2DD4BF'];

/** 去掉舊版預設帳戶名稱結尾的「（本機）」，讓多台電腦看名稱不再混亂 */
export function cleanAccountLabel(label) {
  const s = typeof label === 'string' ? label : '';
  if (s.endsWith('（本機）')) {
    const trimmed = s.slice(0, -4).trim();
    if (trimmed) return trimmed;
  }
  return s;
}

/** 限制帳戶／對話上下分隔比例在安全範圍內 */
export function clampSplitRatio(ratio) {
  const n = Number(ratio);
  if (!Number.isFinite(n)) return SPLIT_DEFAULT;
  return Math.max(SPLIT_MIN, Math.min(SPLIT_MAX, Math.round(n * 1000) / 1000));
}

/** 依電腦識別碼決定一個穩定的代表色 */
export function machineAccent(deviceId, index = 0) {
  if (!deviceId) return MACHINE_PALETTE[index % MACHINE_PALETTE.length];
  let h = 0;
  for (let i = 0; i < deviceId.length; i++) h = ((h << 5) - h + deviceId.charCodeAt(i)) | 0;
  return MACHINE_PALETTE[Math.abs(h) % MACHINE_PALETTE.length];
}

/** 這台桌面電腦在 remote.devices 裡的真實名稱與 id（瀏覽器版或未配對回 null） */
export function selfDeviceInfo(remote, isHub) {
  if (isHub || !isObj(remote)) return null;
  const ownId = str(remote.sync && remote.sync.deviceId) || str(remote.deviceId);
  const devices = Array.isArray(remote.devices) ? remote.devices : [];
  const mine = devices.find((d) => isObj(d) && (d.self === true || (ownId && d.id === ownId)));
  if (!mine) return ownId ? { id: ownId, name: ownId } : null;
  return { id: str(mine.id) || ownId, name: str(mine.name) || str(mine.machineName) || ownId };
}

/** 某台電腦艙體預設要不要展開：Hub 網頁預設全展開；桌面版預設只展開此機 */
export function defaultDeckOpen(isSelf, isHub) {
  return isHub ? true : !!isSelf;
}

function cellOf(account, deviceId) {
  if (!isObj(account) || !Array.isArray(account.devices) || !deviceId) return null;
  return account.devices.find((c) => isObj(c) && c.deviceId === deviceId) || null;
}

function accountTokenTotals(tokensState, accountId) {
  const rec = tokensState && isObj(tokensState.accounts) ? tokensState.accounts[accountId] : null;
  const today = rec && isObj(rec.today) ? rec.today : null;
  if (!today) return { input: 0, output: 0 };
  const input = num(today.input) + num(today.cacheRead) + num(today.cacheWrite);
  const output = num(today.output);
  return { input, output };
}

function sessionCounts(sess) {
  if (!isObj(sess)) return { running: 0, waiting: 0, background: 0, programs: 0, subagents: 0 };
  return {
    running: num(sess.running),
    waiting: num(sess.waiting),
    background: num(sess.background),
    programs: num(sess.programs),
    subagents: num(sess.subagents),
  };
}

/**
 * 依電腦分組建立側欄艦隊模型：
 * - hasMultiDevice：是否有多台電腦（或是 Hub 網頁且至少有一台配對電腦）；false 時側欄維持精簡單一清單，不額外加電腦分組框
 * - decks：每台未撤銷電腦一個艙體（桌面版「此機」排第一，其餘在線在前、離線在後），內含屬於該台的帳戶與摘要數據
 * - ungrouped：沒有歸屬到任何電腦的帳戶（安全網，確保任何帳戶都不會憑空消失）
 */
export function buildFleetDecks({ accounts, remote, tokens, isHub } = {}) {
  const accts = Array.isArray(accounts) ? accounts.filter(isObj) : [];
  const rawDevices = isObj(remote) && Array.isArray(remote.devices) ? remote.devices.filter((d) => isObj(d) && str(d.id) && !d.revoked) : [];
  const ownId = !isHub && isObj(remote) ? (str(remote.sync && remote.sync.deviceId) || str(remote.deviceId)) : '';

  const devices = rawDevices.map((d, idx) => {
    const id = str(d.id);
    const self = !isHub && (d.self === true || (!!ownId && id === ownId));
    const name = str(d.name) || str(d.machineName) || id;
    return {
      id,
      name,
      self,
      online: self ? true : d.online === true,
      reconnecting: !self && d.reconnecting === true,
      accent: machineAccent(id, idx),
    };
  });

  // 排序：桌面版「此機」固定最前面；其餘在線優先、再保留原本順序
  devices.sort((a, b) => {
    if (a.self !== b.self) return a.self ? -1 : 1;
    if (a.online !== b.online) return a.online ? -1 : 1;
    return 0;
  });

  const hasMultiDevice = isHub ? devices.length >= 1 : devices.length >= 2;
  if (!hasMultiDevice) {
    return { hasMultiDevice: false, decks: [], ungrouped: accts };
  }

  const devMap = new Map(devices.map((d) => [d.id, d]));
  const assigned = new Set();

  const decks = devices.map((d) => {
    const items = [];
    let running = 0, waiting = 0, background = 0, programs = 0, subagents = 0;
    let readyCount = 0;
    let todayIn = 0, todayOut = 0;

    for (const a of accts) {
      const c = cellOf(a, d.id);
      let match = false;
      let status = a.status || 'checking';
      let statusText = a.statusText || '';
      let email = a.email || '';
      let sess = null;

      if (c && c.status !== 'absent') {
        match = true;
        status = str(c.status) || status;
        statusText = typeof c.statusText === 'string' ? c.statusText : statusText;
        email = str(c.email) || email;
        if (d.self && !a.remoteOnly) {
          sess = sessionCounts(a.sessions);
        } else if (isObj(c.sessions)) {
          sess = sessionCounts(c.sessions);
        } else if (isHub && (!Array.isArray(a.devices) || a.devices.filter((x) => x && x.status !== 'absent').length <= 1)) {
          sess = sessionCounts(a.sessions);
        } else {
          sess = sessionCounts(null);
        }
      } else if (!isHub && d.self && !a.remoteOnly) {
        match = true;
        sess = sessionCounts(a.sessions);
      } else if (isHub && !Array.isArray(a.devices) && str(a.deviceId) === d.id) {
        match = true;
        sess = sessionCounts(a.sessions);
      }

      if (!match) continue;
      assigned.add(a.id);

      // 找出同一個共享帳戶還有登入在哪幾台其他電腦（供卡片顯示清楚的機器名微標籤）
      const syncedOthers = [];
      if (Array.isArray(a.devices)) {
        for (const oc of a.devices) {
          if (!isObj(oc) || oc.deviceId === d.id || oc.status === 'absent') continue;
          const od = devMap.get(oc.deviceId);
          if (!od) continue;
          syncedOthers.push({
            id: od.id,
            name: od.name,
            self: od.self,
            online: od.online,
            status: str(oc.status) || 'checking',
            accent: od.accent,
          });
        }
      }

      if (status === 'ready') readyCount++;
      running += sess.running;
      waiting += sess.waiting;
      background += sess.background;
      programs += sess.programs;
      subagents += sess.subagents;

      const tk = accountTokenTotals(tokens, a.id);
      todayIn += tk.input;
      todayOut += tk.output;

      items.push({
        key: d.id + '::' + a.id,
        account: a,
        deviceId: d.id,
        deviceName: d.name,
        isSelfDevice: d.self,
        isDeviceOnline: d.online,
        status,
        statusText,
        email,
        sessions: sess,
        syncedOthers,
        remoteOnlyInDeck: !isHub && !d.self && a.remoteOnly === true,
      });
    }

    return {
      ...d,
      items,
      readyCount,
      totalCount: items.length,
      running,
      waiting,
      background,
      programs,
      subagents,
      todayIn,
      todayOut,
    };
  });

  const ungrouped = accts.filter((a) => !assigned.has(a.id));
  return { hasMultiDevice: true, decks, ungrouped };
}
