// 影片與圖片載入失敗之後的自動重試（DOM 的部分；規則與由來在 mediaretryrules.js）。
// 這裡管兩件事：
//   1. 「外面的訊號」：頁面回到前景（visibilitychange、pageshow、focus）、瀏覽器重新連上伺服器（hub-live）、電腦上下線（remote-changed）。
//      整頁只掛一組監聽，等著的影片與圖片登記在這裡（awaitSignal），平常沒有東西在等、訊號來了什麼都不做。
//   2. 對話欄裡的圖片（errorreport.js 在 window 的捕獲階段收到 img 的 error 時交過來）。影片在 framedvideo.js（它在 iframe 裡，error 到不了 window）。
//      經伺服器轉送的原圖重試都失敗時先換成縮圖（破圖什麼都看不到），之後再試到原圖才換回來；點開還是原圖。
import { on } from './store.js';
import { askMediaStatus } from './hubapi.js';
import * as MR from './mediaretryrules.js';

const waiting = new Set();
let installed = false;

function install() {
  if (installed) return;
  installed = true;
  const fire = () => { for (const entry of Array.from(waiting)) entry.signal(); };
  document.addEventListener('visibilitychange', () => { if (!document.hidden) fire(); });
  window.addEventListener('pageshow', fire);
  window.addEventListener('focus', fire);
  on('hub-live', (live) => { if (live) fire(); });
  on('remote-changed', fire);
}

/** 登記一個等訊號的（entry.signal() 在訊號來時被呼叫）；回取消登記的函式 */
export function awaitSignal(entry) {
  install();
  waiting.add(entry);
  return () => waiting.delete(entry);
}

/** 目前有幾個在等訊號（探針用） */
export function waitingCount() {
  return waiting.size;
}

const images = new WeakMap();

function drop(rec) {
  clearTimeout(rec.timer);
  rec.timer = 0;
  rec.wantRetry = false;
  rec.probe = null;
  if (rec.unwait) { rec.unwait(); rec.unwait = null; }
}

const srcOf = (img) => img.currentSrc || img.src || '';

/** 這張圖還是這筆記錄管的那一張（原圖、或先換上的縮圖） */
function current(img, rec) {
  const url = srcOf(img);
  return img.isConnected && (url === rec.url || (!!rec.thumb && url === rec.thumb));
}

function reloadImage(img, rec, counted) {
  rec.timer = 0;
  // 圖已經不在頁面上、或換成別的網址了：不管它
  if (!current(img, rec)) { drop(rec); return; }
  if (document.hidden) { rec.wantRetry = true; return; }
  rec.wantRetry = false;
  if (counted) MR.noteRetry(rec.state, Date.now());
  if (!rec.thumb) {
    // 同一個網址重新指派，瀏覽器會重新載入
    img.src = rec.url;
    return;
  }
  // 縮圖正顯示著：原圖先在旁邊載，載好了才換（還是載不到的話畫面不會又變回破圖）
  if (rec.probe) return;
  const probe = new Image();
  rec.probe = probe;
  const done = (ok) => {
    if (rec.probe !== probe) return;
    rec.probe = null;
    if (!ok || !current(img, rec)) return;
    rec.thumb = null;
    img.src = rec.url;
  };
  probe.onload = () => done(true);
  probe.onerror = () => done(false);
  probe.src = rec.url;
}

/** 接著重試都失敗了：有縮圖就先顯示縮圖 */
function showThumb(img, rec) {
  const thumb = MR.thumbFallbackUrl(rec.url);
  if (!thumb || !current(img, rec)) return;
  rec.thumb = thumb;
  img.src = thumb;
}

const asked = [];

/**
 * 問伺服器一次這個網址為什麼給不出來（只要第一個位元組），寫進回報：img 的 error 事件看不到狀態碼，伺服器與來源電腦的記錄也不一定有。
 * 只問經伺服器轉送的，而且有次數上限；問不成就照沒問的回報
 */
async function askWhy(url) {
  const now = Date.now();
  while (asked.length && now - asked[0] > MR.ASK_WINDOW_MS) asked.shift();
  if (!MR.thumbFallbackUrl(url) || asked.length >= MR.ASK_LIMIT) return null;
  asked.push(now);
  const r = await askMediaStatus(url);
  return MR.describeReply(r.status, r.error);
}

/** 訊號來了、或等夠久了：已經算失敗的再試一次（有次數上限） */
function retryAgain(img, rec) {
  if (!img.isConnected) { drop(rec); return; }
  if (document.hidden) return;
  if (rec.wantRetry) { reloadImage(img, rec, true); return; }
  if (rec.timer) return;
  if (MR.onSignal(rec.state, Date.now())) reloadImage(img, rec, false);
}

/**
 * 圖片的 error（errorreport.js 交過來）：對話欄裡的圖自動重試；report(tag, url, detail, note) 是回報用的函式。
 * 不重試的（檢視器的圖、data:、blob:）照原本的回報一次
 */
export function handleImageError(img, report) {
  const url = srcOf(img);
  if (!MR.imageRetryable(url, !!(img.closest && img.closest('.it')))) {
    report('img', url, null, null);
    return;
  }
  let rec = images.get(img);
  // 先換上的縮圖也載入不到：維持破圖，之後照樣等訊號試原圖
  if (rec && rec.thumb && url === rec.thumb) return;
  if (!rec || rec.url !== url) {
    if (rec) drop(rec);
    rec = { state: MR.newRetryState(), url, timer: 0, wantRetry: false, unwait: null, thumb: null, probe: null, hooked: !!(rec && rec.hooked) };
    images.set(img, rec);
  }
  if (!rec.hooked) {
    rec.hooked = true;
    img.addEventListener('load', () => {
      const now = images.get(img);
      // 載好的是先換上的縮圖：原圖還沒救回來，繼續等
      if (!now || (now.thumb && srcOf(img) === now.thumb)) return;
      MR.onMediaLoaded(now.state);
      drop(now);
    });
  }
  const step = MR.onMediaError(rec.state, Date.now());
  const detail = MR.describeMediaError({ hidden: document.hidden, online: navigator.onLine, attempt: rec.state.attempt, willRetry: step.kind === 'retry' });
  clearTimeout(rec.timer);
  rec.timer = 0;
  if (step.kind === 'retry') {
    if (step.first) report('img', url, detail, null);
    rec.timer = setTimeout(() => reloadImage(img, rec, true), step.delay);
  } else {
    if (step.first) {
      askWhy(url).then((why) => report('img', url, why ? detail + '、' + why : detail, MR.FINAL_NOTE));
      rec.timer = setTimeout(() => { rec.timer = 0; retryAgain(img, rec); }, MR.LATE_RETRY_MS);
    }
    showThumb(img, rec);
  }
  if (!rec.unwait) rec.unwait = awaitSignal({ signal: () => retryAgain(img, rec) });
}
