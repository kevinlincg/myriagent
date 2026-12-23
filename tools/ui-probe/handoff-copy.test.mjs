import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import * as A from '../../web/accountrules.js';

const source = (name) => readFileSync(new URL('../../web/' + name, import.meta.url), 'utf8');

test('完整交接說明只承諾已保存內容按需要讀取，同代理僅嘗試原生續接', () => {
  const same = A.handoffContextDescription(true);
  const cross = A.handoffContextDescription(false);
  assert.match(same, /先嘗試續接原 session/);
  assert.match(same, /不適合原生續接時/);
  assert.match(same, /無法確認交接資料完整時，會停止送出/);
  assert.match(cross, /不同代理會以新的 session/);
  for (const text of [same, cross]) {
    assert.match(text, /已保存的對話、工具結果、待辦與附件參照/);
    assert.match(text, /按需要讀取/);
    assert.match(text, /不代表全部內容已同時載入/);
    assert.doesNotMatch(text, /已成功續接|隱藏狀態已移轉|看不到先前的工具結果/);
  }
});

test('新版執行中選單與待換提示說等這一輪完成，舊宿主保留舊文案', () => {
  const accounts = ['Claude', 'Codex', 'Antigravity', 'Grok'].map((provider, i) => ({ id: 'a' + i, provider, status: 'ready' }));
  const full = A.runningAccountMenu('Claude', accounts, null, null, 'a0', true);
  assert.equal(full.sections[0].header, 'Claude（立即換或等這一輪完成後換）');
  assert.ok(full.sections.slice(1).every((s) => s.header.endsWith('（以完整交接紀錄接手）')));
  assert.match(A.runningAccountMenu('Claude', accounts).sections[0].header, /目前步驟/);
  const hd = { accountId: 'a0', running: true, pendingAccount: { accountId: 'a1', label: '<帳戶>', when: 'turnEnd' } };
  assert.equal(A.pendingSwitchView({ ...hd, fullContextHandoff: true }).hint, '這一輪完成後改用「<帳戶>」');
  assert.equal(A.pendingSwitchView(hd).hint, '目前步驟完成後改用「<帳戶>」');
  assert.equal(A.accountChipHint('Codex', true, false, null, true), '執行中也可以換帳戶（立即或等這一輪完成後換）');
});

test('新版執行中與背景確認不把程序當成交接內容，舊確認維持節錄', () => {
  const running = A.runningSwitchConfirm('副帳戶', 'Claude', 'Codex', true);
  assert.equal(running.choices[1].value, 'turnEnd');
  assert.equal(running.choices[1].label, '這一輪完成後換');
  assert.match(running.detail, /工具結果/);
  assert.match(running.detail, /背景程序不會移轉/);
  assert.doesNotMatch(running.message + running.detail, /前文節錄|目前步驟完成後/);
  const bg = A.backgroundSwitchConfirm('副帳戶', 'Claude', 'Claude', { count: 1, tasks: [{ title: 'npm test' }] }, true);
  assert.match(bg.message, /背景工作會跟著停止/);
  assert.match(bg.detail, /不會移轉到新帳戶/);
  assert.match(bg.detail, /先嘗試續接原 session/);
  assert.match(A.runningSwitchConfirm('副帳戶', 'Claude', 'Codex').message, /先前對話的節錄/);
  assert.match(A.backgroundSwitchConfirm('副帳戶', 'Claude', 'Claude', null).detail, /先前對話的節錄/);
});

function settingsDescription(first, last, fullContext) {
  const text = source('settings.js');
  const start = text.indexOf(first);
  const end = text.indexOf(last, start);
  assert.ok(start >= 0 && end > start);
  // 最後一列另外帶著外層 put(...) 的結尾，只去掉外層，不剝除 row(...)。
  const rowExpr = text.slice(start, end).replace(/    modelLimitSw && row\([^\n]+\n/, '').trim().replace(/,\s*$/, '').replace(/\);\s*$/, '');
  return vm.runInNewContext('(' + rowExpr + ')', {
    state: { fullContextHandoff: fullContext }, switchSw: true, crossSw: true, modelLimitSw: false,
    handoffContextDescription: A.handoffContextDescription,
    row: (_label, desc) => desc,
  });
}

test('設定頁以init能力區分完整交接與舊版節錄，缺少能力不沿用前次宣告', () => {
  const full = settingsDescription("switchSw && row('自動換帳戶繼續'", "resumeSw && row(", true);
  const old = settingsDescription("switchSw && row('自動換帳戶繼續'", "resumeSw && row(", false);
  assert.match(full, /已保存的對話、工具結果、待辦與附件參照/);
  assert.doesNotMatch(full, /看不到先前的工具結果/);
  assert.match(old, /看不到先前的工具結果/);
  const cross = settingsDescription("crossSw && row('同種代理都沒額度時跨代理備援'", "\n  put('remote'", true);
  const crossOld = settingsDescription("crossSw && row('同種代理都沒額度時跨代理備援'", "\n  put('remote'", false);
  assert.match(cross, /不同代理會以新的 session/);
  assert.match(cross, /按需要讀取/);
  assert.match(crossOld, /開新對話並帶著前文節錄接手/);
  const initAssignment = source('app.js').match(/state\.fullContextHandoff\s*=\s*[^;]+;/)?.[0];
  assert.ok(initAssignment);
  const state = { fullContextHandoff: true };
  vm.runInNewContext(initAssignment, { state, m: {} });
  assert.equal(state.fullContextHandoff, false);
  vm.runInNewContext(initAssignment, { state, m: { fullContextHandoff: true } });
  assert.equal(state.fullContextHandoff, true);
});

async function switchConfirmation(header, targetProvider) {
  const text = source('conversation.js');
  const start = text.indexOf('  async switchAccount(a) {');
  const end = text.indexOf('\n  /**', start);
  assert.ok(start >= 0 && end > start);
  let shown = null;
  const context = {
    ownerRunning: (hd) => !!hd.running,
    runningSwitchConfirm: A.runningSwitchConfirm,
    backgroundSwitchConfirm: A.backgroundSwitchConfirm,
    crossProviderSwitchMessage: A.crossProviderSwitchMessage,
    ownBackground: A.ownBackground,
    switchStopsBackground: (hd) => !!hd.switchStopsBackground,
    choiceDialog: async (opts) => { shown = opts; return null; },
    confirmDialog: async (opts) => { shown = opts; return { ok: false }; },
  };
  vm.createContext(context);
  vm.runInContext('class TestConversation {' + text.slice(start, end) + '} this.switchAccount = TestConversation.prototype.switchAccount;', context);
  await context.switchAccount.call({ header, id: 'c', liveInfo: () => ({ origin: 'local' }) }, { id: 'a2', provider: targetProvider, label: '副帳戶' });
  return shown;
}

test('實際換帳戶流程用該對話header能力決定三種確認，而非用本機全域能力冒充遠端', async () => {
  for (const fullContextHandoff of [undefined, false, true]) {
    for (const kind of ['running', 'background', 'cross']) {
      const hd = { accountId: 'a1', provider: 'Claude', fullContextHandoff, running: kind === 'running', isDraft: false,
        switchStopsBackground: kind === 'background', background: { count: 1, tasks: [{ title: 'npm test' }] } };
      const dialog = await switchConfirmation(hd, kind === 'background' ? 'Claude' : 'Codex');
      const copy = dialog.message + (dialog.detail || '');
      if (fullContextHandoff) {
        assert.match(copy, /完整交接紀錄/);
        assert.match(copy, /按需要讀取/);
        assert.doesNotMatch(copy, /前文節錄|先前對話的節錄/);
      } else assert.match(copy, /節錄/);
    }
  }
});
