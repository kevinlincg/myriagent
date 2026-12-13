// Ivy 管理只經宿主傳輸，不直連 iMac 或嵌入遠端頁面。
import { h } from './util.js';
import { state, post, peerId, on, onHostMessage } from './store.js';
import { openDialog, confirmDialog, toast } from './ui.js';
import * as R from './ivyrules.js';
let root, select, banner, body, refreshButton, addButton, updated;
let shown = false, selected = '', snapshot = null, receivedAt = 0, capabilities = {}, pending = null, actionPending = null, timer, deadline, activeTab = 'overview', detailDialog = null;
let error = '', unknownAction = false, nextJob = ''; 
const fmtTime = t => Number.isFinite(t) ? new Date(t * 1000).toLocaleString('zh-TW', { hour12: false }) : '—';
const button = (label, fn, cls = '') => h('button', { type: 'button', class: `btn sm ${cls}`, text: label, onClick: fn });
const tag = text => h('span', { class: 'ivy-tag', text });
const pre = text => h('pre', { class: 'ivy-pre', text: text == null ? '' : typeof text === 'string' ? text : JSON.stringify(text, null, 2) });
const empty = text => h('p', { class: 'ivy-empty', text });
const device = () => R.devicesOf(state.remote).find(d => d.id === selected);
const live = () => state.ready && (!state.connection || state.connection.state === 'online') && !!device()?.online;
const allowed = () => shown && !document.hidden && !unknownAction && R.canControl({ capabilities, online: live(), receivedAt, busy: !!actionPending || !!pending });
const panel = (title, ...children) => h('section', { class: 'ivy-panel' }, h('h2', { text: title }), ...children);
export function initIvy(container) {
  root = container;
  select = h('select', { class: 'ivy-device', 'aria-label': 'Ivy 所在電腦', onChange: () => chooseDevice(select.value) });
  updated = h('span', { class: 'ivy-updated', text: '尚未讀取' });
  refreshButton = button('重新整理', () => { error = ''; read('data', '', true); });
  addButton = button('建立任務', createJob, 'primary');
  banner = h('div', { class: 'ivy-banner', role: 'status', 'aria-live': 'polite' });
  body = h('div', { class: 'ivy-content' });
  const nav = h('nav', { class: 'ivy-tabs', 'aria-label': 'Ivy 管理內容' });
  for (const [id, label] of [['overview', '總覽'], ['jobs', '任務'], ['approvals', '核准'], ['activity', '活動紀錄']]) nav.append(h('button', { type: 'button', class: 'ivy-tab', 'aria-pressed': id === activeTab, text: label, dataset: { tab: id }, onClick: () => { activeTab = id; render(); if (id === 'activity') read('activity'); } }));
  root.append(h('div', { class: 'ivy-inner' }, h('header', { class: 'ivy-head' }, h('div', { class: 'ivy-brand' }, h('span', { class: 'ivy-avatar', text: 'I' }), h('div', {}, h('h1', { text: 'Ivy 工作控制台' }), h('p', { text: '查看艾薇的任務與核准事項' }))), h('div', { class: 'ivy-toolbar' }, select, refreshButton, addButton)), banner, h('div', { class: 'ivy-meta' }, updated, h('span', { text: '顯示中每 5 秒更新' })), nav, body));
  on('remote-changed', () => { const before = selected; devices(); if (shown && selected !== before) read('data'); else if (shown) render(); });
  on('hub-live', online => { if (!online) capabilities = {}; if (shown) { render(); if (online) read('data'); } });
  document.addEventListener('visibilitychange', () => { if (shown && !document.hidden) read('data'); });
  onHostMessage(onMessage); devices(); render();
}
function devices() {
  if (!select) return;
  const rows = R.devicesOf(state.remote), next = R.defaultDevice(rows, selected);
  if (next !== selected) reset(next);
  select.replaceChildren(...rows.map(d => h('option', { value: d.id, text: `${d.name || d.signedName || '未命名電腦'}${d.online ? '' : ' · 離線'}` })));
  select.value = selected; select.disabled = !rows.length || !!actionPending;
}
function reset(id) { selected = id; snapshot = null; receivedAt = 0; capabilities = {}; pending = null; error = ''; clearTimeout(deadline); unknownAction = false; detailDialog?.close(); detailDialog = null; }
function chooseDevice(id) { if (actionPending) return; reset(id); render(); read('data'); }
export function onShown() { shown = true; devices(); render(); read('data'); clearInterval(timer); timer = setInterval(() => { if (shown && !document.hidden) { renderStatus(); if (!detailDialog) read(activeTab === 'activity' ? 'activity' : 'data'); } }, 5000); }
export function onHidden() { shown = false; clearInterval(timer); timer = null; detailDialog?.close(); detailDialog = null; }
export function afterInit() { pending = null; clearTimeout(deadline); if (actionPending) { actionPending = null; unknownAction = true; error = R.errorText('unknown'); } capabilities = {}; detailDialog?.close(); detailDialog = null; devices(); if (shown) { render(); read('data'); } }
function read(resource, jobId = '', acknowledge = false) {
  if (!shown || document.hidden || pending || actionPending || !selected || !live()) { renderStatus(); return false; }
  const id = peerId(); pending = { id, deviceId: selected, resource, jobId, acknowledge };
  const msg = { cmd: 'ivyRead', deviceId: selected, resource, days: resource === 'activity' ? 7 : 1 }; if (jobId) msg.jobId = jobId;
  const sentId = post(msg); if (!sentId) { pending = null; error = '目前沒有連線，讀取請求未送出。'; render(); return false; } pending.id = sentId; renderStatus(); deadline = setTimeout(() => { if (pending?.id === sentId) { pending = null; error = '讀取逾時，請重新整理。'; render(); } }, 20000); return true;
}
function onMessage(m) {
  if (!root) return;
  if (m.type === 'ivyData' && R.belongs(pending, m, selected)) {
    const req = pending; pending = null; clearTimeout(deadline);
    if (m.error) { error = R.errorText(m.errorCode || m.error); capabilities = {}; render(); return; }
    if (!unknownAction || req.acknowledge) error = ''; capabilities = m.capabilities || capabilities;
    if (req.resource === 'data') { snapshot = { ...m.data, activity: snapshot?.activity }; receivedAt = Date.now(); if (req.acknowledge) unknownAction = false; render(); if (nextJob) { const jobId = nextJob; nextJob = ''; read('job', jobId); } }
    else if (req.resource === 'activity') { if (!snapshot) snapshot = {}; snapshot.activity = m.data; render(); }
    else if (req.resource === 'job') showDetail(m.data);
    else if (req.resource === 'diff') { const target = detailDialog?.card.querySelector('.ivy-full-diff'); if (target) { target.replaceChildren(pre(m.data?.diff ?? m.data)); target.dataset.loaded = 'true'; if (m.data?.truncated) target.prepend(h('p', { class: 'ivy-warning', text: '差異超過顯示上限，請從 Ivy 原有介面檢查完整內容；此處不開放推送。' })); for (const b of detailDialog.card.querySelectorAll('[data-ivy-action="push"], [data-ivy-action="fixerPush"]')) b.dataset.valid = String(typeof m.data?.diff === 'string' && m.data.truncated === false && b.dataset.reviewable === 'true'); } }
    if (nextJob && !pending && req.resource !== 'data') read('data');
    renderStatus();
  } else if (m.type === 'ivyResult' && R.belongs(actionPending, m, selected)) {
    actionPending = null; clearTimeout(deadline);
    if (m.error || m.data?.ok === false) { error = m.error ? R.errorText(m.errorCode || m.error) : m.data.msg || '操作未完成。'; unknownAction = true; }
    else { toast(m.data?.msg || 'Ivy 已接受操作'); error = ''; }
    detailDialog?.close(); detailDialog = null; render(); if (!unknownAction) read('data');
  } else if (m.type === 'commandResult') {
    const req = pending?.id === m.commandId ? pending : actionPending?.id === m.commandId ? actionPending : null;
    if (!req || !['rejected', 'unknown'].includes(m.state || m.status)) return;
    const isAction = req === actionPending; if (isAction) { actionPending = null; unknownAction = (m.state || m.status) === 'unknown'; } else pending = null;
    clearTimeout(deadline); error = R.errorText(m.message || m.code || 'unknown'); capabilities = {}; render();
  }
}
function renderStatus() {
  if (!root) return;
  refreshButton.disabled = !live() || !!pending || !!actionPending; addButton.disabled = !allowed(); select.disabled = !select.options.length || !!actionPending;
  const stale = receivedAt && Date.now() - receivedAt >= R.SNAPSHOT_MAX_AGE;
  banner.textContent = error || (unknownAction ? R.errorText('unknown') : '') || (!selected ? '尚未配對電腦，請先設定多電腦同步。' : !live() ? '這台電腦目前離線，顯示的是上次收到的資料。' : pending ? '正在讀取 Ivy…' : actionPending ? '正在等待操作結果，請勿重複送出。' : capabilities.enabled !== true ? 'Ivy 尚未啟用。請在 iMac 開啟 Ivy 整合後重新整理。' : stale ? '資料已過期，重新整理後才能操作。' : capabilities.control !== true ? '目前為唯讀模式；操作權限由 iMac 的 Ivy 整合設定管理。' : '已連線 · 管理操作會先顯示確認內容。');
  banner.dataset.tone = error || !live() ? 'warning' : capabilities.control ? 'ok' : 'neutral';
  updated.textContent = receivedAt ? `更新於 ${new Date(receivedAt).toLocaleTimeString('zh-TW', { hour12: false })}${stale ? ' · 已過期' : ''}` : '尚未讀取';
  for (const el of [root, detailDialog?.card]) if (el) for (const b of el.querySelectorAll('[data-ivy-action]')) b.disabled = !allowed() || b.dataset.valid === 'false';
}
function render() {
  if (!body) return;
  for (const b of root.querySelectorAll('[data-tab]')) b.setAttribute('aria-pressed', String(b.dataset.tab === activeTab)); body.replaceChildren();
  if (!snapshot) { body.append(h('div', { class: 'ivy-welcome' }, h('div', { class: 'ivy-emblem', text: 'I' }), h('h2', { text: '艾薇的工作，都在這裡' }), empty('選擇 Ivy 所在的電腦，即可查看任務、活動與待核准事項。'))); renderStatus(); return; }
  const s = R.summaryOf(snapshot);
  if (activeTab === 'overview') overview(s);
  if (activeTab === 'jobs') { const p = panel(`任務（${s.jobs.length}）`, empty('點選任務查看差異、檢查結果與可執行的操作。')); p.append(...(s.jobs.length ? s.jobs.slice(0, 100).map(jobRow) : [empty('還沒有任務。')])); body.append(p); }
  if (activeTab === 'approvals') approvals(s.writes);
  if (activeTab === 'activity') activity();
  renderStatus();
}
function overview(s) {
  const k = snapshot.kpi || {};
  body.append(h('div', { class: 'ivy-kpis' }, ...[['執行中的任務', s.active], ['待核准', s.pending], ['今日回覆', k.answered ?? '—'], ['工具呼叫', k.tool_calls ?? '—']].map(([label, value]) => h('div', { class: 'ivy-kpi' }, h('strong', { text: String(value) }), h('span', { text: label })))));
  const facts = h('dl', { class: 'ivy-facts' });
  for (const [label, value] of [['所在電腦', device()?.name || device()?.signedName], ['模型', s.status.model], ['執行方式', s.status.llm], ['啟動時間', fmtTime(s.status.started)], ['寫入權限', s.status.writes], ['私訊規則', s.status.dm], ['程式庫', s.status.repos == null ? null : `${s.status.repos} 個`]]) if (value != null) facts.append(h('dt', { text: label }), h('dd', { text: String(value) }));
  const accounts = h('div', { class: 'ivy-accounts' }, ...(s.accounts.length ? s.accounts.map(a => h('div', { class: 'ivy-account' }, h('strong', { text: a.name || '預設帳號' }), tag(a.available ? '未在冷卻期' : '冷卻中'), a.preferred ? h('small', { text: '優先使用' }) : null, !a.available && a.cooldown_until ? h('small', { text: `恢復於 ${fmtTime(a.cooldown_until)}` }) : null)) : [empty('Ivy 未提供帳號摘要。')]));
  body.append(h('div', { class: 'ivy-columns' }, panel('服務資訊', facts), panel('Claude Code 帳號', accounts)));
  const fixer = s.status.fixer || {}, fx = panel('自動修復', h('p', { text: `${fixer.on ? '已啟用' : '未啟用'} · 等待 ${fixer.queued || 0} 件${fixer.running ? ' · 正在執行' : ''}` }));
  for (const f of Array.isArray(fixer.runs) ? fixer.runs.slice(0, 6) : []) { const row = h('div', { class: 'ivy-row' }, h('span', { text: `${f.repo || f.job || f.id || '修復工作'} · ${R.statusLabel(f.outcome || f.status)}` })); if (/^[a-f0-9]{8}$/.test(f.job || f.id || '')) { const a = h('div', { class: 'ivy-actions' }); a.append(button('查看並處理', () => refreshJob(f.job || f.id)));  row.append(a); } fx.append(row); }
  body.append(fx);
  const rows = s.jobs.filter(j => ['working', 'review', 'pending', 'pushing', 'landing', 'verifying', 'land_failed'].includes(j.status)).slice(0, 5), work = panel('需要留意的任務'); work.append(...(rows.length ? rows.map(jobRow) : [empty('目前沒有執行中或待處理的任務。')])); body.append(work);
}
function jobRow(j) { return h('button', { type: 'button', class: 'ivy-job', onClick: () => refreshJob(j.id) }, h('div', { class: 'ivy-job-top' }, h('strong', { text: j.repo || '未指定專案' }), tag(R.statusLabel(j.status)), h('span', { class: 'ivy-id', text: j.id })), h('p', { text: j.task || '未提供任務內容' }), h('small', { text: [j.where, fmtTime(j.created), j.checks_total ? `檢查 ${j.checks_ok}/${j.checks_total}` : ''].filter(Boolean).join(' · ') })); }
function approvals(rows) {
  const p = panel(`寫入核准（${rows.filter(w => w.status === 'pending').length} 件待處理）`);
  for (const w of rows.slice(0, 100)) { const card = h('article', { class: 'ivy-approval' }, h('div', { class: 'ivy-job-top' }, h('strong', { text: w.cluster || w.id }), tag(R.statusLabel(w.status))), pre(w.command), h('p', { text: w.reason || '' }), h('small', { text: `有效期限：${fmtTime(w.expires)}${w.who ? ` · ${w.who}` : ''}` })); if (w.result) card.append(pre(w.result)); if (w.status === 'pending') { if (w.command_redacted) card.append(h('p', { class: 'ivy-warning', text: '指令含隱藏的敏感內容，請使用 Ivy 原有核准管道確認。' })); const payload = { commandDigest: w.commandDigest, command: w.command, expires: w.expires }; card.append(h('div', { class: 'ivy-actions' }, actionButton('同意執行', 'approve', w.id, payload, `${w.cluster || ''}\n${w.command}\n${w.reason || ''}`, R.writeAllowed(w)), actionButton('拒絕', 'denyWrite', w.id, payload, `拒絕這項寫入申請：\n${w.command}`, R.writeAllowed(w)))); } p.append(card); }
  if (!rows.length) p.append(empty('目前沒有寫入申請。')); body.append(p);
}
function activity() {
  const rows = snapshot.activity?.events || snapshot.events || [], p = panel('最近 7 天的活動', h('p', { class: 'ivy-caption', text: snapshot.activity?.truncated ? `僅顯示最近 ${snapshot.activity.returnedEvents || rows.length} 筆，共 ${snapshot.activity.totalEvents || '較多'} 筆紀錄。` : snapshot.activity ? '依 Ivy 提供的活動紀錄顯示。' : '先顯示已載入的摘要，正在讀取完整紀錄。' }));
  for (const e of rows.slice(0, 100)) { const d = h('details', { class: 'ivy-event' }, h('summary', {}, h('time', { text: fmtTime(e.t) }), h('span', { text: e.who || 'Ivy' }), tag(R.statusLabel(e.outcome)), h('span', { class: 'ivy-event-title', text: e.text || e.kind || '活動' }))); if (e.reply) d.append(pre(e.reply)); if (e.reason) d.append(h('p', { text: e.reason })); if (e.tools?.length) d.append(h('p', { text: e.tools.map(t => t.tool).join('、') })); p.append(d); }
  if (!rows.length) p.append(empty('這段時間沒有活動紀錄。')); body.append(p);
}
function actionButton(label, action, jobId, payload, description, valid = true) { const b = button(label, () => act(action, jobId, payload, description), ['push', 'approve', 'start', 'fixerPush'].includes(action) ? 'primary' : ''); b.dataset.ivyAction = action; b.dataset.valid = String(valid); b.disabled = !allowed() || !valid; return b; }
async function act(action, jobId, payload, description) {
  if (!allowed()) return;
  const target = selected, result = await confirmDialog({ title: `確認${({ new: '建立任務', start: '開工', push: '推送', approve: '執行寫入' })[action] || 'Ivy 操作'}`, message: description, detail: `電腦：${device()?.name || device()?.signedName || target}\n由 Ivy 按現有規則執行，結果會記錄在活動中。`, confirmLabel: '確認送出', cancelLabel: '返回檢查', danger: ['push', 'approve', 'drop', 'reland', 'fixerPush'].includes(action) });
  if (!result.ok || selected !== target || !allowed()) return;
  const id = peerId(); actionPending = { id, deviceId: target }; error = '';
  const msg = { cmd: 'ivyAction', deviceId: target, action, body: payload }; if (jobId) msg.jobId = jobId;
  const sentId = post(msg); if (!sentId) { actionPending = null; error = '目前沒有連線，操作未送出。'; render(); return; } actionPending.id = sentId; renderStatus(); clearTimeout(deadline); deadline = setTimeout(() => { if (actionPending?.id === sentId) { actionPending = null; unknownAction = true; error = R.errorText('unknown'); render(); } }, 45000);
}
function refreshJob(id) { nextJob = id; if (!pending) read('data', '', true); }
function showDetail(j) {
  if (!j || !shown) return;
  detailDialog?.close();
  const content = h('div', { class: 'ivy-detail' }, button('重新讀取任務', () => refreshJob(j.id)), h('div', { class: 'ivy-job-top' }, tag(R.statusLabel(j.status)), h('span', { class: 'ivy-id', text: j.id })), h('p', { class: 'ivy-task', text: j.task || '' }));
  if (j.stuck) content.append(h('p', { class: 'ivy-warning', text: j.stuck })); if (j.push_to) content.append(h('p', { text: j.push_to })); if (j.head_sha) content.append(h('p', { class: 'ivy-id', text: `審查版本：${j.head_sha}` })); if (j.result) content.append(panel('執行結果', pre(j.result)));
  const checks = j.checks || j.extra?.checks; if (checks?.length) content.append(panel('驗證結果', ...checks.map(c => h('p', { text: `${c.name || c.kind || c.id || '檢查'} · ${c.verdict || ''}${c.summary ? ` · ${c.summary}` : ''}` }))));
  const diffBox = h('div', { class: 'ivy-full-diff' }, empty('尚未讀取完整差異。')); content.append(button('查看完整差異', () => read('diff', j.id)), diffBox);
  const row = h('div', { class: 'ivy-actions' }); for (const a of R.jobActions(j)) { const b = actionButton(a.label, a.action, j.id, a.body, `${j.repo || ''} / ${j.id}\n${j.task || ''}\n${j.head_sha || ''}`, a.requires && a.action !== 'push'); b.dataset.reviewable = String(a.requires && !j.truncated); row.append(b); } content.append(row);
  if (j.status === 'review') { const instructions = h('textarea', { class: 'ivy-input', rows: 4, placeholder: '描述需要修改或接續的工作…', 'aria-label': '接續工作的說明' }); content.append(h('label', { class: 'ivy-field' }, h('span', { text: '補充要求' }), instructions)); const b = button('請 Ivy 繼續', () => { if (instructions.value.trim()) act('continue', j.id, { instructions: instructions.value.trim(), version: j.version, head_sha: j.head_sha }, instructions.value.trim()); }); b.dataset.ivyAction = 'continue'; b.dataset.valid = 'false'; instructions.addEventListener('input', () => { b.dataset.valid = String(!!instructions.value.trim()); renderStatus(); }); content.append(b); }
  const fixActions = h('div', { class: 'ivy-actions' });
  fixActions.append(actionButton('請修復員重試', 'fixerRetry', j.id, { version: j.version }, `重試任務 ${j.repo || j.id}`, Number.isInteger(j.version)));
  if (j.status === 'review' && j.head_sha) { const push = actionButton('由修復員推送', 'fixerPush', j.id, { head_sha: j.head_sha }, `由修復員推送 ${j.repo || j.id}\n版本：${j.head_sha}`, false); push.dataset.reviewable = String(!j.truncated); fixActions.append(push); }
  const evidence = h('textarea', { class: 'ivy-input', rows: 3, 'aria-label': '標記完成的驗證證據', placeholder: '貼上 MR、pipeline、staging 驗證結果，至少 20 個字…', maxLength: 1500 });
  const resolveButton = button('附證據標記完成', () => { if (evidence.value.trim().length >= 20) act('fixerResolve', j.id, { evidence: evidence.value.trim(), version: j.version }, `標記完成：${j.repo || j.id}\n${evidence.value.trim()}`); });
  resolveButton.dataset.ivyAction = 'fixerResolve'; resolveButton.dataset.valid = 'false'; evidence.addEventListener('input', () => { resolveButton.dataset.valid = String(evidence.value.trim().length >= 20 && Number.isInteger(j.version)); renderStatus(); });
  if (['failed', 'land_failed', 'landing', 'verifying', 'review', 'pushed'].includes(j.status)) content.append(panel('修復員處理', fixActions, h('label', { class: 'ivy-field' }, h('span', { text: '完成證據' }), evidence), resolveButton));
  for (const [token, suggestion] of Object.entries(j.suggested || {})) content.append(actionButton('照建議修改', 'more', j.id, { token, version: j.version, head_sha: j.head_sha }, suggestion));
  if (j.status === 'land_failed') content.append(actionButton('重新合併並驗證', 'reland', j.id, { head_sha: j.head_sha, version: j.version }, `重新合併並驗證：${j.repo || j.id}`));
  detailDialog = openDialog({ title: `${j.repo || 'Ivy 任務'} · ${j.id}`, body: content, width: 850, onClose: () => { detailDialog = null; } }); renderStatus();
}
function createJob() {
  if (!allowed()) return;
  const repo = h('input', { class: 'ivy-input', placeholder: '例如 gobe', maxLength: 160, 'aria-label': '專案名稱' }), task = h('textarea', { class: 'ivy-input', rows: 6, placeholder: '描述希望 Ivy 完成的工作…', maxLength: 12000, 'aria-label': '任務內容' });
  let dialog;
  const submit = button('檢查並建立', async () => { if (!repo.value.trim() || !task.value.trim()) { (!repo.value.trim() ? repo : task).focus(); return; } const data = { repo: repo.value.trim(), task: task.value.trim() }; await act('new', '', data, `專案：${data.repo}\n${data.task}\n\n建立後會出現在 Ivy 與 Slack，仍需核准開工。`); if (actionPending) dialog.close(); }, 'primary');
  dialog = openDialog({ title: '建立 Ivy 任務', body: h('div', { class: 'ivy-form' }, h('p', { text: '建立任務後，Ivy 會通知 Slack，等待核准才開始執行。' }), h('label', { class: 'ivy-field' }, h('span', { text: '專案' }), repo), h('label', { class: 'ivy-field' }, h('span', { text: '工作內容' }), task)), footer: submit, width: 620 });
}
