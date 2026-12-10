import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { clipboardFiles, preferClipboardText } from '../../web/clipboardrules.js';

const source = readFileSync(new URL('../../web/composer.js', import.meta.url), 'utf8');
function method(from, to, dependencies) {
  const text = source.slice(source.indexOf('  ' + from + '('), source.indexOf('  ' + to + '(')).trim();
  // 執行實際 Composer 方法，周邊 DOM／傳輸以合成輸入替代。
  return new Function(...Object.keys(dependencies), 'return new (class {' + text + '})')(...Object.values(dependencies));
}

test('items-only 截圖會送 pasteImage，文字與多檔的既有行為保留', () => {
  const sent = [], others = [], errors = [];
  class Reader { readAsDataURL(file) { this.result = 'data:image/png;base64,cG5n'; this.onload(); } }
  const methods = method('onPaste', 'addFiles', { clipboardFiles, preferClipboardText, MAX_PASTE: 30 * 1024 * 1024, FileReader: Reader, post: (m) => sent.push(m), toast: (...m) => errors.push(m) });
  const composer = Object.assign(methods, { conv: { id: 'conversation-a' }, remoteUploads: () => false, addFiles: (files) => others.push(...files) });
  const image = new File(['png'], 'image.png', { type: 'image/png' });
  const doc = new File(['document'], 'notes.txt', { type: 'text/plain' });
  let prevented = false;
  composer.onPaste({ clipboardData: { files: [], items: [{ kind: 'file', getAsFile: () => image }], getData: () => '' }, preventDefault() { prevented = true; } });
  assert.equal(prevented, true);
  assert.equal(sent[0].cmd, 'pasteImage');
  assert.equal(sent[0].conversationId, 'conversation-a');
  composer.onPaste({ clipboardData: { files: [image], getData: () => '文字' }, preventDefault() { assert.fail('文字貼上不應攔截'); } });
  assert.equal(sent.length, 1);
  composer.pasteFiles([image, doc]);
  assert.equal(sent.length, 2);
  assert.deepEqual(others, [doc]);
  assert.deepEqual(errors, []);
});

test('Mac／Go 迴紋針開HTML選檔，Windows宿主維持attach指令且政策拒絕仍有效', () => {
  const sent = [], errors = [];
  const host = { chrome: { webview: { localFileUploads: true } } };
  const { attach } = method('attach', 'updateAttach', { isHub: false, window: host, post: (m) => sent.push(m), toast: (...m) => errors.push(m) });
  let clicked = 0;
  const composer = { attach, conv: { id: 'conversation-a' }, isReplica: () => false, remoteUploads: () => false, fileInput: { click() { clicked++; } } };
  composer.attach();
  assert.equal(clicked, 1);
  assert.deepEqual(sent, []);
  host.chrome.webview.localFileUploads = false;
  composer.attach();
  assert.deepEqual(sent, [{ cmd: 'attach', conversationId: 'conversation-a' }]);
  composer.isReplica = () => true;
  composer.conv.attachGate = () => ({ enabled: false, reason: '不允許遠端附加' });
  composer.attach();
  assert.equal(clicked, 1);
  assert.equal(sent.length, 1);
  assert.equal(errors[0][0], '不允許遠端附加');
});


test('FileReader 尚未完成時送出被擋，讀完才解鎖', async () => {
  const readers = [], sent = [], errors = [];
  class Reader { readAsDataURL() { readers.push(this); } }
  const methods = method('onPaste', 'addFiles', { clipboardFiles, preferClipboardText, MAX_PASTE: 30 * 1024 * 1024, FileReader: Reader, post: (m) => sent.push(m), toast: (...m) => errors.push(m) });
  const { send } = method('send', 'continueText', { toast: (...m) => errors.push(m) });
  // send 的首段閘門在 voice/draft/transport 之前，所以 pending 時不會碰這些依賴。
  const composer = Object.assign(methods, { send, conv: { id: 'conversation-a' }, remoteUploads: () => false, addFiles: () => {}, voice: { endDictation() {} }, ta: { value: '一起送出' }, state: { attachments: [] }, attachedUploads: () => [], sendGate: () => false, queuePaused: () => false, holdForCacheWarning: () => false, dispatch: () => { sent.push({ cmd: 'send' }); return false; } });
  const read = composer.pasteFiles([new File(['png'], 'image.png', { type: 'image/png' })]);
  assert.equal(composer.clipboardPending, 1);
  composer.send();
  assert.equal(sent.length, 0);
  assert.match(errors[0][0], /圖片還在讀取/);
  readers[0].result = 'data:image/png;base64,cG5n'; readers[0].onload();
  await read;
  assert.equal(composer.clipboardPending, 0);
  assert.equal(sent[0].cmd, 'pasteImage');
});


test('讀取圖片途中關掉對話，延遲onload不能再把附件放回已關閉對話', async () => {
  let reader;
  const sent = [];
  class Reader { readAsDataURL() { reader = this; } }
  const methods = method('onPaste', 'addFiles', { clipboardFiles, preferClipboardText, MAX_PASTE: 30 * 1024 * 1024, FileReader: Reader, post: (m) => sent.push(m), toast: () => {} });
  const composer = Object.assign(methods, { conv: { id: 'closed-a' }, remoteUploads: () => false, addFiles: () => {} });
  const read = composer.pasteFiles([new File(['png'], 'image.png', { type: 'image/png' })]);
  composer.destroyed = true;
  reader.result = 'data:image/png;base64,cG5n'; reader.onload();
  await read;
  assert.deepEqual(sent, []);
  assert.equal(composer.clipboardPending, 0);
});
