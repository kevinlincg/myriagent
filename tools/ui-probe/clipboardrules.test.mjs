import test from 'node:test';
import assert from 'node:assert/strict';
import { clipboardFiles, preferClipboardText, registerClipboardTarget } from '../../web/clipboardrules.js';

test('WebKit 只有 items 的圖片仍可取得，files 已存在時不重複附加', () => {
  const image = new File(['png'], 'image.png', { type: 'image/png' });
  const items = [{ kind: 'string' }, { kind: 'file', getAsFile: () => image }, { kind: 'file', getAsFile: () => null }];
  assert.deepEqual(clipboardFiles({ files: [], items }), [image]);
  assert.deepEqual(clipboardFiles({ files: [image], items }), [image]);
  assert.deepEqual(clipboardFiles(null), []);
});

test('Office 圖片伴隨文字時保留文字，明確檔案拷貝仍附加', () => {
  const dt = { getData: () => '表格中的文字' };
  for (const name of ['image.png', 'clipboard.tiff', 'pasted-image.png', '']) {
    assert.equal(preferClipboardText(dt, [{ name, type: 'image/png' }]), true);
  }
  assert.equal(preferClipboardText(dt, [{ name: '我的截圖.png', type: 'image/png' }]), false);
  assert.equal(preferClipboardText({ getData: () => '' }, [{ name: 'image.png', type: 'image/png' }]), false);
});

test('原生貼圖只送原來且仍聚焦的輸入框，切換對話或關閉後不能誤貼', async () => {
  const doc = {}, host = { atob, File };
  const first = {}, second = {}, files = [], wrongFiles = [];
  const remove = registerClipboardTarget(first, (file) => files.push(file), host, doc);
  registerClipboardTarget(second, (file) => wrongFiles.push(file), host, doc);
  doc.activeElement = first;
  const token = host.myriagentBeginClipboardPaste();
  const data = 'data:image/png;base64,' + btoa('synthetic PNG');
  assert.equal(host.myriagentPasteClipboardImage(token, data, '貼上的截圖.png'), true);
  assert.equal(files.length, 1);
  assert.equal(files[0].type, 'image/png');
  assert.equal(files[0].name, '貼上的截圖.png');
  assert.equal(await files[0].text(), 'synthetic PNG');
  const stale = host.myriagentBeginClipboardPaste();
  doc.activeElement = second;
  assert.equal(host.myriagentPasteClipboardImage(stale, data), false);
  assert.equal(wrongFiles.length, 0);
  doc.activeElement = first;
  const removed = host.myriagentBeginClipboardPaste();
  remove();
  assert.equal(host.myriagentClipboardTarget(), null);
  assert.equal(host.myriagentPasteClipboardImage(removed, data), false);
});

test('原生貼圖拒絕非 PNG、損壞資料與非輸入區焦點', () => {
  const doc = {}, host = { atob, File }, element = {};
  registerClipboardTarget(element, () => assert.fail('格式錯誤不能送出'), host, doc);
  doc.activeElement = element;
  for (const data of ['data:text/html;base64,YQ==', 'data:image/png;base64,???', 'data:image/png;base64,']) {
    assert.equal(host.myriagentPasteClipboardImage(host.myriagentBeginClipboardPaste(), data), false);
  }
  doc.activeElement = {};
  assert.equal(host.myriagentClipboardTarget(), null);
});


test('原生 query 到圖片讀完期間持續擋送出，取消及失敗會解鎖', async () => {
  const doc = {}, host = { atob, File }, element = {};
  let pending = 0, resolve;
  const stop = registerClipboardTarget(element, () => new Promise((done) => { resolve = done; }), host, doc, (delta) => { pending += delta; });
  doc.activeElement = element;
  const request = host.myriagentBeginClipboardPaste();
  assert.equal(pending, 1);
  assert.equal(host.myriagentPasteClipboardImage(request, 'data:image/png;base64,cG5n'), true);
  assert.equal(pending, 1, '讀取還沒完成不能解鎖');
  resolve();
  await new Promise((done) => setImmediate(done));
  assert.equal(pending, 0);
  const cancelled = host.myriagentBeginClipboardPaste();
  host.myriagentEndClipboardPaste(cancelled);
  assert.equal(pending, 0);
  host.myriagentEndClipboardPaste(cancelled);
  assert.equal(pending, 0, '重複結束不能把其他pending扣掉');
  stop();
});
