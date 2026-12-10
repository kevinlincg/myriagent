import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { autoAccountSupported, autoAccountProviders, autoAccountNewTitle } from '../../web/autoaccountrules.js';

const source = readFileSync(new URL('../../web/workspace.js', import.meta.url), 'utf8');
const start = source.indexOf('export function newConversation(');
const end = source.indexOf('\n/**\n * 儀表板健康度', start);
const functions = source.slice(start, end).replace(/^export /gm, '');
function harness() {
  const sent = [], manual = [], menus = [], notices = [], targetCalls = [];
  const pane = { id: 'p1', active: 'c1', newBtn: {} };
  const convs = new Map([['c1', { header: { provider: 'Claude', accountId: 'claude-old' } }]]);
  const sandbox = { window: { chrome: { webview: { localFileUploads: true } } }, isHub: false,
    isCollaborator: () => false, autoAccountSupported, autoAccountProviders, autoAccountNewTitle, convs,
    state: { view: 'chat', accounts: [{ id: 'claude-a', provider: 'Claude', status: 'ready' }, { id: 'claude-b', provider: 'Claude', status: 'ready' }, { id: 'codex-a', provider: 'Codex', status: 'ready' }], providers: [{ key: 'Claude', name: 'Claude Code' }, { key: 'Codex', name: 'Codex' }] },
    paneById: (id) => id === 'p1' ? pane : null, focusedPane: () => pane, activeConversationId: () => pane.active,
    addPane: () => assert.fail('已有窗格，不應重建'), root: {}, post: (m) => sent.push(m), emit() {},
    openNew: (...args) => manual.push(args), openMenu: (anchor, items, opts) => menus.push({ anchor, items, opts }),
    toast: (...args) => notices.push(args), live: { chooseTarget: async (...args) => { targetCalls.push(args); return { accountId: 'remote-account', deviceId: 'remote-device' }; } },
  };
  vm.createContext(sandbox);
  vm.runInContext(functions + '\nthis.api = {newConversation, newAutoConversation, chooseAutoConversation, openInitialConversation};', sandbox);
  return { sandbox, pane, convs, sent, manual, menus, notices, targetCalls };
}
const json = (v) => JSON.parse(JSON.stringify(v));

test('一般新對話沿用代理種類，自動挑帳戶且不帶原帳戶id', () => {
  const { sandbox, sent, manual } = harness();
  sandbox.api.newAutoConversation();
  assert.deepEqual(json(sent), [{ cmd: 'newConversation', autoAccount: true, provider: 'Claude', paneId: 'p1' }]);
  assert.equal(manual.length, 0);
});

test('自動入口只選代理種類，不要求選帳戶，取消不會建立對話', () => {
  const { sandbox, menus, sent } = harness();
  sandbox.api.chooseAutoConversation({}, 'p1');
  assert.equal(sent.length, 0);
  assert.deepEqual(menus[0].items.map((i) => i.label), ['Claude Code：自動挑帳戶', 'Codex：自動挑帳戶']);
  assert.equal(menus[0].opts.keyboard, true);
  assert.match(menus[0].items[0].desc, /預設模型/);
  menus[0].items[1].onSelect();
  assert.deepEqual(json(sent), [{ cmd: 'newConversation', autoAccount: true, provider: 'Codex', paneId: 'p1' }]);
});

test('明確用指定帳戶開新對話仍走原路，不被自動挑選覆蓋', () => {
  const { sandbox, manual, sent } = harness();
  sandbox.api.newConversation('claude-chosen', 'p1');
  assert.deepEqual(json(manual), [['claude-chosen', 'p1', null]]);
  assert.equal(sent.length, 0);
});

test('舊遠端主機維持原選目標流程，不傳新autoAccount欄位', async () => {
  const { sandbox, manual, sent, targetCalls } = harness();
  sandbox.isHub = true;
  sandbox.api.newAutoConversation();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(sent.length, 0);
  assert.equal(targetCalls.length, 1);
  assert.deepEqual(json(manual), [['remote-account', null, 'remote-device']]);
});

test('桌面其他電腦的副本不被改成在本機自動開對話', () => {
  const { sandbox, convs, manual, sent } = harness();
  convs.get('c1').header.deviceId = 'remote-device';
  sandbox.api.newAutoConversation();
  assert.deepEqual(json(manual), [['claude-old', null, null]]);
  assert.equal(sent.length, 0);
});

test('空窗格先選代理，沒有可用種類時明確提示，不偷偷換代理或挑帳號', () => {
  const { sandbox, pane, menus, notices, sent } = harness();
  pane.active = null;
  sandbox.api.newAutoConversation();
  assert.equal(menus.length, 1);
  assert.equal(sent.length, 0);
  sandbox.state.accounts = [{ provider: 'Claude', status: 'notLoggedIn' }, { provider: 'Codex', status: 'ready', remoteOnly: true }];
  sandbox.api.chooseAutoConversation();
  assert.equal(menus.length, 1);
  assert.match(notices[0][0], /沒有已登入的本機帳戶/);
  assert.equal(sent.length, 0);
});

test('沒有作用中對話時每次先選代理種類，不偷偷沿用先前選項', () => {
  const { sandbox, pane, menus, sent } = harness();
  sandbox.api.newAutoConversation('Codex');
  assert.equal(sent.length, 1);
  pane.active = null;
  sandbox.api.newAutoConversation();
  assert.equal(sent.length, 1);
  assert.equal(menus.length, 1);
  assert.match(autoAccountNewTitle(true, null), /選代理種類/);
  assert.match(autoAccountNewTitle(true, { provider: 'Claude' }), /沿用目前代理種類/);
  assert.doesNotMatch(autoAccountNewTitle(true, { provider: 'Claude', deviceId: 'remote' }), /自動/);
  assert.doesNotMatch(autoAccountNewTitle(false, { provider: 'Claude' }), /自動/);
});

test('只列本機已登入帳戶的代理，每種只出現一次，不認得的代理不自動挑', () => {
  const choices = autoAccountProviders([{ provider: 'Claude', status: 'ready' }, { provider: 'Claude', status: 'ready' }, { provider: 'Codex', status: 'notInstalled' }, { provider: 'Grok', status: 'ready', remoteOnly: true }, { provider: 'Unknown', status: 'ready' }], [{ key: 'Claude', name: 'Claude Code' }, { key: 'Claude', name: '重複' }]);
  assert.deepEqual(choices, [{ key: 'Claude', name: 'Claude Code' }]);
  assert.equal(autoAccountSupported(false, true), true);
  assert.equal(autoAccountSupported(true, true), false);
  assert.equal(autoAccountSupported(false, false), false);
});

test('協作人不能透過新入口建立對話', () => {
  const { sandbox, sent, menus, manual } = harness();
  sandbox.isCollaborator = () => true;
  sandbox.api.newAutoConversation(); sandbox.api.chooseAutoConversation();
  assert.equal(sent.length + menus.length + manual.length, 0);
});

test('本機初始化空窗格不偷建固定帳戶草稿、不彈選單，舊遠端初始化維持原路', async () => {
  const { sandbox, sent, menus, manual } = harness();
  sandbox.api.openInitialConversation('p1');
  assert.equal(sent.length + menus.length + manual.length, 0);
  sandbox.isHub = true;
  sandbox.api.openInitialConversation('p1');
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(json(manual), [['remote-account', 'p1', 'remote-device']]);
  assert.match(source, /!seen\.size && opts\.autoNew !== false\) openInitialConversation/);
  assert.match(source, /!panes\.some\(\(p\) => p\.tabs\.length\)\) openInitialConversation/);
});

test('Ctrl+N與窗格入口走自動選帳戶，帳戶卡加號仍為明確手選', () => {
  const app = readFileSync(new URL('../../web/app.js', import.meta.url), 'utf8');
  const sidebar = readFileSync(new URL('../../web/sidebar.js', import.meta.url), 'utf8');
  assert.match(app, /ws\.newAutoConversation\(\)/);
  assert.match(source, /p\.newBtn = iconButton\([^\n]+newAutoConversation\(null, p\.id\)/);
  assert.match(sidebar, /const accountIdOf = \(\) => card\.dataset\.accountId \|\| card\.dataset\.key/);
  assert.match(sidebar, /ws\.newConversation\(accountIdOf\(\), undefined, undefined, isHub \? devId : null\)/);
  assert.match(sidebar, /text: '自動開新對話'/);
});
