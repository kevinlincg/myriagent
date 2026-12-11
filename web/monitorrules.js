// 電腦狀態面板（monitor.js）的純規則：格式化、嚴重度與延遲分級、顯示卡與 CPU 溫度、每台的歷史、要畫的電腦清單、走勢圖的路徑。
// 協定見 docs/web-protocol.md（第一節 deviceStats、第二節 monitor）。
// 沒有 import、不碰 DOM、不讀時鐘：現在時間一律由呼叫端傳入（tools/ui-probe/monitorrules.test.mjs 以 data: URL 直接匯入測試）。
// 樣本時間只拿來顯示「幾秒前」與走勢圖的橫軸，不拿來排序；新舊只看每台各自的 seq（同一份資料會在別台更新時重送）。

/**
 * 每台留幾個樣本（本機約每秒一個、其他電腦約每 2 秒一個）：要比走勢圖的視窗（WINDOW_MS）多留一段——圖滑動時左緣外要有點可以畫
 * （SLIDE_LEAD_MS；2026-12-03 以前是 90，本機的圖只有 90 秒而且每一筆都丟掉最左邊的一點）
 */
export const HISTORY_MAX = 135;
/** 走勢圖的橫軸：最新樣本往前最多多久 */
export const WINDOW_MS = 120000;
/** 歷史還不到 WINDOW_MS 時橫軸拉滿現有的長度，但至少這麼長（剛開始的兩三點不會被拉成整片） */
export const MIN_SPAN_MS = 30000;
/** 樣本超過多久標「資料過時」 */
export const STALE_MS = 20000;
/** 速率圖的刻度至少到這麼多（位元組／秒）：閒置時的幾十 B/s 不會被放大成滿版的鋸齒 */
export const MIN_RATE_SCALE = 8 * 1024;
/** 延遲圖的刻度至少到這麼多（毫秒） */
export const MIN_RTT_SCALE = 100;

const isObj = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
const str = (v) => (typeof v === 'string' && v ? v : null);
const num = (v) => (typeof v === 'number' && Number.isFinite(v) ? v : null);
const nonNeg = (v) => { const n = num(v); return n !== null && n >= 0 ? n : null; };

// ───── 格式化 ─────

const UNITS = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];

/** 位元組（1024 進位）：512 B、1.5 KB、12 MB、931 GB；小於 10 留一位小數。不是有限的非負數回 '—' */
export function fmtBytes(n) {
  const v = nonNeg(n);
  if (v === null) return '—';
  let i = 0, x = v;
  while (x >= 1024 && i < UNITS.length - 1) { x /= 1024; i++; }
  if (i === 0) return Math.round(x) + ' B';
  const t = x < 10 ? x.toFixed(1) : String(Math.round(x));
  return t.replace(/\.0$/, '') + ' ' + UNITS[i];
}

/** 速率（位元組／秒）：0 B/s、980 B/s、1.2 KB/s、12 MB/s */
export function fmtRate(bps) {
  const t = fmtBytes(bps);
  return t === '—' ? '—' : t + '/s';
}

/** 一對容量：同單位時只寫一次（512 / 931 GB），不同時各自寫（800 MB / 1.5 GB） */
export function fmtPair(used, total) {
  const a = fmtBytes(used), b = fmtBytes(total);
  if (a === '—' || b === '—') return '—';
  const ua = a.split(' ')[1], ub = b.split(' ')[1];
  return ua === ub ? a.split(' ')[0] + ' / ' + b : a + ' / ' + b;
}

/** 百分比的數字（不含 %）：小於 10 留一位小數（3.4），其他取整數；null 回 '—' */
export function fmtPct(p) {
  const v = num(p);
  if (v === null) return '—';
  const c = Math.min(100, Math.max(0, v));
  return c < 10 && c > 0 ? c.toFixed(1).replace(/\.0$/, '') : String(Math.round(c));
}

/** 開機時間：12 分鐘、5 小時 12 分、3 天 4 小時；null 或負數回 null */
export function fmtUptime(sec) {
  const s = nonNeg(sec);
  if (s === null) return null;
  const m = Math.floor(s / 60), hr = Math.floor(m / 60), d = Math.floor(hr / 24);
  if (d >= 1) return d + ' 天' + (hr % 24 ? ' ' + (hr % 24) + ' 小時' : '');
  if (hr >= 1) return hr + ' 小時' + (m % 60 ? ' ' + (m % 60) + ' 分' : '');
  return Math.max(1, m) + ' 分鐘';
}

/** 多久以前（毫秒）：剛剛、12 秒前、3 分鐘前、2 小時前、3 天前 */
export function fmtAgo(ms) {
  const v = nonNeg(ms);
  if (v === null) return '';
  const s = Math.floor(v / 1000);
  if (s < 3) return '剛剛';
  if (s < 60) return s + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分鐘前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小時前';
  return Math.floor(s / 86400) + ' 天前';
}

/** 使用量的百分比（0～100）；總量不是正數回 null */
export function pct(used, total) {
  const u = nonNeg(used), t = num(total);
  if (u === null || t === null || t <= 0) return null;
  return Math.min(100, (u / t) * 100);
}

// ───── 分級（嚴重度一律同時給文字：不只靠顏色）─────

function level(p, warnAt, maxAt, texts) {
  const v = num(p);
  if (v === null) return { sev: 'none', text: '' };
  if (v >= maxAt) return { sev: 'max', text: texts[2] };
  if (v >= warnAt) return { sev: 'warn', text: texts[1] };
  return { sev: 'ok', text: texts[0] };
}

/** CPU：≥70 偏高、≥90 滿載 */
export const cpuLevel = (p) => level(p, 70, 90, ['正常', '偏高', '滿載']);
/** 記憶體：≥80 偏高、≥92 吃緊 */
export const memLevel = (p) => level(p, 80, 92, ['正常', '偏高', '吃緊']);
/** 磁碟：≥85 偏高、≥95 快滿 */
export const diskLevel = (p) => level(p, 85, 95, ['正常', '偏高', '快滿']);
/** 顯示卡：同 CPU（≥70 偏高、≥90 滿載） */
export const gpuLevel = (p) => level(p, 70, 90, ['正常', '偏高', '滿載']);
/** CPU 溫度（攝氏）：≥80 偏高、≥90 過熱 */
export const tempLevel = (c) => level(c, 80, 90, ['正常', '偏高', '過熱']);

// ───── 顯示卡與 CPU 溫度 ─────

/** 溫度：52°C（取整數）；不是有限數回 '—' */
export function fmtTemp(c) {
  const v = num(c);
  return v === null ? '—' : Math.round(v) + '°C';
}

/** 溫度條的長度：0～100 °C 對應 0～100% */
export function tempPct(c) {
  const v = num(c);
  return v === null ? null : Math.min(100, Math.max(0, v));
}

/** 溫度的來源（DeviceStats 的 cpuTempSource）：short 放在列尾、long 放在說明；不認得的照原樣（截短） */
const TEMP_SOURCES = new Map([
  ['hwinfo', { short: 'HWiNFO', long: 'HWiNFO' }],
  ['lhm', { short: 'LHM', long: 'LibreHardwareMonitor' }],
  ['ohm', { short: 'OHM', long: 'OpenHardwareMonitor' }],
  ['acpi', { short: 'ACPI', long: 'ACPI 熱區（主機板回報的，未必是 CPU 核心的溫度）' }],
]);
export function tempSource(src) {
  const s = str(src);
  if (!s) return null;
  return TEMP_SOURCES.get(s) || { short: s.slice(0, 8), long: s };
}

/** 顯示卡名稱看得出的廠牌（列首的標籤）；看不出回 null */
export function gpuVendor(name) {
  const n = (str(name) || '').toLowerCase();
  if (/nvidia|geforce|quadro|tesla|\brtx\b|\bgtx\b/.test(n)) return 'NVIDIA';
  if (/\bamd\b|radeon|\bati\b/.test(n)) return 'AMD';
  if (/intel|\barc\b|\biris\b|\buhd\b/.test(n)) return 'Intel';
  if (/qualcomm|adreno/.test(n)) return 'Adreno';
  return null;
}

/**
 * 每張顯示卡那一列的標籤：只有一張是「GPU」；多張時用廠牌（同廠牌的加編號：NVIDIA1、NVIDIA2），看不出廠牌的是 GPU1、GPU2…（依清單位置）
 */
export function gpuLabels(gpus) {
  const list = Array.isArray(gpus) ? gpus : [];
  if (list.length <= 1) return list.map(() => 'GPU');
  const tags = list.map((g) => gpuVendor(g && g.name));
  const total = new Map();
  for (const t of tags) if (t) total.set(t, (total.get(t) || 0) + 1);
  const seen = new Map();
  return tags.map((t, i) => {
    if (!t) return 'GPU' + (i + 1);
    if (total.get(t) === 1) return t;
    seen.set(t, (seen.get(t) || 0) + 1);
    return t + seen.get(t);
  });
}

/**
 * 與伺服器的往返延遲：≤60ms 良好（4 格）、≤150 普通（3 格）、≤400 偏慢（2 格）、更慢（1 格）；
 * null 是沒有連線（未配對的這台是「未配對」）
 */
export function latencyLevel(rtt, unpaired = false) {
  const v = nonNeg(rtt);
  if (v === null) return { tier: 'none', text: unpaired ? '未配對' : '未連線', bars: 0 };
  if (v <= 60) return { tier: 'good', text: '良好', bars: 4 };
  if (v <= 150) return { tier: 'fair', text: '普通', bars: 3 };
  if (v <= 400) return { tier: 'slow', text: '偏慢', bars: 2 };
  return { tier: 'slow', text: '很慢', bars: 1 };
}

/** 延遲的數字（不含單位）：小於 10 留一位小數 */
export function fmtRtt(rtt) {
  const v = nonNeg(rtt);
  if (v === null) return '—';
  return v < 10 ? v.toFixed(1).replace(/\.0$/, '') : String(Math.round(v));
}

/** 環形量表外圈刻度環每秒轉幾度：閒置約 60 秒一圈、滿載約 3 秒一圈；沒有資料不轉 */
export function spinRate(cpu) {
  const v = num(cpu);
  if (v === null) return 0;
  return 6 + Math.min(100, Math.max(0, v)) * 1.14;
}

// ───── deviceStats（web-protocol 第一節）─────

/**
 * 一筆 DeviceStatsView 整理成畫面用的形狀（數字不是有限值的換成 null、百分比夾在 0～100、磁碟只留名稱是字串而且總量是正數的）。
 * 不是物件、或 id 與 self 都不能用（不是這台而且沒有 id）的回 null
 */
export function normalizeStats(v) {
  if (!isObj(v)) return null;
  const self = v.self === true;
  const id = str(v.id);
  if (!self && !id) return null;
  const memTotal = num(v.memTotal);
  const memUsed = nonNeg(v.memUsed);
  const disks = Array.isArray(v.disks) ? v.disks.filter((d) => isObj(d) && str(d.name) && num(d.total) > 0)
    .map((d) => ({ name: d.name, used: Math.min(nonNeg(d.used) ?? 0, d.total), total: d.total })) : [];
  const cpu = num(v.cpu);
  const gpus = Array.isArray(v.gpus) ? v.gpus.filter((g) => isObj(g) && str(g.name)).map((g) => {
    const util = num(g.util);
    const total = num(g.memTotal);
    const used = nonNeg(g.memUsed);
    const mem = total !== null && total > 0 && used !== null;
    return { name: g.name, util: util === null ? null : Math.min(100, Math.max(0, util)), memUsed: mem ? Math.min(used, total) : null, memTotal: mem ? total : null };
  }) : [];
  const hardware = normalizeHardware(isObj(v.hardware) ? { ...v.hardware, ageMs: (nonNeg(v.hardware.ageMs) ?? 3600000) + (nonNeg(v.ageMs) ?? 0) } : null);
  const fresh = hardware && !hardware.stale ? hardware : null;
  const gpusFromHardware = !gpus.length && !!fresh && fresh.gpuUtil !== null;
  if (gpusFromHardware) gpus.push({ name: fresh.gpuName || 'GPU', util: fresh.gpuUtil, memUsed: fresh.gpuMemTotal > 0 && fresh.gpuMemUsed <= fresh.gpuMemTotal ? fresh.gpuMemUsed : null, memTotal: fresh.gpuMemTotal > 0 && fresh.gpuMemUsed !== null && fresh.gpuMemUsed <= fresh.gpuMemTotal ? fresh.gpuMemTotal : null });
  const temp = num(v.cpuTemp) ?? (fresh && fresh.cpuTemp);
  return {
    cpuTempFromHardware: num(v.cpuTemp) === null && !!fresh && fresh.cpuTemp !== null,
    gpusFromHardware,
    hardwareBaseAgeMs: nonNeg(v.hardware?.ageMs),
    id,
    self,
    name: str(v.name),
    seq: num(v.seq),
    ageMs: nonNeg(v.ageMs) ?? 0,
    cpu: cpu === null ? null : Math.min(100, Math.max(0, cpu)),
    cores: num(v.cores) > 0 ? Math.round(v.cores) : null,
    cpuName: str(v.cpuName),
    memUsed: memTotal !== null && memTotal > 0 && memUsed !== null ? Math.min(memUsed, memTotal) : null,
    memTotal: memTotal !== null && memTotal > 0 ? memTotal : null,
    disks,
    netRx: nonNeg(v.netRx),
    netTx: nonNeg(v.netTx),
    rttMs: nonNeg(v.rttMs),
    uptimeSec: nonNeg(v.uptimeSec),
    gpus,
    hardware,
    cpuTemp: temp !== null && temp > -100 && temp < 200 ? temp : null,
    cpuTempSource: temp !== null ? str(v.cpuTempSource) : null,
  };
}

/**
 * deviceStats 的 hub（MyriagentHub 主機自己的負載；HubStatsView）：數值欄位同 DeviceStatsView（沒有 id、self、rttMs），另有 devices（在線的電腦數）、
 * browsers（連著的瀏覽器連線數）。不是物件（null、省略：未配對、伺服器較舊、還沒取樣）回 null
 */
export function normalizeHub(v) {
  if (!isObj(v)) return null;
  const s = normalizeStats(Object.assign({}, v, { id: 'hub', self: false }));
  const count = (x) => (nonNeg(x) === null ? null : Math.round(x));
  // desk：伺服器那台可以遠端桌面（MyriagentDesk 的伺服器模式裝好了；2026-12-03）
  return Object.assign(s, { id: null, hub: true, rttMs: null, devices: count(v.devices), browsers: count(v.browsers), desk: v.desk === true });
}

/** deviceStats 的 devices 整份：整理過的清單（不合格的略過；同一台出現兩次只留第一筆） */
export function parseDeviceStats(list) {
  const out = [];
  const seen = new Set();
  for (const raw of Array.isArray(list) ? list : []) {
    const s = normalizeStats(raw);
    if (!s) continue;
    const key = statsKey(s);
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(s);
  }
  return out;
}

/** 歷史與卡片的鍵：MyriagentHub 主機是 'hub'；這台一律是 'self'（未配對時沒有 id，配對完成後 id 才出現，鍵不變），其他電腦是 id */
export function statsKey(s) {
  if (s && s.hub) return 'hub';
  return s && s.self ? 'self' : (s && s.id) || '';
}

/** 一筆樣本的取樣時間（收到時間 − ageMs） */
export const sampleAt = (s, receivedAt) => receivedAt - ((s && s.ageMs) || 0);

/**
 * 把一則 deviceStats 併進每台的歷史（Map：鍵 → { seq, points: [{ t, cpu, mem, rx, tx, rtt }] }）：seq 和上一筆不同（含 null、變小）才加一點，
 * 每台最多 HISTORY_MAX 點；這則沒有的電腦保留歷史（離線再回來時接著畫）。回傳有加點的鍵
 */
export function mergeHistory(history, entries, receivedAt) {
  const changed = [];
  for (const s of entries) {
    const key = statsKey(s);
    if (!key) continue;
    let rec = history.get(key);
    if (!rec) { rec = { seq: undefined, points: [] }; history.set(key, rec); }
    if (rec.points.length && rec.seq === s.seq && s.seq !== null) continue;
    rec.seq = s.seq;
    const t = sampleAt(s, receivedAt);
    // 時間往回走（宿主換了一次啟動、時鐘調整）：舊的點不再接得上，從頭畫
    if (rec.points.length && t < rec.points[rec.points.length - 1].t) rec.points = [];
    rec.points.push({ t, cpu: s.cpu, mem: pct(s.memUsed, s.memTotal), rx: s.netRx, tx: s.netTx, rtt: s.rttMs, gpu: s.gpus.length ? s.gpus[0].util : null, temp: s.cpuTemp });
    if (rec.points.length > HISTORY_MAX) rec.points.splice(0, rec.points.length - HISTORY_MAX);
    changed.push(key);
  }
  return changed;
}

/**
 * 要畫的電腦（每台一列）：
 * - MyriagentHub 主機（opts.hub 不是 null 時）一律在最上面，名稱是「MyriagentHub 主機」、machine 是伺服器的電腦名稱（副標）；超過 STALE_MS 一樣是 stale。
 * - 桌面：這台一定是第一列（還沒收到資料時是 waiting）。名稱優先用 remote.devices 裡這台的顯示名稱，再來是宿主送的電腦名稱。
 * - 其他電腦照 remote.devices 的順序：在線的在前、離線的在後；已撤銷的不列。在線而有統計的是 live（超過 STALE_MS 是 stale），
 *   在線卻沒有統計的是 nodata，離線的是 offline（不看統計：伺服器在斷線時就不再轉）。
 * - 有統計、卻不在 remote.devices 裡的（清單還沒更新）排在在線的後面，名稱用 id 的開頭。
 * opts：{ remote, entries（parseDeviceStats 的結果）, hub（normalizeHub 的結果）, receivedAt, now, isHub }
 */
export function buildRows(opts) {
  const remote = isObj(opts && opts.remote) ? opts.remote : null;
  const entries = Array.isArray(opts && opts.entries) ? opts.entries : [];
  const now = num(opts && opts.now) ?? 0;
  const receivedAt = num(opts && opts.receivedAt) ?? now;
  const isHub = !!(opts && opts.isHub);
  const ownId = remote && !isHub ? str(remote.deviceId) : null;
  const devices = remote && Array.isArray(remote.devices) ? remote.devices.filter((d) => isObj(d) && str(d.id)) : [];
  const byId = new Map(devices.map((d) => [d.id, d]));
  const statsById = new Map();
  let selfStats = null;
  for (const s of entries) {
    if (s.self) { if (!isHub && !selfStats) selfStats = s; continue; }
    if (!statsById.has(s.id)) statsById.set(s.id, s);
  }
  const liveRow = (s, base) => {
    const at = sampleAt(s, receivedAt);
    return Object.assign(base, { stats: s, sampleAt: at, state: now - at > STALE_MS ? 'stale' : 'live' });
  };

  const rows = [];
  const hub = opts && opts.hub && opts.hub.hub ? opts.hub : null;
  if (hub) rows.push(liveRow(hub, { key: 'hub', id: null, self: false, hub: true, desk: hub.desk === true, name: 'Hub 主機', machine: hub.name, online: true, lastSeenAt: null, paired: true, stats: null, sampleAt: null }));
  if (!isHub) {
    const mine = ownId ? byId.get(ownId) : null;
    const name = (mine && str(mine.name)) || (selfStats && selfStats.name) || '這台電腦';
    const base = { key: 'self', id: ownId, self: true, name, online: true, lastSeenAt: null, paired: !!(remote && ownId), stats: null, sampleAt: null };
    rows.push(selfStats ? liveRow(selfStats, base) : Object.assign(base, { state: 'waiting' }));
  }

  const online = [], unknown = [], offline = [];
  for (const d of devices) {
    if (d.revoked || d.id === ownId || d.self === true) continue;
    const base = { key: d.id, id: d.id, self: false, name: str(d.name) || str(d.machineName) || shortId(d.id), online: d.online === true,
      lastSeenAt: num(d.lastSeenAt), paired: true, stats: null, sampleAt: null };
    if (!base.online) { offline.push(Object.assign(base, { state: 'offline' })); continue; }
    const s = statsById.get(d.id);
    online.push(s ? liveRow(s, base) : Object.assign(base, { state: 'nodata' }));
  }
  for (const [id, s] of statsById) {
    if (byId.has(id) || id === ownId) continue;
    unknown.push(liveRow(s, { key: id, id, self: false, name: shortId(id), online: true, lastSeenAt: null, paired: true, stats: null, sampleAt: null }));
  }
  return rows.concat(online, unknown, offline);
}

/** 沒有名稱時顯示的 id 開頭（d_7K3M…） */
export function shortId(id) {
  const s = str(id) || '';
  return s.length > 8 ? s.slice(0, 6) + '…' : s;
}

/** 面板標題旁的計數：在線的電腦（含這台）／全部（不含已撤銷；MyriagentHub 主機不算） */
export function onlineSummary(rows) {
  const list = (Array.isArray(rows) ? rows : []).filter((r) => !r.hub);
  const total = list.length;
  const on = list.filter((r) => r.state !== 'offline').length;
  return { online: on, total, text: total ? on + ' / ' + total + ' 在線' : '' };
}

/** MyriagentHub 主機的連線數：「3 台電腦、2 個瀏覽器」；兩個都不知道回 '' */
export function hubConnections(s) {
  if (!s) return '';
  const parts = [];
  if (s.devices !== null && s.devices !== undefined) parts.push(s.devices + ' 台電腦');
  if (s.browsers !== null && s.browsers !== undefined) parts.push(s.browsers + ' 個瀏覽器');
  return parts.join('、');
}

/** 卡片副標：CPU 型號（核心數在 CPU 量表下面）；MyriagentHub 主機前面加伺服器的電腦名稱（「Hub 主機 · Intel Xeon E-2386G」）；都沒有回 '' */
export function cpuSubtitle(s, machine) {
  const parts = [];
  if (typeof machine === 'string' && machine) parts.push(machine);
  if (s && s.cpuName) parts.push(s.cpuName);
  return parts.join(' · ');
}

// ───── 走勢圖 ─────

/** 刻度的上限：1、2、5 × 10ⁿ 中第一個 ≥ v 的（至少 floor） */
export function niceMax(v, floor = 1) {
  const x = Math.max(num(v) ?? 0, num(floor) ?? 1, 1e-9);
  const p = Math.pow(10, Math.floor(Math.log10(x)));
  for (const m of [1, 2, 5, 10]) if (m * p >= x - 1e-9) return m * p;
  return 10 * p;
}

/**
 * 速率（位元組／秒）的刻度上限：以 1024 進位的單位（數字不到 500 的最大單位）取 1、2、5、10、20、50、100、200、500 倍（5 MB/s，不是 4.8 MB/s），至少 floor
 */
export function niceRate(v, floor = MIN_RATE_SCALE) {
  const x = Math.max(num(v) ?? 0, num(floor) ?? 1, 1);
  let unit = 1;
  while (x / unit >= 500 && unit < Math.pow(1024, UNITS.length - 1)) unit *= 1024;
  for (const m of [1, 2, 5, 10, 20, 50, 100, 200, 500, 1000]) if (m * unit >= x) return m * unit;
  return 1024 * unit;
}

/**
 * 走勢圖的刻度：同一張圖的線共用同一個 y 軸（上傳／下載一起；延遲另一張圖），上限取視窗內的最大值往上取整數。
 * keys：要一起算的欄位（['rx','tx'] 或 ['rtt']）
 */
export function scaleFor(points, keys, floor, nice = niceMax) {
  let m = 0;
  for (const p of Array.isArray(points) ? points : []) for (const k of keys) { const v = num(p[k]); if (v !== null && v > m) m = v; }
  return nice(m, floor);
}

/** 視窗內的點：最新一點往前 WINDOW_MS（點本身照時間排序） */
export function windowPoints(points) {
  const list = Array.isArray(points) ? points : [];
  if (!list.length) return [];
  const t1 = list[list.length - 1].t;
  return list.filter((p) => p.t >= t1 - WINDOW_MS);
}

/** 橫軸的長度：視窗內第一點到最新一點，夾在 MIN_SPAN_MS～WINDOW_MS */
export function spanOf(list) {
  if (!Array.isArray(list) || !list.length) return MIN_SPAN_MS;
  return Math.min(WINDOW_MS, Math.max(MIN_SPAN_MS, list[list.length - 1].t - list[0].t));
}

/**
 * 一條線的 SVG 路徑（座標系 w × h，y 往下）：x 依時間（最新一點在右緣、往前 spanOf 在左緣），y 依 max；值是 null 的點斷開。
 * 回 { line, area }：area 是線往下封到底的填色（每一段各自封）；沒有任何點回空字串
 */
export function sparkPaths(points, key, w, h, max, leadMs = 0) {
  let list = windowPoints(points);
  if (!list.length || !(max > 0)) return { line: '', area: '' };
  const t1 = list[list.length - 1].t;
  const span = spanOf(list);
  // 滑動用的前導（leadMs）：視窗左緣外再多畫一小段——整張圖往右偏再滑回來時（chartShift）左邊才不會露出空白
  if (leadMs > 0 && Array.isArray(points)) list = points.filter((p) => p.t >= t1 - WINDOW_MS - leadMs && p.t <= t1);
  const x = (t) => (w * (1 - (t1 - t) / span));
  const y = (v) => h - Math.min(1, Math.max(0, v / max)) * h;
  const f = (n) => (Math.round(n * 10) / 10).toString();
  let line = '', area = '', seg = [];
  const close = () => {
    if (!seg.length) return;
    // 只有一點時畫一小段水平線，看得到目前的值
    if (seg.length === 1) seg.push([Math.min(w, seg[0][0] + 1.5), seg[0][1]]);
    line += 'M' + seg.map((p) => f(p[0]) + ' ' + f(p[1])).join('L');
    area += 'M' + f(seg[0][0]) + ' ' + f(h) + 'L' + seg.map((p) => f(p[0]) + ' ' + f(p[1])).join('L') + 'L' + f(seg[seg.length - 1][0]) + ' ' + f(h) + 'Z';
    seg = [];
  };
  for (const p of list) {
    const v = num(p[key]);
    if (v === null) { close(); continue; }
    seg.push([x(p.t), y(v)]);
  }
  close();
  return { line, area };
}

// ───── 平滑更新（2026-12-03 使用者要求：數據與圖表的更新要無縫流暢，不要一跳一跳）─────
// 取樣是一筆一筆來的（這台每秒、其他電腦與主機約每 2 秒）：兩筆之間由畫面補間——量表的弧、走勢圖、圖右緣的光點都以 transform 的
// Web Animations 線性走完一個取樣間隔（合成器在跑，主執行緒只在取樣到的那一下排一次），數字一格一格滾動（CSS 轉場，同樣只動 transform）

/** 取樣間隔（毫秒）夾在這個範圍：間隔太短當成半秒，太長（那台很久沒回報）不拖著慢慢走 */
export const TWEEN_MIN_MS = 500;
export const TWEEN_MAX_MS = 3000;
/**
 * 補間比取樣間隔長這麼多倍：下一筆到的時候這一段還沒走完，由下一段從走到的地方接手（tweenNow、shiftNow）。
 * 剛好等於間隔的話，取樣晚幾毫秒到畫面就停一下再走；而且每一段走完瀏覽器都要多出一格主執行緒的畫面來收尾
 * （2026-12-03 實測：面板開著、沒有串流時主執行緒每秒 9 → 13.5 格）。畫面因此比數據晚四分之一個間隔，換來不停頓
 */
export const TWEEN_STRETCH = 1.25;

/** 補間的長度：最後兩點的時間差（夾在 TWEEN_MIN_MS～TWEEN_MAX_MS）× TWEEN_STRETCH；不到兩點當成間隔 1000 */
export function sampleGap(points) {
  const list = Array.isArray(points) ? points : [];
  let dt = list.length < 2 ? 1000 : list[list.length - 1].t - list[list.length - 2].t;
  dt = Number.isFinite(dt) ? Math.min(TWEEN_MAX_MS, Math.max(TWEEN_MIN_MS, dt)) : 1000;
  return Math.round(dt * TWEEN_STRETCH);
}

/** 補間現在走到哪裡（線性）。tw 是 { from, to, t0, dur }；沒有補間回 null */
export function tweenNow(tw, now) {
  if (!tw || !Number.isFinite(tw.to)) return null;
  if (!Number.isFinite(tw.from) || !(tw.dur > 0) || !Number.isFinite(tw.t0)) return tw.to;
  const k = Math.min(1, Math.max(0, (now - tw.t0) / tw.dur));
  return tw.from + (tw.to - tw.from) * k;
}

/** 往新的值補間：從現在顯示到的地方接著走（上一段還沒走完也不跳）；沒有上一段就直接在新的值 */
export function tweenTo(tw, to, now, dur) {
  const cur = tweenNow(tw, now);
  return { from: cur === null ? to : cur, to, t0: now, dur };
}

/**
 * 量表的弧分成兩個半圓環、各自只轉 0～180 度（monitor.js 的 arcTo）：百分比 p（0～100）→ 右半（a，0～50%）與左半（b，50～100%）各轉幾度
 */
export function arcHalves(p) {
  const v = Math.min(100, Math.max(0, num(p) ?? 0));
  const r = (n) => Math.round(n * 10) / 10;
  return { a: r(Math.min(v, 50) * 3.6), b: r(Math.max(v - 50, 0) * 3.6) };
}

/**
 * 弧從 from 補間到 to 的關鍵影格（兩半各一組 [{ deg, offset }]）：中間經過 50% 時在那個時間點轉折——右半轉滿了左半才開始轉
 * （各自線性地轉到底的話，跨過 50% 的那一段兩半會同時在動、弧中間斷開）
 */
export function arcFrames(from, to) {
  const A = arcHalves(from), B = arcHalves(to);
  const a = [{ deg: A.a, offset: 0 }], b = [{ deg: A.b, offset: 0 }];
  if ((from - 50) * (to - 50) < 0) {
    const k = Math.round(((50 - from) / (to - from)) * 10000) / 10000;
    a.push({ deg: 180, offset: k });
    b.push({ deg: 0, offset: k });
  }
  a.push({ deg: B.a, offset: 1 });
  b.push({ deg: B.b, offset: 1 });
  return { a, b };
}

/** 走勢圖滑動時左緣外多畫多久的點（sparkPaths 的 leadMs） */
export const SLIDE_LEAD_MS = 10000;
/** 整張圖偏移超過寬度的這個比例（分頁藏了很久、一次來了很多點）就不滑，直接換成新的 */
export const SLIDE_MAX_SHIFT = 0.15;

/**
 * 新的一點進來、走勢圖重畫之後，「新的圖要怎麼擺才和重畫前一模一樣」：x_old = a × x_new + b × 寬度（以左緣為原點）。
 * prev、next 是重畫前後的 { t1（最新一點的時間）, span（橫軸的長度） }。橫軸長度固定時（還不到 MIN_SPAN_MS、已經滿 WINDOW_MS）是純平移
 * （b＝這一步佔寬度的比例）；橫軸還在變長時是以左緣為原點的縮放（a＝新舊長度的比例、b＝0）。從這個擺法線性走回 a＝1、b＝0，圖就連續往左流
 */
export function chartShift(prev, next) {
  if (!prev || !next || !(prev.span > 0) || !(next.span > 0) || !(next.t1 > prev.t1)) return null;
  const dt = next.t1 - prev.t1;
  const r = (n) => Math.round(n * 100000) / 100000;
  return { a: r(next.span / prev.span), b: r(1 - (next.span - dt) / prev.span) };
}

/** 滑動現在走到哪裡。tw 是 { a, b, t0, dur }（從 a、b 線性走到 1、0）；沒有或走完了回 { a: 1, b: 0 } */
export function shiftNow(tw, now) {
  if (!tw || !(tw.dur > 0)) return { a: 1, b: 0 };
  const k = Math.min(1, Math.max(0, (now - tw.t0) / tw.dur));
  return { a: 1 + (tw.a - 1) * (1 - k), b: tw.b * (1 - k) };
}

/**
 * 上一段還沒滑完（cur）又來了新的一點（step）：接起來的起點——先照 step 擺回重畫前的樣子，再套上還沒滑完的那一段。
 * 偏移或縮放太大（SLIDE_MAX_SHIFT）回 null：不滑
 */
export function shiftCompose(cur, step) {
  if (!step) return null;
  const c = cur || { a: 1, b: 0 };
  const a = c.a * step.a, b = c.a * step.b + c.b;
  if (!(a > 0) || Math.abs(a - 1) > SLIDE_MAX_SHIFT * 2 || Math.abs(b) > SLIDE_MAX_SHIFT) return null;
  const r = (n) => Math.round(n * 100000) / 100000;
  return { a: r(a), b: r(b) };
}

/** 滑過的位置（0～1，左緣到右緣）最接近的點（視窗內）；沒有點回 null */
export function hoverPoint(points, frac) {
  const list = windowPoints(points);
  if (!list.length) return null;
  const t1 = list[list.length - 1].t;
  const span = spanOf(list);
  const t = t1 - (1 - Math.min(1, Math.max(0, num(frac) ?? 1))) * span;
  let best = list[0];
  for (const p of list) if (Math.abs(p.t - t) < Math.abs(best.t - t)) best = p;
  return { point: best, frac: 1 - (t1 - best.t) / span, agoMs: t1 - best.t };
}

// ───── 動畫的轉速跟著負載（2026-10-25 使用者要求：負載越高動畫越快，轉速改變時畫面要連續、不能跳） ─────
// monitor.js 以 Web Animations 的 updatePlaybackRate 改 CSS 動畫的倍速：保留目前的位置、只改之後的速度（改 animation-duration 會讓位置瞬間跳到別處）；
// 倍速每秒只往目標走一段（easeRate），加速、減速都是幾秒內慢慢變

/** 最慢與最快的倍速（閒置時比原本慢一點，滿載時三倍） */
export const RATE_MIN = 0.6;
export const RATE_MAX = 3;

const lerpRate = (t) => Math.round((RATE_MIN + Math.min(1, Math.max(0, t)) * (RATE_MAX - RATE_MIN)) * 1000) / 1000;

/** 百分比的負載（CPU、顯示卡）對應的倍速：0% 是 RATE_MIN、100% 是 RATE_MAX；不明回 1 */
export function loadRate(pct) {
  const v = num(pct);
  return v === null ? 1 : lerpRate(v / 100);
}

/** CPU 溫度（°C）對應的倍速：40°C 以下 RATE_MIN、95°C 以上 RATE_MAX；不明回 1 */
export function tempRate(c) {
  const v = num(c);
  return v === null ? 1 : lerpRate((v - 40) / 55);
}

/** 網路流量（位元組／秒）對應的倍速：以對數，1 KB/s 以下 RATE_MIN、100 MB/s 以上 RATE_MAX；不明回 1 */
export function netRate(bytesPerSec) {
  const v = nonNeg(bytesPerSec);
  if (v === null) return 1;
  return lerpRate(v <= 1024 ? 0 : (Math.log10(v) - Math.log10(1024)) / (Math.log10(100 * 1024 * 1024) - Math.log10(1024)));
}

/** 這一秒的倍速：從目前的往目標走 45%，差不到 0.02 就直接到；目前不明（第一次）直接用目標 */
export function easeRate(cur, target) {
  if (!Number.isFinite(target)) return Number.isFinite(cur) ? cur : 1;
  if (!Number.isFinite(cur)) return target;
  const next = cur + (target - cur) * 0.45;
  return Math.abs(next - target) < 0.02 ? target : Math.round(next * 1000) / 1000;
}

// ───── 資料流（2026-12-18 使用者要求：電腦之間、電腦與 Hub 之間有傳輸時畫出流向；樣式是「脈衝光束」，monitorflow.js） ─────
// deviceStats.flows 是伺服器量到的這一秒的量（web-protocol 的 FlowsView）：links 是每台電腦和伺服器之間（up＝電腦→伺服器、down＝伺服器→電腦，位元組／秒，
// 面板自己的狀態往來已經扣掉），peers 是經伺服器轉送、兩端都是電腦的（媒體與檔案、遠端桌面、遠端指令的輸出；那些位元組也算在兩端各自的 link 裡）。
// 畫法：清單最右邊一條軌，Hub 在最上面，一發一發的光束沿著軌飛——電腦→Hub（上行）、Hub→電腦（下行）、電腦之間（來源→Hub→目的兩段）。
// 每條線道是一條「光束帶」：一張畫了幾發光束、每隔 FLOW_PERIOD 重複的圖，沿著軌一直循環往前走（只動 transform，合成器自己跑、主執行緒不必每發都動——
// 第一版每一發各開一個動畫，傳輸量大時圖層一直重新分配、主執行緒的耗用明顯變多）；量越大走得越快、帶子上的光束越密。
// 這裡只有算法：哪幾條線道、多快多密、光束的圖樣、抵達終點的時刻；DOM 在 monitorflow.js

/** 這麼多（位元組／秒）以下不畫：連線自己的維持、零星的小訊息不算有傳輸 */
export const FLOW_MIN_RATE = 600;
/** 這麼多以上都算最大（對數刻度的上限） */
export const FLOW_MAX_RATE = 20 * 1024 * 1024;
/** 宿主這麼久沒有新的 deviceStats 就不再畫（連線卡住時不讓光束照舊的量一直打） */
export const FLOW_STALE_MS = 3500;
/** flows 的 links、peers 各最多收幾筆（多的不看：伺服器最多也只給這麼多） */
export const FLOW_MAX_ITEMS = 64;
/** 最多同時畫幾段（一段＝一個合成圖層；量大的先畫，電腦之間的一條算兩段） */
export const FLOW_MAX_LEGS = 12;
/** 一條線道沒有量了之後再留這麼久才收掉（一陣一陣的傳輸看起來是連續的，不會每秒開開關關） */
export const FLOW_LINGER_MS = 1300;
/** 光束帶的圖樣多遠重複一次（px）：帶子走完這麼遠剛好接回原樣 */
export const FLOW_PERIOD = 720;
/** 倍速 1 時帶子每秒走多少 px */
export const FLOW_BASE_SPEED = 600;
/** 倍速 1 時帶子走一圈（一個 FLOW_PERIOD）多久（毫秒） */
export const FLOW_LOOP_MS = FLOW_PERIOD / FLOW_BASE_SPEED * 1000;
/** 一個週期裡的光束 [頭的位置, 長度]（px；往上走的帶子頭在上、拖尾往下，往下走的整個上下顛倒）。密度 d 畫前 d 發；頭離週期的邊緣留一點（光點不被切掉） */
export const FLOW_BEAMS = [[8, 46], [398, 52], [158, 34], [528, 30]];
/** 光束的寬度與頭部光點的直徑（px；monitor.css 的 .mon-strip 寬度要和光點一樣） */
export const FLOW_BEAM_WIDTH = 3;
export const FLOW_GLOW = 9;
/** 抵達時那張卡片閃一下的長度（一圈的比例） */
export const FLOW_HIT_SPAN = 0.34;
/** 轉送的種類（其他值當成 media） */
export const FLOW_KINDS = ['media', 'desk', 'exec'];

const rateOf = (v) => { const n = nonNeg(v); return n === null ? 0 : Math.min(n, 1e12); };

/**
 * 整理宿主送的 flows：{ links: [{ id, up, down }], peers: [{ from, to, rate, kind }] }；形狀不對的項目丟掉、同一台（同一對）只留第一筆；
 * 沒有任何一筆回 null
 */
export function normalizeFlows(v) {
  if (!isObj(v)) return null;
  const links = [], peers = [];
  const seen = new Set();
  for (const l of Array.isArray(v.links) ? v.links : []) {
    if (links.length >= FLOW_MAX_ITEMS) break;
    const id = isObj(l) ? str(l.id) : null;
    if (!id || seen.has(id)) continue;
    const up = rateOf(l.up), down = rateOf(l.down);
    if (!up && !down) continue;
    seen.add(id);
    links.push({ id, up, down });
  }
  const pairs = new Set();
  for (const p of Array.isArray(v.peers) ? v.peers : []) {
    if (peers.length >= FLOW_MAX_ITEMS) break;
    const from = isObj(p) ? str(p.from) : null, to = isObj(p) ? str(p.to) : null;
    const rate = isObj(p) ? rateOf(p.rate) : 0;
    if (!from || !to || from === to || !rate) continue;
    const kind = FLOW_KINDS.includes(p.kind) ? p.kind : 'media';
    const key = from + '>' + to + '>' + kind;
    if (pairs.has(key)) continue;
    pairs.add(key);
    peers.push({ from, to, rate, kind });
  }
  return links.length || peers.length ? { links, peers } : null;
}

/** 流量（位元組／秒）→ 0～1 的強度（對數：FLOW_MIN_RATE 是 0、FLOW_MAX_RATE 以上是 1）；不到 FLOW_MIN_RATE 回 -1（不畫） */
export function flowLevel(rate) {
  const v = nonNeg(rate);
  if (v === null || v < FLOW_MIN_RATE) return -1;
  const t = Math.log(v / FLOW_MIN_RATE) / Math.log(FLOW_MAX_RATE / FLOW_MIN_RATE);
  return Math.round(Math.min(1, Math.max(0, t)) * 1000) / 1000;
}

const unit = (v) => Math.min(1, Math.max(0, num(v) ?? 0));

/**
 * 帶子上畫幾發（1～FLOW_BEAMS.length）：強度每過 0.25 左右多一發；prev 是目前的密度——強度在交界附近來回時不跟著跳（差 0.03 以上才換）
 */
export function flowDensity(level, prev = 0) {
  const t = unit(level), max = FLOW_BEAMS.length;
  const raw = Math.min(max, 1 + Math.floor(t * max * 0.96));
  const cur = Number.isInteger(prev) && prev >= 1 && prev <= max ? prev : 0;
  if (!cur || raw === cur) return raw;
  // 交界是 cur 與相鄰密度之間的那個強度：離交界不到 0.03 就維持原樣
  const edge = Math.min(raw, cur) / (max * 0.96);
  return Math.abs(raw - cur) === 1 && Math.abs(t - edge) < 0.03 ? cur : raw;
}

const byDensity = (list, density) => list[Math.min(list.length, Math.max(1, density | 0)) - 1];

/** 帶子的不透明度：光束越密越亮 */
export const flowBrightness = (density) => byDensity([0.74, 0.84, 0.93, 1], density);

/** 抵達時那張卡片的閃光最亮多少（不透明度） */
export const flowHitPeak = (density) => byDensity([0.5, 0.62, 0.74, 0.86], density);

/** 帶子每秒走多少 px：剛過門檻 420、最大 1300（要看起來快：三百 px 的線道最慢也不到一秒走完） */
export const flowSpeed = (level) => Math.round(420 + 880 * unit(level));

/** 帶子的倍速（Web Animations 的 playbackRate；1＝FLOW_BASE_SPEED） */
export const flowPlayback = (level) => Math.round(flowSpeed(level) / FLOW_BASE_SPEED * 1000) / 1000;

/** 每秒有幾發光束抵達（說明與測試用）：密度 × 速度 ÷ 週期 */
export const flowShotsPerSec = (level, density = flowDensity(level)) => density * flowSpeed(level) / FLOW_PERIOD;

/**
 * 要畫的線道。keyOf(deviceId) → 那台卡片的鍵（沒有卡片、離線回 null）；hubKey 是 Hub 卡片的鍵（沒有 Hub 卡片回空陣列）。
 * - 電腦之間（peers）：{ tone: 'peer', legs: [[來源, hub], [hub, 目的]] }；只有一端有卡片時只畫有卡片的那一段。同一對不同種類的合成一條。
 * - 電腦↔Hub：link 的量扣掉經過它的 peers 之後剩下的才算（上行 tone 'tx'、下行 'rx'），各一段。
 * 每條 { id（穩定：同一條線道的帶子接著用）, tone, rate, level, legs: [[fromKey, toKey], …] }；依量由大到小，合計最多 FLOW_MAX_LEGS 段（之後的不畫）
 */
export function flowLanes(flows, keyOf, hubKey = 'hub') {
  if (!flows || typeof keyOf !== 'function' || !hubKey) return [];
  const lanes = [];
  const viaUp = new Map(), viaDown = new Map(), merged = new Map();
  for (const p of flows.peers) {
    viaUp.set(p.from, (viaUp.get(p.from) || 0) + p.rate);
    viaDown.set(p.to, (viaDown.get(p.to) || 0) + p.rate);
    const key = p.from + '>' + p.to;
    merged.set(key, { from: p.from, to: p.to, rate: (merged.get(key) ? merged.get(key).rate : 0) + p.rate });
  }
  for (const p of merged.values()) {
    const level = flowLevel(p.rate);
    if (level < 0) continue;
    const a = keyOf(p.from), b = keyOf(p.to);
    const legs = [];
    if (a) legs.push([a, hubKey]);
    if (b) legs.push([hubKey, b]);
    if (legs.length) lanes.push({ id: 'peer:' + p.from + '>' + p.to, tone: 'peer', rate: p.rate, level, legs });
  }
  for (const l of flows.links) {
    const key = keyOf(l.id);
    if (!key) continue;
    const up = l.up - (viaUp.get(l.id) || 0), down = l.down - (viaDown.get(l.id) || 0);
    const upLevel = flowLevel(up), downLevel = flowLevel(down);
    if (upLevel >= 0) lanes.push({ id: 'tx:' + l.id, tone: 'tx', rate: up, level: upLevel, legs: [[key, hubKey]] });
    if (downLevel >= 0) lanes.push({ id: 'rx:' + l.id, tone: 'rx', rate: down, level: downLevel, legs: [[hubKey, key]] });
  }
  lanes.sort((x, y) => y.rate - x.rate || (x.id < y.id ? -1 : 1));
  let legs = 0;
  return lanes.filter((l) => (legs += l.legs.length) <= FLOW_MAX_LEGS);
}

const frac = (v) => ((v % 1) + 1) % 1;
const beamsOf = (density) => FLOW_BEAMS.slice(0, Math.min(FLOW_BEAMS.length, Math.max(1, density | 0)));

/**
 * 一條線道（從 y0 到 y1，軌上的座標 px）的範圍：up＝往上走；top、height 是裁切框（兩個接點之間）；帶子比裁切框長一個週期
 * （stripTop、stripHeight：往上走的從裁切框的上緣排起、往下走的往上多出一個週期），一圈走 shift px（往上是負的）。兩點幾乎重疊回 null
 */
export function flowLaneBox(y0, y1) {
  const a = num(y0), b = num(y1);
  if (a === null || b === null || Math.abs(a - b) < 8) return null;
  const up = b < a, height = Math.round(Math.abs(a - b));
  return { up, top: Math.round(Math.min(a, b)), height, stripTop: up ? 0 : -FLOW_PERIOD, stripHeight: height + FLOW_PERIOD, shift: up ? -FLOW_PERIOD : FLOW_PERIOD };
}

/**
 * 帶子的圖樣（CSS 的背景；顏色用變數 --c〔主色〕與 --head〔頭〕）：每發是一條頭亮、拖尾漸漸透明的細線，頭上一個光點；整張每隔 FLOW_PERIOD 重複。
 * 回 { image, size, position }
 */
export function flowStripStyle(up, density) {
  const P = FLOW_PERIOD, half = FLOW_GLOW / 2, pad = (FLOW_GLOW - FLOW_BEAM_WIDTH) / 2;
  const bars = beamsOf(density).map(([o, len]) => (up ? [o, o + len] : [P - o - len, P - o])).sort((x, y) => x[0] - y[0]);
  const stops = ['transparent 0'], glows = [];
  for (const [a, b] of bars) {
    if (up) stops.push(`transparent ${a}px`, `var(--head) ${a}px`, `var(--head) ${a + 3}px`, `var(--c) ${a + 3}px`, `transparent ${b}px`);
    else stops.push(`transparent ${a}px`, `var(--c) ${b - 3}px`, `var(--head) ${b - 3}px`, `var(--head) ${b}px`, `transparent ${b}px`);
    glows.push(`radial-gradient(circle at ${half}px ${up ? a + 1.5 : b - 1.5}px, var(--c) 0, transparent ${half}px)`);
  }
  stops.push(`transparent ${P}px`);
  return {
    image: glows.concat(`linear-gradient(to bottom, ${stops.join(', ')})`).join(', '),
    size: glows.map(() => `${FLOW_GLOW}px ${P}px`).concat(`${FLOW_BEAM_WIDTH}px ${P}px`).join(', '),
    position: glows.map(() => '0 0').concat(`${pad}px 0`).join(', '),
  };
}

/**
 * 光束的頭抵達終點的時刻（一圈裡的比例 0～1，由小到大）：往上走的終點是裁切框的上緣、往下走的是下緣（所以和線道的長度 length 有關）。
 * 帶子從圖樣的原點排起（flowLaneBox 的 stripTop），走到比例 f 時位移 f × shift
 */
export function flowArrivals(up, length, density) {
  const P = FLOW_PERIOD, len = Math.max(0, num(length) ?? 0);
  return beamsOf(density).map(([o]) => Math.round(frac(up ? o / P : (len - (P - o)) / P) * 10000) / 10000).sort((x, y) => x - y);
}

/**
 * 抵達時閃一下的曲線：[{ offset, v }]（offset 由小到大、頭尾是 0 與 1；v 是 0～1）——抵達的那一刻是 1，之後在 span（一圈的比例）內直線降到 0，
 * 兩發靠得近時接著上一發還沒暗完的地方再亮起來。頭尾的值一樣（循環播放接得起來）
 */
export function flowPulse(arrivals, span = FLOW_HIT_SPAN) {
  const w = Math.min(0.9, Math.max(0.02, num(span) ?? FLOW_HIT_SPAN));
  const at = Array.from(new Set((Array.isArray(arrivals) ? arrivals : []).map((x) => frac(num(x) ?? 0)))).sort((x, y) => x - y);
  if (!at.length) return [{ offset: 0, v: 0 }, { offset: 1, v: 0 }];
  const value = (t) => {
    let best = 0;
    for (const x of at) { const d = frac(t - x); if (d < w) best = Math.max(best, 1 - d / w); }
    return Math.round(best * 1000) / 1000;
  };
  const eps = 0.002;
  const points = new Set([0]);
  for (const x of at) { points.add(x); points.add(frac(x + w)); points.add(frac(x - eps)); }
  const out = Array.from(points).sort((x, y) => x - y).map((t) => ({ offset: Math.round(t * 10000) / 10000, v: value(t) }));
  out.push({ offset: 1, v: out[0].v });
  return out;
}

/** 同一條線道每次都從帶子的同一個地方開始（0～1；各條線道不一樣，才不會齊步走） */
export function flowPhase(id) {
  let hash = 0;
  for (const ch of String(id)) hash = (hash * 31 + ch.codePointAt(0)) % 9973;
  return hash / 9973;
}

/**
 * 這一段（軌上第 i 張到第 j 張卡片之間）有沒有哪一段在面板裡看得到：seen[k]＝第 k 張卡片看不看得到（false 才算看不到，還沒量到的當成看得到）。
 * 兩端與中間的卡片都捲出面板了才不發
 */
export function flowSegmentSeen(seen, i, j) {
  if (!Array.isArray(seen)) return true;
  const lo = Math.min(i, j), hi = Math.max(i, j);
  if (!(lo >= 0) || hi >= seen.length) return false;
  for (let k = lo; k <= hi; k++) if (seen[k] !== false) return true;
  return false;
}

// 額外硬體資料：舊版不帶 hardware 仍可顯示；未知值不當成零。
export function normalizeHardware(v) {
  if (!isObj(v)) return null;
  const bounded = (v, lo, hi) => { const x = num(v); return x !== null && x >= lo && x <= hi ? x : null; };
  const bool = (v) => typeof v === 'boolean' ? v : null;
  const text = (v, n) => typeof v === 'string' ? v.replace(/[\x00-\x1f\x7f]/g, '').slice(0, n) : '';
  const age = nonNeg(v.ageMs);
  if (age === null || age > 15000) return { stale: true, fans: [], processes: [] };
  return {
    stale: false, ageMs: age,
    activeAgents: Array.isArray(v.activeAgents) ? v.activeAgents.filter((v) => typeof v === "string").slice(0, 5).map((v) => text(v, 80)) : null,
    memoryStall: bounded(v.memoryStall, 0, 100),
    cpuTemp: bounded(v.cpuTemp, -50, 150), gpuTemp: bounded(v.gpuTemp, -50, 150), gpuUtil: bounded(v.gpuUtil, 0, 100),
    gpuName: text(v.gpuName, 80), gpuMemUsed: bounded(v.gpuMemUsed, 0, 2 ** 60), gpuMemTotal: bounded(v.gpuMemTotal, 1, 2 ** 60),
    fans: (Array.isArray(v.fans) ? v.fans : []).filter((f) => isObj(f) && str(f.name) && bounded(f.rpm, 0, 50000) !== null).slice(0, 8).map((f) => ({ name: text(f.name, 40), rpm: f.rpm })),
    processes: (Array.isArray(v.processes) ? v.processes : []).filter((p) => isObj(p) && str(p.name) && bounded(p.cpu, 0, 409600) !== null && bounded(p.memBytes, 0, 2 ** 60) !== null).slice(0, 5).map((p) => ({ name: text(p.name, 80), cpu: p.cpu, memBytes: p.memBytes })),
    fanless: bool(v.fanless), swapUsed: bounded(v.swapUsed, 0, 2 ** 60), batteryPct: bounded(v.batteryPct, 0, 100), ac: bool(v.ac), charging: bool(v.charging),
    powerWatts: bounded(v.powerWatts, 0, 10000), diskRead: bounded(v.diskRead, 0, 2 ** 50), diskWrite: bounded(v.diskWrite, 0, 2 ** 50),
    memoryPressure: ['normal', 'warning', 'critical'].includes(v.memoryPressure) ? v.memoryPressure : '',
    thermal: ['nominal', 'fair', 'serious', 'critical'].includes(v.thermal) ? v.thermal : '', sensorNote: text(v.sensorNote, 120),
  };
}
const missingHardware = '系統未提供';
export function hardwareSummary(s) {
  const h = s && s.hardware;
  if (h && h.stale) return '感測資料過時';
  const fan = h && h.fanless === true ? '無風扇' : h && h.fans.length ? h.fans.map((f) => Math.round(f.rpm).toLocaleString('en-US') + ' RPM').join(' / ') : '風扇：' + missingHardware;
  return (h?.activeAgents?.length ? h.activeAgents.join('、') + ' · ' : '') + fan + (h && h.powerWatts !== null ? ' · ' + h.powerWatts.toFixed(1) + ' W' : '');
}
export function hardwareDetails(s) {
  const h = s.hardware && !s.hardware.stale ? s.hardware : {};
  const val = (v, format) => v === null || v === undefined ? missingHardware : format(v);
  const pressure = { normal: '正常', warning: '偏高', critical: '吃緊' };
  const thermal = { nominal: '正常', fair: '溫熱', serious: '系統散熱壓力高', critical: '系統散熱壓力嚴重' };
  const gpu = s.gpus && s.gpus[0];
  const rows = [
    ['目前工作', h.activeAgents?.length ? h.activeAgents.join('、') : Array.isArray(h.activeAgents) ? '沒有執行中的 Myriagent 工作' : missingHardware],
    ['CPU 溫度', val(s.cpuTemp, fmtTemp)],
    ['GPU 使用率', gpu ? val(gpu.util, (v) => fmtPct(v) + '%') : missingHardware],
    ['GPU 溫度', val(h.gpuTemp, fmtTemp)],
    ['GPU 記憶體', gpu && gpu.memTotal !== null ? fmtPair(gpu.memUsed, gpu.memTotal) : missingHardware + '（統一記憶體不另計 VRAM）'],
    ['風扇', h.fanless === true ? '無風扇' : h.fans && h.fans.length ? h.fans.map((f) => f.name + ' ' + Math.round(f.rpm) + ' RPM').join('、') : missingHardware],
    ['記憶體壓力', pressure[h.memoryPressure] || (h.memoryStall !== undefined && h.memoryStall !== null ? '近 10 秒等待 ' + h.memoryStall.toFixed(2) + '%' : missingHardware)],
    ['Swap 已用', val(h.swapUsed, fmtBytes)],
    ['電池', val(h.batteryPct, (v) => fmtPct(v) + '%' + (h.charging === true ? ' · 充電中' : ''))],
    ['電源', h.ac === true ? '外接電源' : h.ac === false ? '電池供電' : missingHardware],
    ['整機功耗', val(h.powerWatts, (v) => v.toFixed(1) + ' W')],
    ['散熱狀態', thermal[h.thermal] || missingHardware],
    ['磁碟讀取', val(h.diskRead, fmtRate)], ['磁碟寫入', val(h.diskWrite, fmtRate)],
  ];
  if (h.processes && h.processes.length) for (const [i, p] of h.processes.entries()) rows.push(['程序 ' + (i + 1), p.name + ' · CPU 平均 ' + p.cpu.toFixed(1) + '% · ' + fmtBytes(p.memBytes)]);
  else rows.push(['程序', missingHardware]);
  if (h.sensorNote) rows.push(['感測器', h.sensorNote]);
  if (s.hardware && s.hardware.stale) rows.push(['感測器', '資料過時，等待新樣本']);
  return rows;
}
export function hardwareWarnings(s) {
  const h = s.hardware && !s.hardware.stale ? s.hardware : {};
  const out = [];
  if (h.memoryPressure === 'warning' || h.memoryPressure === 'critical') out.push('系統記憶體壓力' + (h.memoryPressure === 'critical' ? '吃緊' : '偏高'));
  if (h.thermal === 'serious' || h.thermal === 'critical') out.push('系統散熱壓力高，可能限制效能');
  for (const d of s.disks || []) if (d.total > 0 && (d.total - d.used) / d.total < 0.1) out.push(d.name + ' 剩餘空間不到 10%');
  return out;
}

/** 收件後繼續計算感測值的新鮮度；舊協定獨立送來的 CPU/GPU 值不受硬體快取過期影響。 */
export function expireHardware(s, sampleAgeMs) {
  if (!s?.hardware || s.hardware.stale || (s.hardwareBaseAgeMs ?? 0) + Math.max(0, sampleAgeMs) <= 15000) return s;
  return { ...s, hardware: { stale: true, fans: [], processes: [] }, cpuTemp: s.cpuTempFromHardware ? null : s.cpuTemp, gpus: s.gpusFromHardware ? [] : s.gpus };
}
