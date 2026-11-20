// 滑鼠互動才有的兩個效果（第十二批，2026-12-03），共用一組 pointerover／pointermove（每個影格最多處理一次）：
// 一、空白頁的全像視差：滑鼠在空白的新對話、沒有分頁的窗格上移動時，背景的網格與雷達圈往反方向移一點、前景的準星往同方向多移一點（有深度）。
//     只把位置寫成那個容器的 --holo-x／--holo-y（-1～1；fx.css 以 @property 登記成不繼承，重算樣式的只有它和它的偽元素），
//     偽元素的 transform 以轉場跟上（合成器），離開就回到中間。
// 二、程式碼框的行準星：滑鼠在程式碼上時，那一行有一條淡淡的帳戶色橫帶、右邊寫第幾行。橫帶是程式碼框裡的一個元素（第一次滑過才建立），
//     只以 transform 上下移；按著滑鼠（在選取文字）時藏起來。
// 三、輸入框的游標光（第十四批）：滑鼠在輸入框上時，一團很淡的帳戶色光與邊框上一段亮光跟著滑鼠走。第一次滑過才在 .cbox 最前面建立
//     .cbox-lume（裡面兩個圓形漸層；邊框那一層以遮罩只露出 1px 的邊），只以 transform 移到滑鼠的位置（交給合成器、不重畫），離開就淡出。
// 四、儀表板用量圓環的傾斜（第十五批）：滑鼠在圓環上時，圓環朝滑鼠的方向傾斜一點（perspective＋rotateX／rotateY）、中間的數字往同方向多移一點、
//     圓環上靠滑鼠的那一側有一段高光（第一次滑過才建立 .ring-glint）。只寫 transform，離開就以轉場回正。
// 都只在有滑鼠（hover: hover、pointer: fine）、沒有要求減少動態、沒有關掉動態效果時才有；純裝飾，不連動任何數據，平常沒有任何成本。
import { h } from './util.js';
import { calmMotion } from './theme.js';
import { holoShift, codeLineAt, lumeAt, ringTilt } from './fxrules.js';

let inited = false;

export function initHoverFx() {
  if (inited) return;
  inited = true;
  if (!window.matchMedia || !window.matchMedia('(hover: hover) and (pointer: fine)').matches) return;
  let holo = null;      // 正在視差的容器（.draft 或有 .pane-empty 的 .pane-body）
  let code = null;      // 正在畫行準星的 .code
  let lume = null;      // 正在畫游標光的 .cbox
  let ring = null;      // 正在傾斜的 .ring-wrap
  let raf = 0, cx = 0, cy = 0, pressed = false;

  const holoOff = () => {
    if (!holo) return;
    holo.style.removeProperty('--holo-x');
    holo.style.removeProperty('--holo-y');
    holo = null;
  };
  const codeOff = () => {
    if (code && code._cline) code._cline.classList.remove('on');
    code = null;
  };
  const lumeOff = () => {
    if (lume && lume._lume) lume._lume.classList.remove('on');
    lume = null;
  };
  const ringOff = () => {
    if (ring) {
      ring.classList.remove('tilt');
      ring.style.removeProperty('transform');
      if (ring._center) ring._center.style.removeProperty('transform');
    }
    ring = null;
  };
  const paint = () => {
    raf = 0;
    if (ring) {
      const op = ring.isConnected ? ring.offsetParent : null;
      if (!op) ringOff();
      else {
        // 圓環沒有傾斜時的位置：offsetLeft／offsetTop 不受 transform 影響（getBoundingClientRect 量到的是傾斜後的外框，會跟著自己的結果跑）
        const r = op.getBoundingClientRect();
        const t = ringTilt(cx, cy, { left: r.left + op.clientLeft + ring.offsetLeft, top: r.top + op.clientTop + ring.offsetTop, width: ring.offsetWidth, height: ring.offsetHeight });
        if (t && (ring._rx !== t.rx || ring._ry !== t.ry)) {
          ring._rx = t.rx;
          ring._ry = t.ry;
          ring.style.transform = 'perspective(520px) rotateX(' + t.rx + 'deg) rotateY(' + t.ry + 'deg)';
          if (ring._center) ring._center.style.transform = 'translate(' + (t.gx * 2.5).toFixed(1) + 'px, ' + (t.gy * 2.5).toFixed(1) + 'px)';
          ring._glint.firstChild.style.transform = 'translate(' + Math.round(t.gx * 42) + '%, ' + Math.round(t.gy * 42) + '%)';
        }
        if (t) ring.classList.add('tilt');
      }
    }
    if (lume) {
      const el = lume._lume;
      if (!lume.isConnected || !el || !el.isConnected) lume = null;
      else {
        const p = lumeAt(cx, cy, lume.getBoundingClientRect());
        if (p && (el._x !== p.x || el._y !== p.y)) {
          el._x = p.x;
          el._y = p.y;
          const t = 'translate(' + p.x + 'px, ' + p.y + 'px)';
          el._fill.style.transform = t;
          el._rim.style.transform = t;
        }
        if (p) el.classList.add('on');
      }
    }
    if (holo) {
      if (!holo.isConnected) holo = null;
      else {
        const s = holoShift(cx, cy, holo.getBoundingClientRect());
        if (holo._hx !== s.x) { holo._hx = s.x; holo.style.setProperty('--holo-x', String(s.x)); }
        if (holo._hy !== s.y) { holo._hy = s.y; holo.style.setProperty('--holo-y', String(s.y)); }
      }
    }
    if (code) {
      const pre = code._pre, line = code._cline;
      if (!pre || !pre.isConnected || !line || !line.isConnected) { code = null; return; }
      const m = code._metrics;
      const pr = pre.getBoundingClientRect();
      const i = pressed ? -1 : codeLineAt(cy, pr.top, m.pad, m.lh, m.lines);
      if (i < 0) { line.classList.remove('on'); return; }
      if (line._i !== i) {
        line._i = i;
        line.style.transform = 'translateY(' + Math.round(pr.top - code.getBoundingClientRect().top + m.pad + i * m.lh) + 'px)';
        line.dataset.n = String(i + 1);
      }
      line.classList.add('on');
    }
  };
  const schedule = () => { if (!raf) raf = requestAnimationFrame(paint); };

  document.addEventListener('pointerover', (e) => {
    if (e.pointerType !== 'mouse' || !(e.target instanceof Element)) return;
    const t = e.target;
    // 空白頁
    const empty = t.closest('.draft, .pane-empty');
    const area = empty ? (empty.classList.contains('pane-empty') ? empty.parentElement : empty) : null;
    if (area !== holo) {
      holoOff();
      if (area && !calmMotion()) { holo = area; holo._hx = holo._hy = null; }
    }
    // 程式碼框（圖表的原始碼收起來時沒有 pre 可指）
    const pre = t.closest('.code > pre');
    const block = pre ? pre.parentElement : null;
    if (block !== code) {
      codeOff();
      if (block && !calmMotion()) {
        const cs = getComputedStyle(pre);
        const lh = parseFloat(cs.lineHeight), pad = parseFloat(cs.paddingTop) || 0;
        const text = pre.textContent || '';
        const lines = text ? text.replace(/\n$/, '').split('\n').length : 0;
        if (lh > 0 && lines >= 2) {
          if (!block._cline || !block._cline.isConnected) {
            block._cline = h('span', { class: 'fx-cline', 'aria-hidden': 'true' });
            block.append(block._cline);
          }
          block._cline.style.height = lh + 'px';
          block._cline._i = -1;
          block._pre = pre;
          block._metrics = { lh, pad, lines };
          code = block;
        }
      }
    }
    // 輸入框
    const box = t.closest('.cbox');
    if (box !== lume) {
      lumeOff();
      if (box && !calmMotion()) {
        if (!box._lume || !box._lume.isConnected) {
          const fill = h('i'), rim = h('i');
          const el = h('span', { class: 'cbox-lume', 'aria-hidden': 'true' }, h('span', { class: 'lume-fill' }, fill), h('span', { class: 'lume-rim' }, rim));
          el._fill = fill;
          el._rim = rim;
          box.prepend(el); // 放最前面：畫在輸入框的底色上、建議清單與按鈕的下面
          box._lume = el;
        }
        lume = box;
      }
    }
    // 儀表板的用量圓環
    const rw = t.closest('.ring-wrap');
    if (rw !== ring) {
      ringOff();
      if (rw && !calmMotion()) {
        if (!rw._glint || !rw._glint.isConnected) {
          rw._glint = h('span', { class: 'ring-glint', 'aria-hidden': 'true' }, h('i'));
          rw.append(rw._glint);
          rw._center = rw.querySelector('.ring-center');
        }
        rw._rx = rw._ry = null;
        ring = rw;
      }
    }
    if (holo || code || lume || ring) { cx = e.clientX; cy = e.clientY; schedule(); }
  }, { passive: true });
  document.addEventListener('pointermove', (e) => {
    if (!holo && !code && !lume && !ring) return;
    cx = e.clientX;
    cy = e.clientY;
    pressed = e.buttons !== 0;
    schedule();
  }, { passive: true });
  const leave = () => { holoOff(); codeOff(); lumeOff(); ringOff(); };
  document.addEventListener('pointerleave', leave);
  window.addEventListener('blur', leave);
}
