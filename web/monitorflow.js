// 電腦狀態面板的資料流（2026-12-18 使用者要求：電腦之間、電腦與 Hub 之間有傳輸時畫出流向，要看起來很快、但不可以吃掉太多計算資源；
// 四種樣式裡使用者選了「脈衝光束」；中間換成「卡片內的連線列」一天，2026-12-19 改回來、溝槽從清單左邊搬到最右邊）。
// 清單最右邊留一條溝槽：一條軌從 Hub 的卡片往下，每張在線的卡片一個接點；有傳輸時一發一發的光束沿著軌飛——
// 電腦→Hub（粉紅）、Hub→電腦（藍）、電腦之間（琥珀：來源→Hub→目的兩段接著飛），抵達時那張卡片的外框與接點閃一下。
// 資料是 deviceStats.flows（伺服器量的每秒位元組；面板自己的狀態往來已經扣掉，所以沒有傳輸時這裡完全靜止）；算法在 monitorrules.js 的「資料流」。
//
// 面板一直開著、每一筆傳輸都會走到這裡，成本要壓在合成器上：
// - 一條線道（一段：電腦↔Hub）是一個裁切框（.mon-lane，兩個接點之間）裡的一條光束帶（.mon-strip）：帶子的背景畫了幾發光束、每隔 FLOW_PERIOD 重複，
//   以一個無限循環、只動 transform 的 Web Animations 往前走一個週期。光束怎麼飛都是合成器在跑，主執行緒只在量變了的時候（每秒一則 deviceStats）
//   改倍速（updatePlaybackRate：位置接著走、不跳）或換一張密一點的背景。
//   第一版是每一發各開一個有限長度的動畫：動畫的開始與結束一直增減合成圖層，傳輸量大時主執行緒的耗用明顯變多（圖層重新分配、
//   每個結束多一格主執行緒的畫面），所以改成這樣。
// - 抵達的閃光是每張目的卡片一個蓋在卡片上的元素（.mon-hitbox），只動 opacity 的無限循環：關鍵影格照「光束的頭抵達的時刻」排（flowArrivals、flowPulse），
//   和帶它的那條線道同一個時間、同一個倍速，所以閃的那一下就是光束到的那一下。
// - 沒有傳輸時什麼都沒有：線道沒有量了留 FLOW_LINGER_MS 再淡出、移除（動畫取消、元素拿掉），沒有計時器、沒有動畫、沒有合成圖層。
// - 不能播（面板藏起來、減少動態、關掉動態效果、頁面看不到、視窗沒有焦點——同 monitor.js 的 canTween）時線道與閃光都拿掉，接點的燈照樣亮著當狀態指示。
//   沒有版面的元素上的動畫合成器接不了、會退回主執行緒每一格推進，所以藏起來時一定要取消，不能只是看不到。
// - 位置只在卡片的大小、順序變了時量（ResizeObserver 的回呼裡讀——那時版面是乾淨的；順序變了時在影格裡量一次）；對帳（apply）不讀版面。
// - 圖層：軌與接點是靜態的、排在線道前面（排在會動的圖層後面的元素會被升成合成圖層）；每條看得到的線道一層、每張收到的卡片一層。
//   帶子在樣式裡帶 will-change: transform（monitor.css；帶子只在有傳輸時存在）：倍速改過（updatePlaybackRate 讓合成器重新接手一次）之後，
//   沒有它的帶子圖層原因會變成只剩「重疊」、靠剛好疊到別的圖層才留著。
//   裁切框自己是 visibility: hidden（帶子設回 visible）：Chrome 替每個看得到的框記點擊測試的資料，疊在前一條線道的帶子上就各佔一個不畫東西的圖層
//   ；所以淡入淡出也掛在帶子上，不掛在裁切框。
import { h } from './util.js';
import { wakeAt, cancelWake } from './fxclock.js';
import * as R from './monitorrules.js';

/** 接點在卡片上緣往下多少（對齊卡片標題那一行的中線；monitor.css 的 .mon-hitbox::after 跟著它） */
const PORT_DY = 14;
const HUB = 'hub';
const FADE_IN_MS = 220;
const FADE_OUT_MS = 260;
/** 倍速差這麼多才改：每改一次合成器要重新接手一次，量小幅起伏時不跟著動 */
const RATE_STEP = 0.03;
/** 帶閃光的線道換人的門檻：新的要比原本的強這麼多（兩條差不多時不來回換顏色與節奏） */
const DRIVER_EDGE = 0.08;

let listEl = null;
let canTween = () => false;
let isShown = () => false;
let layer = null;
let rail = null;
/** 鍵 → { el, y（接點）, top、h、w（那張卡片；還沒量到是 null）, on } */
const ports = new Map();
/** 軌上的卡片，由上到下（Hub 在最前面；離線的不在軌上）：[{ key, el }] */
let order = [];
/** 鍵 → order 的位置 */
const index = new Map();
let orderSig = null;
let ownId = null;
let ro = null;
let measureQueued = false;

let flows = null;
let flowsAt = -Infinity;
/** '線道 id#第幾段' → { key, gen, id, tone, from, to, level, density, rate（緩動中的倍速）, applied（動畫上的倍速）, box, el, strip, anim, fade, liveUntil, goneAt } */
const lanes = new Map();
/** 目的卡片的鍵 → { el, anim, tone, sig, driver, applied, top, h, w } */
const hits = new Map();
let gen = 0;
/** 'up|密度' → 帶子的背景 */
const stripStyles = new Map();

/**
 * 讓 anim 和 src 走同一個時間：同一個倍速、同一個起點（起點與倍速都一樣的動畫位置永遠一樣；不靠「等合成器回報開始的時刻」——
 * 那要等幾個影格，主執行緒忙的時候更久，兩個動畫等到的時刻還可能不一樣）。src 有還沒生效的倍速（updatePlaybackRate 之後、下一個影格之前）時
 * 跟著排同一個，兩個會在同一個時刻換。applied 是 src 最後要的倍速
 */
function mirror(anim, src, applied) {
  anim.playbackRate = src.playbackRate;
  if (src.startTime !== null) anim.startTime = src.startTime;
  else anim.currentTime = src.currentTime;
  if (applied !== src.playbackRate) anim.updatePlaybackRate(applied);
}

const keyOf = (id) => {
  const key = id === ownId ? 'self' : id;
  return index.has(key) && key !== HUB ? key : null;
};

/** opts：{ list（.mon-list）, canTween（能不能播動畫）, shown（面板看不看得到） } */
export function initFlow(opts) {
  listEl = opts.list;
  canTween = opts.canTween;
  isShown = opts.shown;
}

/**
 * 清單畫完之後（monitor.js 的 render；每秒都會叫，沒變就什麼都不做）：rows 是 buildRows 的結果、cardOf(key) 是那一列的卡片元素、
 * own 是這台的裝置 id（瀏覽器版是 null）。有 Hub 的卡片才有軌；卡片的組成或順序變了就重新對位
 */
export function syncRows(rows, cardOf, own) {
  if (!listEl) return;
  const linked = rows.some((r) => r.hub) ? rows.filter((r) => r.hub || r.state !== 'offline') : [];
  const sig = (own || '') + '|' + linked.map((r) => r.key).join('|');
  if (sig === orderSig) return;
  orderSig = sig;
  ownId = own || null;
  const next = [];
  for (const r of linked) { const el = cardOf(r.key); if (el) next.push({ key: r.hub ? HUB : r.key, el }); }
  if (next.length < 2) { teardown(); return; }
  if (!layer) build();
  const gone = new Map(order.map((o) => [o.key, o.el]));
  order = next;
  index.clear();
  order.forEach((o, i) => {
    index.set(o.key, i);
    if (gone.get(o.key) !== o.el) { if (gone.has(o.key)) ro.unobserve(gone.get(o.key)); ro.observe(o.el); }
    gone.delete(o.key);
    if (!ports.has(o.key)) addPort(o.key);
  });
  for (const [key, el] of gone) { ro.unobserve(el); dropPort(key); }
  // 卡片在同一個位置時 ResizeObserver 不會叫（只是順序換了）：在影格裡量一次
  queueMeasure();
  run(performance.now(), false);
}

/** 宿主的 deviceStats.flows（monitorrules.normalizeFlows 整理過；沒有是 null）；now 是 performance.now() */
export function setFlows(v, now) {
  flows = v;
  flowsAt = now;
  run(now, true);
}

/** 面板顯示／隱藏、動態效果的設定、視窗有沒有焦點變了：重新量位置，能播就接著播、不能播就收掉 */
export function refresh() {
  if (!layer) return;
  queueMeasure();
  run(performance.now(), false);
}

function build() {
  rail = h('i', { class: 'mon-rail' });
  layer = h('div', { class: 'mon-flows', 'aria-hidden': 'true' }, rail);
  // 放在清單的最後：monitor.js 以 listEl.children[i] 對位卡片，前面不能多出別的元素
  listEl.append(layer);
  ro = new ResizeObserver(() => measure());
}

function teardown() {
  if (!layer) return;
  ro.disconnect();
  ro = null;
  for (const [key, lane] of lanes) dropLane(key, lane);
  for (const [key, hit] of hits) dropHit(key, hit);
  layer.remove();
  layer = rail = null;
  order = [];
  index.clear();
  ports.clear();
  cancelWake(sweep);
}

function addPort(key) {
  const el = h('i', { class: 'mon-port' });
  if (key === HUB) el.dataset.hub = '';
  // 排在線道與閃光（會動的圖層）前面、其他接點後面
  layer.insertBefore(el, layer.querySelector('.mon-lane, .mon-hitbox'));
  ports.set(key, { el, y: null, top: null, h: null, w: null, on: false });
}

function dropPort(key) {
  const p = ports.get(key);
  if (!p) return;
  p.el.remove();
  ports.delete(key);
}

function queueMeasure() {
  if (measureQueued) return;
  measureQueued = true;
  requestAnimationFrame(() => { measureQueued = false; measure(); });
}

/** 量每張卡片在清單裡的位置、擺接點與軌（先全部讀、再全部寫）。面板沒有顯示時量到的都是 0：不量，顯示出來時（refresh）再量 */
function measure() {
  if (!layer || !isShown() || !listEl.isConnected) return;
  const rects = order.map((o) => [o.el.offsetTop, o.el.offsetHeight, o.el.offsetWidth]);
  let lo = Infinity, hi = -Infinity, moved = false;
  order.forEach((o, i) => {
    const p = ports.get(o.key), [top, height, width] = rects[i], y = top + PORT_DY;
    if (y < lo) lo = y;
    if (y > hi) hi = y;
    if (p.top !== top || p.h !== height || p.w !== width) { p.top = top; p.h = height; p.w = width; moved = true; }
    if (p.y === y) return;
    p.y = y;
    p.el.style.top = y + 'px';
  });
  const top = lo + 'px', height = Math.max(0, hi - lo) + 'px';
  if (rail.style.top !== top) rail.style.top = top;
  if (rail.style.height !== height) rail.style.height = height;
  if (moved) run(performance.now(), false);
}

function run(now, fresh) {
  const next = apply(now, fresh);
  if (next < Infinity) wakeAt(sweep, next);
  else cancelWake(sweep);
}

/** 到期的事（線道留夠久了要淡出、淡完要移除、宿主太久沒有新的資料）：fxclock 在那一格叫 */
function sweep(now) {
  const next = apply(now, false);
  return next < Infinity ? next : undefined;
}

/**
 * 對帳：依目前的 flows、卡片的位置、能不能播，建立、調整、收掉線道與閃光，接點的燈跟著亮暗。fresh＝這次是新的一筆資料（倍速才往目標走一步）。
 * 回下一次要再看的時刻（沒有就 Infinity）。不讀版面（位置是 measure 記下的）
 */
function apply(now, fresh) {
  if (!layer) return Infinity;
  if (flows && now - flowsAt > R.FLOW_STALE_MS) flows = null;
  const want = R.flowLanes(flows, keyOf, HUB);
  const play = canTween();
  const lit = new Set();
  const live = new Set();
  const seen = play ? order.map((o) => o.el._monSeen) : null;
  for (const l of want) {
    l.legs.forEach((leg, i) => {
      lit.add(leg[0]);
      lit.add(leg[1]);
      if (play && upsertLane(l, i, leg, now, fresh, seen)) live.add(l.id + '#' + i);
    });
  }
  let next = want.length ? flowsAt + R.FLOW_STALE_MS + 1 : Infinity;
  for (const [key, lane] of lanes) {
    if (live.has(key)) continue;
    if (!play || (lane.goneAt && now >= lane.goneAt) || !ports.has(lane.from) || !ports.has(lane.to)) { dropLane(key, lane); continue; }
    if (!lane.goneAt && now >= lane.liveUntil) {
      lane.fade = lane.strip.animate([{ opacity: R.flowBrightness(lane.density) }, { opacity: 0 }], { duration: FADE_OUT_MS, easing: 'ease-in', fill: 'forwards' });
      lane.goneAt = now + FADE_OUT_MS + 20;
    }
    // 還留著的線道上還有光束在飛：兩端的燈跟著亮
    if (!lane.goneAt) { lit.add(lane.from); lit.add(lane.to); }
    next = Math.min(next, lane.goneAt || lane.liveUntil);
  }
  for (const [key, p] of ports) {
    const on = lit.has(key);
    if (p.on === on) continue;
    p.on = on;
    p.el.classList.toggle('on', on);
  }
  syncHits(play);
  return next;
}

/** 這一段線道：沒有就建、有就照新的量調整。回 false＝現在不畫（位置還沒量到、整段都捲出面板） */
function upsertLane(l, legIndex, leg, now, fresh, seen) {
  const key = l.id + '#' + legIndex;
  const a = ports.get(leg[0]), b = ports.get(leg[1]);
  const box = a && b && a.y !== null && b.y !== null ? R.flowLaneBox(a.y, b.y) : null;
  let lane = lanes.get(key);
  if (lane && box && lane.box.up !== box.up) { dropLane(key, lane); lane = null; }
  if (!box || !R.flowSegmentSeen(seen, index.get(leg[0]), index.get(leg[1]))) return false;
  const target = R.flowPlayback(l.level);
  if (!lane) {
    const strip = h('i', { class: 'mon-strip' });
    const el = h('i', { class: 'mon-lane', dataset: { tone: l.tone } }, strip);
    lane = { key, gen: ++gen, id: l.id, tone: l.tone, from: leg[0], to: leg[1], level: l.level, density: 0, rate: target, applied: target, box: null, el, strip, anim: null, fade: null, liveUntil: 0, goneAt: 0 };
    place(lane, box);
    paint(lane, R.flowDensity(l.level));
    layer.append(el);
    lanes.set(key, lane);
    lane.anim = strip.animate([{ transform: 'translateY(0)' }, { transform: 'translateY(' + box.shift + 'px)' }], { duration: R.FLOW_LOOP_MS, iterations: Infinity });
    // 同一條線道的另一段（電腦之間：來源→Hub、Hub→目的）走同一個時間：上一段的光束到 Hub 的那一刻，下一段的光束剛好從 Hub 出發
    const twin = lanes.get(l.id + '#' + (legIndex ? 0 : 1));
    const tl = document.timeline.currentTime;
    if (twin) {
      lane.rate = twin.rate;
      lane.applied = twin.applied;
      mirror(lane.anim, twin.anim, twin.applied);
    } else {
      lane.anim.playbackRate = target;
      // 起點明確給：現在就在帶子上自己的那個位置（各條線道不一樣，才不會齊步走）
      if (tl !== null) lane.anim.startTime = tl - R.flowPhase(l.id) * R.FLOW_LOOP_MS / target;
      else lane.anim.currentTime = R.flowPhase(l.id) * R.FLOW_LOOP_MS;
    }
    lane.fade = strip.animate([{ opacity: 0 }, { opacity: R.flowBrightness(lane.density) }], { duration: FADE_IN_MS, easing: 'ease-out' });
  } else {
    if (lane.goneAt) {
      // 正在淡出又有量了：從淡到一半的地方亮回來
      lane.goneAt = 0;
      try { lane.fade.reverse(); } catch { lane.fade.cancel(); }
    }
    place(lane, box);
    paint(lane, R.flowDensity(l.level, lane.density));
    lane.level = l.level;
    if (fresh) lane.rate = R.easeRate(lane.rate, target);
    if (Math.abs(lane.rate - lane.applied) >= RATE_STEP) {
      lane.applied = lane.rate;
      lane.anim.updatePlaybackRate(lane.applied);
    }
  }
  lane.liveUntil = now + R.FLOW_LINGER_MS;
  return true;
}

function place(lane, box) {
  const b = lane.box;
  lane.box = box;
  if (b && b.top === box.top && b.height === box.height) return;
  lane.el.style.top = box.top + 'px';
  lane.el.style.height = box.height + 'px';
  lane.strip.style.top = box.stripTop + 'px';
  lane.strip.style.height = box.stripHeight + 'px';
}

/** 帶子的背景：密度變了才換（那一層重畫一次） */
function paint(lane, density) {
  if (lane.density === density) return;
  lane.density = density;
  const id = (lane.box.up ? 'u' : 'd') + density;
  let s = stripStyles.get(id);
  if (!s) stripStyles.set(id, s = R.flowStripStyle(lane.box.up, density));
  const st = lane.strip.style;
  st.backgroundImage = s.image;
  st.backgroundSize = s.size;
  st.backgroundPosition = s.position;
  st.opacity = R.flowBrightness(density);
}

function dropLane(key, lane) {
  lane.anim.cancel();
  if (lane.fade) lane.fade.cancel();
  lane.el.remove();
  lanes.delete(key);
}

function dropHit(key, hit) {
  if (hit.anim) hit.anim.cancel();
  hit.el.remove();
  hits.delete(key);
}

/** 這張卡片現在畫不畫閃光：位置量到了、沒有捲出面板 */
function hitPort(key) {
  const p = ports.get(key), i = index.get(key);
  return p && p.h !== null && i !== undefined && order[i].el._monSeen !== false ? p : null;
}

/** 抵達的閃光：每張有光束抵達的卡片一個，跟著抵達它的最強的那條線道（顏色、節奏、倍速都照它） */
function syncHits(play) {
  const want = new Map();
  if (play) {
    for (const lane of lanes.values()) {
      if (lane.goneAt) continue;
      const cur = want.get(lane.to);
      if (!cur || lane.level > cur.level) want.set(lane.to, lane);
    }
  }
  for (const [key, hit] of hits) {
    const top = want.get(key);
    if (!top || !hitPort(key)) { dropHit(key, hit); continue; }
    const held = lanes.get(hit.driver);
    if (held && held !== top && !held.goneAt && held.to === key && held.level >= top.level - DRIVER_EDGE) want.set(key, held);
  }
  for (const [key, lane] of want) {
    const p = hitPort(key);
    if (!p) continue;
    let hit = hits.get(key);
    if (!hit) {
      hit = { el: h('i', { class: 'mon-hitbox' }), anim: null, tone: null, sig: null, driver: null, applied: NaN, top: null, h: null, w: null };
      layer.append(hit.el);
      hits.set(key, hit);
    }
    if (hit.top !== p.top || hit.h !== p.h || hit.w !== p.w) {
      hit.top = p.top; hit.h = p.h; hit.w = p.w;
      const st = hit.el.style;
      st.top = p.top + 'px';
      st.height = p.h + 'px';
      st.setProperty('--card-w', p.w + 'px');
    }
    if (hit.tone !== lane.tone) { hit.tone = lane.tone; hit.el.dataset.tone = lane.tone; }
    const sig = lane.gen + '|' + lane.density + '|' + lane.box.height;
    if (hit.sig !== sig) {
      hit.sig = sig;
      hit.driver = lane.key;
      const peak = R.flowHitPeak(lane.density);
      const frames = R.flowPulse(R.flowArrivals(lane.box.up, lane.box.height, lane.density)).map((f) => ({ offset: f.offset, opacity: Math.round(f.v * peak * 1000) / 1000 }));
      if (hit.anim) hit.anim.effect.setKeyframes(frames);
      else hit.anim = hit.el.animate(frames, { duration: R.FLOW_LOOP_MS, iterations: Infinity });
      // 和那條線道同一個時間（之後一起改倍速，不會走散）
      mirror(hit.anim, lane.anim, lane.applied);
      hit.applied = lane.applied;
    } else if (hit.applied !== lane.applied) {
      hit.applied = lane.applied;
      hit.anim.updatePlaybackRate(lane.applied);
    }
  }
}
