// 電腦選單的同步對話框排版（2026-12-07；Web/layoutsyncrules.js）的純規則
import { test } from 'node:test';
import assert from 'node:assert/strict';
import * as R from '../../web/layoutsyncrules.js';

const W = (...panes) => ({ panes: panes.map((tabs, i) => ({ id: 'p' + (i + 1), tabs, active: tabs[0] || null })) });

test('layoutCommand：一定帶 deviceId', () => {
  assert.deepEqual(R.layoutCommand({ dev: 'd_LAB', requestId: 'lay1' }), { cmd: 'deviceLayout', deviceId: 'd_LAB', requestId: 'lay1' });
});

test('parseState：有排版或有錯誤才收，錯誤時不帶排版', () => {
  const ok = R.parseState({ type: 'deviceLayoutState', requestId: 'r1', windows: [W(['a']), 'x', null], error: null });
  assert.deepEqual(ok, { requestId: 'r1', windows: [W(['a'])], error: null });
  assert.deepEqual(R.parseState({ type: 'deviceLayoutState', requestId: 'r2', windows: null, error: '那台沒有接受' }), { requestId: 'r2', windows: null, error: '那台沒有接受' });
  assert.equal(R.parseState({ type: 'deviceLayoutState', requestId: 'r3', windows: [], error: null }), null, '沒有排版也沒有錯誤');
  assert.equal(R.parseState({ type: 'deviceControlState', requestId: 'r4' }), null);
  assert.equal(R.parseState(null), null);
  assert.equal(R.parseState({ type: 'deviceLayoutState', windows: [W(['a'])] }).requestId, null);
});

test('tabIds、summarize：全部視窗去重複，這台看不到的另外算', () => {
  const windows = [W(['a', 'b'], ['c', 'a']), W(['d', 7]), 'x'];
  assert.deepEqual(R.tabIds(windows), ['a', 'b', 'c', 'd']);
  const known = new Set(['a', 'c']);
  assert.deepEqual(R.summarize(windows, (id) => known.has(id)), { windows: 3, tabs: 4, visible: 2, hidden: 2 });
  assert.deepEqual(R.summarize(null, () => true), { windows: 0, tabs: 0, visible: 0, hidden: 0 });
});

test('confirmText：那台的數字、看不到的才提、說明怎麼改回來', () => {
  const t = R.confirmText('LAB', { windows: 2, tabs: 5, visible: 4, hidden: 1 });
  assert.equal(t.message, '「LAB」目前有 2 個視窗、5 個對話分頁，其中 1 個這台看不到（不會開）。');
  assert.match(t.detail, /打到一半的字與還沒送出的新對話會保留/);
  assert.match(t.detail, /回復上一個排版/);
  assert.equal(R.confirmText('LAB', { windows: 1, tabs: 3, visible: 3, hidden: 0 }).message, '「LAB」目前有 1 個視窗、3 個對話分頁。');
});

test('parseBackup、backupDesc：回到哪個時候的排版', () => {
  assert.equal(R.parseBackup(null), null);
  assert.equal(R.parseBackup({ source: 'LAB' }), null, '沒有時間不算');
  const at = new Date(2026, 11, 7, 9, 5).getTime();
  assert.deepEqual(R.parseBackup({ at, source: 'LAB' }), { at, source: 'LAB' });
  assert.deepEqual(R.parseBackup({ at, source: '' }), { at, source: null });
  assert.equal(R.backupDesc({ at, source: 'LAB' }), '回到 12/7 09:05 套用「LAB」之前的排版');
  assert.equal(R.backupDesc({ at, source: null }), '回到 12/7 09:05 回復之前的排版');
  assert.equal(R.backupDesc(null), '還沒有從其他電腦同步過排版');
});
