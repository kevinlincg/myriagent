import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { matchSent, sendKey } from '../../web/sendrules.js';
const source = readFileSync(new URL('../../web/composer.js', import.meta.url), 'utf8');
function methods(from, to, deps) {
  const text = source.slice(source.indexOf('\n  ' + from + '('), source.indexOf('\n  ' + to + '(')).trim();
  return new Function(...Object.keys(deps), 'return new (class {' + text + '})')(...Object.values(deps));
}
function harness() {
  const dialogs = [], sent = [], notices = [], timers = [];
  function h(tag, props, ...children) {
    return Object.assign({ tag, children: children.filter(Boolean), events: {}, style: {}, addEventListener(event, fn) { this.events[event] = fn; }, focus() {}, click() { if (!this.disabled) this.events.click?.(); } }, props);
  }
  const deps = { h, state: { parallelTasks: true }, setText: (el, text) => { el.text = text; }, toast: (...v) => notices.push(v),
    nextRequestId: () => 'qe-1', post: (m) => { sent.push(m); }, setTimeout: (fn) => { timers.push(fn); return timers.length; }, clearTimeout() {},
    openDialog(opts) { const d = { opts, closed: false, close() { d.closed = true; opts.onClose?.(); } }; dialogs.push(d); return d; } };
  const composer = methods('editQueued', 'renderTodo', deps);
  Object.assign(composer, { conv: { id: 'c1' }, state: { queue: [{ id: 'q1', text: '原訊息（附件註記）', editText: '原訊息', attachmentCount: 1 }], attachments: [] }, ta: { value: '現有草稿' }, attachedUploads: () => [], steers: () => true, sendGate: () => false });
  return { composer, dialogs, sent, notices, timers };
}

test('執行中的選擇先不送出，取消保留文字與附件，排隊和引導各傳正確模式', () => {
  const { composer, dialogs } = harness();
  const chosen = [];
  composer.chooseSendMode((mode) => chosen.push(mode));
  composer.chooseSendMode(() => assert.fail('不能重複開選擇框'));
  assert.equal(dialogs.length, 1);
  assert.deepEqual(chosen, []);
  dialogs[0].opts.footer[0].click();
  assert.equal(composer.ta.value, '現有草稿');
  assert.deepEqual(composer.state.attachments, []);
  composer.chooseSendMode((mode) => chosen.push(mode));
  dialogs[1].opts.footer[1].click();
  dialogs[1].opts.footer[1].click(); // 離場動畫期間連按也只送一次。
  composer.chooseSendMode((mode) => chosen.push(mode));
  dialogs[2].opts.footer[2].click();
  assert.deepEqual(chosen, ['queue', 'steer']);
});

test('有附件或代理不支援引導時，仍可排隊而引導按鈕停用', () => {
  const { composer, dialogs } = harness();
  composer.state.attachments.push({ id: 'a1' });
  composer.chooseSendMode(() => assert.fail('不能選引導'));
  assert.equal(dialogs[0].opts.footer[2].disabled, true);
  dialogs[0].opts.footer[2].click();
  dialogs[0].close();
  assert.equal(composer.state.attachments.length, 1);
  composer.state.attachments = []; composer.steers = () => false;
  composer.chooseSendMode(() => {});
  assert.equal(dialogs[1].opts.footer[2].disabled, true);
  assert.equal(dialogs[1].opts.footer[1].disabled, undefined);
});

test('交給新代理是獨立第三種選項，取消與不支援時不送任務', () => {
  const { composer, dialogs } = harness();
  const modes = [];
  composer.header = { parallelTasks: true };
  composer.steers = () => false;
  composer.chooseSendMode((mode) => modes.push(mode));
  assert.equal(dialogs[0].opts.footer[2].disabled, true);
  assert.equal(dialogs[0].opts.footer[3].disabled, false);
  dialogs[0].opts.footer[3].click();
  assert.deepEqual(modes, ['branch']);
  composer.header = {};
  composer.chooseSendMode(() => assert.fail('舊主機不能開支線'));
  assert.equal(dialogs[1].opts.footer[3].disabled, true);
  dialogs[1].close();
  composer.header = { parallelTasks: true }; composer.state.attachments.push({ id: 'keep' });
  composer.chooseSendMode(() => assert.fail('附件不能被默默取走'));
  assert.equal(dialogs[2].opts.footer[3].disabled, true);
  dialogs[2].close();
  assert.equal(composer.ta.value, '現有草稿');
  assert.equal(composer.state.attachments.length, 1);
});

test('支線派送使用獨立指令，不發send或steer，不在原對話偽造使用者泡泡', () => {
  const sent = [], bubbles = [];
  const state = { parallelTasks: true };
  const { dispatch } = methods('dispatch', 'resend', { toast() {}, state, isHub: true, showsSending: (o) => o.steers, post: (m) => { sent.push(m); }, peerId: () => 'unused' });
  const cp = { dispatch, state: { busy: false, attachments: [] }, clipboardPending: 0, header: { parallelTasks: true }, runningNow: () => true, steers: () => true, isReplica: () => true,
    conv: { id: 'parent', clearFailed() {}, addSending: (...v) => bubbles.push(v), ctx: {} }, showSettle() {} };
  assert.equal(cp.dispatch('獨立回答問題', [], 'branch'), true);
  assert.deepEqual(sent, [{ cmd: 'parallelTask', conversationId: 'parent', text: '獨立回答問題' }]);
  assert.equal(bubbles.length, 0);
  state.parallelTasks = false;
  assert.equal(cp.dispatch('伺服器不支援', [], 'branch'), false);
  state.parallelTasks = true;
  cp.header = {};
  assert.equal(cp.dispatch('主機變舊', [], 'branch'), false);
  cp.header = { parallelTasks: true }; cp.state.attachments.push({ id: 'a' });
  assert.equal(cp.dispatch('保留附件', [], 'branch'), false);
  assert.equal(sent.length, 1);
});

test('支線被遠端政策拒絕時保留任務全文；結果不明時不自動重送', () => {
  const kept = [], failed = [], restored = [], messages = [];
  const { onParallelSettled } = methods('onParallelSettled', 'resend', { failureOf: (o) => o });
  const cp = { onParallelSettled, conv: { addSending: (text) => kept.push(text), failSending: (text, reason) => failed.push({ text, reason }) },
    restoreText: (text) => restored.push(text), showSettle: (text) => messages.push(text) };
  cp.onParallelSettled('不可遺失的支線任務', 'rejected', 'policy');
  assert.deepEqual(kept, ['不可遺失的支線任務']);
  assert.deepEqual(restored, ['不可遺失的支線任務']);
  cp.onParallelSettled('可能已建立的支線', 'unknown', '');
  assert.equal(kept.length, 2); assert.equal(failed.length, 2); assert.equal(restored.length, 1);
  assert.match(messages[0], /先查看原對話/);
  cp.onParallelSettled('已成功', 'done', '');
  assert.equal(kept.length, 2);
});

test('編輯排隊訊息用原id傳文字，不動現有草稿，成功確認後才關閉', () => {
  const { composer, dialogs, sent } = harness();
  composer.editQueued('q1');
  const e = composer.queueEditor;
  assert.equal(e.input.value, '原訊息');
  e.input.value = '修改後';
  e.save.click();
  assert.deepEqual(sent, [{ cmd: 'editQueued', conversationId: 'c1', id: 'q1', text: '修改後', requestId: 'qe-1' }]);
  assert.equal(dialogs[0].closed, false);
  assert.equal(e.input.readOnly, true);
  assert.equal(e.cancel.disabled, true);
  assert.equal(composer.ta.value, '現有草稿');
  composer.onEditQueuedResult({ id: 'q1', requestId: 'wrong', ok: true });
  assert.equal(dialogs[0].closed, false);
  composer.onEditQueuedResult({ id: 'q1', requestId: 'qe-1', ok: true });
  assert.equal(dialogs[0].closed, true);
});

test('編輯期間訊息出列，或後端拒絕儲存，都保留修改文字供複製', () => {
  const { composer, dialogs, sent } = harness();
  composer.editQueued('q1');
  const e = composer.queueEditor; e.input.value = '不能丟掉的修改';
  e.save.click();
  composer.onEditQueuedResult({ id: 'q1', requestId: 'qe-1', ok: false, error: '已開始執行' });
  assert.equal(dialogs[0].closed, false);
  assert.equal(e.input.value, '不能丟掉的修改');
  assert.match(e.status.text, /已開始執行/);
  assert.equal(e.input.readOnly, false);
  assert.equal(e.cancel.disabled, false);
  composer.state.queue = []; e.save.click();
  assert.equal(sent.length, 1);
  assert.equal(dialogs[0].closed, false);
  assert.equal(e.input.value, '不能丟掉的修改');
});

test('一般送出在執行中先等待選擇，選排隊後才dispatch並清空文字', () => {
  const choices = [], calls = [];
  const send = methods('send', 'continueText', { toast() {}, rememberInput() {}, noteSent() {}, idleNav: () => ({}) }).send;
  const cp = { send, clipboardPending: 0, voice: { endDictation() {} }, ta: { value: '第二則' }, state: { attachments: [] }, attachedUploads: () => [], sendGate: () => false, queuePaused: () => false, runningNow: () => true, explicitSendModes: () => true,
    chooseSendMode: (fn) => choices.push(fn), holdForCacheWarning: () => false, dispatch: (...v) => { calls.push(v); return true; },
    conv: { id: 'c1', stickToBottom() {} }, sendFx() {}, autosize() {}, updateSend() {}, draftSync: { flush() {} }, closeSuggest() {} };
  cp.send();
  assert.equal(cp.ta.value, '第二則'); assert.equal(calls.length, 0);
  choices[0]('queue');
  assert.deepEqual(calls[0], ['第二則', [], 'queue']); assert.equal(cp.ta.value, '');
});


test('附件only的原文維持空字串，舊版只有展示文字時不開編輯', () => {
  const { composer, dialogs, notices } = harness();
  composer.state.queue = [{ id: 'q1', text: '（圖片：a.png）', editText: '', attachmentCount: 1 }];
  composer.editQueued('q1');
  assert.equal(composer.queueEditor.input.value, '');
  dialogs[0].close();
  composer.state.queue = [{ id: 'q1', text: '含附件註記的展示文字' }];
  composer.editQueued('q1');
  assert.equal(dialogs.length, 1);
  assert.match(notices[0][0], /請先更新/);
});


test('儲存等待超時會解鎖，仍保留編輯文字可以重試或取消', () => {
  const { composer, timers, dialogs } = harness();
  composer.editQueued('q1');
  const e = composer.queueEditor; e.input.value = '尚未確認的修改'; e.save.click();
  assert.equal(e.save.disabled, true); assert.equal(e.input.readOnly, true);
  timers[0]();
  assert.equal(e.save.disabled, false); assert.equal(e.input.readOnly, false); assert.equal(e.cancel.disabled, false);
  assert.equal(e.input.value, '尚未確認的修改'); assert.equal(dialogs[0].closed, false);
  assert.match(e.status.text, /尚未確認/);
});

test('dispatch依選擇帶sendMode，排隊不顯示已插入的送出中泡泡', () => {
  const sent = [], sending = [];
  const { dispatch } = methods('dispatch', 'resend', { toast() {}, isHub: false, showsSending: (o) => o.steers, post: (m) => { sent.push(m); }, peerId: () => 'cmd1' });
  const cp = { dispatch, state: { busy: false, attachments: [] }, clipboardPending: 0, header: {}, runningNow: () => true, steers: () => true, isReplica: () => false,
    conv: { id: 'c1', clearFailed() {}, addSending: (...v) => sending.push(v), ctx: {} }, showSettle() {} };
  assert.equal(cp.dispatch('排隊文字', [], 'queue'), true);
  assert.equal(sent[0].sendMode, 'queue'); assert.equal(sending.length, 0);
  cp.dispatch('引導文字', [], 'steer');
  assert.equal(sent[1].sendMode, 'steer'); assert.equal(sending.length, 1);
});

test('繼續與重新送出同樣先選模式，取消不修改現有草稿', () => {
  const chosen = [], calls = [];
  const { sendContinue } = methods('sendContinue', 'sendFx', { toast() {}, replayClass() {} });
  const { resend } = methods('resend', 'putBack', { toast() {}, noteSent() {} });
  const cp = { sendContinue, resend, sendGate: () => false, holdForCacheWarning: () => false, runningNow: () => true, explicitSendModes: () => true,
    chooseSendMode: (fn) => chosen.push(fn), attachedUploads: () => [], continueText: () => '繼續文字', contBtn: {},
    dispatch: (...v) => { calls.push(v); return true; }, conv: { id: 'c1', stickToBottom() {} }, ta: { value: '正在寫的草稿' }, autosize() {}, updateSend() {} };
  cp.sendContinue(); cp.resend('失敗的訊息');
  assert.equal(calls.length, 0); assert.equal(cp.ta.value, '正在寫的草稿');
  chosen[0]('queue'); chosen[1]('steer');
  assert.deepEqual(calls, [['繼續文字', [], 'queue'], ['失敗的訊息', [], 'steer']]);
  assert.equal(cp.ta.value, '正在寫的草稿');
});

test('新模式限同bundle本機橋接，舊遠端不送未知欄位', () => {
  const window = { chrome: { webview: { localFileUploads: true } } };
  const { explicitSendModes } = methods('explicitSendModes', 'chooseSendMode', { window, isHub: false });
  assert.equal(explicitSendModes.call({ isReplica: () => false }), true);
  assert.equal(explicitSendModes.call({ isReplica: () => true }), false);
  window.chrome.webview.localFileUploads = false;
  assert.equal(explicitSendModes.call({ isReplica: () => false }), false);
});

test('送出方式依對話主機能力開放，網頁與遠端副本不受本機上傳旗標限制', () => {
  for (const isHub of [false, true]) {
    for (const replica of [false, true]) {
      const { explicitSendModes } = methods('explicitSendModes', 'chooseSendMode', { window: {}, isHub });
      const cp = { header: { explicitSendModes: true }, isReplica: () => replica };
      assert.equal(explicitSendModes.call(cp), true);
      cp.header = {};
      assert.equal(explicitSendModes.call(cp), false);
      cp.header = { explicitSendModes: false };
      assert.equal(explicitSendModes.call(cp), false);
      cp.header = { fullContextHandoff: true };
      assert.equal(explicitSendModes.call(cp), true);
      cp.header = { fullContextHandoff: true, explicitSendModes: false };
      assert.equal(explicitSendModes.call(cp), false);
    }
  }
});

test('網頁連線依主機能力顯示選擇，選引導才送出且不改為排隊', () => {
  const { composer, dialogs } = harness();
  const { explicitSendModes } = methods('explicitSendModes', 'chooseSendMode', { window: {}, isHub: true });
  const { send } = methods('send', 'continueText', { toast() {}, rememberInput() {}, noteSent() {}, idleNav: () => ({}) });
  const calls = [];
  Object.assign(composer, { send, explicitSendModes, header: { explicitSendModes: true }, isReplica: () => true,
    clipboardPending: 0, voice: { endDictation() {} }, queuePaused: () => false, runningNow: () => true,
    holdForCacheWarning: () => false, dispatch: (...args) => { calls.push(args); return true; },
    conv: { id: 'c1', stickToBottom() {} }, sendFx() {}, autosize() {}, updateSend() {}, draftSync: { flush() {} }, closeSuggest() {} });
  composer.send();
  assert.equal(calls.length, 0);
  assert.equal(dialogs.length, 1);
  dialogs[0].opts.footer[2].click();
  assert.deepEqual(calls, [['現有草稿', [], 'steer']]);
});

test('已部署的完整交接主機未提供新能力欄位時，網頁也能選引導且未知舊主機仍維持相容模式', () => {
  const { explicitSendModes } = methods('explicitSendModes', 'chooseSendMode', { window: {}, isHub: true });
  const cp = { header: { fullContextHandoff: true, steer: true }, isReplica: () => true };
  assert.equal(explicitSendModes.call(cp), true);
  cp.header = { steer: true };
  assert.equal(explicitSendModes.call(cp), false);
});


test('舊輪次已接受的ACK只清除送出中，不恢復文字或重送至新輪次', () => {
  const app = readFileSync(new URL('../../web/app.js', import.meta.url), 'utf8');
  const clause = app.slice(app.indexOf("    case 'sendAccepted':"), app.indexOf("    case 'sendRejected':"));
  assert.match(clause, /case 'sendAccepted':/);
  const route = new Function('m', 'ws', 'flushConv', 'const id = m.conversationId; switch (m.type) {' + clause + '}');
  const conversation = readFileSync(new URL('../../web/conversation.js', import.meta.url), 'utf8');
  const funcs = conversation.slice(conversation.indexOf('\n  removeSending('), conversation.indexOf('\n  settleQueued('));
  const cleared = [], removed = [], changes = [], flushed = [];
  const cv = new Function('matchSent', 'clearTimeout', 'return new (class {' + funcs + '})')(matchSent, (timer) => cleared.push(timer));
  cv.sending = [{ key: sendKey('已接受 <方向>\n下一步'), text: '已接受 <方向>\n下一步', afterSeq: 80, state: 'pending', timer: 9, node: { remove: () => removed.push(true) } }];
  cv.afterChange = (...v) => changes.push(v);
  cv.restoreText = cv.failSending = () => assert.fail('已接受不得當成失敗或恢復草稿');
  const ws = { getConv: (id) => id === 'c1' ? cv : null };
  const ack = { type: 'sendAccepted', conversationId: 'c1', text: '已接受 <方向>\n下一步', html: '已接受 &lt;方向&gt;<br>下一步', reason: '已接受，但對話已切換' };
  route(ack, ws, (id) => flushed.push(id));
  assert.equal(cv.sending.length, 0);
  assert.deepEqual(cleared, [9]); assert.equal(removed.length, 1); assert.deepEqual(changes, [[false]]);
  assert.deepEqual(flushed, ['c1']);
  route(ack, ws, () => {}); // 重複 ACK 不會重複操作。
  route({ ...ack, conversationId: 'gone' }, ws, () => {});
  assert.equal(removed.length, 1);
});
