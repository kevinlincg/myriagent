import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
const source = readFileSync(new URL('../../web/ivyrules.js', import.meta.url), 'utf8');
const R = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));
test('選擇 iMac 並排除撤銷裝置，保留使用者所選電腦', () => {
  const devices = R.devicesOf({ devices: [{ id: 'm', name: 'M5', online: true }, { id: 'i', signedName: 'KevindeiMac', online: true }, { id: 'r', name: 'iMac', revoked: true }] });
  assert.deepEqual(devices.map(d => d.id), ['m', 'i']); assert.equal(R.defaultDevice(devices, ''), 'i'); assert.equal(R.defaultDevice(devices, 'm'), 'm'); assert.equal(R.defaultDevice([], ''), '');
});
test('操作必須有明確權限、新鮮資料與連線，讀取中或逾時不能操作', () => {
  const v = { capabilities: { enabled: true, control: true }, online: true, receivedAt: 1000, now: 2000 };
  assert.equal(R.canControl(v), true);
  for (const patch of [{ capabilities: {} }, { capabilities: { enabled: true, control: false } }, { online: false }, { busy: true }, { now: 21000 }, { now: 999 }, { receivedAt: 0 }]) assert.equal(R.canControl({ ...v, ...patch }), false);
});
test('寫入核准必須綁定完整未遮蔽命令摘要、期限與 pending 狀態', () => {
  const w = { status: 'pending', command: 'kubectl rollout restart', commandDigest: 'a'.repeat(64), expires: 100 };
  assert.equal(R.writeAllowed(w, 99999), true);
  for (const patch of [{ status: 'approved' }, { command_redacted: true }, { commandDigest: '' }, { command: '' }, { expires: 0 }, { expires: NaN }]) assert.equal(R.writeAllowed({ ...w, ...patch }, 99999), false);
  assert.equal(R.writeAllowed(w, 100000), false);
});
test('工作操作使用目前版本或 head，不憑摘要開工與推送', () => {
  assert.equal(R.jobActions({ id: 'abcdef12', status: 'pending' })[0].requires, false);
  assert.deepEqual(R.jobActions({ id: 'abcdef12', status: 'pending', version: 4 })[0].body, { version: 4 });
  assert.equal(R.jobActions({ id: 'abcdef12', status: 'review' })[0].requires, false);
  assert.deepEqual(R.jobActions({ id: 'abcdef12', status: 'review', head_sha: 'abc' })[0].body, { head_sha: 'abc' });
  assert.deepEqual(R.jobActions({ id: '../../x', status: 'pending', version: 4 }), []);
});
test('回覆同時綁定指令和裝置，切換電腦後不套用舊資料', () => {
  const p = { id: 'one', deviceId: 'i' };
  assert.equal(R.belongs(p, { commandId: 'one', deviceId: 'i' }, 'i'), true);
  assert.equal(R.belongs(p, { commandId: 'two', deviceId: 'i' }, 'i'), false);
  assert.equal(R.belongs(p, { commandId: 'one', deviceId: 'm' }, 'm'), false);
});
test('上線流程有中文狀態，合併與驗證中都算執行中', () => {
  for (const s of ['landing', 'verifying', 'land_failed', 'landed', 'pushed']) assert.notEqual(R.statusLabel(s), s);
  const summary = R.summaryOf({ status: { jobs: ['working', 'pushing', 'landing', 'verifying', 'landed'].map(status => ({ status })) } });
  assert.equal(summary.active, 4);
});
test('只有明確完整的差異回覆才算已檢查，缺欄位不能解鎖推送', () => {
  assert.equal(R.reviewedDiff({ diff: '+change', truncated: false }), true);
  for (const data of [null, {}, '+change', { diff: '+change' }, { truncated: false }, { diff: null, truncated: false }, { diff: '+change', truncated: true }]) assert.equal(R.reviewedDiff(data), false);
});
