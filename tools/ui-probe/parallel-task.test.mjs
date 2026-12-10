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
