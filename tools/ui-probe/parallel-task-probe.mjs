// 獨立支線的真實網頁傳輸探針：本機 Chrome＋Go transport-hub.js＋假 WebSocket，不連正式服務。
import { chromium } from 'playwright';
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import * as LF from './live-fixtures.mjs';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const out = '/tmp/myriagent-parallel-browser';
fs.mkdirSync(out, { recursive: true });
const origin = 'https://parallel.probe.local';
const mime = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.woff2': 'font/woff2' };
const now = Date.now(), parent = LF.CONV.codex, child = LF.convId(80);
const browser = await chromium.launch({ channel: 'chrome', headless: true });
try {
  for (const width of [1440, 390]) {
    const context = await browser.newContext({ viewport: { width, height: 900 }, reducedMotion: 'reduce', locale: 'zh-TW' });
    const page = await context.newPage(), commands = [], errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    const base = LF.liveList(now).find((c) => c.id === parent);
    const source = { ...base, running: true, waiting: false, title: '主線持續工作' };
    const branch = { ...source, id: child, running: false, title: '支線：進度整理' };
    await page.route(origin + '/**', async (route) => {
      const u = new URL(route.request().url());
      if (u.pathname === '/api/v1/auth/me') return route.fulfill({ json: { userName: 'admin', role: 'owner', defaultPassword: false } });
      if (u.pathname.startsWith('/api/')) return route.fulfill({ json: {} });
      const name = u.pathname === '/app/' ? 'index.html' : u.pathname.startsWith('/app/') ? u.pathname.slice(5) : u.pathname.slice(1);
      const file = name === 'transport-hub.js' ? path.join(root, 'internal/hubserver/wwwroot/transport-hub.js') : path.join(root, 'web', name);
      if (!fs.existsSync(file) || !fs.statSync(file).isFile()) return route.fulfill({ status: 404, body: '' });
      let body = fs.readFileSync(file);
      if (name === 'index.html') body = Buffer.from(body.toString().replace('<script type="module" src="app.js"></script>', '<script src="/transport-hub.js"></script><script type="module" src="app.js"></script>'));
      return route.fulfill({ contentType: mime[path.extname(name)] || 'application/octet-stream', body });
    });
    await page.routeWebSocket('wss://parallel.probe.local/ws/v1/browser', (ws) => {
      const push = (msg) => ws.send(JSON.stringify({ t: 'msg', m: 'Msg', d: msg }));
      ws.onMessage((raw) => {
        const frame = JSON.parse(String(raw));
        if (frame.t !== 'call') return;
        ws.send(JSON.stringify({ t: 'ret', id: frame.id, d: { accepted: true } }));
        if (frame.m !== 'Cmd') return;
        const { cmd, commandId } = frame.d;
        commands.push(cmd);
        if (cmd.cmd === 'ready') {
          const init = LF.liveBrowserInit(now, { conversations: [source], layout: { panes: [{ id: 'p1', tabs: [parent], active: parent }], focusedPane: 'p1', view: 'chat' } });
          init.parallelTasks = true; init.fullContextHandoff = true;
          init.settings = { ...init.settings, notifications: false, voiceNotifications: false };
          push(init);
        }
        if (cmd.cmd === 'open') {
          const isSource = cmd.conversationId === parent;
          push(LF.conversationMessage(now, cmd.conversationId, isSource ? source.title : branch.title, {
            header: { provider: 'Codex', accountId: source.accountId, running: isSource, steer: true, explicitSendModes: true, parallelTasks: true },
            items: [{ id: 'u1', kind: 'User', status: 'Done', time: now, seq: 1, html: '<p>整理目前進度</p>' },
              { id: 'a1', kind: 'Assistant', status: isSource ? 'Running' : 'Done', time: now, seq: 2, html: isSource ? '<p>主線持續工作</p>' : '<p>支線獨立整理完成</p>' }],
          }));
        }
        if (cmd.cmd === 'parallelTask') {
          push({ type: 'parallelTaskCreated', conversationId: parent, childConversationId: child, text: cmd.text });
          setTimeout(() => {
            push({ type: 'conversations', items: [source, branch] });
            push({ type: 'item', conversationId: parent, item: { id: 'parallel-done', seq: 3, kind: 'Notice', html: '支線任務已完成，結果在支線分頁。', noticeKind: 'parallelTask', parallelTask: { conversationId: child, status: 'completed' } } });
          }, 100);
          push({ type: 'commandResult', commandId, state: 'done', code: '', message: '' });
        }
      });
    });
    await page.goto(origin + '/app/');
    const input = page.locator(`.conv[data-conv="${parent}"] textarea`).first();
    await input.waitFor({ state: 'visible' });
    await input.fill('不要影響主線，請獨立整理目前進度');
    await input.press('Enter');
    const button = page.getByRole('button', { name: '交給新代理', exact: true });
    await button.waitFor({ state: 'visible' });
    assert.equal(await button.isEnabled(), true);
    const bounds = await button.boundingBox();
    assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= width, '支線按鈕必須在視窗內');
    await page.screenshot({ path: path.join(out, `choice-${width}.png`) });
    await button.click();
    await page.locator(`.conv[data-conv="${child}"]`).waitFor({ state: 'visible' });
    const sent = commands.filter((m) => m.cmd === 'parallelTask');
    assert.equal(sent.length, 1); assert.equal(sent[0].conversationId, parent);
    assert.equal(commands.some((m) => m.cmd === 'stop' || (m.cmd === 'send' && m.sendMode === 'steer')), false);
    await page.screenshot({ path: path.join(out, `child-${width}.png`) });
    assert.deepEqual(errors, []);
    console.log(`${width}px：可選支線、只送一次獨立指令、新分頁開啟、沒有主線停止或引導`);
    await context.close();
  }
} finally { await browser.close(); }
