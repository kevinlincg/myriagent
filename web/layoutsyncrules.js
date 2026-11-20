// 電腦選單的同步對話框排版（2026-12-07；deviceLayout、layoutApply、layoutRestore，web-protocol）的純規則。不碰 DOM

const isObj = (v) => v !== null && typeof v === 'object' && !Array.isArray(v);

/** 送給宿主的 deviceLayout（一定帶 deviceId：經伺服器轉給那台） */
export function layoutCommand({ dev, requestId }) {
  return { cmd: 'deviceLayout', deviceId: dev, requestId };
}

/** 宿主或伺服器回的 deviceLayoutState → { requestId, windows（版面的陣列）或 null, error }；形狀不對回 null */
export function parseState(m) {
  if (!isObj(m) || m.type !== 'deviceLayoutState') return null;
  const windows = Array.isArray(m.windows) ? m.windows.filter(isObj) : null;
  const error = typeof m.error === 'string' && m.error ? m.error : null;
  if (!error && (!windows || !windows.length)) return null;
  return { requestId: typeof m.requestId === 'string' ? m.requestId : null, windows: error ? null : windows, error };
}

/** 這份排版的分頁 id（全部視窗，去重複） */
export function tabIds(windows) {
  const ids = [];
  const seen = new Set();
  for (const w of Array.isArray(windows) ? windows : []) {
    for (const p of isObj(w) && Array.isArray(w.panes) ? w.panes : []) {
      for (const id of isObj(p) && Array.isArray(p.tabs) ? p.tabs : []) {
        if (typeof id === 'string' && !seen.has(id)) { seen.add(id); ids.push(id); }
      }
    }
  }
  return ids;
}

/**
 * 確認框要說的數字：幾個視窗、幾個分頁、這台看得到幾個（known(id)：這台的對話清單有它；其他電腦的對話在桌面也在清單裡）
 */
export function summarize(windows, known) {
  const ids = tabIds(windows);
  const visible = ids.filter((id) => known(id)).length;
  return { windows: Array.isArray(windows) ? windows.length : 0, tabs: ids.length, visible, hidden: ids.length - visible };
}

/** 確認框的文字：message 是那台的數字、detail 是會換掉什麼、留著什麼、怎麼改回來 */
export function confirmText(name, s) {
  return {
    message: `「${name}」目前有 ${s.windows} 個視窗、${s.tabs} 個對話分頁` + (s.hidden ? `，其中 ${s.hidden} 個這台看不到（不會開）。` : '。'),
    detail: '這台每個視窗的窗格、分頁、側欄與目前的頁面都會換成那台的樣子（視窗多的關掉、少的新開，網頁會重新載入一次）；'
      + '打到一半的字與還沒送出的新對話會保留。之後想改回來，在這台的電腦卡片按右鍵選「回復上一個排版」。',
  };
}

/** 時間的短寫（月/日 時:分） */
export function shortTime(ms) {
  const d = new Date(ms);
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getMonth() + 1}/${d.getDate()} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** init 的 layoutBackup → { at, source } 或 null */
export function parseBackup(b) {
  if (!isObj(b) || !Number.isFinite(b.at)) return null;
  return { at: b.at, source: typeof b.source === 'string' && b.source ? b.source : null };
}

/** 「回復上一個排版」的說明：回到哪個時候的排版 */
export function backupDesc(backup) {
  if (!backup) return '還沒有從其他電腦同步過排版';
  return backup.source ? `回到 ${shortTime(backup.at)} 套用「${backup.source}」之前的排版` : `回到 ${shortTime(backup.at)} 回復之前的排版`;
}
