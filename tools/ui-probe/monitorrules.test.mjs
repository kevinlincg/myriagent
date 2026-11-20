// 電腦狀態面板的純規則（web/monitorrules.js）：格式化、分級、deviceStats 的整理、歷史、要畫的電腦清單、走勢圖的路徑，
// 以及 monitor.js、monitorrules.js 沒有 HTML 寫入點、monitorrules.js 沒有 import。
// 規則模組沒有 import，以 data: URL 匯入（同 rules.test.mjs）。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const webDir = path.resolve(here, '..', '..', 'src', 'Myriagent', 'Web');
const source = readFileSync(path.join(webDir, 'monitorrules.js'), 'utf8');
const M = await import('data:text/javascript;base64,' + Buffer.from(source + '\n// monitorrules.test\n', 'utf8').toString('base64'));

const KB = 1024, MB = 1024 * KB, GB = 1024 * MB;
const stat = (o = {}) => Object.assign({ id: 'd_A', self: false, name: null, seq: 1, ageMs: 0, cpu: 12.5, cores: 8, cpuName: 'CPU X', memUsed: 8 * GB, memTotal: 16 * GB,
  disks: [{ name: 'C:', used: 100 * GB, total: 200 * GB }], netRx: 1500, netTx: 300, rttMs: 42, uptimeSec: 3600 }, o);
const dev = (id, o = {}) => Object.assign({ id, name: 'PC-' + id.slice(2), signedName: 'PC', self: false, online: true, lastSeenAt: 1000, revoked: null }, o);

test('位元組、速率、成對容量的格式', () => {
  assert.equal(M.fmtBytes(0), '0 B');
  assert.equal(M.fmtBytes(512), '512 B');
  assert.equal(M.fmtBytes(1536), '1.5 KB');
  assert.equal(M.fmtBytes(10 * KB), '10 KB');
  assert.equal(M.fmtBytes(12.6 * MB), '13 MB');
  assert.equal(M.fmtBytes(2 * GB), '2 GB', '整數不留 .0');
  assert.equal(M.fmtBytes(1.5 * 1024 * GB), '1.5 TB');
  assert.equal(M.fmtBytes(-1), '—');
  assert.equal(M.fmtBytes(null), '—');
  assert.equal(M.fmtBytes(NaN), '—');
  assert.equal(M.fmtRate(980), '980 B/s');
  assert.equal(M.fmtRate(1.2 * MB), '1.2 MB/s');
  assert.equal(M.fmtRate(undefined), '—');
  assert.equal(M.fmtPair(512 * GB, 931 * GB), '512 / 931 GB', '同單位只寫一次');
  assert.equal(M.fmtPair(800 * MB, 1.5 * GB), '800 MB / 1.5 GB');
  assert.equal(M.fmtPair(null, 1), '—');
});

test('百分比、開機時間、多久以前、延遲數字', () => {
  assert.equal(M.fmtPct(23.4), '23');
  assert.equal(M.fmtPct(3.44), '3.4', '小於 10 留一位小數');
  assert.equal(M.fmtPct(0), '0');
  assert.equal(M.fmtPct(120), '100', '夾在 0～100');
  assert.equal(M.fmtPct(null), '—');
  assert.equal(M.fmtUptime(30), '1 分鐘');
  assert.equal(M.fmtUptime(12 * 60), '12 分鐘');
  assert.equal(M.fmtUptime(5 * 3600 + 12 * 60), '5 小時 12 分');
  assert.equal(M.fmtUptime(3 * 86400 + 4 * 3600), '3 天 4 小時');
  assert.equal(M.fmtUptime(2 * 86400), '2 天');
  assert.equal(M.fmtUptime(null), null);
  assert.equal(M.fmtAgo(1000), '剛剛');
  assert.equal(M.fmtAgo(12000), '12 秒前');
  assert.equal(M.fmtAgo(3 * 60000), '3 分鐘前');
  assert.equal(M.fmtAgo(2 * 3600000), '2 小時前');
  assert.equal(M.fmtAgo(3 * 86400000), '3 天前');
  assert.equal(M.fmtRtt(42.4), '42');
  assert.equal(M.fmtRtt(4.25), '4.3');
  assert.equal(M.fmtRtt(null), '—');
  assert.equal(M.pct(1, 4), 25);
  assert.equal(M.pct(5, 4), 100);
  assert.equal(M.pct(1, 0), null);
});

test('分級：嚴重度一律帶文字，延遲依門檻分四格', () => {
  assert.deepEqual(M.cpuLevel(69.9), { sev: 'ok', text: '正常' });
  assert.deepEqual(M.cpuLevel(70), { sev: 'warn', text: '偏高' });
  assert.deepEqual(M.cpuLevel(90), { sev: 'max', text: '滿載' });
  assert.equal(M.cpuLevel(null).sev, 'none');
  assert.equal(M.memLevel(80).text, '偏高');
  assert.equal(M.memLevel(92).text, '吃緊');
  assert.equal(M.diskLevel(84.9).sev, 'ok');
  assert.equal(M.diskLevel(95).text, '快滿');
  assert.deepEqual(M.latencyLevel(60), { tier: 'good', text: '良好', bars: 4 });
  assert.deepEqual(M.latencyLevel(61), { tier: 'fair', text: '普通', bars: 3 });
  assert.deepEqual(M.latencyLevel(150), { tier: 'fair', text: '普通', bars: 3 });
  assert.deepEqual(M.latencyLevel(400), { tier: 'slow', text: '偏慢', bars: 2 });
  assert.deepEqual(M.latencyLevel(401), { tier: 'slow', text: '很慢', bars: 1 });
  assert.deepEqual(M.latencyLevel(null), { tier: 'none', text: '未連線', bars: 0 });
  assert.equal(M.latencyLevel(null, true).text, '未配對');
  assert.equal(M.spinRate(null), 0, '沒有資料不轉');
  assert.ok(M.spinRate(100) > M.spinRate(50) && M.spinRate(50) > M.spinRate(0) && M.spinRate(0) > 0, 'CPU 越高轉越快');
  assert.equal(M.spinRate(500), M.spinRate(100), '夾在 100');
});

test('deviceStats 的整理：不合格的略過、數字夾範圍、同一台只留第一筆', () => {
  assert.equal(M.normalizeStats(null), null);
  assert.equal(M.normalizeStats({ self: false }), null, '不是這台又沒有 id');
  const self = M.normalizeStats({ id: null, self: true, name: 'OFFICE', seq: 3, cpu: 140, memUsed: 20, memTotal: 10, disks: [{ name: 'C:', used: 5, total: 0 }, { name: 'D:', used: 50, total: 40 }, { used: 1, total: 2 }], netRx: -5, rttMs: 'x' });
  assert.equal(self.self, true);
  assert.equal(self.cpu, 100);
  assert.equal(self.memUsed, 10, '用量不超過總量');
  assert.deepEqual(self.disks, [{ name: 'D:', used: 40, total: 40 }], '總量不是正數或沒有名稱的磁碟略過');
  assert.equal(self.netRx, null);
  assert.equal(self.rttMs, null);
  assert.equal(M.statsKey(self), 'self');
  const list = M.parseDeviceStats([stat(), stat({ seq: 9 }), { bogus: true }, stat({ id: 'd_B' }), self]);
  assert.deepEqual(list.map((s) => [M.statsKey(s), s.seq]), [['d_A', 1], ['d_B', 1], ['self', 3]]);
  assert.deepEqual(M.parseDeviceStats('x'), []);
});

test('顯示卡與 CPU 溫度：整理、分級、格式、來源、列首標籤', () => {
  const s = M.normalizeStats(stat({
    gpus: [{ name: 'NVIDIA GeForce RTX 4070', util: 120, memUsed: 20 * GB, memTotal: 16 * GB }, { name: 'AMD Radeon(TM) Graphics', util: 'x', memUsed: 5 }, { util: 3 }, null, { name: '' }],
    cpuTemp: 67.84, cpuTempSource: 'hwinfo',
  }));
  assert.deepEqual(s.gpus, [
    { name: 'NVIDIA GeForce RTX 4070', util: 100, memUsed: 16 * GB, memTotal: 16 * GB },
    { name: 'AMD Radeon(TM) Graphics', util: null, memUsed: null, memTotal: null },
  ], '沒有名稱的略過、使用率夾住、記憶體要總量與已用都有');
  assert.equal(s.cpuTemp, 67.84);
  assert.equal(s.cpuTempSource, 'hwinfo');
  const old = M.normalizeStats(stat());
  assert.deepEqual([old.gpus, old.cpuTemp, old.cpuTempSource], [[], null, null], '舊版沒有這些欄位');
  assert.deepEqual([M.normalizeStats(stat({ cpuTemp: 'hot', cpuTempSource: 'acpi' })).cpuTemp, M.normalizeStats(stat({ cpuTemp: 'hot', cpuTempSource: 'acpi' })).cpuTempSource], [null, null]);
  assert.equal(M.normalizeStats(stat({ cpuTemp: 999 })).cpuTemp, null);
  assert.equal(M.normalizeStats(stat({ gpus: 'x' })).gpus.length, 0);

  assert.deepEqual([M.tempLevel(79.9).sev, M.tempLevel(80).text, M.tempLevel(90).text, M.tempLevel(null).sev], ['ok', '偏高', '過熱', 'none']);
  assert.deepEqual([M.gpuLevel(69).sev, M.gpuLevel(70).text, M.gpuLevel(95).text], ['ok', '偏高', '滿載']);
  assert.equal(M.fmtTemp(67.5), '68°C');
  assert.equal(M.fmtTemp(null), '—');
  assert.deepEqual([M.tempPct(-5), M.tempPct(52.5), M.tempPct(130), M.tempPct(null)], [0, 52.5, 100, null]);
  assert.deepEqual(M.tempSource('lhm'), { short: 'LHM', long: 'LibreHardwareMonitor' });
  assert.match(M.tempSource('acpi').long, /未必是 CPU/);
  assert.deepEqual(M.tempSource('some-new-tool'), { short: 'some-new', long: 'some-new-tool' }, '不認得的照原樣');
  assert.deepEqual(M.tempSource('__proto__'), { short: '__proto_', long: '__proto__' }, '不會拿到原型上的東西');
  assert.equal(M.tempSource(null), null);

  assert.deepEqual(M.gpuLabels([{ name: 'NVIDIA GeForce RTX 4070' }]), ['GPU'], '只有一張');
  assert.deepEqual(M.gpuLabels([{ name: 'NVIDIA GeForce RTX 4070' }, { name: 'AMD Radeon(TM) Graphics' }]), ['NVIDIA', 'AMD']);
  assert.deepEqual(M.gpuLabels([{ name: 'NVIDIA RTX A6000' }, { name: 'Intel(R) UHD Graphics 770' }, { name: 'NVIDIA RTX A6000' }, { name: 'Matrox G200eW3' }]),
    ['NVIDIA1', 'Intel', 'NVIDIA2', 'GPU4'], '同廠牌加編號、看不出廠牌的依位置');
  assert.deepEqual(M.gpuLabels([]), []);
  assert.deepEqual(M.gpuLabels(null), []);
  assert.equal(M.gpuVendor('Intel(R) Arc(TM) A770 Graphics'), 'Intel');
  assert.equal(M.gpuVendor('Radeon RX 7900 XTX'), 'AMD');
  assert.equal(M.gpuVendor('Qualcomm(R) Adreno(TM) X1-85 GPU'), 'Adreno');
  assert.equal(M.gpuVendor('Microsoft Basic Display Adapter'), null);
  assert.equal(M.gpuVendor('Camden'), null, '字中間的 amd 不算');
});

test('歷史：seq 變了才加點、上限 HISTORY_MAX、時間往回走從頭畫', () => {
  const hist = new Map();
  const a = M.parseDeviceStats([stat({ seq: 1, ageMs: 500 })]);
  assert.deepEqual(M.mergeHistory(hist, a, 10000), ['d_A']);
  assert.deepEqual(M.mergeHistory(hist, a, 11000), [], '同一個 seq 在別台更新時重送：不加點');
  assert.equal(hist.get('d_A').points.length, 1);
  assert.equal(hist.get('d_A').points[0].t, 9500, '樣本時間＝收到時間 − ageMs');
  assert.equal(hist.get('d_A').points[0].mem, 50);
  M.mergeHistory(hist, M.parseDeviceStats([stat({ seq: 2 })]), 12000);
  assert.equal(hist.get('d_A').points.length, 2);
  M.mergeHistory(hist, M.parseDeviceStats([stat({ seq: 1 })]), 13000);
  assert.equal(hist.get('d_A').points.length, 3, 'seq 變小（宿主重開）也算新樣本');
  M.mergeHistory(hist, M.parseDeviceStats([stat({ seq: 4, ageMs: 9000 })]), 13500);
  assert.equal(hist.get('d_A').points.length, 1, '樣本時間比上一點早：從頭畫');
  for (let i = 0; i < M.HISTORY_MAX + 15; i++) M.mergeHistory(hist, M.parseDeviceStats([stat({ seq: 100 + i })]), 20000 + i * 1000);
  assert.equal(hist.get('d_A').points.length, M.HISTORY_MAX);
  M.mergeHistory(hist, [], 999999);
  assert.ok(hist.has('d_A'), '這則沒有的電腦保留歷史');
});

test('電腦清單（桌面）：這台第一、在線的照 remote.devices 的順序、沒資料的在線、離線排後、撤銷不列', () => {
  const remote = { mode: 'desktop', deviceId: 'd_SELF', devices: [
    dev('d_OFF', { online: false, lastSeenAt: 500 }),
    dev('d_SELF', { self: true, name: '我的電腦' }),
    dev('d_B'),
    dev('d_REV', { revoked: { at: 1, reason: 'retired' } }),
    dev('d_ND'),
  ] };
  const entries = M.parseDeviceStats([stat({ id: 'd_SELF', self: true, name: 'OFFICE-PC' }), stat({ id: 'd_B' }), stat({ id: 'd_NEW' }), stat({ id: 'd_OFF' })]);
  const rows = M.buildRows({ remote, entries, receivedAt: 50000, now: 50000, isHub: false });
  assert.deepEqual(rows.map((r) => [r.key, r.state]), [['self', 'live'], ['d_B', 'live'], ['d_ND', 'nodata'], ['d_NEW', 'live'], ['d_OFF', 'offline']]);
  assert.equal(rows[0].name, '我的電腦', '這台的名稱優先用 remote.devices 的顯示名稱');
  assert.equal(rows[0].paired, true);
  assert.equal(rows[3].name, 'd_NEW', '不在清單裡的用 id 開頭（短的照原樣）');
  assert.equal(rows[4].lastSeenAt, 500);
  assert.equal(rows[4].stats, null, '離線的不看統計');
  assert.deepEqual(M.onlineSummary(rows), { online: 4, total: 5, text: '4 / 5 在線' });
});

test('電腦清單：未配對的桌面只有這台；還沒收到資料是 waiting；超過 STALE_MS 是 stale', () => {
  const none = M.buildRows({ remote: null, entries: [], now: 1000, isHub: false });
  assert.deepEqual(none.map((r) => [r.key, r.state, r.name, r.paired]), [['self', 'waiting', '這台電腦', false]]);
  const entries = M.parseDeviceStats([stat({ id: null, self: true, name: 'HOME', ageMs: 1000 })]);
  const fresh = M.buildRows({ remote: null, entries, receivedAt: 10000, now: 10000 + M.STALE_MS - 1001, isHub: false });
  assert.equal(fresh[0].state, 'live');
  assert.equal(fresh[0].name, 'HOME', '未配對時用宿主送的電腦名稱');
  const stale = M.buildRows({ remote: null, entries, receivedAt: 10000, now: 10000 + M.STALE_MS, isHub: false });
  assert.equal(stale[0].state, 'stale');
  assert.equal(stale[0].sampleAt, 9000);
});

test('電腦清單（瀏覽器版）：沒有這台、self 的統計不採用', () => {
  const remote = { mode: 'browser', deviceId: null, devices: [dev('d_A'), dev('d_C', { online: false })] };
  const entries = M.parseDeviceStats([stat({ id: 'd_A' }), stat({ id: null, self: true })]);
  const rows = M.buildRows({ remote, entries, receivedAt: 0, now: 0, isHub: true });
  assert.deepEqual(rows.map((r) => [r.key, r.state]), [['d_A', 'live'], ['d_C', 'offline']]);
  assert.deepEqual(M.buildRows({ remote: undefined, entries: [], now: 0, isHub: true }), []);
  assert.equal(M.shortId('d_7K3MABCDEF'), 'd_7K3M…');
});

test('副標、刻度', () => {
  assert.equal(M.cpuSubtitle({ cpuName: 'AMD Ryzen 9', cores: 16 }), 'AMD Ryzen 9', '核心數在 CPU 量表下面');
  assert.equal(M.cpuSubtitle({ cpuName: 'Xeon' }, 'Hub 主機'), 'Hub 主機 · Xeon', '主機前面加電腦名稱');
  assert.equal(M.cpuSubtitle({ cpuName: null, cores: null }), '');
  assert.equal(M.cpuSubtitle(null, 'HUB-PC'), 'HUB-PC');
  assert.equal(M.niceMax(0, 1), 1);
  assert.equal(M.niceMax(3), 5);
  assert.equal(M.niceMax(120), 200);
  assert.equal(M.niceMax(500), 500);
  assert.equal(M.niceMax(501), 1000);
  assert.equal(M.niceMax(10, 100), 100, '至少 floor');
  const pts = [{ t: 0, rx: 3000, tx: 9000 }, { t: 1, rx: 100, tx: null }];
  assert.equal(M.scaleFor(pts, ['rx', 'tx'], 1), 10000, '上傳下載共用一個刻度');
  assert.equal(M.scaleFor(pts, ['rx'], 1), 5000);
  assert.equal(M.scaleFor([], ['rx'], M.MIN_RATE_SCALE), 10000, '沒有點時用 floor 往上取整');
});

test('走勢圖的路徑：最新一點在右緣、超出視窗的不畫、null 斷開、只有一點畫一小段', () => {
  const t1 = 500000;
  const pts = [
    { t: t1 - M.WINDOW_MS - 1, v: 9 },
    { t: t1 - M.WINDOW_MS, v: 0 },
    { t: t1 - M.WINDOW_MS / 2, v: 5 },
    { t: t1 - 1000, v: null },
    { t: t1, v: 10 },
  ];
  const p = M.sparkPaths(pts, 'v', 240, 40, 10);
  assert.equal(p.line, 'M0 40L120 20M240 0L240 0', '視窗外的點不畫、null 斷開；最後一段只有一點時往右補 1.5（夾在右緣）');
  assert.ok(p.area.startsWith('M0 40L0 40L120 20L120 40Z'), p.area);
  assert.deepEqual(M.sparkPaths([], 'v', 240, 40, 10), { line: '', area: '' });
  assert.deepEqual(M.sparkPaths(pts, 'v', 240, 40, 0), { line: '', area: '' });
  assert.equal(M.windowPoints(pts).length, 4);
  const hp = M.hoverPoint(pts, 0.5);
  assert.equal(hp.point.t, t1 - M.WINDOW_MS / 2);
  assert.equal(hp.frac, 0.5);
  assert.equal(M.hoverPoint(pts, 2).point.t, t1, '超出右緣夾在最新一點');
  assert.equal(M.hoverPoint([], 0.5), null);
});

test('MyriagentHub 主機（hub）：整理、最上面一張、不算進電腦計數、歷史的鍵是 hub', () => {
  assert.equal(M.normalizeHub(null), null);
  assert.equal(M.normalizeHub(undefined), null);
  assert.equal(M.normalizeHub([1]), null);
  const hub = M.normalizeHub({ name: 'HUB-PC', seq: 7, ageMs: 300, cpu: 22.5, cores: 8, cpuName: 'Xeon', memUsed: 20 * GB, memTotal: 64 * GB,
    disks: [{ name: 'C:', used: 1, total: 2 }], netRx: 10, netTx: 20, uptimeSec: 9, devices: 3, browsers: 2.4, rttMs: 99, id: 'd_X', self: true });
  assert.equal(hub.hub, true);
  assert.equal(hub.id, null);
  assert.equal(hub.self, false, '伺服器帶 self 也不算這台');
  assert.equal(hub.rttMs, null, '主機沒有延遲');
  assert.equal(hub.browsers, 2);
  assert.equal(hub.name, 'HUB-PC');
  assert.equal(M.statsKey(hub), 'hub');
  assert.equal(M.normalizeHub({ name: 'X', devices: -1 }).devices, null);
  assert.equal(hub.desk, false, '伺服器沒帶 desk：不能遠端桌面');
  assert.equal(M.normalizeHub({ name: 'X', desk: true }).desk, true);
  assert.equal(M.normalizeHub({ name: 'X', desk: 'yes' }).desk, false);
  assert.equal(M.hubConnections(hub), '3 台電腦、2 個瀏覽器');
  assert.equal(M.hubConnections({ devices: null, browsers: null }), '');

  const hist = new Map();
  assert.deepEqual(M.mergeHistory(hist, [hub], 1000), ['hub']);
  const remote = { mode: 'browser', deviceId: null, devices: [dev('d_A'), dev('d_C', { online: false })] };
  const rows = M.buildRows({ remote, entries: M.parseDeviceStats([stat({ id: 'd_A' })]), hub, receivedAt: 1000, now: 1000, isHub: true });
  assert.deepEqual(rows.map((r) => [r.key, r.state]), [['hub', 'live'], ['d_A', 'live'], ['d_C', 'offline']]);
  assert.equal(rows[0].desk, false);
  assert.equal(M.buildRows({ remote, entries: [], hub: M.normalizeHub({ name: 'X', desk: true }), receivedAt: 1000, now: 1000, isHub: true })[0].desk, true,
    '伺服器的卡片帶 desk：右鍵選單有「遠端桌面…」');
  assert.equal(rows[0].name, 'Hub 主機');
  assert.equal(rows[0].machine, 'HUB-PC');
  assert.equal(rows[0].sampleAt, 700);
  assert.deepEqual(M.onlineSummary(rows), { online: 1, total: 2, text: '1 / 2 在線' }, '主機不算進電腦');
  const stale = M.buildRows({ remote: null, entries: [], hub, receivedAt: 1000, now: 1000 + M.STALE_MS, isHub: false });
  assert.deepEqual(stale.map((r) => [r.key, r.state]), [['hub', 'stale'], ['self', 'waiting']], '桌面：主機在這台之前');
  assert.deepEqual(M.buildRows({ remote: null, entries: [], hub: null, now: 0, isHub: false }).map((r) => r.key), ['self'], 'hub 是 null 不顯示');
});

test('速率刻度取 1024 進位的整數、橫軸長度夾在 MIN_SPAN_MS～WINDOW_MS', () => {
  assert.equal(M.niceRate(0), 10 * KB, '至少 MIN_RATE_SCALE（8 KB）往上取整');
  assert.equal(M.niceRate(2.6 * MB), 5 * MB);
  assert.equal(M.niceRate(400 * KB), 500 * KB);
  assert.equal(M.niceRate(600 * KB), 1 * MB, '數字到 500 以上換大一級的單位');
  assert.equal(M.niceRate(9.8 * MB), 10 * MB);
  assert.equal(M.fmtRate(M.niceRate(2.6 * MB)), '5 MB/s');
  assert.equal(M.scaleFor([{ rx: 2.6 * MB, tx: 1 }], ['rx', 'tx'], M.MIN_RATE_SCALE, M.niceRate), 5 * MB);
  assert.equal(M.spanOf([]), M.MIN_SPAN_MS);
  assert.equal(M.spanOf([{ t: 0 }, { t: 5000 }]), M.MIN_SPAN_MS, '剛開始的幾點不拉成整片');
  assert.equal(M.spanOf([{ t: 0 }, { t: 60000 }]), 60000, '還不到 WINDOW_MS：拉滿現有的長度');
  assert.equal(M.spanOf([{ t: 0 }, { t: 500000 }]), M.WINDOW_MS);
  const p = M.sparkPaths([{ t: 0, v: 10 }, { t: 15000, v: 0 }], 'v', 300, 30, 10);
  assert.equal(p.line, 'M150 0L300 30', '15 秒的歷史畫在 30 秒寬的右半邊');
  assert.equal(M.hoverPoint([{ t: 0, v: 1 }, { t: 15000, v: 2 }], 0.5).point.t, 0);
});

test('monitor.js、monitorrules.js 沒有 HTML 寫入點；規則模組沒有 import', () => {
  const sinks = /innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\(|new Function|createContextualFragment|setHTMLUnsafe|parseHTMLUnsafe|DOMParser|srcdoc/;
  for (const name of ['monitor.js', 'monitorrules.js']) {
    const lines = readFileSync(path.join(webDir, name), 'utf8').split('\n').filter((l) => sinks.test(l));
    assert.deepEqual(lines, [], name);
  }
  assert.ok(!/^\s*import\s/m.test(source), 'monitorrules.js 不能有 import（以 data: URL 匯入測試）');
  const css = readFileSync(path.join(webDir, 'index.html'), 'utf8');
  assert.ok(css.includes('<link rel="stylesheet" href="monitor.css">'));
  assert.ok(css.includes('<script type="module" src="app.js"></script>'), 'app.js 錨點不變');
});

test('動畫倍速跟著負載：CPU、顯示卡、溫度、網路，不明是 1', () => {
  assert.equal(M.loadRate(0), M.RATE_MIN);
  assert.equal(M.loadRate(100), M.RATE_MAX);
  assert.equal(M.loadRate(50), 1.8);
  assert.equal(M.loadRate(150), M.RATE_MAX, '夾在範圍內');
  assert.equal(M.loadRate(null), 1);
  assert.equal(M.tempRate(30), M.RATE_MIN);
  assert.equal(M.tempRate(95), M.RATE_MAX);
  assert.ok(M.tempRate(70) > 1 && M.tempRate(70) < M.RATE_MAX);
  assert.equal(M.tempRate(undefined), 1);
  assert.equal(M.netRate(500), M.RATE_MIN);
  assert.equal(M.netRate(100 * MB), M.RATE_MAX);
  assert.ok(M.netRate(1 * MB) > M.netRate(10 * KB) && M.netRate(10 * MB) > M.netRate(1 * MB), '越多越快');
  assert.equal(M.netRate(-5), 1);
});

test('倍速每秒只往目標走一段：幾秒內連續變快變慢，最後剛好到目標', () => {
  assert.equal(M.easeRate(undefined, 2), 2, '第一次直接用目標');
  let r = 0.6;
  const seen = [r];
  for (let i = 0; i < 12; i++) { r = M.easeRate(r, 3); seen.push(r); }
  assert.equal(r, 3);
  for (let i = 1; i < seen.length; i++) {
    assert.ok(seen[i] >= seen[i - 1], '不倒退');
    assert.ok(seen[i] - seen[i - 1] <= (3 - 0.6) * 0.45 + 1e-9, '每秒變化不超過剩下的 45%');
  }
  assert.ok(M.easeRate(3, 0.6) > 0.6 && M.easeRate(3, 0.6) < 3, '減速也是一段一段');
  assert.equal(M.easeRate(1.99, 2), 2, '差很小直接到');
  assert.equal(M.easeRate(1.5, NaN), 1.5);
});

// ───── 平滑更新（2026-12-03）─────

test('sampleGap：最後兩點的間隔（夾在 500～3000 毫秒）再拉長 TWEEN_STRETCH 倍；不到兩點當成 1000', () => {
  assert.equal(M.TWEEN_STRETCH, 1.25);
  assert.equal(M.sampleGap([]), 1250);
  assert.equal(M.sampleGap([{ t: 5 }]), 1250);
  assert.equal(M.sampleGap([{ t: 0 }, { t: 1000 }, { t: 3000 }]), 2500);
  assert.equal(M.sampleGap([{ t: 0 }, { t: 100 }]), 625);
  assert.equal(M.sampleGap([{ t: 0 }, { t: 60000 }]), 3750);
  assert.equal(M.sampleGap(null), 1250);
});

test('tweenNow／tweenTo：從現在顯示到的地方接著走，不跳', () => {
  assert.equal(M.tweenNow(null, 0), null);
  const a = M.tweenTo(null, 40, 1000, 1000);
  assert.deepEqual(a, { from: 40, to: 40, t0: 1000, dur: 1000 });
  const b = M.tweenTo(a, 60, 2000, 1000);
  assert.equal(M.tweenNow(b, 2000), 40);
  assert.equal(M.tweenNow(b, 2500), 50);
  assert.equal(M.tweenNow(b, 9999), 60);
  // 走到一半（50）又來新的目標：從 50 接著走
  const c = M.tweenTo(b, 20, 2500, 1000);
  assert.equal(c.from, 50);
  assert.equal(M.tweenNow(c, 3000), 35);
  assert.equal(M.tweenNow({ from: 1, to: 9, t0: 0, dur: 0 }, 5), 9);
});

test('arcHalves：右半管 0～50%、左半管 50～100%，各 0～180 度', () => {
  assert.deepEqual(M.arcHalves(0), { a: 0, b: 0 });
  assert.deepEqual(M.arcHalves(25), { a: 90, b: 0 });
  assert.deepEqual(M.arcHalves(50), { a: 180, b: 0 });
  assert.deepEqual(M.arcHalves(75), { a: 180, b: 90 });
  assert.deepEqual(M.arcHalves(100), { a: 180, b: 180 });
  assert.deepEqual(M.arcHalves(140), { a: 180, b: 180 });
  assert.deepEqual(M.arcHalves(-3), { a: 0, b: 0 });
  assert.deepEqual(M.arcHalves(null), { a: 0, b: 0 });
});

test('arcFrames：跨過 50% 時在那個時間點轉折，兩半不會同時在動', () => {
  assert.deepEqual(M.arcFrames(10, 30), { a: [{ deg: 36, offset: 0 }, { deg: 108, offset: 1 }], b: [{ deg: 0, offset: 0 }, { deg: 0, offset: 1 }] });
  const up = M.arcFrames(40, 80);
  assert.deepEqual(up.a, [{ deg: 144, offset: 0 }, { deg: 180, offset: 0.25 }, { deg: 180, offset: 1 }]);
  assert.deepEqual(up.b, [{ deg: 0, offset: 0 }, { deg: 0, offset: 0.25 }, { deg: 108, offset: 1 }]);
  const down = M.arcFrames(90, 30);
  assert.deepEqual(down.a.map((x) => x.offset), [0, 0.6667, 1]);
  assert.deepEqual(down.b, [{ deg: 144, offset: 0 }, { deg: 0, offset: 0.6667 }, { deg: 0, offset: 1 }]);
  // 剛好在 50% 起迄的不必轉折
  assert.equal(M.arcFrames(50, 70).a.length, 2);
  assert.equal(M.arcFrames(20, 50).b.length, 2);
});

test('chartShift：橫軸長度固定時是平移，還在變長時是以左緣為原點的縮放；重畫前後畫面相同', () => {
  // 視窗已滿：每一步是 dt／span 的平移
  assert.deepEqual(M.chartShift({ t1: 200000, span: 120000 }, { t1: 201000, span: 120000 }), { a: 1, b: 0.00833 });
  // 還在變長（40 秒 → 41 秒）：左緣不動、只縮放
  assert.deepEqual(M.chartShift({ t1: 40000, span: 40000 }, { t1: 41000, span: 41000 }), { a: 1.025, b: 0 });
  assert.equal(M.chartShift(null, { t1: 1, span: 1 }), null);
  assert.equal(M.chartShift({ t1: 5, span: 100 }, { t1: 5, span: 100 }), null);
  // 驗算：某個時間點在重畫前後的位置，套上 a、b 之後相同（位置＝1 −（t1 − t）／span，佔寬度的比例）
  for (const [prev, next] of [[{ t1: 200000, span: 120000 }, { t1: 202000, span: 120000 }], [{ t1: 40000, span: 40000 }, { t1: 42000, span: 42000 }], [{ t1: 119000, span: 119000 }, { t1: 121000, span: 120000 }]]) {
    const s = M.chartShift(prev, next);
    for (const t of [prev.t1, prev.t1 - 10000, prev.t1 - prev.span]) {
      const xOld = 1 - (prev.t1 - t) / prev.span, xNew = 1 - (next.t1 - t) / next.span;
      assert.ok(Math.abs(s.a * xNew + s.b - xOld) < 1e-4, JSON.stringify({ prev, next, t, s }));
    }
  }
});

test('shiftNow／shiftCompose：上一段還沒滑完時接起來；偏太多不滑', () => {
  assert.deepEqual(M.shiftNow(null, 0), { a: 1, b: 0 });
  const tw = { a: 1, b: 0.01, t0: 0, dur: 1000 };
  assert.deepEqual(M.shiftNow(tw, 500), { a: 1, b: 0.005 });
  assert.deepEqual(M.shiftNow(tw, 2000), { a: 1, b: 0 });
  // 還剩 0.005 沒滑完，又來一步 0.01：從 0.015 開始
  assert.deepEqual(M.shiftCompose(M.shiftNow(tw, 500), { a: 1, b: 0.01 }), { a: 1, b: 0.015 });
  assert.deepEqual(M.shiftCompose(null, { a: 1.025, b: 0 }), { a: 1.025, b: 0 });
  assert.equal(M.shiftCompose(null, null), null);
  assert.equal(M.shiftCompose(null, { a: 1, b: 0.2 }), null);
  // 補間比間隔長 1.25 倍：每一步都還剩五分之一沒滑完，累積的偏移收斂在 1.25 步（不會越積越多）
  let cur = null, run = null;
  for (let i = 0; i < 40; i++) {
    cur = M.shiftCompose(M.shiftNow(run, i * 1000), { a: 1, b: 0.01 });
    run = { a: cur.a, b: cur.b, t0: i * 1000, dur: 1250 };
  }
  assert.ok(Math.abs(cur.b - 0.0125) < 0.0002, String(cur.b));
  assert.equal(M.shiftCompose(null, { a: 1.5, b: 0 }), null);
});

test('sparkPaths 的前導：視窗左緣外多畫一段（x 是負的），不帶前導時和以前一樣', () => {
  const pts = [];
  for (let i = 0; i <= 140; i++) pts.push({ t: i * 1000, v: 5 });
  const plain = M.sparkPaths(pts, 'v', 240, 40, 10);
  assert.ok(!/M-|L-/.test(plain.line), plain.line.slice(0, 40));
  const lead = M.sparkPaths(pts, 'v', 240, 40, 10, M.SLIDE_LEAD_MS);
  assert.ok(/^M-/.test(lead.line), lead.line.slice(0, 40));
  assert.ok(lead.line.split('L').length > plain.line.split('L').length);
  // 右緣（最新一點）的位置不變
  assert.equal(lead.line.split('L').pop(), plain.line.split('L').pop());
});

// ───── 資料流（2026-12-18：脈衝光束） ─────

const flowsOf = (links, peers = []) => M.normalizeFlows({ links, peers });
const keyOfAll = (id) => (id === 'd_SELF' ? 'self' : id);

test('資料流：整理宿主送的 flows（形狀不對的丟掉、重複的只留第一筆、都沒有是 null）', () => {
  assert.equal(M.normalizeFlows(null), null);
  assert.equal(M.normalizeFlows([]), null);
  assert.equal(M.normalizeFlows({ links: [], peers: [] }), null);
  assert.equal(M.normalizeFlows({ links: [{ id: 'd_A', up: 0, down: 0 }] }), null, '兩個方向都是 0 的不算');
  assert.deepEqual(M.normalizeFlows({ links: [{ id: 'd_A', up: 1000, down: 'x' }, { id: 'd_A', up: 5, down: 5 }, { id: '', up: 9 }, null, { id: 'd_B', up: -4, down: 7 }] }),
    { links: [{ id: 'd_A', up: 1000, down: 0 }, { id: 'd_B', up: 0, down: 7 }], peers: [] });
  assert.deepEqual(M.normalizeFlows({ peers: [{ from: 'd_A', to: 'd_B', rate: 800, kind: 'desk' }, { from: 'd_A', to: 'd_B', rate: 1, kind: 'desk' },
    { from: 'd_A', to: 'd_A', rate: 9, kind: 'media' }, { from: 'd_A', to: 'd_B', rate: 0, kind: 'media' }, { from: 'd_B', to: 'd_A', rate: 5, kind: '<img>' }, 'x'] }),
    { links: [], peers: [{ from: 'd_A', to: 'd_B', rate: 800, kind: 'desk' }, { from: 'd_B', to: 'd_A', rate: 5, kind: 'media' }] });
  assert.deepEqual(M.normalizeFlows({ links: 'x', peers: { a: 1 } }), null);
  // 各最多收 FLOW_MAX_ITEMS 筆
  const big = M.normalizeFlows({ links: Array.from({ length: 200 }, (_, i) => ({ id: 'd_' + i, up: 1000 + i, down: 0 })),
    peers: Array.from({ length: 200 }, (_, i) => ({ from: 'd_' + i, to: 'd_x', rate: 5000, kind: 'media' })) });
  assert.ok(big.links.length === M.FLOW_MAX_ITEMS && big.peers.length === M.FLOW_MAX_ITEMS && big.links[63].id === 'd_63');
});

test('資料流：強度是對數刻度，門檻以下不畫', () => {
  assert.equal(M.flowLevel(M.FLOW_MIN_RATE - 1), -1);
  assert.equal(M.flowLevel(0), -1);
  assert.equal(M.flowLevel(null), -1);
  assert.equal(M.flowLevel(-5), -1);
  assert.equal(M.flowLevel(M.FLOW_MIN_RATE), 0);
  assert.equal(M.flowLevel(M.FLOW_MAX_RATE), 1);
  assert.equal(M.flowLevel(M.FLOW_MAX_RATE * 50), 1);
  const a = M.flowLevel(10 * KB), b = M.flowLevel(1 * MB), c = M.flowLevel(10 * MB);
  assert.ok(a > 0.2 && a < b && b < c && c < 1, [a, b, c].join(' '));
  // 剛過門檻約每兩秒 1 發、最大約每秒 7 發；量越大抵達得越頻繁
  assert.ok(Math.abs(M.flowShotsPerSec(0) - 420 / 720) < 1e-9 && Math.abs(M.flowShotsPerSec(1) - 4 * 1300 / 720) < 1e-9 && M.flowShotsPerSec(5) === M.flowShotsPerSec(1));
  for (let i = 1; i <= 100; i++) assert.ok(M.flowShotsPerSec(i / 100) >= M.flowShotsPerSec((i - 1) / 100), String(i));
});

test('資料流：線道——電腦↔Hub 的量扣掉經過它的轉送，電腦之間是來源→Hub→目的兩段', () => {
  const flows = flowsOf([{ id: 'd_SELF', up: 50 * KB, down: 2 * MB + 3000 }, { id: 'd_LAB', up: 2 * MB + 100, down: 900 }, { id: 'd_GONE', up: 9 * MB, down: 0 }],
    [{ from: 'd_LAB', to: 'd_SELF', rate: 2 * MB, kind: 'media' }]);
  const keyOf = (id) => (id === 'd_GONE' ? null : keyOfAll(id));
  const lanes = M.flowLanes(flows, keyOf);
  assert.deepEqual(lanes.map((l) => [l.id, l.tone, l.rate, l.legs]), [
    ['peer:d_LAB>d_SELF', 'peer', 2 * MB, [['d_LAB', 'hub'], ['hub', 'self']]],
    ['tx:d_SELF', 'tx', 50 * KB, [['self', 'hub']]],
    ['rx:d_SELF', 'rx', 3000, [['hub', 'self']]],
    ['rx:d_LAB', 'rx', 900, [['hub', 'd_LAB']]],
  ], 'LAB 上行扣掉轉送剩 100 B/s（不到門檻）不畫；沒有卡片的那台不畫；依量排序');
  assert.ok(lanes.every((l) => l.level >= 0 && l.level <= 1));
  // 同一對不同種類的轉送合成一條；只有一端有卡片時只畫那一段；量不到門檻的不畫
  const two = M.flowLanes(flowsOf([], [{ from: 'd_A', to: 'd_B', rate: 400, kind: 'media' }, { from: 'd_A', to: 'd_B', rate: 400, kind: 'desk' },
    { from: 'd_A', to: 'd_GONE', rate: 5000, kind: 'exec' }, { from: 'd_C', to: 'd_A', rate: 100, kind: 'exec' }]), keyOf);
  assert.deepEqual(two.map((l) => [l.id, l.rate, l.legs]), [['peer:d_A>d_GONE', 5000, [['d_A', 'hub']]], ['peer:d_A>d_B', 800, [['d_A', 'hub'], ['hub', 'd_B']]]]);
  assert.deepEqual(M.flowLanes(null, keyOf), []);
  // 很多台同時在傳：量大的先畫，合計最多 FLOW_MAX_LEGS 段（電腦之間的一條算兩段；放不下的那條與之後的都不畫）
  const crowd = M.flowLanes(flowsOf(Array.from({ length: 30 }, (_, i) => ({ id: 'd_' + i, up: (i + 1) * 10 * KB, down: 0 })), [{ from: 'd_A', to: 'd_B', rate: 150 * KB, kind: 'desk' }]), keyOf);
  assert.equal(crowd.reduce((n, l) => n + l.legs.length, 0), M.FLOW_MAX_LEGS);
  assert.deepEqual(crowd.slice(0, 17).map((l) => l.id), ['tx:d_29', 'tx:d_28', 'tx:d_27', 'tx:d_26', 'tx:d_25', 'tx:d_24', 'tx:d_23', 'tx:d_22', 'tx:d_21', 'tx:d_20', 'tx:d_19', 'tx:d_18'].slice(0, crowd.length));
  const odd = M.flowLanes(flowsOf(Array.from({ length: 11 }, (_, i) => ({ id: 'd_' + i, up: 0, down: (i + 2) * MB })), [{ from: 'd_A', to: 'd_B', rate: 1 * MB, kind: 'desk' }, { from: 'd_C', to: 'd_D', rate: 900 * KB, kind: 'desk' }]), keyOf);
  assert.deepEqual(odd.map((l) => l.legs.length), [1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1], '第 12、13 段是一條兩段的：放不下就整條不畫，後面的也不畫');
  assert.deepEqual(M.flowLanes(flows, keyOf, null), [], '沒有 Hub 的卡片：不畫');
  assert.deepEqual(M.flowLanes(flows, null), []);
});

test('資料流：量越大帶子走得越快、光束越密；密度在交界附近不來回跳', () => {
  assert.equal(M.FLOW_LOOP_MS, 1200);
  assert.equal(M.flowSpeed(0), 420);
  assert.equal(M.flowSpeed(1), 1300);
  assert.equal(M.flowSpeed(-3), 420);
  assert.equal(M.flowSpeed(9), 1300);
  assert.equal(M.flowPlayback(0), 0.7);
  assert.equal(M.flowPlayback(1), 2.167);
  assert.equal(M.flowPlayback(0.5), Math.round((420 + 440) / 600 * 1000) / 1000);
  assert.deepEqual([0, 0.25, 0.27, 0.5, 0.53, 0.77, 0.8, 1, 7].map((v) => M.flowDensity(v)), [1, 1, 2, 2, 3, 3, 4, 4, 4]);
  assert.equal(M.flowDensity(null), 1);
  // 交界（約 0.26）附近：差不到 0.03 維持原樣，過了才換；一次差兩級的直接換
  assert.equal(M.flowDensity(0.27, 1), 1);
  assert.equal(M.flowDensity(0.3, 1), 2);
  assert.equal(M.flowDensity(0.25, 2), 2);
  assert.equal(M.flowDensity(0.22, 2), 1);
  assert.equal(M.flowDensity(0.6, 1), 3);
  assert.equal(M.flowDensity(0.27, 9), 2, '不認得的目前值當成沒有');
  for (let d = 2; d <= M.FLOW_BEAMS.length; d++) {
    assert.ok(M.flowBrightness(d) > M.flowBrightness(d - 1) && M.flowHitPeak(d) > M.flowHitPeak(d - 1));
  }
  assert.ok(M.flowBrightness(1) > 0.5 && M.flowBrightness(4) === 1 && M.flowHitPeak(4) < 1 && M.flowBrightness(0) === M.flowBrightness(1) && M.flowHitPeak(9) === M.flowHitPeak(4));
});

test('資料流：線道的範圍——裁切框在兩個接點之間，帶子多一個週期、往前走一個週期', () => {
  const P = M.FLOW_PERIOD;
  // 往上（電腦→Hub）
  assert.deepEqual(M.flowLaneBox(400, 20), { up: true, top: 20, height: 380, stripTop: 0, stripHeight: 380 + P, shift: -P });
  // 往下（Hub→電腦）：帶子往上多出一個週期、往下走
  assert.deepEqual(M.flowLaneBox(20, 400), { up: false, top: 20, height: 380, stripTop: -P, stripHeight: 380 + P, shift: P });
  assert.equal(M.flowLaneBox(20, 24), null);
  assert.equal(M.flowLaneBox(null, 20), null);
  assert.equal(M.flowLaneBox(20, NaN), null);
});

/** 帶子走到一圈的比例 f 時，第 o 發的頭在裁切框裡的位置（照 flowLaneBox 的擺法自己算一次；每個週期一個） */
const headsAt = (up, o, f, length) => {
  const P = M.FLOW_PERIOD, out = [];
  for (let k = -4; k <= 4; k++) {
    // 帶子上的位置 s → 裁切框裡的位置 c = s + stripTop + f × shift
    const s = (up ? o : P - o) + k * P;
    out.push(s + (up ? 0 : -P) + f * (up ? -P : P));
  }
  return out;
};

test('資料流：帶子的圖樣——幾發光束、頭亮尾淡、每個週期重複，往下的上下顛倒', () => {
  const P = M.FLOW_PERIOD;
  for (const up of [true, false]) {
    for (let d = 1; d <= M.FLOW_BEAMS.length; d++) {
      const s = M.flowStripStyle(up, d);
      const layers = s.image.split(/, (?=radial-gradient|linear-gradient)/);
      assert.equal(layers.length, d + 1);
      assert.equal(layers.filter((l) => l.startsWith('radial-gradient')).length, d);
      assert.ok(layers[d].startsWith('linear-gradient(to bottom, transparent 0, '), layers[d]);
      assert.equal(s.size.split(', ').length, d + 1);
      assert.equal(s.position.split(', ').length, d + 1);
      assert.ok(s.size.endsWith(M.FLOW_BEAM_WIDTH + 'px ' + P + 'px') && s.size.startsWith(M.FLOW_GLOW + 'px ' + P + 'px'));
      assert.ok(s.position.endsWith((M.FLOW_GLOW - M.FLOW_BEAM_WIDTH) / 2 + 'px 0'));
      // 色標的位置由小到大、都在一個週期裡
      const at = [...layers[d].matchAll(/ (\d+(?:\.\d+)?)px/g)].map((m) => Number(m[1]));
      assert.ok(at.length === d * 5 + 1 && at.every((v, i) => v >= 0 && v <= P && (i === 0 || v >= at[i - 1])), layers[d]);
      assert.ok(!/[<>"']/.test(s.image + s.size + s.position));
    }
  }
  // 往上：頭在上（位置 8）、拖尾往下到 54；往下：整個顛倒，頭在下（720 − 8）
  assert.ok(M.flowStripStyle(true, 1).image.includes('transparent 8px, var(--head) 8px, var(--head) 11px, var(--c) 11px, transparent 54px, transparent 720px'));
  assert.ok(M.flowStripStyle(false, 1).image.includes('transparent 666px, var(--c) 709px, var(--head) 709px, var(--head) 712px, transparent 712px, transparent 720px'));
  assert.ok(M.flowStripStyle(true, 1).image.startsWith('radial-gradient(circle at 4.5px 9.5px, var(--c) 0, transparent 4.5px), '));
  assert.ok(M.flowStripStyle(false, 1).image.startsWith('radial-gradient(circle at 4.5px 710.5px, var(--c) 0, transparent 4.5px), '));
  // 光束之間不重疊（含接回下一個週期的地方），頭上的光點不被週期的邊切掉
  const bars = M.FLOW_BEAMS.map(([o, len]) => [o, o + len]).sort((x, y) => x[0] - y[0]);
  bars.forEach((b, i) => {
    assert.ok(b[0] - M.FLOW_GLOW / 2 + 1.5 >= 0 && b[1] <= P - 8, JSON.stringify(b));
    if (i) assert.ok(b[0] - bars[i - 1][1] >= 40, '兩發之間要有空隙：' + JSON.stringify(bars));
  });
  assert.equal(M.flowStripStyle(true, 0).image, M.flowStripStyle(true, 1).image);
  assert.equal(M.flowStripStyle(true, 99).image, M.flowStripStyle(true, M.FLOW_BEAMS.length).image);
});

test('資料流：抵達的時刻——光束的頭到終點（往上是上緣、往下是下緣）的那一刻', () => {
  for (const up of [true, false]) {
    for (const length of [40, 133, 380, 720, 1999]) {
      for (let d = 1; d <= M.FLOW_BEAMS.length; d++) {
        const at = M.flowArrivals(up, length, d);
        assert.equal(at.length, d);
        assert.ok(at.every((v, i) => v >= 0 && v < 1 && (i === 0 || v >= at[i - 1])), JSON.stringify(at));
        const goal = up ? 0 : length;
        // 每一發在某個抵達的時刻剛好到終點；每個抵達的時刻都有一發到
        for (const [o] of M.FLOW_BEAMS.slice(0, d)) {
          assert.ok(at.some((f) => headsAt(up, o, f, length).some((c) => Math.abs(c - goal) < 0.2)), [up, length, d, o, at].join(' '));
        }
        for (const f of at) {
          assert.ok(M.FLOW_BEAMS.slice(0, d).some(([o]) => headsAt(up, o, f, length).some((c) => Math.abs(c - goal) < 0.2)), [up, length, d, f].join(' '));
        }
      }
    }
  }
  // 電腦之間的兩段同一個時間：上一段的光束到 Hub（上緣）的那一刻，下一段的同一發剛好從 Hub（上緣）出發
  for (const [o] of M.FLOW_BEAMS) {
    const f = M.flowArrivals(true, 300, M.FLOW_BEAMS.length).find((v) => headsAt(true, o, v, 300).some((c) => Math.abs(c) < 0.2));
    assert.ok(headsAt(false, o, f, 500).some((c) => Math.abs(c) < 0.2), String(o));
  }
});

test('資料流：抵達的閃光——到的那一刻最亮、之後直線變暗，頭尾接得起來', () => {
  const lerp = (frames, t) => {
    for (let i = 1; i < frames.length; i++) {
      const a = frames[i - 1], b = frames[i];
      if (t <= b.offset) return a.offset === b.offset ? b.v : a.v + (b.v - a.v) * (t - a.offset) / (b.offset - a.offset);
    }
    return frames[frames.length - 1].v;
  };
  const exact = (at, w, t) => Math.max(0, ...at.map((x) => { const d = (((t - x) % 1) + 1) % 1; return d < w ? 1 - d / w : 0; }));
  assert.deepEqual(M.flowPulse([]), [{ offset: 0, v: 0 }, { offset: 1, v: 0 }]);
  assert.deepEqual(M.flowPulse(null), [{ offset: 0, v: 0 }, { offset: 1, v: 0 }]);
  for (const [at, w] of [[[0.25], 0.2], [[0.9], 0.3], [[0.1, 0.2], 0.3], [[0, 0.5], 0.34], [[0.0111, 0.2194, 0.5528, 0.7333], 0.34], [[0.98, 0.99], 0.5]]) {
    const frames = M.flowPulse(at, w);
    assert.ok(frames[0].offset === 0 && frames[frames.length - 1].offset === 1 && frames[0].v === frames[frames.length - 1].v, JSON.stringify(frames));
    assert.ok(frames.every((f, i) => f.v >= 0 && f.v <= 1 && f.offset >= 0 && f.offset <= 1 && (i === 0 || f.offset >= frames[i - 1].offset)), JSON.stringify(frames));
    for (const x of at) assert.equal(lerp(frames, x), 1, '抵達的那一刻最亮');
    // 關鍵影格之間直線內插出來的就是原本的曲線（亮起來的那 0.002 圈除外）
    for (let i = 0; i < 500; i++) {
      const t = i / 500;
      if (at.some((x) => { const d = (((x - t) % 1) + 1) % 1; return d > 0 && d < 0.004; })) continue;
      assert.ok(Math.abs(lerp(frames, t) - exact(at, w, t)) < 0.02, [JSON.stringify(at), w, t, lerp(frames, t), exact(at, w, t)].join(' '));
    }
  }
  // 預設的長度；太長、太短的收進範圍
  assert.deepEqual(M.flowPulse([0.5]), M.flowPulse([0.5], M.FLOW_HIT_SPAN));
  assert.deepEqual(M.flowPulse([0.5], 5), M.flowPulse([0.5], 0.9));
  assert.deepEqual(M.flowPulse([0.5], 0), M.flowPulse([0.5], 0.02));
});

test('資料流：每條線道從帶子上固定的地方開始，各條不一樣', () => {
  const a = M.flowPhase('tx:d_A'), b = M.flowPhase('rx:d_A'), c = M.flowPhase('peer:d_A>d_B');
  assert.ok([a, b, c].every((v) => v >= 0 && v < 1));
  assert.ok(a !== b && b !== c && a !== c);
  assert.equal(M.flowPhase('tx:d_A'), a);
});

test('資料流：兩端與中間的卡片都捲出面板才不發', () => {
  assert.equal(M.flowSegmentSeen([true, false, false], 0, 2), true);
  assert.equal(M.flowSegmentSeen([false, false, false], 0, 2), false);
  assert.equal(M.flowSegmentSeen([false, undefined, false], 2, 0), true, '還沒量到的當成看得到');
  assert.equal(M.flowSegmentSeen([false, true, false, false], 2, 3), false);
  assert.equal(M.flowSegmentSeen([true], 0, 5), false, '位置不在軌上');
  assert.equal(M.flowSegmentSeen(null, 0, 1), true);
});

test('資料流：樣式和規則一致，monitorflow.js 不讀版面、不輪詢、循環的動畫只有帶子與閃光', () => {
  const css = readFileSync(path.join(webDir, 'monitor.css'), 'utf8');
  const rule = (sel) => { const m = new RegExp('\\n' + sel.replace(/[.:]/g, '\\$&') + ' \\{([^}]*)\\}').exec(css); assert.ok(m, sel); return m[1]; };
  assert.ok(new RegExp('width: ' + M.FLOW_GLOW + 'px;').test(rule('.mon-lane')) && /overflow: clip; visibility: hidden;/.test(rule('.mon-lane')), '裁切框自己不畫、不佔圖層');
  assert.ok(new RegExp('width: ' + M.FLOW_GLOW + 'px;').test(rule('.mon-strip')) && /background-repeat: repeat-y; visibility: visible; will-change: transform;/.test(rule('.mon-strip')),
    '帶子帶 will-change（只在有傳輸時存在）：倍速改過之後圖層不靠重疊留著');
  assert.ok(/opacity: 0;/.test(rule('.mon-hitbox')), '閃光平常看不到');
  // 溝槽在清單的最右邊（2026-12-19 使用者要求）：清單右邊留 20px，軌、接點、線道、閃光都從右緣定位（清單出現捲軸時跟著內容區的右緣走）
  assert.ok(/padding-right: 20px;/.test(rule('.mon-flow .mon-list')) && !/padding-left/.test(rule('.mon-flow .mon-list')));
  for (const sel of ['.mon-flows', '.mon-rail', '.mon-port', '.mon-port::before', '.mon-lane', '.mon-hitbox', '.mon-hitbox::after']) {
    assert.ok(/[; ]right: -?\d+(px)?;/.test(rule(sel)) && !/[; ]left:/.test(rule(sel)), sel + '：從右緣定位');
  }
  assert.ok(/left: 0; right: 20px;/.test(rule('.mon-hitbox::before')) && /inset -14px 0 16px -9px/.test(rule('.mon-hitbox::before')), '卡片的閃光：溝槽那 20px 不蓋、亮的是右緣');
  for (const sel of ['.mon-lane', '.mon-strip', '.mon-hitbox', '.mon-hitbox::before', '.mon-hitbox::after', '.mon-flows', '.mon-rail', '.mon-port', '.mon-port::before']) {
    const body = sel === '.mon-strip' ? rule(sel).replace('will-change: transform;', '') : rule(sel);
    assert.ok(!/will-change|filter|animation|transition|translate3d|translateZ/.test(body), sel + '：圖層只在動畫播的時候才有、不用濾鏡');
  }
  const js = readFileSync(path.join(webDir, 'monitorflow.js'), 'utf8');
  const code = js.replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '');
  assert.ok(!/innerHTML|outerHTML|insertAdjacentHTML|document\.write/.test(code));
  assert.ok(!/setInterval|setTimeout|onfinish|addEventListener|getAnimations|getBoundingClientRect|getComputedStyle|scrollHeight|clientHeight/.test(code), '不輪詢、不聽事件、對帳時不讀版面');
  // 接點方框的位置跟著 PORT_DY（方框 9px、中心對準接點）
  const dy = Number(/const PORT_DY = (\d+);/.exec(code)[1]);
  assert.equal(Number(/top: (\d+)px/.exec(rule('.mon-hitbox::after'))[1]), dy - 4);
  // 無限循環的動畫只有兩個：帶子（transform）與閃光（opacity）；其餘是有限長度的淡入淡出（opacity）
  assert.equal((code.match(/iterations: Infinity/g) || []).length, 2);
  assert.equal((code.match(/\.animate\(/g) || []).length, 4);
  const props = [...code.matchAll(/\.animate\(\[\{ (\w+):/g)].map((m) => m[1]).sort();
  assert.deepEqual(props, ['opacity', 'opacity', 'transform']);
  assert.ok(/\(\{ offset: f\.offset, opacity: /.test(code), '閃光的關鍵影格只有 opacity');
});
