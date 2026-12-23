// 臨時對話（2026-11-11 使用者要求：右上角的對話鈕開一個浮動面板，問日常、不屬於任何專案的問題；可以選帳戶、模型與推理強度，
// 不用選工作資料夾；回覆可以按「朗讀」念出來）。帳戶在面板裡對話標頭的帳戶晶片換（同一般對話），模型與推理強度在輸入區。
// 面板裡嵌的是一般的對話畫面（workspace 的 dock）：宿主以 quickChat 開草稿（header.ephemeral），第一次送出才建立。
// 留最近 10 則（2026-12-20 使用者要求：保留最近 10 則，開面板時可以回顧與接續；以前關掉面板就刪掉）：關掉面板送 quickChatEnd
// （宿主留著已建立的、只留最近幾則，還沒送出的草稿直接丟掉；瀏覽器版送 close，那台電腦自己只留最近幾則）；
// 歷史清單（quickChatHistory）在標題列的「歷史」鈕與新的臨時對話的空白畫面，點一則就開回面板接著問，每一則可以刪掉。
// 朗讀：桌面交給宿主以語音通知同一個 SAPI 念（speakItem）；瀏覽器版從畫面上的回覆取文字、以瀏覽器的語音念（voice.js 的 readAloud）。
// 純規則在 quickchatrules.js
import { h, setHidden, fmtRelative } from './util.js';
import { icon } from './icons.js';
import { post, state, isHub, isCollaborator, accountOf } from './store.js';
import { isDraftId } from './liverules.js';
import { toast, openMenu, closeMenu, confirmDialog } from './ui.js';
import { readAloud, stopReadAloud, primeSpeech, setSpeakFilter } from './voice.js';
import * as ws from './workspace.js';
import {
  QUICK_DOCK, QUICK_RECT_KEY, QUICK_ACCOUNT_KEY, QUICK_AUTO_SPEAK_KEY, QUICK_MIN_W, QUICK_MIN_H, QUICK_KEEP, panelRect, speechChunks, CODE_BLOCK_SPOKEN, autoSpeakEnabled,
  historyList, historyDesc, historyWithout, historyForEmpty,
} from './quickchatrules.js';

let panel = null;
let open = false;
let pending = false; // 送了 quickChat（或要開回歷史裡的一則）、還沒嵌進來
let history = [];    // 留著的臨時對話（historyList 的列，新到舊）
let keep = QUICK_KEEP;
let menuWanted = 0;  // 按了「歷史」鈕、在等清單回來的時間（回來就開選單）
let emptyBox = null; // 新的臨時對話空白畫面裡的最近清單（ConvView 重畫空白畫面時換掉）
let carry = '';      // 〔遠端〕伺服器重開過、面板上的草稿不在了：輸入框裡還沒送出的字，新的草稿嵌進來時放回去
const MENU_WAIT_MS = 4000;

const read = (key) => { try { return localStorage.getItem(key); } catch { return null; } };
const write = (key, v) => { try { if (v == null) localStorage.removeItem(key); else localStorage.setItem(key, v); } catch { /* 存不了就算了 */ } };

/** 頂端列的對話鈕（app.js 插在設定鈕之前） */
export function quickChatButton() {
  const btn = h('button', { type: 'button', id: 'btnQuickChat', class: 'ibtn qc-toggle', title: '臨時對話（不屬於任何專案；留最近 10 則，可以回顧、接著問）', 'aria-label': '臨時對話', 'aria-pressed': 'false' }, icon('chat'));
  btn.addEventListener('click', () => toggleQuickChat());
  return btn;
}

/** init 與帳戶清單變了（app.js）：協作人與彈出視窗不顯示對話鈕；面板上的帳戶名稱跟著更新 */
export function refreshQuickChat() {
  const btn = document.getElementById('btnQuickChat');
  const hide = isCollaborator() || state.mode === 'popout';
  if (btn) setHidden(btn, hide);
  if (hide && open) closePanel();
  if (panel) setHidden(panel.btnHist, state.hostCapabilities?.quickChatHistory === false);
  paintAccount();
}

export function toggleQuickChat(force) {
  const want = typeof force === 'boolean' ? force : !open;
  if (want) openPanel(); else closePanel();
}

function usableAccounts() {
  return (state.accounts || []).filter((a) => a && a.status === 'ready');
}

function currentAccountId() {
  const cv = ws.dockedConv(QUICK_DOCK);
  return (cv && cv.header && cv.header.accountId) || read(QUICK_ACCOUNT_KEY);
}

function build() {
  const title = h('span', { class: 'qc-title', text: '臨時對話' });
  const btnNew = h('button', { type: 'button', class: 'ibtn sm', title: '新的臨時對話（目前這一則留在歷史裡）', 'aria-label': '新的臨時對話', dataset: { field: 'quickRestart' } }, icon('plus'));
  btnNew.addEventListener('click', () => restart(currentAccountId()));
  // 歷史（2026-12-20）：留著的最近幾則，點一則開回面板接著問
  const btnHist = h('button', { type: 'button', class: 'ibtn sm', title: '歷史：回顧、接續最近的臨時對話', 'aria-label': '臨時對話的歷史', 'aria-haspopup': 'menu', 'aria-expanded': 'false', dataset: { field: 'quickHistory' } }, icon('clock'));
  btnHist.addEventListener('click', () => toggleHistoryMenu(btnHist));
  setHidden(btnHist, state.hostCapabilities?.quickChatHistory === false);
  const btnStop = h('button', { type: 'button', class: 'ibtn sm', title: '停止朗讀', 'aria-label': '停止朗讀', dataset: { field: 'quickStopSpeak' } }, icon('stop'));
  btnStop.addEventListener('click', () => stopSpeaking());
  // 自動朗讀回覆（2026-11-17 使用者要求，預設開）：每一輪回答完自動念最後的回答
  const btnAuto = h('button', { type: 'button', class: 'ibtn sm qc-auto', dataset: { field: 'quickAutoSpeak' } }, icon('speaker'));
  btnAuto.addEventListener('click', () => {
    const on = !autoSpeakOn();
    write(QUICK_AUTO_SPEAK_KEY, on ? null : '0');
    paintAuto(btnAuto);
    if (on) primeSpeech(); else stopSpeaking();
  });
  paintAuto(btnAuto);
  const btnClose = h('button', { type: 'button', class: 'ibtn sm', title: '關掉（這一則留在歷史裡，下次可以接著問）', 'aria-label': '關閉', dataset: { field: 'quickClose' } }, icon('x'));
  btnClose.addEventListener('click', () => closePanel());
  const head = h('div', { class: 'qc-head' }, icon('chat', 'qc-ic'), title, h('span', { class: 'grow' }), btnAuto, btnHist, btnNew, btnStop, btnClose);
  const body = h('div', { class: 'qc-body' });
  const empty = h('div', { class: 'qc-empty', hidden: true, dataset: { field: 'quickEmpty' } });
  const el = h('div', { class: 'qc', hidden: true, role: 'dialog', 'aria-label': '臨時對話', dataset: { field: 'quickChat' } }, head, body, empty);
  document.body.append(el);
  // 瀏覽器版的自動朗讀：在面板裡點按或按鍵（送出問題的那一下）時先解開發聲的限制（iPhone 要在點按當下念過一句，voice.primeSpeech）
  const prime = () => { if (isHub && autoSpeakOn()) primeSpeech(); };
  el.addEventListener('pointerdown', prime, { capture: true, passive: true });
  el.addEventListener('keydown', prime, { capture: true });
  ws.registerDock(QUICK_DOCK, body, onDock);
  dragHead(el, head);
  const ro = new ResizeObserver(() => { if (open && !el.classList.contains('full')) saveRect(el); });
  ro.observe(el);
  window.addEventListener('resize', () => { if (open) place(el); });
  return { el, body, empty, btnHist };
}

function onDock(id, reason, released) {
  if (reason === 'mounted') {
    pending = false;
    const cv = carry ? ws.dockedConv(QUICK_DOCK) : null;
    if (cv) cv.restoreText(carry);
    carry = '';
    // 嵌進來的是新的草稿：空白畫面要列最近的幾則，清單重新要一次（剛放開的那一則這時才進歷史）
    requestHistory();
  }
  if (reason === 'failed') {
    // 要開回的那一則已經不在了（別處刪掉、超過保留數）：說明、開一個新的
    pending = false;
    carry = released && released.text ? released.text : '';
    toast('那一則臨時對話已經不在了，開了一個新的');
    if (open) request(currentAccountId());
  }
  if (reason === 'released' && open && !pending) {
    // 宿主關掉或刪除了（例如在歷史清單刪掉面板上這一則、在別的視窗結束；瀏覽器版伺服器重開過，還沒送出的草稿就不在了）：
    // 面板開著就開一個新的
    carry = released && isDraftId(released.id) ? released.text : '';
    request(currentAccountId());
  }
  paintAccount();
}

function paintAccount() {
  if (!panel) return;
  const none = !usableAccounts().length;
  setHidden(panel.empty, !none);
  if (none) panel.empty.textContent = '沒有可用的帳戶：請先在儀表板登入一個帳戶。';
}

/** wantId＝要開回面板的那一則（點了它的系統通知）；沒給就接著面板上原本的，沒有就開新的 */
function openPanel(wantId) {
  if (!panel) panel = build();
  open = true;
  setHidden(panel.el, false);
  place(panel.el);
  const btn = document.getElementById('btnQuickChat');
  if (btn) { btn.classList.add('on'); btn.setAttribute('aria-pressed', 'true'); }
  ws.setDock(QUICK_DOCK, true, true);
  const cv = ws.dockedConv(QUICK_DOCK);
  if (wantId && wantId !== currentId()) openHistory(wantId);
  else if (cv) requestAnimationFrame(() => cv.focusInput());
  else if (!ws.dockExpecting(QUICK_DOCK)) request(read(QUICK_ACCOUNT_KEY));
  paintAccount();
}

function closePanel() {
  if (!panel) return;
  open = false;
  pending = false;
  carry = '';
  menuWanted = 0;
  if (panel.btnHist.classList.contains('is-open')) closeMenu();
  stopSpeaking();
  end();
  ws.setDock(QUICK_DOCK, false, false);
  setHidden(panel.el, true);
  const btn = document.getElementById('btnQuickChat');
  if (btn) { btn.classList.remove('on'); btn.setAttribute('aria-pressed', 'false'); }
}

/**
 * 面板放開上面的這一個（關掉面板、開新的、換成歷史裡的另一則）：桌面送 quickChatEnd（宿主把還沒送出的草稿丟掉，已經建立的留著、
 * 只留最近幾則）；瀏覽器版一律送 close（伺服器丟掉還沒送出的草稿；已經建立的只是這條連線不再看它，留在那台電腦、那台自己只留最近幾則）。
 * 2026-12-20 以前是刪掉（已建立的送 delete）
 */
function end() {
  const cv = ws.dockedConv(QUICK_DOCK);
  const id = cv ? cv.id : ws.dockExpecting(QUICK_DOCK);
  if (!id) return;
  // 下次照這次用的帳戶開（在對話標頭的帳戶晶片換過也算）
  if (cv && cv.header && cv.header.accountId) write(QUICK_ACCOUNT_KEY, cv.header.accountId);
  pending = true; // 放開時的 released 不要自己開新的
  ws.releaseDock(QUICK_DOCK, false);
  pending = false;
  post(isHub ? { cmd: 'close', conversationId: id } : { cmd: 'quickChatEnd', conversationId: id });
}

function restart(accountId) {
  if (!usableAccounts().length) { paintAccount(); return; }
  stopSpeaking();
  end();
  request(accountId);
}

function request(accountId) {
  if (!open || pending || !usableAccounts().length) { paintAccount(); return; }
  pending = true;
  if (accountId) write(QUICK_ACCOUNT_KEY, accountId);
  post({ cmd: 'quickChat', paneId: QUICK_DOCK, accountId: accountId || null });
}

/**
 * 〔遠端〕重新連線之後（app.js；嵌著的、等著開回來的由 workspace.reopenAll 重送 open）：面板開著卻什麼都沒有＝斷線時要的草稿沒回來，
 * 重新要一個（以前面板就一直空著，要關掉再開）
 */
export function quickChatReconnected() {
  if (!open || currentId()) return;
  pending = false;
  request(read(QUICK_ACCOUNT_KEY));
}

// ───── 歷史：留著的最近幾則（回顧、接著問、刪掉） ─────

/** 面板上現在是哪一個（嵌著的、或正在等它載入的） */
function currentId() {
  const cv = ws.dockedConv(QUICK_DOCK);
  return cv ? cv.id : ws.dockExpecting(QUICK_DOCK);
}

function requestHistory() {
  if (state.hostCapabilities?.quickChatHistory === false) return;
  post({ cmd: 'quickChatHistory' });
}

/** 宿主（瀏覽器版是伺服器）回的 quickChatHistory：{ keep, items }（app.js） */
export function onQuickChatHistory(m) {
  keep = Number.isInteger(m && m.keep) && m.keep > 0 ? m.keep : QUICK_KEEP;
  history = historyList(m && m.items, keep);
  paintEmptyHistory();
  if (menuWanted && Date.now() - menuWanted < MENU_WAIT_MS && open && panel) { menuWanted = 0; showHistoryMenu(panel.btnHist); }
  else menuWanted = 0;
}

/** 「歷史」鈕：先向宿主要最新的清單，回來才開選單（再按一次是關掉） */
function toggleHistoryMenu(anchor) {
  if (anchor.classList.contains('is-open')) { closeMenu(); return; }
  menuWanted = Date.now();
  requestHistory();
}

function rowDesc(row, current) {
  const acc = accountOf(row.accountId);
  return historyDesc(row, row.updatedAt ? fmtRelative(row.updatedAt) : '', acc ? acc.label : null, current);
}

function showHistoryMenu(anchor) {
  const cur = currentId();
  const items = [{ type: 'header', label: history.length ? (history.length > keep ? '最近 ' + keep + ' 則與尚待處理的臨時對話' : '最近的臨時對話（只留最近 ' + keep + ' 則）') : '還沒有留著的臨時對話（送出過的會留最近 ' + keep + ' 則）' }];
  for (const row of history) {
    const current = row.id === cur;
    items.push({
      label: row.title, desc: rowDesc(row, current), checked: current, cls: 'qc-hist-item',
      title: current ? '面板上開著的就是這一則' : '開回面板：回顧、接著問',
      onSelect: () => openHistory(row.id),
      side: { icon: 'trash', title: '刪掉這一則（連同紀錄）', onSelect: () => removeHistory(row) },
    });
  }
  items.push({ type: 'sep' });
  items.push({ label: '新的臨時對話', icon: 'plus', onSelect: () => restart(currentAccountId()) });
  if (history.length) items.push({ label: '全部刪除…', icon: 'trash', danger: true, onSelect: () => removeAllHistory() });
  openMenu(anchor, items, { placement: 'bottom-end', minWidth: 300, className: 'qc-hist', force: true });
}

/** 把留著的那一則開回面板（回顧、接著問）：面板上原本的照 end 放開（草稿丟掉、已建立的留著） */
function openHistory(id) {
  if (!open || !id || id === currentId()) return;
  stopSpeaking();
  end();
  pending = true;
  ws.expectDock(QUICK_DOCK, id);
  // 桌面：宿主回的 conversation 帶面板的記號（那一則不在了就回一個新的草稿）；瀏覽器版：一般的 open，回覆照等著的 id 嵌進來
  post(isHub ? { cmd: 'open', conversationId: id } : { cmd: 'quickChat', paneId: QUICK_DOCK, conversationId: id, accountId: null });
}

/** 刪掉歷史裡的一則：桌面由宿主直接刪（回新的清單），瀏覽器版照一般的刪除交給那台電腦（臨時對話不進回收區） */
function removeHistory(row) {
  post(isHub ? { cmd: 'delete', conversationId: row.id } : { cmd: 'quickChatDelete', conversationId: row.id });
  history = historyWithout(history, row.id);
  paintEmptyHistory();
}

async function removeAllHistory() {
  const n = history.length;
  if (!n) return;
  const r = await confirmDialog({ title: '刪除全部的臨時對話？', message: '留著的 ' + n + ' 則臨時對話會連同紀錄一起刪掉，不能復原。', confirmLabel: '全部刪除', danger: true });
  if (!r.ok) return;
  if (isHub) for (const row of history) post({ cmd: 'delete', conversationId: row.id });
  else post({ cmd: 'quickChatDelete', all: true });
  history = historyWithout(history, null, true);
  paintEmptyHistory();
}

/**
 * 新的臨時對話的空白畫面裡的「最近的臨時對話」（ConvView.renderEmpty 呼叫，每次重畫都拿新的元素）：開面板時就看得到、點一則接著問。
 * 沒有留著的就是空的（不佔位置）
 */
export function quickHistoryBlock() {
  emptyBox = h('div', { class: 'qc-recent', dataset: { field: 'quickRecent' } });
  paintEmptyHistory();
  return emptyBox;
}

function paintEmptyHistory() {
  if (!emptyBox) return;
  const rows = historyForEmpty(history, currentId());
  emptyBox.textContent = '';
  setHidden(emptyBox, !rows.length);
  if (!rows.length) return;
  emptyBox.append(h('div', { class: 'qc-recent-head', text: history.length > keep ? '最近與尚待處理的臨時對話（點一則接著問）' : '最近的臨時對話（點一則接著問）' }));
  for (const row of rows) {
    const btn = h('button', { type: 'button', class: 'qc-recent-row' + (row.status ? ' has-status' : ''), title: '開回面板：回顧、接著問', dataset: { field: 'quickRecentRow', id: row.id } },
      h('span', { class: 'qc-recent-title', text: row.title }),
      h('span', { class: 'qc-recent-desc', text: rowDesc(row, false) }));
    btn.addEventListener('click', () => openHistory(row.id));
    emptyBox.append(btn);
  }
}

/**
 * 系統通知點過來的是臨時對話（app.js 的 focusConversation）：面板上就是這一則時把面板叫出來；quick＝宿主說它是留著的臨時對話
 * （面板關著時做完的那一則）——打開面板、把它開回來。都不開成分頁。回 true＝已處理
 */
export function focusQuickChat(id, quick) {
  if (!id || state.mode === 'popout' || isCollaborator()) return false;
  if (currentId() === id) { openPanel(); return true; }
  // 瀏覽器版的通知沒有帶是不是臨時對話：這一頁的歷史清單裡有它就是
  if (!quick && !history.some((row) => row.id === id)) return false;
  openPanel(id);
  return true;
}

// ───── 位置與大小 ─────

function topOf() {
  const bar = document.querySelector('.topbar');
  return bar ? Math.round(bar.getBoundingClientRect().bottom) : 48;
}

function place(el) {
  let saved = null;
  try { saved = JSON.parse(read(QUICK_RECT_KEY) || 'null'); } catch { saved = null; }
  const r = panelRect(saved, window.innerWidth, window.innerHeight, topOf());
  el.classList.toggle('full', r.full);
  el.style.left = r.x + 'px';
  el.style.top = r.y + 'px';
  el.style.width = r.w + 'px';
  el.style.height = r.h + 'px';
}

function saveRect(el) {
  const b = el.getBoundingClientRect();
  if (b.width < QUICK_MIN_W / 2 || b.height < QUICK_MIN_H / 2) return;
  write(QUICK_RECT_KEY, JSON.stringify({ x: Math.round(b.left), y: Math.round(b.top), w: Math.round(b.width), h: Math.round(b.height) }));
}

function dragHead(el, head) {
  head.addEventListener('pointerdown', (e) => {
    if (e.button !== 0 || el.classList.contains('full') || e.target.closest('button')) return;
    const b = el.getBoundingClientRect();
    const dx = e.clientX - b.left, dy = e.clientY - b.top;
    head.setPointerCapture(e.pointerId);
    const move = (ev) => {
      const r = panelRect({ x: ev.clientX - dx, y: ev.clientY - dy, w: b.width, h: b.height }, window.innerWidth, window.innerHeight, topOf());
      el.style.left = r.x + 'px';
      el.style.top = r.y + 'px';
    };
    const up = () => {
      head.removeEventListener('pointermove', move);
      head.removeEventListener('pointerup', up);
      head.removeEventListener('pointercancel', up);
      saveRect(el);
    };
    head.addEventListener('pointermove', move);
    head.addEventListener('pointerup', up);
    head.addEventListener('pointercancel', up);
  });
}

// ───── 朗讀 ─────

export function autoSpeakOn() {
  return autoSpeakEnabled(read(QUICK_AUTO_SPEAK_KEY));
}

function paintAuto(btn) {
  const on = autoSpeakOn();
  btn.setAttribute('aria-pressed', on ? 'true' : 'false');
  const label = on ? '自動朗讀回覆：開（按一下關掉）' : '自動朗讀回覆：關（按一下打開）';
  btn.title = label;
  btn.setAttribute('aria-label', label);
}

/** 面板上嵌著的就是這個對話嗎 */
function isQuick(conversationId) {
  const cv = ws.dockedConv(QUICK_DOCK);
  return !!cv && cv.id === conversationId;
}

// 臨時對話不念語音通知的「完成」「失敗」：回覆自己會念（或使用者自己按朗讀），兩個聲音會疊在一起（桌面由宿主自己不念）
setSpeakFilter(isQuick);

let speakingBtn = null; // 瀏覽器版正在念的那則回覆的朗讀鈕（念完換回來）

function paintSpeaking(btn) {
  if (speakingBtn && speakingBtn !== btn) speakingBtn.classList.remove('speaking');
  speakingBtn = btn || null;
  if (btn) btn.classList.add('speaking');
}

/**
 * 回覆的「朗讀」鈕（items.js 經 ConvView 的 ctx 呼叫）：桌面交給宿主念，瀏覽器版自己念畫面上的文字（念的時候再按一次是停止）。
 * auto＝一輪結束時的自動朗讀（念不出來不跳提示）
 */
export function speakItem(conversationId, itemId, mdEl, btn, auto = false) {
  if (!isHub) {
    post({ cmd: 'speakItem', conversationId, itemId });
    return;
  }
  if (btn && btn === speakingBtn && !auto) { stopSpeaking(); return; }
  const text = textOf(mdEl);
  if (!text) { if (!auto) toast('這則沒有可以朗讀的文字'); return; }
  const started = readAloud(speechChunks(text), () => { if (speakingBtn === btn) paintSpeaking(null); });
  if (!started) { if (!auto) toast('這個瀏覽器不能朗讀', 'error'); return; }
  paintSpeaking(btn || null);
}

/** 臨時對話的一輪正常結束了（ConvView.scheduleTurnEnd）：自動朗讀開著就念這一輪最後的回答 */
export function quickTurnEnded(conversationId, itemId, mdEl, btn) {
  if (!open || !autoSpeakOn() || !isQuick(conversationId)) return;
  speakItem(conversationId, itemId, mdEl, btn, true);
}

function stopSpeaking() {
  paintSpeaking(null);
  if (isHub) stopReadAloud(); else post({ cmd: 'speakStop' });
}

/** 畫面上的回覆 → 念的文字：程式碼區塊換成一句說明（同 C# 的 QuickChatRules.SpeechText） */
function textOf(mdEl) {
  if (!mdEl) return '';
  const copy = mdEl.cloneNode(true);
  for (const pre of copy.querySelectorAll('pre, .code-wrap')) pre.replaceWith(document.createTextNode('\n' + CODE_BLOCK_SPOKEN + '\n'));
  for (const junk of copy.querySelectorAll('button, svg, .code-copy')) junk.remove();
  for (const block of copy.querySelectorAll('p, li, h1, h2, h3, h4, h5, h6, tr, blockquote')) block.append(document.createTextNode('\n'));
  return (copy.textContent || '').replace(/[ \t]+/g, ' ').replace(/\n\s*\n+/g, '\n').trim();
}
