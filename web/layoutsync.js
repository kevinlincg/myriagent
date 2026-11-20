// 電腦狀態面板的電腦選單：同步對話框排版（2026-12-07 使用者要求：把那台所有視窗的排版與開啟狀態同步到這台，每一台電腦都用得到習慣的排列；
// 也要能回到上一個排版；web-protocol 的 deviceLayout、layoutApply、layoutRestore）。
// 其他電腦的卡片「同步對話框排版到這台…」：讀那台的排版（那台要「可以操作」，舊版由伺服器回「版本太舊」）→ 確認框（幾個視窗、幾個分頁、
// 這台看得到幾個）→ 送 layoutApply，宿主存備份、改設定、重新載入各視窗。這台的卡片「回復上一個排版」送 layoutRestore。
// 只有桌面（瀏覽器版沒有可以套用的視窗）。文字一律 textContent（ui.js 的 confirmDialog、toast）
import { post, nextRequestId, state } from './store.js';
import { confirmDialog, toast } from './ui.js';
import { track } from './cmdtrack.js';
import * as R from './layoutsyncrules.js';

/** requestId → 收到 deviceLayoutState 時的回呼 */
const waiting = new Map();

/** 這台目前可以回復的排版（init 的 layoutBackup；套用、回復之後網頁重新載入，新的 init 帶新的） */
let backup = null;

/** init 的 layoutBackup（app.js 呼叫） */
export function setBackup(b) {
  backup = R.parseBackup(b);
}

/** 宿主或伺服器回的 deviceLayoutState（app.js 呼叫）：自己送的才收 */
export function onState(m) {
  const st = R.parseState(m);
  if (!st || !st.requestId) return;
  const cb = waiting.get(st.requestId);
  if (!cb) return;
  waiting.delete(st.requestId);
  cb(st);
}

/** 讀那台的排版：回呼收到 { windows } 或 { error }（沒送出、被拒、不知道有沒有收到都是 error） */
function fetchLayout(dev, cb) {
  const requestId = nextRequestId('lay');
  waiting.set(requestId, cb);
  const fail = (error) => {
    if (!waiting.has(requestId)) return;
    waiting.delete(requestId);
    cb({ requestId, windows: null, error });
  };
  const id = post(R.layoutCommand({ dev, requestId }));
  if (id === null) { fail('沒有送出：目前沒有連上伺服器'); return; }
  if (typeof id === 'string') {
    track(id, { onSettle: (st, _code, _origin, _ms, message) => {
      if (st !== 'done') fail(message || (st === 'rejected' ? '那台沒有接受' : '不知道那台有沒有收到，請再試一次'));
    } });
  }
}

/** 同步那台的排版到這台：先讀、再問、按了套用才送 layoutApply */
export function syncFrom(dev, name) {
  toast(`正在讀取「${name}」的對話框排版…`);
  fetchLayout(dev, async (st) => {
    if (st.error) { toast(st.error, 'error'); return; }
    const summary = R.summarize(st.windows, (id) => state.convMap.has(id));
    const text = R.confirmText(name, summary);
    const { ok } = await confirmDialog({ title: '同步對話框排版到這台', message: text.message, detail: text.detail, confirmLabel: '套用', width: 480 });
    if (!ok) return;
    post({ cmd: 'layoutApply', source: name, windows: st.windows });
  });
}

/** 回復上一個排版 */
export async function restore() {
  if (!backup) return;
  const { ok } = await confirmDialog({
    title: '回復上一個排版',
    message: R.backupDesc(backup) + '？',
    detail: '這台每個視窗的窗格與分頁會換回去（網頁會重新載入一次）；打到一半的字與還沒送出的新對話會保留。目前的排版會先存起來，再回復一次就換回來。',
    confirmLabel: '回復',
  });
  if (ok) post({ cmd: 'layoutRestore' });
}

/** 其他電腦的卡片選單的一項（devicefiles.js）：disabled／why 照檔案傳輸的條件（那台的「可以操作」） */
export function syncMenuItem(dev, name, disabled = false, why = null) {
  return { label: '同步對話框排版到這台…', icon: 'grid', disabled, desc: why || '把那台每個視窗的窗格與分頁搬到這台；之後可以回復', onSelect: () => syncFrom(dev, name) };
}

/** 這台的卡片選單的一項（devicefiles.js）：沒有備份時不能按 */
export function restoreMenuItem() {
  return { label: '回復上一個排版', icon: 'refresh', disabled: !backup, desc: R.backupDesc(backup), onSelect: () => restore() };
}
