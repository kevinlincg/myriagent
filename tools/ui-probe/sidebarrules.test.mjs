import test from 'node:test';
import assert from 'node:assert/strict';
import * as R from '../../web/sidebarrules.js';

test('cleanAccountLabel 移除舊版（本機）後綴，保留一般名稱', () => {
  assert.equal(R.cleanAccountLabel('Claude（本機）'), 'Claude');
  assert.equal(R.cleanAccountLabel('Codex（本機）'), 'Codex');
  assert.equal(R.cleanAccountLabel('Claude 工作帳號'), 'Claude 工作帳號');
  assert.equal(R.cleanAccountLabel('（本機）'), '（本機）');
  assert.equal(R.cleanAccountLabel(''), '');
});

test('clampSplitRatio 限制範圍並處理無效值', () => {
  assert.equal(R.clampSplitRatio(NaN), R.SPLIT_DEFAULT);
  assert.equal(R.clampSplitRatio(0.05), R.SPLIT_MIN);
  assert.equal(R.clampSplitRatio(0.99), R.SPLIT_MAX);
  assert.equal(R.clampSplitRatio(0.625), 0.625);
});

test('selfDeviceInfo 在桌面版回傳真實電腦名，Hub 版回 null', () => {
  const remote = {
    deviceId: 'd_mac',
    devices: [
      { id: 'd_mac', name: 'KevindeMacBook-Pro', self: true, online: true },
      { id: 'd_imac', name: 'KevindeiMac', online: true },
    ],
  };
  assert.deepEqual(R.selfDeviceInfo(remote, false), { id: 'd_mac', name: 'KevindeMacBook-Pro' });
  assert.equal(R.selfDeviceInfo(remote, true), null);
});

test('buildFleetDecks 單機未配對時不啟用多機分組', () => {
  const res = R.buildFleetDecks({
    accounts: [{ id: 'local-claude', provider: 'Claude', label: 'Claude', status: 'ready' }],
    remote: null,
    isHub: false,
  });
  assert.equal(res.hasMultiDevice, false);
  assert.equal(res.decks.length, 0);
  assert.equal(res.ungrouped.length, 1);
});

test('buildFleetDecks 多機時桌面版把此機排第一，共享帳戶帶出其他機器名稱且不重複遺漏', () => {
  const remote = {
    deviceId: 'd_mbp',
    devices: [
      { id: 'd_win', name: 'G8KEVIN', online: false },
      { id: 'd_imac', name: 'KevindeiMac', online: true },
      { id: 'd_mbp', name: 'KevindeMacBook-Pro', self: true, online: true },
      { id: 'd_old', name: 'OLD-PC', online: false, revoked: true },
    ],
  };
  const accounts = [
    {
      id: 'local-claude',
      provider: 'Claude',
      label: 'Claude（本機）',
      status: 'ready',
      sessions: { running: 2, waiting: 1 },
      devices: [
        { deviceId: 'd_mbp', status: 'ready', self: true },
        { deviceId: 'd_imac', status: 'ready', sessions: { running: 1 } },
        { deviceId: 'd_win', status: 'absent' },
      ],
    },
    {
      id: 'la_win_codex',
      provider: 'Codex',
      label: 'Codex',
      remoteOnly: true,
      status: 'ready',
      devices: [
        { deviceId: 'd_mbp', status: 'absent' },
        { deviceId: 'd_win', status: 'ready' },
      ],
    },
  ];
  const res = R.buildFleetDecks({ accounts, remote, isHub: false });
  assert.equal(res.hasMultiDevice, true);
  assert.deepEqual(res.decks.map((d) => d.id), ['d_mbp', 'd_imac', 'd_win']);
  assert.equal(res.decks[0].self, true);
  assert.equal(res.decks[0].running, 2);
  assert.equal(res.decks[0].waiting, 1);
  assert.equal(res.decks[0].items.length, 1);
  assert.deepEqual(res.decks[0].items[0].syncedOthers.map((x) => x.name), ['KevindeiMac']);

  assert.equal(res.decks[1].items.length, 1);
  assert.equal(res.decks[1].running, 1);
  assert.deepEqual(res.decks[1].items[0].syncedOthers.map((x) => x.name), ['KevindeMacBook-Pro']);

  assert.equal(res.decks[2].items.length, 1);
  assert.equal(res.decks[2].items[0].account.id, 'la_win_codex');
  assert.equal(res.ungrouped.length, 0);
});

test('defaultDeckOpen 桌面預設只展開此機、Hub 預設全展開', () => {
  assert.equal(R.defaultDeckOpen(true, false), true);
  assert.equal(R.defaultDeckOpen(false, false), false);
  assert.equal(R.defaultDeckOpen(false, true), true);
});
