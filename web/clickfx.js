// 點按準星（第十二批，2026-12-03）：按下按鈕、分頁、對話列這類可以點的東西時，游標的位置有四個角括號從外面收進來、轉正、淡掉（約 0.3 秒）。
// 整頁共用一個元素（第一次點才建立，掛在 body、不接受點擊），位置與動畫都只動 transform／opacity（Web Animations，交給合成器）；
// 平常它是透明的、沒有動畫在跑，不多任何合成圖層。顏色跟著點到的對話或帳戶（讀行內樣式的 --acc，不算樣式）。
// 滑鼠在按下的那一下播；觸控等 click（手指按下可能是要捲動）。系統要求減少動態、設定關掉動態效果時不播（calmMotion）。
import { h } from './util.js';
import { calmMotion } from './theme.js';
import { CLICK_FX_MS } from './fxrules.js';

/** 點了會有反應的元素（停用的不算） */
const TARGETS = 'button, a[href], summary, [role="button"], [role="tab"], [role="option"], [role="menuitem"], .tab, .crow, .macct, .acard';
/** 帶帳戶色（行內樣式的 --acc，util.setAcc 設的）的容器 */
const ACC_HOSTS = '.conv, .tab, .crow, .macct, .acard, .menu';

const FRAMES = [
  { transform: 'scale(1.9) rotate(45deg)', opacity: 0 },
  { opacity: 1, offset: 0.3 },
  { transform: 'scale(1) rotate(0deg)', opacity: 1, offset: 0.72 },
  { transform: 'scale(.8) rotate(0deg)', opacity: 0 },
];

let inited = false;
let root = null, mark = null, anim = null;

function play(target, x, y) {
  if (calmMotion() || !(target instanceof Element)) return;
  const hit = target.closest(TARGETS);
  if (!hit || hit.disabled || hit.getAttribute('aria-disabled') === 'true') return;
  if (!root) {
    mark = h('i');
    root = h('span', { class: 'fx-click', 'aria-hidden': 'true' }, mark);
  }
  if (!root.isConnected) document.body.append(root);
  const host = hit.closest(ACC_HOSTS);
  const acc = host ? host.style.getPropertyValue('--acc') : '';
  if (acc) root.style.setProperty('--fx-click', acc);
  else root.style.removeProperty('--fx-click');
  root.style.transform = 'translate(' + Math.round(x) + 'px, ' + Math.round(y) + 'px)';
  if (anim) anim.cancel();
  anim = mark.animate(FRAMES, { duration: CLICK_FX_MS, easing: 'cubic-bezier(.2, .8, .2, 1)' });
}

export function initClickFx() {
  if (inited) return;
  inited = true;
  let touch = false;
  document.addEventListener('pointerdown', (e) => {
    if (!e.isPrimary) return;
    touch = e.pointerType !== 'mouse';
    if (!touch && e.button === 0) play(e.target, e.clientX, e.clientY);
  }, { capture: true, passive: true });
  document.addEventListener('click', (e) => {
    if (!touch) return;
    touch = false;
    // 鍵盤觸發的 click 沒有座標（0, 0）：不播
    if (e.clientX || e.clientY) play(e.target, e.clientX, e.clientY);
  }, { capture: true, passive: true });
}
