import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { reloadDraftsJson, parseReloadDrafts } from '../../web/liverules.js';

const bridge = readFileSync(new URL('../../internal/agent/bridge.js', import.meta.url), 'utf8');
const transport = readFileSync(new URL('../../web/transport.js', import.meta.url), 'utf8');

function localBridge(fetchImpl) {
  const sockets = [], timers = [];
  class Socket {
    constructor(url) { this.url = url; this.sent = []; this.readyState = 0; sockets.push(this); }
    send(value) { this.sent.push(JSON.parse(value)); }
  }
  const sandbox = {
    window: {}, location: { protocol: 'http:', host: '127.0.0.1:43210', reload() {} },
    WebSocket: Socket, FormData, Blob, File, fetch: fetchImpl, console,
    setTimeout(fn) { timers.push(fn); },
  };
  vm.createContext(sandbox);
  vm.runInContext(bridge, sandbox, { filename: 'bridge.js' });
  vm.runInContext(transport.replace(/^export /gm, '') + '\nthis.transportAPI = { postWithFiles, post };', sandbox, { filename: 'transport.js' });
  return { sandbox, sockets, timers, socket: sockets[0], api: sandbox.transportAPI, webview: sandbox.window.chrome.webview };
}
const tick = () => new Promise((resolve) => setImmediate(resolve));

test('本機 File 透過目前檢視的 HTTP 上傳橋接，不需要作業系統檔案路徑', async () => {
  const calls = [];
  const { api, socket, webview } = localBridge(async (url, init) => { calls.push({ url, init }); return { ok: true, json: async () => ({ accepted: 2 }) }; });
  assert.equal(typeof webview.postMessageWithAdditionalObjects, 'function');
  assert.equal(webview.localFileUploads, true);
  const image = new File([Uint8Array.of(137, 80, 78, 71)], '截圖.png', { type: 'image/png' });
  const text = new File(['report'], 'report.txt', { type: 'text/plain' });
  const message = { cmd: 'addFiles', conversationId: 'conversation-1' };
  assert.equal(api.postWithFiles(message, [image]), false, '尚未建立檢視不能上傳');
  socket.readyState = 1; socket.onopen();
  assert.equal(api.postWithFiles(message, [image]), false, '尚未取得檢視權杖不能上傳');
  socket.onmessage({ data: JSON.stringify({ type: 'localBridge', uploadToken: 'test-view-token' }) });
  assert.equal(api.postWithFiles(message, [image, text]), true);
  await tick();
  assert.equal(calls.length, 1);
  const { url, init } = calls[0];
  assert.equal(url, '/local-upload');
  assert.equal(init.method, 'POST');
  assert.equal(init.credentials, 'same-origin');
  assert.equal(init.headers['X-Myriagent-Upload'], 'test-view-token');
  assert.deepEqual(JSON.parse(init.body.get('command')), { cmd: 'addFiles', conversationId: 'conversation-1', fileCount: 2 });
  const files = init.body.getAll('files');
  assert.deepEqual(files.map((f) => f.name), ['截圖.png', 'report.txt']);
  assert.deepEqual(new Uint8Array(await files[0].arrayBuffer()), new Uint8Array(await image.arrayBuffer()));
  assert.equal(await files[1].text(), 'report');
  assert.equal(socket.sent.length, 0, 'HTTP 已接管，不能再送沒有路徑的 addFiles');
  assert.equal(api.postWithFiles({ cmd: 'peerUpload', uploadId: 'one' }, [image]), false, '其他命令保留原本 fallback');
  assert.equal(calls.length, 1);
  socket.onclose();
  assert.equal(api.postWithFiles(message, [image]), false, '斷線後不能沿用舊權杖');
});

test('本機上傳 HTTP 拒絕時回報原檢視，不讓失敗靜默消失', async () => {
  const { api, socket, webview } = localBridge(async () => ({ ok: false, json: async () => ({ error: '每則訊息最多附 20 個檔案' }) }));
  const messages = [];
  webview.addEventListener('message', (e) => messages.push(e.data));
  socket.readyState = 1; socket.onopen();
  socket.onmessage({ data: JSON.stringify({ type: 'localBridge', uploadToken: 'test-view-token' }) });
  assert.equal(messages.length, 0, '內部能力訊息不交給產品介面');
  assert.equal(api.postWithFiles({ cmd: 'addFiles', conversationId: 'one' }, [new File(['x'], 'x.txt')]), true);
  await tick(); await tick();
  assert.equal(messages.length, 1);
  assert.equal(messages[0].type, 'toast');
  assert.equal(messages[0].level, 'error');
  assert.match(messages[0].text, /每則訊息最多附 20 個檔案/);
});


test('HTTP 尚未開始接收時就擋住同對話送出，並讓輸入框保留文字', async () => {
  let finish;
  const { api, socket, webview } = localBridge(() => new Promise((resolve) => { finish = resolve; }));
  const messages = [];
  webview.addEventListener('message', (e) => messages.push(e.data));
  socket.readyState = 1; socket.onopen();
  socket.onmessage({ data: JSON.stringify({ type: 'localBridge', uploadToken: 'test-view-token' }) });
  assert.equal(api.postWithFiles({ cmd: 'addFiles', conversationId: 'one' }, [new File(['x'], 'x.txt')]), true);
  assert.equal(api.post({ cmd: 'send', conversationId: 'one', text: '連同圖片送出' }), null, '同步回 null，既有 dispatch 不清掉文字');
  assert.equal(socket.sent.length, 0);
  assert.match(messages[0].text, /附件還在上傳中/);
  api.post({ cmd: 'send', conversationId: 'other', text: '其他對話' });
  assert.equal(socket.sent.length, 1);
  await tick();
  finish({ ok: true, json: async () => ({ accepted: 1 }) });
  await tick(); await tick();
  api.post({ cmd: 'send', conversationId: 'one', text: '連同圖片送出' });
  assert.equal(socket.sent.length, 2);
  assert.equal(socket.sent[1].conversationId, 'one');
});

test('連線中斷後送出必須回報失敗，不能把文字清空後丟在重載會消失的佇列', () => {
  const { api, socket, webview } = localBridge(async () => assert.fail('不應上傳'));
  const messages = [];
  webview.addEventListener('message', (e) => messages.push(e.data));
  socket.readyState = 1; socket.onopen();
  socket.readyState = 3; socket.onclose();
  assert.equal(api.post({ cmd: 'send', conversationId: 'one', text: '必須保留的文字' }), null);
  assert.equal(api.post({ cmd: 'pasteImage', conversationId: 'one', dataUrl: 'data:image/png;base64,eA==' }), null);
  assert.equal(socket.sent.length, 0);
  assert.match(messages[0].text, /連線已中斷/);
  assert.equal(messages.length, 1, '同一次斷線只提示一次');
});

test('初次連線前的 ready 仍會在建立連線後送出', () => {
  const { api, socket } = localBridge(async () => assert.fail('不應上傳'));
  api.post({ cmd: 'ready', mode: 'main' });
  assert.equal(socket.sent.length, 0);
  socket.readyState = 1; socket.onopen();
  assert.deepEqual(socket.sent, [{ cmd: 'ready', mode: 'main' }]);
});


function installReloadDrafts(sandbox, drafts, failStorage = false) {
  const entries = new Map();
  sandbox.window.sessionStorage = {
    setItem(key, value) { if (failStorage) throw new Error('儲存額度已滿'); entries.set(key, value); },
    getItem(key) { return entries.get(key) ?? null; },
    removeItem(key) { entries.delete(key); },
  };
  sandbox.ws = { draftTexts: () => drafts, getConv: () => null, cardInputs: () => [], allConvs: () => [] };
  sandbox.reloadDraftsJson = reloadDraftsJson;
  sandbox.parseReloadDrafts = parseReloadDrafts;
  const live = readFileSync(new URL('../../web/liveview.js', import.meta.url), 'utf8');
  const functions = live.slice(live.indexOf('export function saveDrafts()'), live.indexOf('\nfunction showBuildBanner()')).replace(/^export /gm, '');
  vm.runInContext('const isHub = false; const RELOAD_DRAFTS_KEY = "myriagent.app.reloadDrafts.v1"; let savedDrafts = null;\n' + functions + '\nwindow.myriagentBeforeReload = saveDrafts; this.restoreReloadDraft = takeReloadDraft;', sandbox);
}

test('離線輸入並嘗試送出後重連，先保存全部輸入框，重載後本機對話可還原一次', () => {
  const { sandbox, socket, sockets, timers, api } = localBridge(async () => assert.fail('不應上傳'));
  const drafts = [{ conversationId: 'c1111111111111111', text: '離線才輸入的草稿' }, { conversationId: 'c2222222222222222', text: '另一個分頁也要保留' }];
  installReloadDrafts(sandbox, drafts);
  let reloads = 0;
  sandbox.location.reload = () => { reloads++; };
  socket.readyState = 1; socket.onopen();
  socket.readyState = 3; socket.onclose();
  assert.equal(api.post({ cmd: 'send', conversationId: 'c1111111111111111', text: drafts[0].text }), null);
  timers.shift()();
  sockets[1].readyState = 1; sockets[1].onopen();
  assert.equal(reloads, 1);
  assert.equal(sandbox.restoreReloadDraft('c1111111111111111').text, drafts[0].text);
  assert.equal(sandbox.restoreReloadDraft('c2222222222222222').text, drafts[1].text);
  assert.equal(sandbox.restoreReloadDraft('c1111111111111111'), null);
  assert.match(readFileSync(new URL('../../web/app.js', import.meta.url), 'utf8'), /window\.myriagentBeforeReload = live\.saveDrafts/);
});

test('重連時草稿存不進sessionStorage就不重載，也不能在未ready的連線上假稱送出成功', () => {
  const { sandbox, socket, sockets, timers, api, webview } = localBridge(async () => assert.fail('不應上傳'));
  installReloadDrafts(sandbox, [{ conversationId: 'c1111111111111111', text: '仍留在原本輸入框' }], true);
  const messages = [];
  webview.addEventListener('message', (e) => messages.push(e.data));
  let reloads = 0;
  sandbox.location.reload = () => { reloads++; };
  socket.readyState = 1; socket.onopen(); socket.readyState = 3; socket.onclose();
  timers.shift()(); sockets[1].readyState = 1; sockets[1].onopen();
  assert.equal(reloads, 0);
  assert.match(messages[0].text, /無法保存草稿/);
  assert.equal(api.post({ cmd: 'send', conversationId: 'c1111111111111111', text: '保留文字' }), null);
  assert.equal(sockets[1].sent.length, 0);
  assert.match(messages.at(-1).text, /保留未送出的內容/);
  assert.doesNotMatch(messages.at(-1).text, /等重新連線/);
});


test('本機草稿 id 只在本機能力開啟時接受，hub 的格式檢查不放寬', () => {
  const drafts = [{ conversationId: 'c1111111111111111', text: '草稿' }];
  assert.equal(reloadDraftsJson(drafts), null);
  const json = reloadDraftsJson(drafts, true);
  assert.equal(parseReloadDrafts(json).size, 0);
  assert.equal(parseReloadDrafts(json, true).get(drafts[0].conversationId).text, drafts[0].text);
});

test('重連時超出草稿快照上限也不能悄悄截掉後面的輸入框', () => {
  const { sandbox } = localBridge(async () => assert.fail('不應上傳'));
  const drafts = Array.from({ length: 101 }, (_, i) => ({ conversationId: 'c' + i.toString(16).padStart(16, '0'), text: '每份都要保留' }));
  installReloadDrafts(sandbox, drafts);
  assert.equal(sandbox.window.myriagentBeforeReload(), false);
});


test('本機重連遇到核准或問卷未送出輸入時不重載', () => {
  const { sandbox, socket, sockets, timers } = localBridge(async () => assert.fail('不應上傳'));
  installReloadDrafts(sandbox, []);
  sandbox.ws.cardInputs = () => [{ conversationId: 'c1111111111111111', itemId: 'question' }];
  sandbox.location.reload = () => assert.fail('表單未保存不能重載');
  socket.readyState = 1; socket.onopen(); socket.readyState = 3; socket.onclose();
  timers.shift()(); sockets[1].readyState = 1; sockets[1].onopen();
});

test('本機新草稿有文字或附件時不自動重載，空白草稿不阻擋', () => {
  const { sandbox } = localBridge(async () => assert.fail('不應上傳'));
  installReloadDrafts(sandbox, []);
  const composer = { ta: { value: '' }, state: { attachments: [], busy: false }, uploads: [], clipboardPending: 0 };
  sandbox.ws.allConvs = () => [{ header: { isDraft: true }, composer }];
  assert.equal(sandbox.window.myriagentBeforeReload(), true);
  composer.ta.value = '尚未建立正式對話';
  assert.equal(sandbox.window.myriagentBeforeReload(), false);
  composer.ta.value = ''; composer.state.attachments.push({ id: 'attachment' });
  assert.equal(sandbox.window.myriagentBeforeReload(), false);
  composer.state.attachments = []; composer.uploads.push({ state: 'uploading' });
  assert.equal(sandbox.window.myriagentBeforeReload(), false);
});


test('正式對話讀取截圖或附加檔案期間也不能重載', () => {
  const { sandbox } = localBridge(async () => assert.fail('不應上傳'));
  installReloadDrafts(sandbox, []);
  const composer = { ta: { value: '' }, state: { attachments: [], busy: false }, uploads: [], clipboardPending: 1 };
  sandbox.ws.allConvs = () => [{ header: { isDraft: false }, composer }];
  assert.equal(sandbox.window.myriagentBeforeReload(), false);
  composer.clipboardPending = 0; composer.state.busy = true;
  assert.equal(sandbox.window.myriagentBeforeReload(), false);
  composer.state.busy = false;
  assert.equal(sandbox.window.myriagentBeforeReload(), true);
});
