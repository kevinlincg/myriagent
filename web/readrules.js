// 已讀的純規則（web-protocol 的 conversationRead／conversationReads；readmark.js、attnflash.js 用）。測試：tools/ui-probe/readrules.test.mjs

/** 提醒比「看過」晚這麼多以內也算看過了（同 C# 的 ConversationReadRules.SlackMs） */
export const READ_SLACK_MS = 3000;

/** attentionAt（開始閃的時間，這個頁面的時鐘）的提醒，被 ageMs 以前的「看過」蓋過嗎 */
export function readCovers(ageMs, attentionAt, now) {
  return typeof ageMs === 'number' && ageMs >= 0 && ageMs <= now - attentionAt + READ_SLACK_MS;
}

/**
 * 「看過」到哪裡的記號：清單上這個對話的狀態加最後一次開始閃的時間。和上次送的一樣就不必再送。
 * 執行中不看更新時間（一直在變）：執行中最多送一次，結束、提問、等你回應之後再碰到它才再送
 */
export function readKey(summary, flashedAt) {
  const s = summary || {};
  return (s.running ? 'r' : 'u' + (s.updatedAt || 0)) + (s.waiting ? 'w' : '') + (s.unread ? 'n' : '') + '|' + (flashedAt || 0);
}

/** 收到的清單：形狀不對的丟掉，回 [{id, ageMs}] */
export function parseReads(msg) {
  const list = msg && Array.isArray(msg.reads) ? msg.reads : [];
  return list.filter((r) => r && typeof r.conversationId === 'string' && typeof r.ageMs === 'number' && r.ageMs >= 0)
    .map((r) => ({ id: r.conversationId, ageMs: r.ageMs }));
}
