import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
const source = readFileSync(new URL('../../web/monitorrules.js', import.meta.url), 'utf8');
const R = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));
const stat = (h) => R.normalizeStats({ self: true, cpu: 12, memUsed: 20, memTotal: 100, disks: [{ name: '/', used: 95, total: 100 }], hardware: h });
test('有效零值與缺值分開，過時資料不冒充即時', () => {
  const s = stat({ ageMs: 0, gpuUtil: 0, cpuTemp: 60, fans: [{ name: '風扇 1', rpm: 0 }], powerWatts: 0 });
  assert.equal(s.gpus[0].util, 0); assert.equal(s.cpuTemp, 60);
  assert.match(R.hardwareSummary(s), /0 RPM/);
  assert.match(R.hardwareSummary(s), /0.0 W/);
  assert.equal(stat({ ageMs: 16000, cpuTemp: 60, gpuUtil: 30 }).gpus.length, 0);
  assert.match(R.hardwareSummary(stat({ ageMs: 16000 })), /過時/);
  assert.equal(R.normalizeHardware({ ageMs: 0, gpuUtil: 101 }).gpuUtil, null);
});
test('概要、詳細資訊與有原因的提示', () => {
  const s = stat({ ageMs: 1, activeAgents: ['Codex · 2 個工作'], fanless: true, memoryPressure: 'critical', thermal: 'serious', swapUsed: 1024 });
  assert.match(R.hardwareSummary(s), /無風扇/);
  assert.equal(R.hardwareWarnings(s).length, 3);
  const d = new Map(R.hardwareDetails(s));
  assert.match(d.get('目前工作'), /Codex/); assert.equal(d.get('Swap 已用'), '1 KB');
  assert.match(d.get('GPU 溫度'), /未提供/);
  assert.equal(new Map(R.hardwareDetails(stat(undefined))).get('目前工作'), '系統未提供');
});
test('歷史保留 GPU 與溫度；未知資料不畫成零', () => {
  const history = new Map();const s = stat({ ageMs: 0, gpuUtil: 20, cpuTemp: 60 });
  R.mergeHistory(history, [s], 1000);
  assert.equal(history.get('self').points[0].gpu, 20);
  assert.equal(history.get('self').points[0].temp, 60);
  assert.ok(!R.sparkPaths([{ t: 1, gpu: null }], 'gpu', 100, 20, 100).line);
});
test('傳輸留存與收到後時間都計入；硬體過期不可清掉獨立 GPU／CPU 舊協定資料', () => {
  const remote = R.normalizeStats({ self: true, ageMs: 17000, hardware: { ageMs: 0, gpuUtil: 20, cpuTemp: 60 } });
  assert.equal(remote.hardware.stale, true); assert.equal(remote.gpus.length, 0);
  const s = stat({ ageMs: 2000, gpuUtil: 20, cpuTemp: 60 });
  const expired = R.expireHardware(s, 14000);
  assert.equal(expired.hardware.stale, true); assert.equal(expired.gpus.length, 0); assert.equal(expired.cpuTemp, null);
  const old = R.normalizeStats({ self: true, cpuTemp: 55, gpus: [{ name: 'Windows GPU', util: 30 }], hardware: { ageMs: 2000 } });
  const oldExpired = R.expireHardware(old, 14000);
  assert.equal(oldExpired.cpuTemp, 55); assert.equal(oldExpired.gpus[0].util, 30);
});
