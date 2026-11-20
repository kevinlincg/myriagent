// 里程碑的碎片（第十二批，2026-12-03）：待辦清單全部完成、做了一分鐘以上的一輪正常結束時，從那個位置迸出一圈小方塊、外加一個擴散的方框。
// 每次建一組暫時的元素（掛在 body、不接受點擊），每顆只動 transform／opacity（Web Animations，交給合成器），播完整組移除——
// 平常沒有任何元素與動畫。只在事件發生的那一下量一次位置；看不到的（捲出畫面、頁面在背景）、減少動態、關掉動態效果時不播。
import { h } from './util.js';
import { calmMotion } from './theme.js';
import { burstVectors, BURST_MS } from './fxrules.js';

const EASE = 'cubic-bezier(.16, .84, .3, 1)';

/** 在視窗座標 (x, y) 迸一次；color 是 CSS 顏色（不給用綠色） */
export function burstAt(x, y, color, count = 12) {
  if (calmMotion() || document.visibilityState !== 'visible') return null;
  const root = h('span', { class: 'fx-burst', 'aria-hidden': 'true' });
  root.style.transform = 'translate(' + Math.round(x) + 'px, ' + Math.round(y) + 'px)';
  if (color) root.style.setProperty('--fx-burst', color);
  const ring = h('b');
  root.append(ring);
  for (const v of burstVectors(count)) {
    const p = h('i');
    root.append(p);
    p.animate([
      { transform: 'translate(0, 0) scale(1) rotate(0deg)', opacity: 1 },
      { opacity: 1, offset: 0.55 },
      { transform: 'translate(' + v.dx + 'px, ' + v.dy + 'px) scale(.35) rotate(' + v.rot + 'deg)', opacity: 0 },
    ], { duration: v.ms, delay: v.delay, easing: EASE, fill: 'both' });
  }
  ring.animate([
    { transform: 'scale(.4) rotate(0deg)', opacity: 0.9 },
    { transform: 'scale(2.6) rotate(90deg)', opacity: 0 },
  ], { duration: 520, easing: EASE, fill: 'both' });
  document.body.append(root);
  setTimeout(() => root.remove(), BURST_MS + 120);
  return root;
}

/** 從元素的中心迸一次：不在文件裡、沒有大小、在視窗外的不播 */
export function burstFrom(el, color, count) {
  if (!el || !el.isConnected || calmMotion()) return null;
  const r = el.getBoundingClientRect();
  if (!(r.width > 0) || !(r.height > 0)) return null;
  const x = r.left + r.width / 2, y = r.top + r.height / 2;
  if (x < 0 || y < 0 || x > window.innerWidth || y > window.innerHeight) return null;
  return burstAt(x, y, color, count);
}

/**
 * 暫時的效果元素（第十三批）：在 parent 裡加一個 cls 的 span（可帶子元素）、ms 毫秒後移除；動畫由 fx.css 照 cls 給（播一次）。
 * 減少動態、關掉動態效果、頁面看不到、parent 不在文件裡時不加（回 null）——平常沒有這個元素
 */
export function tempFx(parent, cls, ms, ...kids) {
  if (!parent || !parent.isConnected || calmMotion() || document.visibilityState !== 'visible') return null;
  const el = h('span', { class: cls, 'aria-hidden': 'true' }, ...kids);
  parent.append(el);
  setTimeout(() => el.remove(), ms);
  return el;
}
