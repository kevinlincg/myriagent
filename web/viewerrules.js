// 圖片燈箱的縮放範圍與觸控手勢（兩指捏合、雙點、點一下與拖曳的分辨）：viewer.js 接指標事件，這裡只算數字。
// 純函式、沒有 import（tools/ui-probe/viewerrules.test.mjs 以 data: URL 匯入）；座標一律相對舞台（.lb-stage）的左上角

/** 雙點：兩下的間隔（毫秒）與距離（像素）上限 */
export const DOUBLE_TAP_MS = 300;
export const DOUBLE_TAP_PX = 30;

/** 縮放的範圍：最小是符合視窗與 10% 較小的那個，最大 800% */
export function zoomRange(fitScale) {
  return { min: Math.min(fitScale, 0.1), max: 8 };
}

/**
 * 圖片的 transform：tx、ty 是圖片左上角在舞台上的位置，scale 是對原始像素的倍率，base 是元素排版時用的倍率（符合視窗的倍率）。
 * 元素的排版大小是「原始大小 × base」（不會比舞台大），所以轉換裡的倍率是 scale ÷ base——viewer.js 檔頭說明為什麼不照原始大小排版
 */
export function viewTransform(tx, ty, scale, base) {
  const k = base > 0 ? scale / base : scale;
  return 'translate(' + tx.toFixed(1) + 'px,' + ty.toFixed(1) + 'px) scale(' + k.toFixed(5) + ')';
}

/** 移動超過這個距離（|dx|+|dy|）就是拖曳、不是點一下：滑鼠 3px；手指會抖，觸控與觸控筆放寬到 10px */
export function tapSlop(pointerType) {
  return pointerType === 'mouse' ? 3 : 10;
}

/**
 * 兩指捏合開始：記下兩指的距離、當時的倍率，以及兩指中點底下是圖片的哪一點（圖片的原始像素座標）。
 * view 是 { scale, tx, ty }（圖片左上角在舞台上的位置與倍率），a、b 是兩指的 { x, y }；兩指疊在同一點時回 null
 */
export function pinchStart(view, a, b) {
  const dist = Math.hypot(b.x - a.x, b.y - a.y);
  if (!(dist > 0) || !(view.scale > 0)) return null;
  const mx = (a.x + b.x) / 2, my = (a.y + b.y) / 2;
  return { dist, scale: view.scale, ix: (mx - view.tx) / view.scale, iy: (my - view.ty) / view.scale };
}

/**
 * 捏合中：倍率照兩指距離的比例縮放（夾在 range 內），開始時中點底下的那一點跟著現在的中點走（兩指一起移動＝平移）。
 * 回 { scale, tx, ty }；不讓圖片離開視窗與置中由燈箱的 constrain 處理
 */
export function pinchMove(start, a, b, range) {
  const dist = Math.hypot(b.x - a.x, b.y - a.y);
  const scale = Math.min(range.max, Math.max(range.min, start.scale * dist / start.dist));
  const mx = (a.x + b.x) / 2, my = (a.y + b.y) / 2;
  return { scale, tx: mx - start.ix * scale, ty: my - start.iy * scale };
}

/** 捏合放開時比符合視窗還小：彈回符合視窗 */
export function snapBackAfterPinch(scale, fitScale) {
  return scale < fitScale - 0.001;
}

/** 這一下和上一下算不算雙點（prev、tap 是 { t, x, y }，t 是毫秒；prev 為 null 時不算） */
export function isDoubleTap(prev, tap) {
  if (!prev || !tap) return false;
  const dt = tap.t - prev.t;
  return dt >= 0 && dt <= DOUBLE_TAP_MS && Math.hypot(tap.x - prev.x, tap.y - prev.y) <= DOUBLE_TAP_PX;
}

/** 燈箱左上的影像資訊：「1920 × 1080・PNG」（實際解析度與副檔名；沒有尺寸回空字串，認不出格式只寫解析度） */
export function imageInfoLabel(nw, nh, nameOrUrl) {
  if (!(nw > 0) || !(nh > 0)) return '';
  const m = /\.([a-z0-9]{2,5})(?:$|[?#])/i.exec(typeof nameOrUrl === 'string' ? nameOrUrl : '');
  return nw + ' × ' + nh + (m ? '・' + m[1].toUpperCase() : '');
}

// ───── 拖曳關閉（觸控：沒有放大時單指把圖片或影片拖到旁邊放開就關閉）─────

/** 拖曳關閉只在沒有放大時（符合視窗或更小）：放大後單指拖曳照舊是平移 */
export function canSwipeDismiss(scale, fitScale) {
  return scale <= fitScale + 0.001;
}

/** 拖到這麼遠才算數的參考距離：舞台短邊的 40%，至少 120px */
function dismissRef(w, h) {
  return Math.max(120, Math.min(w, h) * 0.4);
}

/** 拖曳關閉的進度 0～1（背景跟著變淡、工具列跟著收）：拖動距離對參考距離的比例 */
export function dismissProgress(dx, dy, w, h) {
  const d = Math.hypot(dx, dy);
  return d > 0 ? Math.min(1, d / dismissRef(w, h)) : 0;
}

/** 甩出去：放開前的速度至少這麼快（px／ms），而且已經拖了一段距離、方向和位移相同 */
export const FLING_SPEED = 0.6;
export const FLING_MIN_PX = 24;

/**
 * 放開時要不要關閉：拖過舞台短邊的 18%（至少 80px），或往拖的方向甩出去。
 * dx、dy 是放開時的位移，vx、vy 是放開前的速度（px／ms，releaseVelocity），w、h 是舞台大小
 */
export function shouldDismiss(dx, dy, vx, vy, w, h) {
  const d = Math.hypot(dx, dy);
  if (d >= Math.max(80, Math.min(w, h) * 0.18)) return true;
  if (d < FLING_MIN_PX) return false;
  const speed = Math.hypot(vx, vy);
  // 速度在位移方向上的分量：往回拉的不算甩出去
  const along = (vx * dx + vy * dy) / d;
  return speed >= FLING_SPEED && along >= FLING_SPEED * 0.7;
}

/**
 * 放開前的速度（px／ms）：samples 是依時間排序的 { t, x, y }，取最後 100 毫秒內的頭尾相減；
 * 停在原地超過 100 毫秒才放開（只剩一點）是 0
 */
export function releaseVelocity(samples, windowMs = 100) {
  if (!samples || samples.length < 2) return { vx: 0, vy: 0 };
  const last = samples[samples.length - 1];
  let first = last;
  for (let i = samples.length - 2; i >= 0; i--) {
    if (last.t - samples[i].t > windowMs) break;
    first = samples[i];
  }
  const dt = last.t - first.t;
  if (!(dt > 0)) return { vx: 0, vy: 0 };
  return { vx: (last.x - first.x) / dt, vy: (last.y - first.y) / dt };
}

/** 關閉時沿著拖曳的方向飛出舞台：從原位算起的總位移（距離是舞台的對角線，一定飛得出去）；沒有位移時往下 */
export function flingOffset(dx, dy, w, h) {
  const d = Math.hypot(dx, dy);
  const far = Math.hypot(w, h);
  if (!(d > 0)) return { x: 0, y: far };
  return { x: dx / d * far, y: dy / d * far };
}

// ───── 檢視器開著時的記號（瀏覽器版：頁面被系統結束時留下線索）─────

/**
 * 檢視器開著時留在 localStorage 的記號：圖片的原始大小、目前與放到過最大的倍率（百分比）、舞台大小、裝置像素比、頁面是不是在背景。
 * 不含檔名與網址
 */
export function viewCrumb(now, nw, nh, scale, maxScale, vw, vh, dpr, hidden) {
  return { t: now, nw, nh, pct: Math.round(scale * 100), maxPct: Math.round(Math.max(scale, maxScale || 0) * 100), vw: Math.round(vw), vh: Math.round(vh), dpr: dpr || 1, bg: !!hidden };
}

/**
 * 下次開啟時看到上次留下的記號（raw 是 localStorage 的字串）：頁面在前景、檢視器開著時結束的才回報 { message, detail }——
 * 多半是瀏覽器程序被系統結束（記憶體不夠）；使用者開著檢視器直接把 app 滑掉也會有。在背景被收掉的、讀不懂的回 null
 */
export function crumbReport(raw, now) {
  let c = null;
  try { c = JSON.parse(raw); } catch { return null; }
  if (!c || typeof c !== 'object' || !(c.nw > 0) || !(c.nh > 0) || !(c.t > 0) || c.bg) return null;
  const detail = { image: c.nw + '×' + c.nh, megapixels: Math.round(c.nw * c.nh / 1e5) / 10, zoomPct: c.pct, maxZoomPct: c.maxPct, stage: c.vw + '×' + c.vh, dpr: c.dpr,
    minutesAgo: Math.max(0, Math.round((now - c.t) / 60000)) };
  return { message: '上次頁面結束時圖片檢視器還開著（可能是瀏覽器把頁面結束了）', detail: JSON.stringify(detail) };
}

// ───── 長按（觸控長按＝右鍵選單）─────

/** 按著不動這麼久（毫秒）就是長按 */
export const LONG_PRESS_MS = 500;

/** 長按期間手指移動超過這個距離（|dx|+|dy|，同觸控的 tapSlop）就不是長按（是捲動或拖曳） */
export function longPressMoved(dx, dy) {
  return Math.abs(dx) + Math.abs(dy) > tapSlop('touch');
}

/**
 * 這次的 contextmenu 要不要略過：長按時自己送過一次（firedAt），瀏覽器（Android、Windows 觸控）在 windowMs 內又送一次原生的。
 * firedAt 是上次自己送的時間（沒有時 -Infinity），now 是現在
 */
export function duplicateContextMenu(firedAt, now, windowMs = 1000) {
  return now - firedAt >= 0 && now - firedAt < windowMs;
}
