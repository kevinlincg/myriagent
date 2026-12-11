// macOS 真實採集→Go agent→WebSocket 的隔離測試；不開正式資料、不裝服務、不啟動代理 CLI。
import { chromium } from 'playwright';
import { mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { resolve, join } from 'node:path';
import { spawn } from 'node:child_process';
import assert from 'node:assert/strict';
if (process.platform !== 'darwin') throw new Error('此探針需要 macOS');
const dir = await mkdtemp(join(tmpdir(), 'myriagent-hardware-native-'));
await writeFile(join(dir, 'settings.json'), JSON.stringify({ values: { autoUpdateCli: false, autoUpdateApp: false, voiceNotifications: false, notifications: false } }));
const binary = resolve(process.argv[2] || 'dist/Clode Myriagent.app/Contents/MacOS/myriagent');
const child = spawn(binary, ['agent', '--data', dir, '--port', '47940'], { stdio: 'ignore' });
let browser;
try {
  let status;
  for (let i = 0; i < 100; i++) {
    try { status = JSON.parse(await readFile(join(dir, 'agent.json'), 'utf8')); break; } catch {}
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.ok(status?.url, '隔離 agent 應啟動');
  browser = await chromium.launch({ channel: 'chrome', headless: true });
  const page = await browser.newPage();
  await page.goto(status.url);
  const stats = await page.evaluate(() => new Promise((resolve, reject) => {
    const socket = new WebSocket(location.origin.replace('http', 'ws') + '/ws');
    const timer = setTimeout(() => { socket.close(); reject(new Error('等待硬體樣本逾時')); }, 20000);
    socket.onopen = () => socket.send(JSON.stringify({ cmd: 'ready' }));
    socket.onmessage = (e) => {
      const m = JSON.parse(e.data);
      if (m.type === 'init') socket.send(JSON.stringify({ cmd: 'monitor', on: true }));
      const s = m.type === 'deviceStats' && m.devices.find((d) => d.self);
      if (s?.hardware?.fans?.length && s.hardware.cpuTemp != null && s.hardware.diskRead != null) {
        clearTimeout(timer); socket.close(); resolve(s);
      }
    };
    socket.onerror = () => { clearTimeout(timer); reject(new Error('隔離 WebSocket 連線失敗')); };
  }));
  const h = stats.hardware;
  assert.ok(h.fans.every((f) => f.rpm >= 0 && f.rpm < 50000));
  assert.ok(h.cpuTemp > 0 && h.cpuTemp < 150);
  assert.ok(h.gpuTemp > 0 && h.gpuTemp < 150);
  assert.ok(h.gpuUtil >= 0 && h.gpuUtil <= 100);
  assert.ok(h.diskRead >= 0 && h.diskWrite >= 0);
  assert.deepEqual(h.activeAgents, []);
  assert.ok(h.processes.every((p) => !p.name.includes('/')));
  await writeFile(join(dir, 'hardware-sample.json'), JSON.stringify(stats, null, 2));
  console.log(JSON.stringify({ ok: true, dataDirectory: dir, cpuTemp: h.cpuTemp, gpuTemp: h.gpuTemp, gpuUtil: h.gpuUtil, fans: h.fans, powerWatts: h.powerWatts, diskRead: h.diskRead, diskWrite: h.diskWrite }));
} finally {
  if (browser) await browser.close();
  child.kill('SIGTERM');
}
