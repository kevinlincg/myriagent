// 剪貼簿在不同 WebKit 版本可能只把圖片放在 items，不一定填 files。
export function clipboardFiles(dt) {
  const files = Array.from((dt && dt.files) || []);
  if (files.length) return files;
  return Array.from((dt && dt.items) || [])
    .filter((item) => item && item.kind === 'file' && typeof item.getAsFile === 'function')
    .map((item) => item.getAsFile()).filter(Boolean);
}

// Office 的文字伴隨預覽圖時仍貼文字；真正複製的檔案不受影響。
export function preferClipboardText(dt, files) {
  const text = dt && typeof dt.getData === 'function' ? dt.getData('text/plain') : '';
  return !!(text || '').trim() && files.length > 0 && files.every((file) =>
    /^image\//.test(file.type) && /^(?:image|clipboard|pasted[- ]?image)(?:\.(?:png|tiff?|jpe?g))?$/i.test(file.name || 'image'));
}

const targets = new WeakMap();
const pastes = new Map();
let nextTarget = 0;
let nextPaste = 0;

function endPaste(request) {
  const pending = pastes.get(request);
  if (!pending) return;
  pastes.delete(request);
  clearTimeout(pending.timer);
  pending.entry.busy(-1);
}

/** 原生貼圖只交給發起貼上的那個、仍有焦點的輸入框；等待圖片時先擋送出。 */
export function registerClipboardTarget(element, receive, host = window, doc = document, busy = () => {}) {
  const entry = { token: 'clipboard-' + (++nextTarget), element, receive, busy };
  targets.set(element, entry);
  host.myriagentClipboardTarget = () => targets.get(doc.activeElement)?.token || null;
  host.myriagentBeginClipboardPaste = () => {
    const current = targets.get(doc.activeElement);
    if (!current) return null;
    const request = current.token + '-paste-' + (++nextPaste);
    current.busy(1);
    pastes.set(request, { entry: current, timer: setTimeout(() => endPaste(request), 15000) });
    return request;
  };
  host.myriagentEndClipboardPaste = endPaste;
  host.myriagentPasteClipboardImage = (request, dataUrl, name = '貼上的圖片.png') => {
    const pending = pastes.get(request);
    const current = targets.get(doc.activeElement);
    if (!pending || current !== pending.entry || typeof dataUrl !== 'string' || !dataUrl.startsWith('data:image/png;base64,')) { endPaste(request); return false; }
    try {
      const raw = host.atob(dataUrl.slice('data:image/png;base64,'.length));
      if (!raw.length || raw.length > 30 * 1024 * 1024) { endPaste(request); return false; }
      const bytes = Uint8Array.from(raw, (c) => c.charCodeAt(0));
      Promise.resolve(current.receive(new host.File([bytes], name, { type: 'image/png' })))
        .catch(() => {}).finally(() => endPaste(request));
      return true;
    } catch { endPaste(request); return false; }
  };
  return () => {
    for (const [request, pending] of pastes) if (pending.entry === entry) endPaste(request);
    targets.delete(element);
  };
}
