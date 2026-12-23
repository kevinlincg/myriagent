// 已讀（2026-12-15 使用者回報：在其他電腦看過的對話，這台還一直閃著未讀）：使用者在這個頁面碰了一個對話，就告訴宿主「看過了」（conversationRead），
// 宿主經伺服器讓其他電腦與瀏覽器停下那個對話的閃爍、清掉未讀；別處看過的從 conversationReads 進來。
// 「碰了」＝點分頁、側欄那一列或對話裡，在對話裡按鍵（同 attnflash.js 停下閃爍的條件）；這個頁面沒在閃的對話（例：其他電腦的對話在桌面不閃），
// 在對話裡捲動，或滑鼠在正在用的那個對話裡移動也算——那時沒有閃爍提醒使用者去點它。同一個狀態只送一次（readrules.readKey）
import { post, state, summaryOf, isCollaborator } from './store.js';
import { isDraftId } from './liverules.js';
import { conversationAt, isFlashing, flashedAt, coverFlash } from './attnflash.js';
import { readKey, parseReads } from './readrules.js';

const sent = new Map(); // 對話 id → 上次送的記號

/** 使用者看過這個對話了 */
export function markRead(id) {
  if (state.hostCapabilities?.conversationRead === false) return;
  if (typeof id !== 'string' || !id || isDraftId(id) || isCollaborator()) return;
  const summary = summaryOf(id);
  if (!summary) return; // 還沒進清單（新對話、臨時對話）
  const key = readKey(summary, flashedAt(id));
  if (sent.get(id) === key) return;
  if (post({ cmd: 'conversationRead', conversationId: id }) !== null) sent.set(id, key); // 沒有連線（null）：下次碰到再送
}

/** 宿主的 conversationReads：別處看過的，看過之前開始閃的停下 */
export function onConversationReads(msg) {
  for (const r of parseReads(msg)) coverFlash(r.id, r.ageMs);
}

/** 掛上監聽（app.js 呼叫一次）。activeId()＝正在用的窗格的對話 */
export function initReadMark(activeId) {
  // 排到這個事件處理完之後：點側欄、分頁時對話才正要打開，這裡不和它搶
  const touched = (id) => { if (id) setTimeout(() => markRead(id), 0); };
  document.addEventListener('pointerdown', (e) => touched(conversationAt(e.target)), { capture: true, passive: true });
  document.addEventListener('keydown', (e) => {
    if (!(e.target instanceof Element)) return;
    if (!e.target.closest('.conv') && e.key !== 'Enter' && e.key !== ' ') return;
    touched(conversationAt(e.target));
  }, { capture: true });
  // 沒有點，只是在看：一秒最多看一次
  let lookedAt = 0;
  const looking = (e, onlyActive) => {
    const now = Date.now();
    if (now - lookedAt < 1000 || !(e.target instanceof Element) || !document.hasFocus()) return;
    lookedAt = now;
    const conv = e.target.closest('.conv');
    const id = conv && conv.dataset.conv;
    if (id && !isFlashing(id) && (!onlyActive || id === activeId())) markRead(id);
  };
  document.addEventListener('wheel', (e) => looking(e, false), { capture: true, passive: true });
  document.addEventListener('pointermove', (e) => looking(e, true), { capture: true, passive: true });
}
