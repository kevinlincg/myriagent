import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
const source = fs.readFileSync(new URL('../../web/workspace.js', import.meta.url), 'utf8');
const start = source.indexOf('const pendingParallelTasks =');
const end = source.indexOf('\n/**', start);
const script = source.slice(start, end).replace(/^export /gm, '');
function harness() {
  const opened = [], map = new Map();
  const ctx = { Date, state: { convMap: map }, paneOf: () => ({ id: 'p-source' }), openConversation: (...args) => opened.push(args) };
  vm.createContext(ctx); vm.runInContext(script + '\nthis.api={openParallelTask,settleParallelTasks};', ctx);
  return { ctx, opened, map, ...ctx.api };
}

test('支線ACK早於清單時等待發布，再開來源旁的新分頁，重複清單不重開', () => {
  const h = harness(), id = 'c1234567890abcdef';
  h.openParallelTask('parent', id);
  assert.equal(h.opened.length, 0);
  h.map.set(id, { id }); h.settleParallelTasks(); h.settleParallelTasks();
  assert.deepEqual(h.opened, [[id, 'p-source']]);
});

test('遠端子ID可開分頁，來源分頁關閉或不合格ID則不搶焦點', () => {
  const h = harness(), id = '1234567890abcdef1234567890abcdef';
  h.map.set(id, { id }); h.openParallelTask('parent', id);
  assert.deepEqual(h.opened, [[id, 'p-source']]);
  h.ctx.paneOf = () => null; h.openParallelTask('closed', id); h.openParallelTask('parent', '../../bad');
  assert.equal(h.opened.length, 1);
});

test('完成通知的開啟按鈕只開子對話，不送引導或主線訊息', () => {
  const text = fs.readFileSync(new URL('../../web/items.js', import.meta.url), 'utf8');
  const a = text.indexOf('function paintParallelTask('), b = text.indexOf('\n/**', a);
  const opened = [], nodes = [];
  const ctx = { h: (tag, props) => ({ ...props, addEventListener: (_, f) => nodes.push(f) }) };
  vm.createContext(ctx); vm.runInContext(text.slice(a, b) + '\nthis.paint=paintParallelTask;', ctx);
  const n = { _md: { append() {} } };
  ctx.paint(n, { parallelTask: { conversationId: 'child' } }, { openConversation: (id) => opened.push(id) });
  nodes[0](); assert.deepEqual(opened, ['child']);
});

test('主機拒絕支線時走專用保留流程，一般訊息拒絕仍維持原行為', () => {
  const app = fs.readFileSync(new URL('../../web/app.js', import.meta.url), 'utf8');
  const clause = app.slice(app.indexOf("    case 'sendRejected':"), app.indexOf("    case 'peerUpload':"));
  const seen = [], normal = [];
  const cv = { composer: { onParallelSettled: (...args) => seen.push(args) }, failSending: (...args) => normal.push(args), restoreText: (text) => normal.push(text) };
  const run = new Function('m', 'id', 'ws', 'flushConv', 'failureOf', 'switch(m.type){' + clause + '}');
  const ws = { getConv: () => cv };
  run({ type: 'sendRejected', text: '不可丟的任務', reason: '帳戶已移除', parallelTask: true }, 'parent', ws, () => {}, (o) => o);
  assert.deepEqual(seen, [['不可丟的任務', 'rejected', '', '帳戶已移除']]);
  assert.deepEqual(normal, []);
  run({ type: 'sendRejected', text: '普通訊息', reason: '其他原因' }, 'parent', ws, () => {}, (o) => o);
  assert.equal(seen.length, 1); assert.equal(normal.length, 2);
});

test('支線失敗紀錄不會被同文的主線訊息、佇列或一般拒絕誤收掉', async () => {
  const { sendKey, matchSent, queuedSent, rejectedSent } = await import('../../web/sendrules.js');
  const branch = { key: sendKey('相同問題'), text: '相同問題', files: 0, afterSeq: 1, sendMode: 'branch' };
  const ordinary = { ...branch, sendMode: null };
  assert.equal(matchSent([branch, ordinary], { kind: 'User', html: '相同問題', seq: 2 }), 1);
  assert.deepEqual(queuedSent([branch, ordinary], [{ id: 'q1', text: '相同問題' }]), [1]);
  assert.equal(rejectedSent([ordinary, branch], '相同問題'), 0);
  assert.equal(matchSent([branch], { kind: 'User', html: '相同問題', seq: 2 }), -1);
});

test('失敗支線重試仍指定branch，即使主線已閒置也不會改成主線訊息', () => {
  const text = fs.readFileSync(new URL('../../web/conversation.js', import.meta.url), 'utf8');
  const a = text.indexOf('\n  renderSendingState('), b = text.indexOf('\n  failEntry(', a);
  const buttons = [], calls = [];
  const h = (tag, props, ...children) => { if (tag === 'button') buttons.push(props); return { tag, props, children }; };
  const cv = new Function('h', 'icon', 'return new(class {' + text.slice(a, b) + '})')(h, () => null);
  cv.composer = { resend: (...args) => calls.push(args) };
  cv.renderSendingState({ state: 'failed', sendMode: 'branch', text: '同一個支線任務', node: { classList: { toggle() {} }, _meta: { append() {} } }, failure: { label: '尚未建立支線' } });
  const retry = buttons.find((p) => p.text === '重開支線');
  assert.ok(retry); retry.onClick();
  assert.deepEqual(calls, [['同一個支線任務', 'branch']]);
});
