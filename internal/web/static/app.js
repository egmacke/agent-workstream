// agent-workstream browser client. No framework, no build step.
import { initFlow, showView, refresh as refreshFlowView, currentView } from './flow.js';
import { toggleEpicsFold } from './focus.js';
import { renderMarkdown } from './md.js';
import { initAssistant, toggleAssistant, refreshAssistant, assistantOpen, focusInput as focusAssistant } from './assistant.js';

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (v) => String(v ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const safeURL = (u) => (/^https?:\/\//i.test(u || '') ? u : '');

const S = {
  boot: null, ws: 'all', stream: '', ov: null, drawer: null, limits: {}, selected: null,
  es: null, refetchTimer: null, transcriptAfter: 0, searchSel: -1, lastVersion: 0,
};

// ---------------------------------------------------------------- api
async function api(path, body) {
  const opt = body === undefined ? {} : {
    method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Agent-Workstream': '1' }, body: JSON.stringify(body),
  };
  const r = await fetch(path, opt);
  const txt = await r.text();
  let data = null;
  try { data = txt ? JSON.parse(txt) : null; } catch { data = { error: txt }; }
  if (r.status === 401 && path.startsWith('/api/')) { location.href = '/login'; }
  if (!r.ok) { const e = new Error((data && data.error) || `HTTP ${r.status}`); e.status = r.status; e.data = data; throw e; }
  return data;
}

function toast(msg, err = false) {
  const t = $('#toast');
  t.textContent = msg;
  t.className = 'toast show' + (err ? ' err' : '');
  clearTimeout(toast.t);
  toast.t = setTimeout(() => { t.className = 'toast'; }, err ? 6000 : 2500);
}

// ---------------------------------------------------------------- formatting
function ago(ts) {
  if (!ts || ts.startsWith('0001')) return '—';
  const s = (Date.now() - new Date(ts).getTime()) / 1000;
  if (s < 0) return 'in ' + dur(-s);
  if (s < 45) return 'just now';
  return dur(s) + ' ago';
}
function dur(s) {
  if (s < 3600) return Math.round(s / 60) + 'm';
  if (s < 86400) return Math.round(s / 3600) + 'h';
  return Math.round(s / 86400) + 'd';
}
const time = (ts) => `<time class="mono faint" datetime="${esc(ts)}" title="${esc(new Date(ts).toLocaleString())}">${esc(ago(ts))}</time>`;

const SESSION_ST = {
  running: ['info', 'running'], waiting_input: ['warn', 'waiting for input'], waiting_approval: ['warn', 'waiting for approval'],
  idle: ['idle', 'idle'], completed: ['ok', 'completed'], failed: ['bad', 'failed'], stopped: ['idle hollow', 'stopped'], unknown: ['idle hollow', 'unknown'],
};
function sessionStatus(s) {
  const [cls, label] = SESSION_ST[s.status] || SESSION_ST.unknown;
  if (s.kind === 'history' && !s.live) return `<span class="st idle hollow" title="From session history; no live evidence">not running</span>`;
  if (!s.live) return `<span class="st ${cls} hollow" title="No live evidence since ${esc(s.observed_at)}">last seen ${esc(label)} · ${esc(ago(s.observed_at))}</span>`;
  return `<span class="st ${cls}" title="Source: ${esc(s.status_source)}; raw: ${esc(s.raw_status)}">${esc(label)}</span>`;
}
function stateBadge(stateType, label) {
  const cls = { started: 'info', unstarted: 'idle', done: 'ok', cancelled: 'idle hollow', backlog: 'idle hollow' }[stateType] || 'idle hollow';
  return `<span class="st ${cls}">${esc(label || stateType)}</span>`;
}
const basis = (b) => b ? `<span class="basis ${esc(b)}" title="${b === 'confirmed' ? 'Fresh from the source' : b === 'inferred' ? 'Derived from indirect evidence' : 'Source not refreshed recently or failing'}">${esc(b)}</span>` : '';
function who(actor) {
  if (!actor) return '';
  if (actor.who === 'me') return `<span class="who me" title="You can act">you</span>`;
  if (actor.who === 'other') return `<span class="who" title="Someone else">${esc((actor.names || []).join(', '))}</span>`;
  return `<span class="who" title="Owner unknown">${esc((actor.names || []).join(', ') || 'unknown')}</span>`;
}
const prio = (p) => p ? `<span class="prio" title="Priority">P${p}</span>` : '';
const wsName = (id) => (S.boot?.workspaces.find((w) => w.id === id) || {}).name || id;
const kindIcon = { story: '▸', epic: '◇', project: '▤', pr: '⑂', session: '◎' };

// ---------------------------------------------------------------- boot
async function boot() {
  S.boot = await api('/api/bootstrap');
  applyTheme(S.boot.theme || localStorage.getItem('theme') || 'system');
  const sel = S.boot.selected || {};
  S.ws = sel.workspace && (sel.workspace === 'all' || S.boot.workspaces.some((w) => w.id === sel.workspace)) ? sel.workspace : (S.boot.workspaces.length > 1 ? 'all' : (S.boot.workspaces[0]?.id || 'all'));
  S.stream = sel.workstream || '';
  renderSwitcher();
  initFlow({ api, esc, ago, safeURL, wsName, ws: () => S.ws, toast, openItem, openSession, openNewSession, openCleanup, syncInfo, syncNow, showView: (v, o) => showView(v, o) });
  initAssistant({ api, esc, toast, consoleLine, requestCard, growInput });
  await loadOverview();
  const ep = location.hash.match(/^#epic=([^&]+)/);
  await showView(ep ? 'const' : currentView(), ep ? { id: decodeURIComponent(ep[1]) } : {});
  S.flowReady = true;
  connectEvents();
  setInterval(reportUI, 1500);
  checkWorkEnvs();
  resumeInterrupted();
  oauthReturn();
  if (!S.boot.workspaces.length) openSettings('workspaces');
  else if (S.boot.setup_needed && !location.hash) openSetup();
}

function renderSwitcher() {
  const tabs = [{ id: 'all', name: 'All' }, ...S.boot.workspaces];
  $('#ws-tabs').innerHTML = tabs.map((w, i) => `<button role="tab" data-ws="${esc(w.id)}" aria-selected="${w.id === S.ws}" title="${esc(w.name)} (${i})">${esc(w.name)}${i < 10 ? `<kbd>${i}</kbd>` : ''}</button>`).join('');
  const streams = (S.boot.workstreams || []).filter((s) => S.ws === 'all' || s.workspace === S.ws);
  if (S.stream && !streams.some((s) => s.id === S.stream)) S.stream = '';
  $('#stream-select').innerHTML = `<option value="">All workstreams</option>` + streams.map((s) => `<option value="${esc(s.id)}" ${s.id === S.stream ? 'selected' : ''}>${esc(s.name)}${S.ws === 'all' ? ' · ' + esc(wsName(s.workspace)) : ''}</option>`).join('');
}

async function selectWorkspace(id, stream = '') {
  S.ws = id; S.stream = stream; S.limits = {};
  renderSwitcher();
  api('/api/select', { workspace: S.ws, workstream: S.stream }).catch(() => {});
  await loadOverview();
}

async function loadOverview() {
  const q = new URLSearchParams({ ws: S.ws, stream: S.stream });
  const t0 = performance.now();
  const seq = (loadOverview.seq = (loadOverview.seq || 0) + 1);
  try {
    const ov = await api('/api/overview?' + q);
    if (seq !== loadOverview.seq) return; // a newer request (e.g. another workspace) is on its way
    S.ov = ov;
    S.lastVersion = ov.version;
    render();
    if (S.flowReady) refreshFlowView();
    document.body.dataset.loadMs = Math.round(performance.now() - t0);
  } catch (e) {
    if (seq === loadOverview.seq) banner('Could not load overview: ' + e.message);
  }
}

function banner(msg) {
  const b = $('#banner');
  b.hidden = !msg;
  b.textContent = msg || '';
}

// ---------------------------------------------------------------- agents menu
// Closing a session panel leaves the session running; this menu gets you back.
function allAgents() {
  const out = [];
  const walk = (rows) => (rows || []).forEach((r) => { out.push(r); walk(r.children); });
  walk(S.ov?.tracked_agents);
  walk(S.ov?.other_agents);
  return out;
}

const LIVE_ST = ['running', 'waiting_input', 'waiting_approval'];
function renderAgentsMenu() {
  const all = allAgents();
  const live = all.filter((s) => s.live && LIVE_ST.includes(s.status));
  const waiting = live.filter((s) => s.status !== 'running').length;
  const btn = $('#btn-agents');
  btn.className = 'agents-btn' + (waiting ? ' waiting' : live.length ? ' working' : '');
  btn.innerHTML = live.length ? `<span class="fx-agent-dot" aria-hidden="true"></span>${live.length} agent${live.length === 1 ? '' : 's'}${waiting ? ` · ${waiting} wait${waiting === 1 ? 's' : ''}` : ''}` : 'Agents';
  const recent = all.filter((s) => !live.includes(s) && s.kind !== 'history' && s.observed_at)
    .sort((a, b) => String(b.observed_at).localeCompare(String(a.observed_at))).slice(0, 6);
  const row = (s) => `<button type="button" class="agents-row" data-session="${esc(s.id)}">${sessionStatus(s)}<span class="agents-name">${esc(s.name || s.session_id || s.id)}</span>
    <span class="faint mono agents-where">${esc([s.repo, s.branch && '⎇ ' + s.branch].filter(Boolean).join(' ') || s.cwd || '')}</span></button>`;
  $('#agents-pop').innerHTML = `${live.length ? `<h3>Running now</h3>${live.map(row).join('')}` : '<p class="faint">No agents running.</p>'}
    ${recent.length ? `<h3>Recent</h3>${recent.map(row).join('')}` : ''}
    <p class="faint agents-note">Closing a session panel never stops the session. Open it again here.</p>
    <button type="button" class="btn small" id="agents-new">New session…</button>`;
  $('#agents-new').onclick = () => { toggleAgents(false); openNewSession(); };
}

function toggleAgents(open) {
  const pop = $('#agents-pop'), btn = $('#btn-agents');
  open = open ?? pop.hidden;
  pop.hidden = !open;
  btn.setAttribute('aria-expanded', open);
  if (open) pop.querySelector('button')?.focus();
}
$('#btn-agents').onclick = () => toggleAgents();
$('#btn-assistant').onclick = () => toggleAssistant();
document.addEventListener('click', (e) => {
  if (!e.target.closest('.agents-menu')) { if (!$('#agents-pop').hidden) toggleAgents(false); return; }
  if (e.target.closest('#agents-pop [data-session]')) toggleAgents(false);
}, true);

// ---------------------------------------------------------------- render
function render() {
  const ov = S.ov;
  renderSync(ov.sync || []);
  renderAgentsMenu();
  const failing = (ov.sync || []).filter((s) => s.enabled && s.error);
  banner(failing.length ? `Showing cached data. ${failing.map((s) => `${wsName(s.workspace)}/${s.source}: ${s.error}`).join(' · ')}` : (ov.truncated || []).join(' · '));
}

const SRC_NAME = { shortcut: 'Shortcut', github: 'GitHub', notion: 'Notion' };
const srcName = (s) => SRC_NAME[s] || s;

// renderSync draws one chip per source. A running sync shows a spinner and
// "syncing…"; a finished one shows "✓ updated" (or "✗ failed") for a few
// seconds, and syncs you started also report in a toast.
function renderSync(rows) {
  const by = {};
  for (const r of rows) (by[r.source] ||= []).push(r);
  const now = Date.now();
  const done = [];
  const flash = (S.syncFlash ||= {});
  const watch = (S.syncWatch ||= {});
  for (const k of Object.keys(watch)) if (now - watch[k] >= 180000) delete watch[k]; // gave up waiting
  for (const [src, rs] of Object.entries(by)) {
    const en = rs.filter((r) => r.enabled);
    const running = en.some((r) => r.running);
    const attempt = Math.max(0, ...en.map((r) => +new Date(r.last_attempt || 0)));
    const prev = (S.syncPrev ||= {})[src];
    const asked = watch[src] && now - watch[src] < 180000;
    // Finished: it was seen running, or you asked and a newer attempt has ended.
    if (!running && ((prev && prev.running) || (asked && attempt >= watch[src] - 2000))) {
      const err = en.find((r) => r.error);
      flash[src] = { at: now, ok: !err };
      if (asked || (prev && prev.asked)) done.push({ src, err: err?.error });
      delete watch[src];
    }
    S.syncPrev[src] = { running, asked: !!asked || !!(prev?.running && prev.asked) };
  }
  if (done.length) {
    const bad = done.filter((d) => d.err);
    toast(bad.length ? bad.map((d) => `${srcName(d.src)} refresh failed: ${d.err}`).join(' · ')
      : `${done.map((d) => srcName(d.src)).join(' and ')} refreshed ✓`, !!bad.length);
  }
  let anyRunning = false;
  $('#sync-chips').innerHTML = Object.entries(by).map(([src, rs]) => {
    const en = rs.filter((r) => r.enabled);
    if (!en.length) return '';
    const err = en.find((r) => r.error);
    const running = en.some((r) => r.running) || !!watch[src];
    anyRunning ||= running;
    const last = en.map((r) => r.last_success).filter(Boolean).sort()[0];
    const f = flash[src] && now - flash[src].at < 5000 ? flash[src] : null;
    const cls = running ? 'info' : err ? 'bad' : en.some((r) => r.stale) ? 'warn' : 'ok';
    const label = running ? 'syncing…' : f ? (f.ok ? '✓ updated' : '✗ failed') : err ? 'error' : en.some((r) => r.stale) ? 'stale' : 'synced ' + ago(last);
    const title = en.map((r) => `${wsName(r.workspace)}: ${r.error ? 'error: ' + r.error : 'ok'} · last success ${r.last_success ? new Date(r.last_success).toLocaleString() : 'never'}`).join('\n');
    const shown = running || f;
    return `<button class="chip${running ? ' syncing' : ''}${f ? ' flash' : ''}" data-sync="${esc(src)}" title="${esc(srcName(src))}: ${esc(label)}\n${esc(title)}\nClick to refresh ${esc(srcName(src))}"><span class="st ${cls}">${running ? '<span class="spin" aria-hidden="true"></span>' : ''}${esc(src)}${shown ? ` <span class="chip-note">${esc(label)}</span>` : `<span class="sr"> ${esc(label)}</span>`}</span></button>`;
  }).join('');
  $('#btn-refresh').classList.toggle('spinning', anyRunning);
  $('#btn-refresh').setAttribute('aria-busy', String(anyRunning));
  // Redraw once the "✓ updated" note has had its few seconds.
  clearTimeout(renderSync.t);
  if (Object.values(flash).some((x) => now - x.at < 5000)) renderSync.t = setTimeout(() => S.ov && renderSync(S.ov.sync || []), 5100);
}

// watchSync marks sources as refreshing right away (before the server
// reports it) and has their completion reported in a toast.
function watchSync(sources) {
  const now = Date.now();
  for (const src of sources) (S.syncWatch ||= {})[src] = now;
  if (S.ov) renderSync(S.ov.sync || []);
}
const enabledSources = () => [...new Set((S.ov?.sync || []).filter((r) => r.enabled && (S.ws === 'all' || r.workspace === S.ws)).map((r) => r.source))];

function actCls(code) {
  return { blocked: 'bad', fix_ci: 'bad', resolve_conflicts: 'bad', respond_changes: 'warn', review_requested: 'info', request_review: 'warn', mark_ready: 'idle',
    await_review: 'idle', ready_to_merge: 'ok', wait_ci: 'idle', open_pr: 'warn', start: 'idle', merge_blocked: 'warn', merged: 'ok' }[code] || 'idle';
}

function sessionRow(s, child = false) {
  const key = 'sess:' + s.id;
  const linked = (s.linked_to || []).map((l) => `<span class="mono">${esc(l.ref)}</span>`).join(' ');
  return `<div class="row${child ? ' child' : ''}" tabindex="0" data-key="${esc(key)}" data-session="${esc(s.id)}">
    <span class="kind-icon" title="${esc(s.kind)}">${child ? '└' : '◎'}</span>
    <span class="title">${esc(s.name || s.session_id || s.id)}</span>
    <span class="right">${s.pending ? `<span class="st warn">${s.pending} pending</span>` : ''}${sessionStatus(s)}</span>
    <span class="sub"><span class="mono">${esc(s.kind)}</span><span class="mono" title="${esc(s.cwd)}">${esc(shortPath(s.cwd))}</span>
      ${s.branch ? `<span class="mono">⎇ ${esc(s.branch)}</span>` : ''}${linked}
      <span class="faint">${esc(s.host)}${s.env ? '/' + esc(s.env) : ''} · ${esc(s.env_reachable)}</span>
      ${s.controllable ? '<span class="st ok hollow">controllable</span>' : ''}${time(s.last_activity || s.observed_at)}${basis(s.confidence)}</span></div>`;
}
const storyRow = (r) => `<div class="row" tabindex="0" data-key="${esc('item:' + r.id)}" data-item="${esc(r.id)}">
    <span class="ref">${esc(r.ref)}</span><span class="title">${esc(r.title)}</span><span class="right">${stateBadge(r.state_type, r.state)}</span></div>`;
const shortPath = (p) => (p || '').replace(/^\/home\/[^/]+/, '~');

// ---------------------------------------------------------------- drawer
async function openItem(id, push = true) {
  S.drawer = { type: 'item', id };
  showDrawer('Loading…');
  try {
    const d = await api('/api/item?id=' + encodeURIComponent(id));
    if (S.drawer?.id !== id) return;
    renderItem(d);
  } catch (e) { $('#drawer-body').innerHTML = `<p class="empty">${esc(e.message)}</p>`; }
  if (push) setHash('item=' + encodeURIComponent(id));
}

// The URL names the open panel; with an epic map showing it keeps #epic= too.
function setHash(h) {
  const ep = currentView() === 'const' && location.hash.match(/^#epic=[^&]+/);
  const v = ep ? ep[0] + (h ? '&' + h : '') : h ? '#' + h : '';
  history.replaceState(null, '', v || location.pathname);
}

function showDrawer(title) {
  const d = $('#drawer');
  d.hidden = false;
  document.body.classList.add('drawer-open');
  $('#drawer-title').textContent = title;
  $('#drawer-body').classList.remove('sd');
  if (!showDrawer.prev || !d.contains(document.activeElement)) showDrawer.prev = document.activeElement;
}
function closeDrawer() {
  $('#drawer').hidden = true;
  document.body.classList.remove('drawer-open');
  S.drawer = null;
  setHash('');
  if (showDrawer.prev && document.contains(showDrawer.prev)) showDrawer.prev.focus();
}

function renderItem(d) {
  const r = d.row, it = d.item;
  $('#drawer-title').innerHTML = `<span class="ref">${esc(r.ref)}</span> ${esc(r.title)}`;
  const n = r.next || {};
  const prs = (r.prs || []).map((p) => `<div class="card">
      <div class="line"><a class="mono" href="${esc(safeURL(p.url))}" target="_blank" rel="noopener noreferrer">${esc(p.ref)} ↗</a> ${esc(p.title)}</div>
      <div class="line"><span class="st ${actCls(p.action.code)}">${esc(p.action.label)}</span>${who(p.action.actor)}${basis(p.action.basis)}
        <span class="faint">${esc(p.action.evidence)}</span></div>
      <div class="line faint mono">⎇ ${esc(p.head)} → ${esc(p.base)}${p.stacked_on ? ` (stacked on ${esc(p.stacked_on)})` : ''} · by ${esc(p.author)} · checks ${p.checks.passed}/${p.checks.total} passed${p.checks.failed ? `, ${p.checks.failed} failed` : ''}${p.checks.pending ? `, ${p.checks.pending} pending` : ''} · review ${esc(p.review || 'none')} · link: ${esc(p.origin)}</div>
    </div>`).join('') || '<p class="faint">No pull requests linked.</p>';
  const blockers = (d.blocked_by || []).map((b) => `<div class="card"><div class="line"><button class="small" data-item="${esc(b.id)}">${esc(b.ref)}</button> ${esc(b.title)} ${stateBadge(b.state_type, b.state)} ${who({ who: 'other', names: b.owners })}</div></div>`).join('');
  const refs = (arr) => (arr || []).map((x) => `<li><button class="small" data-item="${esc(x.id)}">${esc(x.ref === 'notion' ? 'Notion' : x.ref)}</button> ${esc(x.title)}${safeURL(x.url) ? ` <a href="${esc(x.url)}" target="_blank" rel="noopener noreferrer">↗</a>` : ''}</li>`).join('');
  const sessions = (d.sessions || []).map((s) => sessionRow(s)).join('') || '<p class="faint">No agent sessions linked.</p>';
  const sugg = (d.suggested || []).map((l) => `<div class="card"><div class="line">Suggested ${esc(l.kind)}: <span class="mono">${esc(l.other.ref)}</span> ${esc(l.other.title)} <span class="faint">(${esc(l.evidence)})</span>
      <button class="small" data-link="${esc(JSON.stringify({ src: l.src, dst: l.dst, kind: l.kind, origin: 'manual' }))}">Accept</button>
      <button class="small" data-link="${esc(JSON.stringify({ src: l.src, dst: l.dst, kind: l.kind, origin: 'rejected' }))}">Reject</button></div></div>`).join('');
  const manual = (d.links || []).filter((l) => l.origin === 'manual' || l.origin === 'rejected').map((l) => `<li><span class="mono">${esc(l.kind)}</span> ${esc(l.other.ref)} ${esc(l.other.title)} <span class="basis">${esc(l.origin)}</span>
      <button class="small" data-link="${esc(JSON.stringify({ src: l.src, dst: l.dst, kind: l.kind, origin: '' }))}">Remove</button></li>`).join('');
  const startBtn = it.kind === 'story' ? `<button class="small" data-start="${esc(it.id)}" data-ref="${esc(r.ref)}" data-title="${esc(r.title)}">Start Claude session for this ticket…</button>` : '';
  $('#drawer-body').innerHTML = `
    <div class="next-action ${n.code === 'blocked' ? 'blocked' : ''}"><div class="line"><strong>Next: ${esc(n.label)}</strong> ${who(n.actor)} ${basis(n.basis)}</div>
      <div class="faint">${esc(n.evidence || '')}</div>${safeURL(n.url) ? `<a href="${esc(n.url)}" target="_blank" rel="noopener noreferrer">Open ↗</a>` : ''}</div>
    <h3>Actions</h3><div id="item-actions" class="actions" aria-live="polite"><p class="faint">Loading…</p></div>
    <h3>Details</h3>
    <dl class="kv"><dt>State</dt><dd>${stateBadge(r.state_type, r.state)} ${basis(r.basis)}</dd>
      <dt>Owners</dt><dd>${esc((r.owners || []).join(', ') || 'unowned')}</dd>
      ${r.epic ? `<dt>Epic</dt><dd><button class="small" data-item="${esc(r.epic.id)}">${esc(r.epic.ref)}</button> ${esc(r.epic.title)}</dd>` : ''}
      ${r.progress ? `<dt>Progress</dt><dd>${esc(r.progress)}</dd>` : ''}
      <dt>Workspace</dt><dd>${esc(wsName(r.workspace))}</dd>
      <dt>Source</dt><dd><a href="${esc(safeURL(r.url))}" target="_blank" rel="noopener noreferrer">${esc(it.provider)} ↗</a> <span class="mono faint">${esc(it.id)}</span></dd>
      <dt>Updated</dt><dd>${time(r.updated_at)} <span class="faint">synced ${esc(ago(r.synced_at))}</span></dd></dl>
    ${blockers ? `<h3>Blocked by</h3>${blockers}` : ''}
    ${d.blocks?.length ? `<h3>Blocks</h3><ul>${refs(d.blocks)}</ul>` : ''}
    ${it.kind === 'story' ? `<h3>Pull requests (${(r.prs || []).length})</h3>${prs}` : ''}
    ${(r.mapped || []).length ? `<h3>Mapped records</h3><ul>${refs(r.mapped)}</ul>` : ''}
    ${(d.notes || []).length ? `<h3>Linked notes</h3><ul>${refs(d.notes)}</ul>` : ''}
    ${(d.related || []).length ? `<h3>Related</h3><ul>${refs(d.related)}</ul>` : ''}
    ${(d.stories || []).length ? `<h3>Stories (${d.stories.length})</h3><div class="list">${d.stories.slice(0, 100).map(storyRow).join('')}</div>` : ''}
    ${sugg ? `<h3>Suggested links</h3>${sugg}` : ''}
    <h3>Agent sessions</h3><div class="list">${sessions}</div>${startBtn}
    ${manual ? `<h3>Your link decisions</h3><ul>${manual}</ul>` : ''}
    <h3>Add link</h3>
    <div class="line"><label class="sr" for="link-kind">Link type</label><select id="link-kind">${(it.kind === 'story'
      ? [['pr', 'Pull request'], ['note', 'Notion page (note)'], ['relates', 'Related ticket']]
      : [['project', 'Same project (map Notion ⇄ epic)'], ['relates', 'Related']]).map(([v, l]) => `<option value="${v}">${l}</option>`).join('')}</select>
      <label class="sr" for="link-item-target">Record</label><input id="link-item-target" type="text" placeholder="ref or title" class="mono">
      <button class="small" id="btn-link-item" data-src="${esc(it.id)}">Link</button></div>`;
  loadActions(it.id);
}

// ---------------------------------------------------------------- provider writes
async function loadActions(id) {
  const el = $('#item-actions');
  if (!el) return;
  let r;
  try { r = await api('/api/item/actions?id=' + encodeURIComponent(id)); } catch (e) { el.innerHTML = `<p class="faint">${esc(e.message)}</p>`; return; }
  if (S.drawer?.id !== id || !document.contains(el)) return;
  if (r.disabled) { el.innerHTML = `<p class="faint">Read-only: ${esc(r.disabled)}</p>`; return; }
  if (!r.actions.length) { el.innerHTML = '<p class="faint">Nothing can be changed on this record.</p>'; return; }
  el.innerHTML = r.actions.map((a, i) => {
    const inputId = `act-in-${i}`;
    let input = '';
    if (a.input === 'choice') input = `<label class="sr" for="${inputId}">${esc(a.label)}</label><select id="${inputId}">${a.choices.map((c) => `<option ${c === a.default ? 'selected' : ''}>${esc(c)}</option>`).join('')}</select>`;
    else if (a.input === 'text') input = `<label class="sr" for="${inputId}">${esc(a.label)}</label><textarea id="${inputId}" rows="2" maxlength="10000" placeholder="${esc(a.hint || '')}"></textarea>`;
    else if (a.input === 'logins') input = `<label class="sr" for="${inputId}">${esc(a.label)}</label><input type="text" id="${inputId}" class="mono" placeholder="${esc(a.hint || '')}">`;
    const hint = a.input === 'text' || a.input === 'logins' ? '' : (a.hint ? `<span class="faint">${esc(a.hint)}</span>` : '');
    return `<div class="line act-row">${input}<button class="small ${a.danger ? 'danger' : ''}" data-act="${i}">${esc(a.label)}</button>${hint}</div>`;
  }).join('');
  $$('[data-act]', el).forEach((b) => { b.onclick = () => runAction(id, r.actions[+b.dataset.act], $(`#act-in-${b.dataset.act}`), b); });
}

async function runAction(id, a, input, btn) {
  const value = input ? input.value.trim() : '';
  if ((a.kind === 'comment' || a.kind === 'request_changes' || a.input === 'logins') && !value) { toast('Enter some text first', true); input?.focus(); return; }
  if (a.input === 'choice' && value === a.default && a.kind !== 'merge') { toast('Already ' + value); return; }
  const what = `${a.label}${value && a.input !== 'text' ? ': ' + value : ''}`;
  if (!confirm(`${what}\n\nThis changes the record in the provider, as you.`)) return;
  if (a.danger && prompt(`${a.hint || ''}\n\nType "${a.kind}" to confirm.`) !== a.kind) { toast('Not confirmed'); return; }
  btn.disabled = true;
  try {
    const r = await api('/api/item/action', { id, kind: a.kind, value, expect: a.expect || '' });
    toast(r.message);
    if (input && a.input === 'text') input.value = '';
  } catch (e) {
    toast(e.status === 409 ? e.message + ' (reloaded)' : e.message, true);
  }
  btn.disabled = false;
  loadActions(id);
}

async function openSetup(wsID = '') {
  S.boot = await api('/api/bootstrap');
  const real = S.boot.workspaces.filter((w) => !w.demo);
  if (!real.length) { toast('Add a workspace first (demo workspaces need no credentials)'); openSettings('workspaces'); return; }
  const w = real.find((x) => x.id === wsID) || real[0];
  const prov = [
    ['shortcut', 'Shortcut', 'Or an API token from Shortcut → Settings → API Tokens.', w.shortcut?.enabled],
    ['github', 'GitHub', 'Fine-grained token limited to this workspace\'s repositories. Read: Pull requests, Contents, Metadata, Actions. For changes, also write access to Pull requests and Actions, and to Contents to merge.' + (w.github?.use_gh ? ' Leave empty to keep using the GitHub CLI token.' : ''), w.github?.enabled],
    ['notion', 'Notion', 'Internal integration secret. Capabilities: Read content; for changes also Update content and Insert comments.', w.notion?.enabled],
  ];
  openModal('Set up credentials', `<form id="setup-form" class="setup">
    <p>Workspace <select id="su-ws">${real.map((x) => `<option value="${esc(x.id)}" ${x.id === w.id ? 'selected' : ''}>${esc(x.name)}</option>`).join('')}</select></p>
    <p class="faint">Each token is checked with its provider, then stored in: <strong>${esc(S.boot.secret_backend || '')}</strong>. Tokens are never shown again or sent to the browser. Changes are off unless you allow them.</p>
    ${prov.map(([k, name, help, on]) => `<fieldset><legend><label><input type="checkbox" id="su-${k}-on" ${on || w.secrets?.[k] ? 'checked' : ''}> ${name}</label> ${credLabel(w, k)}</legend>
      ${oauthBlock(w, k)}
      <p class="faint">${esc(help)}</p>
      <label for="su-${k}-tok">Token</label> <input type="password" id="su-${k}-tok" autocomplete="off" spellcheck="false" placeholder="${w.secrets?.[k] ? 'leave blank to keep the stored token' : ''}">
      <label><input type="checkbox" id="su-${k}-w" ${w[k]?.allow_writes ? 'checked' : ''}> Allow the dashboard to make changes in ${name}</label></fieldset>`).join('')}
    <div id="su-out" aria-live="polite"></div>
    <div class="line"><button class="btn primary" type="submit">Check and save</button> <button class="btn" type="button" id="su-skip">Not now</button></div></form>`);
  $('#su-ws').onchange = (e) => openSetup(e.target.value);
  wireOAuth(w);
  $('#su-skip').onclick = async () => { await api('/api/setup', { workspace: w.id, providers: {} }).catch(() => {}); closeModal(); };
  $('#setup-form').onsubmit = async (e) => {
    e.preventDefault();
    const providers = {};
    for (const [k] of prov) if ($(`#su-${k}-on`).checked) providers[k] = { token: $(`#su-${k}-tok`).value.trim(), allow_writes: $(`#su-${k}-w`).checked };
    const btn = e.submitter; if (btn) btn.disabled = true;
    try {
      const r = await api('/api/setup', { workspace: w.id, providers });
      for (const [k] of prov) $(`#su-${k}-tok`).value = '';
      $('#su-out').innerHTML = `<ul>${r.results.map((x) => `<li>${esc(x.provider)}: ${x.error ? `<span class="st bad">not saved</span> ${esc(x.error)}` : `<span class="st ok">saved</span> acting as <strong>${esc(x.who.login)}</strong>${x.who.scopes ? ` <span class="faint">(scopes: ${esc(x.who.scopes)})</span>` : ''}`}</li>`).join('')}</ul>`;
      await reboot();
    } catch (err) { toast(err.message, true); }
    if (btn) btn.disabled = false;
  };
}

function credLabel(w, k) {
  const c = w.credentials?.[k];
  if (c?.kind === 'oauth') return `<span class="basis">signed in${c.account ? ' as ' + esc(c.account) : ''}</span>`;
  return c?.kind === 'token' ? '<span class="basis">token stored</span>' : '';
}

// OAuth sign-in, where the provider offers it. GitHub: device flow (enter a
// code on github.com). Notion and Shortcut: the browser goes to the provider
// and comes back to /oauth/<provider>/callback. Tokens stay on the server.
function oauthBlock(w, k) {
  if (k === 'shortcut') {
    return `<details class="oauth" open><summary>Sign in with Shortcut (recommended)</summary>
      <p class="faint">Nothing to register: the dashboard registers itself with Shortcut, then you approve access there. It asks to read, and to change stories and comments only if you allow changes below. Tokens renew automatically.</p>
      <button class="btn" type="button" id="su-sc-go">Sign in with Shortcut</button>
      <div id="su-sc-out" aria-live="polite"></div></details>`;
  }
  if (k === 'github') {
    const g = w.github || {};
    return `<details class="oauth" ${g.oauth_client_id ? 'open' : ''}><summary>Sign in with GitHub (recommended)</summary>
      <p class="faint">Uses your own GitHub App (enable Device Flow in its settings) or OAuth App. Tokens are short-lived and renewed automatically.</p>
      <label for="su-gh-cid">Client ID</label> <input id="su-gh-cid" spellcheck="false" autocomplete="off" value="${esc(g.oauth_client_id || '')}">
      <label for="su-gh-app">App type</label> <select id="su-gh-app"><option value="github-app">GitHub App</option><option value="oauth-app" ${g.oauth_app === 'oauth-app' ? 'selected' : ''}>OAuth App</option></select>
      <button class="btn" type="button" id="su-gh-go">Sign in with GitHub</button>
      <div id="su-gh-out" aria-live="polite"></div></details>`;
  }
  if (k === 'notion') {
    const n = w.notion || {};
    return `<details class="oauth" ${n.oauth_client_id ? 'open' : ''}><summary>Connect with Notion OAuth</summary>
      <p class="faint">Uses your own public Notion integration. Register this redirect URI with it exactly: <code id="su-nt-redir">${esc(location.origin + '/oauth/notion/callback')}</code></p>
      <label for="su-nt-cid">OAuth client ID</label> <input id="su-nt-cid" spellcheck="false" autocomplete="off" value="${esc(n.oauth_client_id || '')}">
      <label for="su-nt-sec">OAuth client secret</label> <input type="password" id="su-nt-sec" autocomplete="off" spellcheck="false" placeholder="${w.secrets?.['notion-client-secret'] ? 'leave blank to keep the stored secret' : ''}">
      <button class="btn" type="button" id="su-nt-go">Connect Notion</button></details>`;
  }
  return '';
}

function wireOAuth(w) {
  const gh = $('#su-gh-go');
  if (gh) gh.onclick = async () => {
    gh.disabled = true;
    const out = $('#su-gh-out');
    try {
      const d = await api('/api/oauth/github/start', { workspace: w.id, client_id: $('#su-gh-cid').value.trim(), app: $('#su-gh-app').value, allow_writes: $('#su-github-w').checked });
      out.innerHTML = `<p>Open <a href="${esc(d.verification_uri)}" target="_blank" rel="noopener noreferrer">${esc(d.verification_uri)}</a> and enter <strong class="mono usercode">${esc(d.user_code)}</strong></p><p class="faint">Waiting for GitHub…</p>`;
      for (;;) {
        await new Promise((r) => setTimeout(r, 2000));
        if (!document.body.contains(out)) return; // dialog closed
        const st = await api(`/api/oauth/github/status?workspace=${encodeURIComponent(w.id)}`);
        if (st.status === 'done') { out.innerHTML = `<span class="st ok">signed in</span> as <strong>${esc(st.login)}</strong>`; await reboot(); break; }
        if (st.status === 'failed') { out.innerHTML = `<span class="st bad">not signed in</span> ${esc(st.error)}`; break; }
      }
    } catch (e) { out.innerHTML = `<span class="st bad">not signed in</span> ${esc(e.message)}`; }
    gh.disabled = false;
  };
  const sc = $('#su-sc-go');
  if (sc) sc.onclick = async () => {
    sc.disabled = true;
    try {
      const r = await api('/api/oauth/shortcut/start', { workspace: w.id, allow_writes: $('#su-shortcut-w').checked });
      if (!r.paste) { location.assign(r.url); return; }
      // Shortcut only returns to this machine's loopback address, which this
      // device cannot open: the user pastes the address back instead.
      window.open(r.url, '_blank', 'noopener,noreferrer');
      $('#su-sc-out').innerHTML = `<p>Approve access in the Shortcut tab (<a href="${esc(r.url)}" target="_blank" rel="noopener noreferrer">open it again</a>). Shortcut then sends that tab to <code>${esc(r.redirect_uri)}</code>, which this device cannot open. Copy that tab's whole address and paste it here.</p>
        <label for="su-sc-paste">Address</label> <input id="su-sc-paste" spellcheck="false" autocomplete="off" placeholder="http://127.0.0.1:…/oauth/shortcut/callback?code=…">
        <button class="btn" type="button" id="su-sc-fin">Finish sign-in</button>`;
      $('#su-sc-fin').onclick = async () => {
        try {
          await api('/api/oauth/shortcut/finish', { url: $('#su-sc-paste').value.trim() });
          $('#su-sc-out').innerHTML = '<span class="st ok">Shortcut connected</span>';
          await reboot();
        } catch (e) { toast(e.message, true); }
      };
    } catch (e) { toast(e.message, true); }
    sc.disabled = false;
  };
  const nt = $('#su-nt-go');
  if (nt) nt.onclick = async () => {
    nt.disabled = true;
    try {
      const r = await api('/api/oauth/notion/start', { workspace: w.id, client_id: $('#su-nt-cid').value.trim(), client_secret: $('#su-nt-sec').value.trim(), allow_writes: $('#su-notion-w').checked });
      $('#su-nt-sec').value = '';
      location.assign(r.url);
    } catch (e) { toast(e.message, true); nt.disabled = false; }
  };
}

// Back from Notion's or Shortcut's sign-in page.
function oauthReturn() {
  const q = new URLSearchParams(location.search);
  if (!q.get('oauth')) return;
  const name = { notion: 'Notion', shortcut: 'Shortcut' }[q.get('oauth')] || 'Provider';
  if (q.get('ok')) toast(name + ' connected');
  else toast(name + ' not connected: ' + (q.get('error') || 'unknown error'), true);
  history.replaceState(null, '', location.pathname + location.hash);
}

async function linkItem(src) {
  const kind = $('#link-kind').value, q = $('#link-item-target').value.trim();
  if (!q) return;
  const want = { pr: ['pr'], note: ['project'], relates: ['story', 'epic', 'project'], project: ['project', 'epic'] }[kind];
  const hits = ((await api(`/api/search?q=${encodeURIComponent(q)}&ws=all`).catch(() => [])) || []).filter((h) => want.includes(h.type) && h.id !== src);
  const hit = hits.find((h) => h.ref.toLowerCase() === q.toLowerCase() || h.title.toLowerCase() === q.toLowerCase()) || (hits.length === 1 ? hits[0] : null);
  if (!hit) { toast(hits.length ? `Ambiguous: ${hits.slice(0, 5).map((h) => h.title).join(' · ')}` : 'No matching record', true); return; }
  try {
    await api('/api/links', { src, dst: hit.id, kind, origin: 'manual' });
    toast('Linked ' + (hit.ref === 'notion' ? hit.title : hit.ref));
    await loadOverview();
    openItem(src, false);
  } catch (e) { toast(e.message, true); }
}

async function openSession(id, push = true) {
  S.drawer = { type: 'session', id };
  S.transcriptAfter = 0;
  showDrawer('Loading…');
  await refreshSession(true);
  loadGh();
  if (push) setHash('session=' + encodeURIComponent(id));
}

// The session panel's title, with a rename button. Renaming only changes the
// name (here and in Claude's session list); the agent keeps working.
function sessionTitle(s) {
  const h = $('#drawer-title');
  if (h.querySelector('#sd-rename-in')) return; // being edited: leave it alone
  const name = s.name || s.session_id || s.id;
  const canRename = !s.id.startsWith('peer:') && s.kind !== 'subagent';
  h.innerHTML = `<span class="sd-name" ${canRename ? 'title="Double-click or press F2 to rename"' : ''}>${esc(name)}</span>${canRename ? ' <button class="icon sd-rename" id="sd-rename" aria-label="Rename session (F2)" title="Rename session (F2)">✎</button>' : ''}`;
  h.dataset.sid = s.id;
  h.dataset.name = name;
}

function renameSession() {
  const h = $('#drawer-title');
  if (S.drawer?.type !== 'session' || !$('#sd-rename', h)) return;
  const id = h.dataset.sid, old = h.dataset.name || '';
  h.innerHTML = `<form id="sd-rename-form" class="sd-rename-form"><input type="text" id="sd-rename-in" maxlength="80" aria-label="Session name" value="${esc(old)}"><button class="btn primary small" type="submit">Save</button><button class="btn small" type="button" id="sd-rename-cancel">Cancel</button></form>`;
  const input = $('#sd-rename-in', h);
  input.focus();
  input.select();
  let done = false;
  const finish = async (save) => {
    if (done) return;
    done = true;
    const name = input.value.trim();
    h.innerHTML = '';
    let s = { id, name: old };
    if (save && name && name !== old) {
      try { s = await api('/api/sessions/rename', { id, name }); toast('Renamed'); } catch (e) { toast(e.message, true); }
    }
    sessionTitle(s);
    if (save && name !== old) loadOverview();
    // Back to typing for the agent, if the console is open.
    ($('#composer-text') || $('#sd-rename'))?.focus();
  };
  $('#sd-rename-form', h).onsubmit = (e) => { e.preventDefault(); finish(true); };
  $('#sd-rename-cancel', h).onclick = () => finish(false);
  input.addEventListener('keydown', (e) => { if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); finish(false); } });
  input.addEventListener('blur', () => setTimeout(() => { if (!h.contains(document.activeElement)) finish(true); }, 0));
}

async function refreshSession(full = false) {
  const id = S.drawer?.id;
  if (!id) return;
  let d;
  try { d = await api(`/api/session?id=${encodeURIComponent(id)}&after=${full ? 0 : S.transcriptAfter}`); } catch (e) {
    if (S.drawer?.id !== id) return;
    // Already showing this session: keep it (and anything typed) and say so.
    if ($('#console')?.dataset.sid === id) toast('Could not refresh the session: ' + e.message, true);
    else $('#drawer-body').innerHTML = `<p class="empty">${esc(e.message)}</p>`;
    return;
  }
  if (S.drawer?.id !== id) return;
  const s = d.row;
  if (s.id !== id) { S.drawer.id = s.id; setHash('session=' + encodeURIComponent(s.id)); }
  const composer = $('#composer-text');
  const draft = composer ? composer.value : '';
  const hadFocus = composer && document.activeElement === composer;
  const caret = composer ? [composer.selectionStart, composer.selectionEnd] : null;
  const oldScroll = $('#console');
  const same = oldScroll?.dataset.sid === id || oldScroll?.dataset.sid === s.id;
  const atBottom = !same || oldScroll.scrollTop + oldScroll.clientHeight >= oldScroll.scrollHeight - 20;
  const oldTop = oldScroll?.scrollTop || 0;
  // Half-answered requests (choices, "Other" text, deny reasons) survive the rebuild.
  const pend = new Map(same ? $$('.con-pending input').map((i) => [pendKey(i), CHECK.test(i.type) ? i.checked : i.value]) : []);
  const pendFocus = same && document.activeElement?.closest?.('.con-pending') ? pendKey(document.activeElement) : '';
  const prevT = full ? '' : ($('#transcript')?.innerHTML || '');
  const rcDraft = $('#rc-link')?.value || '';
  const rcFocus = document.activeElement?.id === 'rc-link';
  sessionTitle(s);
  const pending = d.requests.filter((r) => r.state === 'pending');
  const done = d.requests.filter((r) => r.state !== 'pending').slice(0, 8);
  // Overlapping refreshes can return the same entries; keep only ones newer than what is shown.
  const shown = prevT ? +($('#transcript .t:last-child')?.dataset.seq || 0) : 0;
  const fresh = d.transcript.filter((t) => !t.seq || t.seq > shown);
  const tx = fresh.map(consoleLine).join('');
  S.transcriptAfter = Math.max(S.transcriptAfter || 0, shown, ...d.transcript.map((t) => t.seq || 0));
  const ctl = s.controllable;
  const busy = s.live && s.status === 'running';
  $('#drawer-body').classList.add('sd');
  const linked = (s.linked_to || []).map((l) => `<li><button class="small" data-item="${esc(l.id)}">${esc(l.ref)}</button> ${esc(l.title)}
      <button class="small" data-link="${esc(JSON.stringify({ src: l.id, dst: s.id, kind: 'session', origin: 'rejected' }))}" title="Unlink (kept across syncs)">unlink</button></li>`).join('');
  const refs = (s.linked_to || []).map((l) => `<button class="small" data-item="${esc(l.id)}" title="${esc(l.title)}">${esc(l.ref)}</button>`).join(' ');
  const where = [s.repo, s.branch && '⎇ ' + s.branch].filter(Boolean).join(' ') || s.cwd;
  const rc = d.remote_control || {};
  const rcURL = safeURL(rc.url) ? rc.url : '';
  $('#drawer-body').innerHTML = `
    <div class="sd-head">${sessionStatus(s)}${s.waiting_for ? ` <span>${esc(s.waiting_for)}</span>` : ''} <span class="mono faint sd-where" title="${esc(s.cwd)}">${esc(where || '')}</span> ${refs}${rcURL ? ` <a class="rc-open" href="${esc(rcURL)}" target="_blank" rel="noopener noreferrer" title="Continue this session in claude.ai/code or the Claude app">Remote Control ↗</a>` : ''}</div>
    ${rcPanel(rc, rcURL, ctl)}
    ${ghNote(s)}
    <details class="sd-more" id="sd-more" ${S.sessionDetailsOpen ? 'open' : ''}><summary>Details</summary>
    <dl class="kv"><dt>Status</dt><dd>${sessionStatus(s)} ${basis(s.confidence)} <span class="faint">observed ${esc(ago(s.observed_at))} via ${esc(s.status_source || '?')}${s.raw_status ? ` (raw: ${esc(s.raw_status)})` : ''}</span></dd>
      <dt>Kind</dt><dd class="mono">${esc(s.kind)} · ${esc(s.provider)}</dd>
      <dt>Where</dt><dd class="mono">${esc(s.host)} · env ${esc(s.env || '—')} · ${esc(s.env_reachable)}${s.profile ? ' · profile ' + esc(s.profile) : ''}</dd>
      <dt>Directory</dt><dd class="mono">${esc(s.cwd)}</dd>
      <dt>Repo / branch</dt><dd class="mono">${esc(s.repo || '—')} ⎇ ${esc(s.branch || '—')}${s.worktree && s.worktree !== s.cwd ? ` · worktree ${esc(s.worktree)}` : ''}</dd>
      <dt>Session id</dt><dd class="mono">${esc(s.session_id || '—')}${s.pid ? ` · pid ${s.pid}` : ''}</dd>
      <dt>Started</dt><dd>${time(s.started_at)}</dd></dl>
    <h3>Linked work</h3>${linked ? `<ul>${linked}</ul>` : '<p class="faint">Not linked.</p>'}
    <div class="line"><label class="sr" for="link-target">Link to ticket</label><input id="link-target" type="text" placeholder="Link to ticket, e.g. sc-1042" class="mono"> <button class="small" id="btn-link-session">Link</button></div>
    ${(s.suggested || []).length ? `<p class="faint">Suggested: ${s.suggested.map((x) => esc(x.ref)).join(', ')}</p>` : ''}
    ${ctl ? '<div class="line"><button class="small" data-act="close">End dashboard control</button></div>' : ''}
    ${done.length ? `<h3>Recent decisions</h3>${done.map((r) => requestCard(r, false)).join('')}` : ''}
    ${(s.children || []).length ? `<h3>Subagents</h3><div class="list">${s.children.map((c) => sessionRow(c, true)).join('')}</div>` : ''}
    </details>
    ${(S.weList || []).some((w) => w.session_id === s.id) ? `<div class="we-card"><strong>This session left ${S.weList.filter((w) => w.session_id === s.id).length === 1 ? 'a worktree' : 'worktrees'} behind.</strong> Keep for reuse, or clean up? <button class="btn small primary" type="button" id="we-open">Keep or clean up…</button></div>` : ''}
    <div class="console" id="console" data-sid="${esc(s.id)}" aria-label="Agent console">
      <div id="transcript" aria-live="off">${prevT}${tx}</div>
      ${!prevT && !tx ? (s.last_output ? consoleLine({ kind: 'assistant', text: s.last_output }) : '<div class="t faint">No output captured for this session.</div>') : ''}
      ${busy ? '<div class="con-live"><span class="con-cursor"></span> working…</div>' : ''}
    </div>
    ${pending.length ? `<div class="con-pending"><h3>Needs you (${pending.length})</h3>${pending.map((r) => requestCard(r, ctl)).join('')}</div>` : ''}
    ${ctl ? `<div class="con-input"><span class="con-ps" aria-hidden="true">›</span><label class="sr" for="composer-text">Message Claude</label><textarea id="composer-text" rows="1" spellcheck="false" placeholder="Message Claude…"></textarea>
        <button class="btn primary small" data-act="send">Send</button>${busy ? '<button class="small" data-act="interrupt">Interrupt</button>' : ''}</div>
      <div class="con-hint faint">Enter to send · Shift+Enter for a new line · ↑ for earlier messages · Ctrl+C to interrupt</div>`
      : `<div class="unsupported"><strong>Not controllable from the dashboard.</strong> ${esc(s.control_reason || '')}
        ${s.handoff_cmd ? `<br>Terminal handoff: <code>${esc(s.handoff_cmd)}</code> <button class="small" data-copy="${esc(s.handoff_cmd)}">copy</button>` : ''}
        ${s.session_id && !s.live && s.provider !== 'demo' ? `<br><button class="small" data-resume="${esc(s.session_id)}" data-cwd="${esc(s.cwd)}">Resume here (dashboard control)…</button>` : ''}</div>`}`;
  $('#sd-more').ontoggle = (e) => { S.sessionDetailsOpen = e.target.open; };
  $('#sd-rc') && ($('#sd-rc').ontoggle = (e) => { S.rcOpen = e.target.open; });
  const rl = $('#rc-link');
  if (rl) {
    rl.value = rcDraft;
    if (rcFocus) rl.focus();
    rl.onkeydown = (e) => { if (e.key === 'Enter') { e.preventDefault(); saveRemoteControl(); } };
  }
  $('#we-open') && ($('#we-open').onclick = () => openCleanup(s.id));
  const t = $('#console');
  if (t) t.scrollTop = atBottom ? t.scrollHeight : oldTop;
  $$('.con-pending input').forEach((i) => {
    const k = pendKey(i);
    if (pend.has(k)) CHECK.test(i.type) ? (i.checked = pend.get(k)) : (i.value = pend.get(k));
    if (k === pendFocus) i.focus();
  });
  const c2 = $('#composer-text');
  if (c2) {
    c2.value = draft;
    growInput(c2);
    c2.oninput = () => growInput(c2);
    if (hadFocus) { c2.focus(); c2.setSelectionRange(caret[0], caret[1]); }
  }
  // A new question or approval takes the keyboard, as in Claude's terminal,
  // unless something is being typed (a draft message, a field elsewhere).
  const card = pendingCard();
  if (c2 && card) c2.placeholder = 'Claude is waiting on you above: ↑ to answer';
  if (card && ctl && !pendFocus && card.dataset.req !== S.pendingFocused?.[s.id]) {
    S.pendingFocused = { ...(S.pendingFocused || {}), [s.id]: card.dataset.req };
    const a = document.activeElement;
    const typingElsewhere = a && a !== c2 && /^(INPUT|TEXTAREA|SELECT)$/.test(a.tagName);
    const outside = a && a !== document.body && !$('#drawer').contains(a);
    if (!typingElsewhere && !outside && !draft) focusRequest(card);
  }
}

const CHECK = /^(radio|checkbox)$/;
const pendKey = (i) => [i.type, i.name, i.dataset.req, i.dataset.other, i.dataset.reason, CHECK.test(i.type) ? i.value : ''].join('\0');

// ---------------------------------------------------------------- GitHub CLI login
// Agents the dashboard starts on this host use the GitHub CLI login the
// service sees, which is not the one a shell profile's GH_TOKEN gives a
// terminal. When gh is installed but not logged in there, the session panel
// says so and offers GitHub's device login: a code to enter in any browser.

// Sessions that inherit the service's environment: started or resumed by
// this dashboard, on a local environment.
function usesServiceGh(s) {
  if (!s || s.provider !== 'bridge' || String(s.id).startsWith('peer:')) return false;
  for (const w of S.boot.workspaces || []) for (const e of w.environments || []) if (e.id === s.env) return (e.kind || 'local') !== 'ssh';
  return true;
}

async function loadGh(fresh = false) {
  try { S.gh = await api('/api/gh/status' + (fresh ? '?fresh=1' : '')); } catch { return; }
  paintGh();
}

function paintGh() {
  const el = $('#gh-note');
  if (el) el.outerHTML = ghNote(S.ghFor || {});
  const st = S.gh?.login?.state;
  clearTimeout(S.ghPoll);
  if (st === 'starting' || st === 'waiting') S.ghPoll = setTimeout(() => loadGh(true), 2000);
  if (st === 'done' && S.ghDoneShown === false) {
    S.ghDoneShown = true;
    toast(`GitHub CLI logged in${S.gh.account ? ' as ' + S.gh.account : ''}. Ask the agent to try again.`);
  }
}

function ghNote(s) {
  S.ghFor = s;
  const g = S.gh;
  if (!g || !g.installed || !usesServiceGh(s)) return '<div id="gh-note" hidden></div>';
  const f = g.login || {};
  if (g.logged_in && f.state !== 'waiting') return '<div id="gh-note" hidden></div>';
  let body;
  if (f.state === 'waiting' && f.code) {
    body = `<p>Enter this code at <a href="${esc(f.url)}" target="_blank" rel="noopener noreferrer">${esc(f.url.replace(/^https:\/\//, ''))} ↗</a>, then approve. This waits until you do.</p>
      <div class="gh-code"><code class="mono">${esc(f.code)}</code> <button class="small" type="button" data-copy="${esc(f.code)}">copy</button>
      <a class="btn small primary" href="${esc(f.url)}" target="_blank" rel="noopener noreferrer">Open GitHub ↗</a>
      <button class="small" type="button" id="gh-cancel">Cancel</button></div>`;
  } else if (f.state === 'starting') {
    body = '<p>Asking GitHub for a login code…</p>';
  } else {
    body = `<p>Agents on this host cannot use <code>gh</code>: it is not logged in for the dashboard's service${g.detail ? ` <span class="faint">(${esc(g.detail)})</span>` : ''}. A <code>GH_TOKEN</code> in your shell profile does not reach it.</p>
      ${f.state === 'failed' ? `<p class="bad">Login failed: ${esc(f.error || 'unknown error')}</p>` : ''}
      <div><button class="btn small primary" type="button" id="gh-login">Log in to GitHub</button> <button class="small" type="button" id="gh-recheck">Check again</button></div>`;
  }
  return `<div id="gh-note" class="gh-note" role="status"><strong>GitHub CLI</strong>${body}</div>`;
}

async function ghLogin() {
  S.ghDoneShown = false;
  try { S.gh = await api('/api/gh/login', {}); } catch (e) { toast(e.message, true); return; }
  paintGh();
  if (S.gh?.login?.state === 'waiting' && S.gh.login.code) navigator.clipboard?.writeText(S.gh.login.code).then(() => toast('Code copied'), () => {});
}

// rcPanel says how to reach the session from Remote Control (claude.ai/code
// or the Claude app). Collapsed: one line until it is needed.
function rcPanel(rc, url, ctl) {
  if (!url && !(rc.steps || []).length && !rc.can_paste) return '';
  const steps = (rc.steps || []).map((st) => `<li>${esc(st.text)}${st.cmd ? `<div class="rc-cmd"><code>${esc(st.cmd)}</code> <button class="small" type="button" data-copy="${esc(st.cmd)}">copy</button></div>` : ''}${st.act === 'end_control' && ctl ? ` <button class="small" type="button" data-act="close">End dashboard control</button>` : ''}</li>`).join('');
  const body = url
    ? `<p>Linked${rc.source === 'pasted' ? ' by you' : ' automatically'}: <a class="mono" href="${esc(url)}" target="_blank" rel="noopener noreferrer">${esc(url)}</a> <button class="small" type="button" data-copy="${esc(url)}">copy</button>${rc.source === 'pasted' ? ' <button class="small" type="button" id="rc-clear">Remove</button>' : ''}</p>`
    : `${steps ? `<ol class="rc-steps">${steps}</ol>` : ''}
      <p class="faint">Once Remote Control is on, the link appears here by itself within about a minute. Remote Control needs a claude.ai login; API keys do not work. To have it on for every new session, turn on "Enable Remote Control for all sessions" in Claude's /config.</p>`;
  const paste = rc.can_paste ? `<div class="line rc-paste"><label class="sr" for="rc-link">Remote Control link</label><input id="rc-link" type="text" class="mono" placeholder="${url ? 'Replace with another link' : 'Or paste the link: https://claude.ai/code/…'}" autocomplete="off" spellcheck="false"> <button class="small" type="button" id="rc-save">Save</button></div>` : '';
  return `<details class="sd-rc" id="sd-rc" ${S.rcOpen ? 'open' : ''}><summary>${url ? 'Remote Control link' : 'Connect via Remote Control'}</summary>${body}${paste}</details>`;
}

async function saveRemoteControl(link) {
  const id = S.drawer?.id;
  if (!id) return;
  const v = link ?? ($('#rc-link')?.value || '').trim();
  if (link === undefined && !v) { toast('Paste a https://claude.ai/code/… link first', true); return; }
  try {
    await api('/api/sessions/remote-control', { id, link: v });
    if ($('#rc-link')) $('#rc-link').value = '';
    toast(v ? 'Remote Control link saved' : 'Remote Control link removed');
    refreshSession(true);
  } catch (e) { toast(e.message, true); }
}

const CON_PS = { user: '›', subagent: '↳', tool: '·', request: '?', result: '■', error: '!' };
// Claude's own words (replies, subagent replies, final results) are
// markdown; prompts, tool calls and errors stay as typed.
const CON_MD = new Set(['assistant', 'subagent', 'result']);
function consoleLine(t) {
  const md = CON_MD.has(t.kind);
  return `<div class="t ${esc(t.kind)}"${t.seq ? ` data-seq="${+t.seq}"` : ''}><span class="k" aria-label="${esc(t.kind)}">${esc(CON_PS[t.kind] || '')}</span><span class="x${md ? ' md' : ''}">${md ? renderMarkdown(t.text) : esc(t.text)}</span></div>`;
}

function growInput(el) {
  el.style.height = 'auto';
  el.style.height = Math.min(el.scrollHeight, 200) + 'px';
}

// Terminal-style keys for the console input. Returns true when handled.
function consoleKey(e) {
  const el = e.target;
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); sessionAct('send'); return true; }
  if (e.key === 'c' && e.ctrlKey && el.selectionStart === el.selectionEnd) { e.preventDefault(); sessionAct('interrupt'); return true; }
  if (e.key === 'Escape') { el.blur(); return true; }
  // Claude is waiting on a question or approval: ↑ from an empty box goes there.
  if (e.key === 'ArrowUp' && !el.value && focusRequest(pendingCard())) { e.preventDefault(); return true; }
  const up = e.key === 'ArrowUp' && !el.value.slice(0, el.selectionStart).includes('\n');
  const down = e.key === 'ArrowDown' && !el.value.slice(el.selectionEnd).includes('\n');
  if (!up && !down) return false;
  const past = $$('#transcript .t.user .x').map((x) => x.textContent);
  const h = S.hist && S.hist.id === S.drawer?.id ? S.hist : (S.hist = { id: S.drawer?.id, i: past.length, draft: '' });
  if (h.i === past.length) h.draft = el.value;
  const i = Math.max(0, Math.min(past.length, h.i + (up ? -1 : 1)));
  if (i === h.i) return false;
  e.preventDefault();
  h.i = i;
  el.value = i === past.length ? h.draft : past[i];
  growInput(el);
  el.setSelectionRange(el.value.length, el.value.length);
  return true;
}

function requestCard(r, controllable) {
  let input = '';
  try { input = JSON.stringify(r.input, null, 2); } catch { input = ''; }
  if (r.state !== 'pending') {
    return `<div class="request done"><div class="line"><span class="st ${r.state === 'allowed' || r.state === 'answered' ? 'ok' : r.state === 'denied' ? 'bad' : 'idle'}">${esc(r.state)}</span> <strong>${esc(r.summary)}</strong></div>
      <div class="faint">${esc(r.outcome || '')} ${r.decided_at ? '· ' + esc(ago(r.decided_at)) : ''}</div></div>`;
  }
  const expires = `<span class="faint mono" title="${esc(r.expires_at)}">expires ${esc(ago(r.expires_at))}</span>`;
  if (r.origin === 'hook') {
    return `<div class="request"><div class="line"><span class="st warn">${esc(r.kind)}</span><strong>${esc(r.summary)}</strong></div>
      <pre>${esc(input)}</pre><div class="unsupported">Observed via hooks. Answer it in the Claude terminal or Remote Control; the dashboard does not decide for sessions it does not control.</div></div>`;
  }
  let body = '';
  if (r.tool === 'AskUserQuestion') {
    const qs = (r.input && r.input.questions) || [];
    body = qs.map((q, qi) => `<fieldset><legend>${esc(q.header || 'Question')}: ${esc(q.question)}</legend>
      ${(q.options || []).map((o, oi) => `<label class="opt"><input type="${q.multiSelect ? 'checkbox' : 'radio'}" name="q-${esc(r.id)}-${qi}" value="${esc(o.label)}" data-question="${esc(q.question)}">${oi < 9 ? `<kbd class="kn" aria-hidden="true">${oi + 1}</kbd>` : ''} ${esc(o.label)} <span class="faint">${esc(o.description || '')}</span></label>`).join('')}
      <label class="opt">Other: <input type="text" data-other="${esc(q.question)}" data-req="${esc(r.id)}"></label></fieldset>`).join('');
    const multi = qs.length > 1 || qs.some((q) => q.multiSelect);
    return `<div class="request" data-req="${esc(r.id)}"><div class="line"><span class="st warn">question</span>${expires}</div>${body}
      ${controllable ? `<div class="req-keys faint">↑↓ move · 1–9 pick · ${multi ? 'Space toggles · Enter next, then sends' : 'Enter answers'} · Esc back to the message box</div>` : ''}
      <div class="actions"><button class="btn primary" data-decide="answer" data-req="${esc(r.id)}" ${controllable ? '' : 'disabled'}>Send answer</button>
      <button class="btn" data-decide="deny" data-req="${esc(r.id)}" ${controllable ? '' : 'disabled'}>Decline</button><span class="outcome faint"></span></div></div>`;
  }
  return `<div class="request" data-req="${esc(r.id)}"><div class="line"><span class="st warn">approval</span><strong>${esc(r.tool)}</strong>${expires}</div>
    <pre>${esc(input)}</pre>
    <div class="actions"><button class="btn primary" data-decide="allow" data-req="${esc(r.id)}" ${controllable ? '' : 'disabled'}><kbd class="kn" aria-hidden="true">1</kbd> Allow once</button>
    <button class="btn danger" data-decide="deny" data-req="${esc(r.id)}" ${controllable ? '' : 'disabled'}><kbd class="kn" aria-hidden="true">2</kbd> Deny</button>
    <input type="text" placeholder="Reason (optional, sent with deny)" data-reason="${esc(r.id)}"><span class="outcome faint"></span></div>
    ${controllable ? '<div class="req-keys faint">1 allow · 2 deny · arrows move · Enter in the reason box denies with it · Esc back to the message box</div>' : ''}</div>`;
}

// ---------------------------------------------------------------- answering from the keyboard
// A pending question or approval works like Claude's terminal prompt: arrows
// move between choices, digits pick, Enter confirms, Esc goes back to the
// message box. Works wherever request cards show (session panel, assistant).
const reqChoices = (card) => $$('input[data-question], input[data-other], [data-decide], input[data-reason]', card).filter((x) => !x.disabled && x.offsetParent);

function focusRequest(card) {
  const first = card && (card.querySelector('input[data-question]:checked') || reqChoices(card)[0]);
  if (first) { first.focus({ preventScroll: true }); first.scrollIntoView({ block: 'nearest' }); }
  return !!first;
}

// The first pending card in the open session panel.
const pendingCard = () => $('#drawer .con-pending .request[data-req]');

// Leaves the question el is in: on to the next question, else sends the
// answer (or focuses the send button when nothing is chosen yet).
function reqAdvance(card, el) {
  const sets = $$('fieldset', card);
  const next = sets[sets.indexOf(el.closest('fieldset')) + 1];
  if (next) { $('input', next)?.focus(); return; }
  const send = $('[data-decide="answer"]', card);
  const answered = $$('input[data-question]:checked', card).length || $$('input[data-other]', card).some((i) => i.value.trim());
  if (answered) send?.click(); else send?.focus();
}

function requestKey(e) {
  const card = e.target.closest?.('.request[data-req]');
  if (!card || e.ctrlKey || e.metaKey || e.altKey || e.isComposing) return false;
  const el = e.target, text = el.matches('input[type=text]');
  if ($('[data-decide="answer"], [data-decide="allow"]', card)?.disabled) return false; // not controllable, or already sent
  const list = reqChoices(card);
  const move = (d) => {
    e.preventDefault();
    const n = list[(list.indexOf(el) + d + list.length) % list.length];
    if (n) { n.focus(); n.scrollIntoView({ block: 'nearest' }); }
    return true;
  };
  switch (e.key) {
    case 'ArrowDown': return move(1);
    case 'ArrowUp': return move(-1);
    case 'ArrowRight': case 'ArrowLeft':
      return el.matches('button') ? move(e.key === 'ArrowRight' ? 1 : -1) : false;
    case 'Escape': {
      e.preventDefault();
      const c = card.closest('#assistant') ? $('#as-text') : $('#composer-text');
      if (c) c.focus(); else el.blur();
      return true;
    }
    case 'Enter':
      if (el.matches('button')) return false; // native click
      e.preventDefault();
      if (el.dataset.reason !== undefined) { $('[data-decide="deny"]', card)?.click(); return true; }
      if (el.type === 'radio') el.checked = true;
      reqAdvance(card, el);
      return true;
  }
  if (text || !/^[1-9]$/.test(e.key)) return false;
  e.preventDefault();
  const n = +e.key - 1;
  if (!$('fieldset', card)) { // approval: 1 allow, 2 deny
    $(`[data-decide="${['allow', 'deny'][n] || 'none'}"]`, card)?.click();
    return true;
  }
  const opt = $$('input[data-question]', el.closest('fieldset') || $('fieldset', card))[n];
  if (!opt) return true;
  opt.focus();
  if (opt.type === 'checkbox') { opt.checked = !opt.checked; return true; }
  opt.checked = true;
  reqAdvance(card, opt);
  return true;
}

async function decide(btn) {
  const id = btn.dataset.req, behavior = btn.dataset.decide;
  const card = btn.closest('.request');
  const inAssistant = !!btn.closest('#assistant');
  const body = { request_id: id, behavior };
  if (behavior === 'answer') {
    const answers = {};
    $$('input[data-question]', card).forEach((i) => { if (i.checked) answers[i.dataset.question] = answers[i.dataset.question] ? answers[i.dataset.question] + ', ' + i.value : i.value; });
    $$('input[data-other]', card).forEach((i) => { if (i.value.trim()) answers[i.dataset.other] = i.value.trim(); });
    if (!Object.keys(answers).length) { toast('Choose an answer first', true); return; }
    body.answers = answers;
  }
  if (behavior === 'deny') body.message = ($(`[data-reason="${CSS.escape(id)}"]`, card)?.value || '').trim();
  $$('button', card).forEach((b) => { b.disabled = true; });
  const out = $('.outcome', card);
  if (out) out.textContent = 'Sending…';
  try {
    const res = await api('/api/sessions/decide', body);
    if (out) out.textContent = res.request.outcome;
    toast(res.request.outcome);
  } catch (e) {
    if (out) out.textContent = e.message;
    toast((e.status === 409 ? 'Duplicate: ' : e.status === 410 ? 'Expired: ' : '') + e.message, true);
  }
  setTimeout(() => (inAssistant ? refreshAssistant(false) : refreshSession(true)), 300);
}

// ---------------------------------------------------------------- driven by Claude
// runUI carries out a command from the agent-workstream MCP server (the
// assistant panel, or Claude Code in a terminal). Only these actions exist.
async function runUI(c) {
  switch (c.action) {
    case 'open_item': if (c.id) await openItem(c.id); break;
    case 'open_session': if (c.id) await openSession(c.id); break;
    case 'open_epic': if (c.id) { closeModal(); await showView('const', { id: c.id }); } break;
    case 'show_focus': closeModal(); await showView('focus'); break;
    case 'close_panel': if (S.drawer) closeDrawer(); break;
    case 'select_workspace': {
      const ok = c.workspace === 'all' || S.boot.workspaces.some((w) => w.id === c.workspace);
      if (!ok) { toast('Unknown workspace ' + c.workspace, true); break; }
      await selectWorkspace(c.workspace, c.workstream || '');
      break;
    }
    case 'search': $('#search').value = c.q || ''; await doSearch(); break;
    case 'notify': toast(String(c.text || '').slice(0, 300)); break;
    case 'open_settings': openSettings(c.tab || 'workspaces'); break;
    case 'new_session': openNewSession({ cwd: c.cwd || '', prompt: c.prompt || '', link: c.link_item || '' }); break;
  }
}

// reportUI tells the server what this tab shows, so Claude can resolve "this".
function reportUI() {
  if (document.hidden) return;
  const ep = location.hash.match(/^#epic=([^&]+)/);
  const st = {
    view: currentView() === 'const' ? 'epic map' : 'focus', epic: ep ? decodeURIComponent(ep[1]) : undefined,
    workspace: S.ws, workspace_name: S.ws === 'all' ? 'All' : wsName(S.ws), workstream: S.stream || undefined,
    panel: S.drawer ? { type: S.drawer.type, id: S.drawer.id, title: ($('#drawer-title .sd-name') || $('#drawer-title')).textContent } : undefined,
    dialog: $('#modal').hidden ? undefined : $('#modal-title').textContent,
    search: $('#search').value || undefined,
  };
  const j = JSON.stringify(st);
  if (j === reportUI.last && Date.now() - (reportUI.at || 0) < 60000) return;
  reportUI.last = j; reportUI.at = Date.now();
  fetch('/api/ui/state', { method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Agent-Workstream': '1' }, body: j }).catch(() => {});
}

// ---------------------------------------------------------------- queue actions

// ---------------------------------------------------------------- search
let searchTimer;
async function doSearch() {
  const q = $('#search').value.trim();
  const box = $('#search-results');
  const seq = (doSearch.seq = (doSearch.seq || 0) + 1);
  if (!q) { box.hidden = true; $('#search').setAttribute('aria-expanded', 'false'); return; }
  const hits = (await api(`/api/search?q=${encodeURIComponent(q)}&ws=${encodeURIComponent(S.ws)}`).catch(() => [])) || [];
  if (seq !== doSearch.seq) return; // a newer query is on its way
  S.searchSel = hits.length ? 0 : -1;
  box.innerHTML = hits.length ? hits.map((h, i) => `<div role="option" id="sr-${i}" aria-selected="${i === 0}" data-${h.type === 'session' ? 'session' : 'item'}="${esc(h.id)}">
      <span class="kind-icon">${kindIcon[h.type] || '·'}</span><span class="ref">${esc(h.ref)}</span><span>${esc(h.title)}</span><span class="faint">${esc(h.state)}${S.ws === 'all' ? ' · ' + esc(wsName(h.workspace)) : ''}</span></div>`).join('')
    : '<div class="empty">No matches.</div>';
  box.hidden = false;
  $('#search').setAttribute('aria-expanded', 'true');
}
function moveSearch(d) {
  const opts = $$('#search-results [role=option]');
  if (!opts.length) return;
  S.searchSel = (S.searchSel + d + opts.length) % opts.length;
  opts.forEach((o, i) => o.setAttribute('aria-selected', i === S.searchSel));
  $('#search').setAttribute('aria-activedescendant', opts[S.searchSel].id);
  opts[S.searchSel].scrollIntoView({ block: 'nearest' });
}
function closeSearch() { $('#search-results').hidden = true; $('#search').setAttribute('aria-expanded', 'false'); }

// ---------------------------------------------------------------- live updates
function connectEvents() {
  if (S.es || document.hidden) return;
  const es = new EventSource('/api/events');
  S.es = es;
  const onChange = (e) => {
    if (Number(e.data) === S.lastVersion) return;
    clearTimeout(S.refetchTimer);
    S.refetchTimer = setTimeout(() => {
      loadOverview();
      if (S.drawer?.type === 'session') refreshSession(false);
      if (assistantOpen()) refreshAssistant(false);
      checkWorkEnvs();
    }, 250);
  };
  es.addEventListener('ui', (e) => { try { runUI(JSON.parse(e.data)); } catch (err) { toast('Could not show that: ' + err.message, true); } });
  es.addEventListener('changed', onChange);
  es.addEventListener('update', () => loadUpdate());
  es.addEventListener('hello', onChange); // reconnects: catch up on what changed meanwhile
  es.onerror = () => { if (es.readyState === EventSource.CLOSED) { S.es = null; setTimeout(connectEvents, 5000); } };
}
document.addEventListener('visibilitychange', () => {
  if (document.hidden) { S.es?.close(); S.es = null; return; }
  connectEvents();
  loadOverview();
  if (S.drawer?.type === 'session') refreshSession(false);
  // Coming back to the tab: refresh Shortcut and GitHub if the data is over 2 minutes old.
  const si = syncInfo();
  if (!si.running && (!si.at || Date.now() - new Date(si.at) > 120000)) syncNow(true);
});

// When Shortcut and GitHub last synced for the current workspace (the older of the two).
function syncInfo() {
  const rows = (S.ov?.sync || []).filter((r) => r.enabled && (r.source === 'shortcut' || r.source === 'github') && (S.ws === 'all' || r.workspace === S.ws));
  const at = rows.map((r) => r.last_success).filter(Boolean).sort()[0] || '';
  return { at, running: rows.some((r) => r.running), error: rows.some((r) => r.error) };
}

function syncNow(quiet = false) {
  if (!quiet) watchSync(enabledSources());
  return api('/api/sync', { workspace: S.ws }).then(() => { if (!quiet) toast('Refreshing ' + enabledSources().map(srcName).join(', ') + '…'); }).catch((e) => { S.syncWatch = {}; if (!quiet) toast(e.message, true); });
}
setInterval(() => { if (!document.hidden && S.ov) loadOverview(); }, 60000); // refresh relative ages and liveness

// ---------------------------------------------------------------- theme
function applyTheme(t) {
  const dark = t === 'dark' || (t === 'system' && matchMedia('(prefers-color-scheme: dark)').matches);
  document.documentElement.dataset.theme = dark ? 'dark' : 'light';
  localStorage.setItem('theme', t);
  S.theme = t;
}

// ---------------------------------------------------------------- modal / settings
function openModal(title, html) {
  openModal.prev = document.activeElement;
  $('#modal-title').textContent = title;
  $('#modal-body').innerHTML = html;
  $('#modal').hidden = false;
  $('#modal-title').focus();
}
function closeModal() {
  $('#modal').hidden = true;
  if (openModal.prev && document.contains(openModal.prev)) openModal.prev.focus();
}

const lines = (a) => (a || []).join('\n');
const splitLines = (s) => s.split(/[\n,]/).map((x) => x.trim()).filter(Boolean);

async function openSettings(tab = 'workspaces') {
  S.boot = await api('/api/bootstrap');
  const tabs = [['workspaces', 'Workspaces'], ['checkouts', 'Checkouts'], ['workstreams', 'Workstreams'], ['claude', 'Claude'], ['remote', 'Remote'], ['network', 'Network access'], ['updates', 'Updates'], ['diag', 'Diagnostics'], ['keys', 'Keyboard']];
  openModal('Settings', `<div class="tabs" role="tablist">${tabs.map(([k, l]) => `<button role="tab" data-tab="${k}" aria-selected="${k === tab}">${l}</button>`).join('')}</div><div id="settings-body"></div>`);
  renderSettingsTab(tab);
}

// again redraws a settings tab after an await, unless you moved to another tab or closed the dialog.
function again(tab) { if (S.settingsTab === tab && !$('#modal').hidden && $('#settings-body')) renderSettingsTab(tab); }
// guard makes a click handler report failures instead of failing silently.
const guard = (fn) => async (...a) => { try { await fn(...a); } catch (e) { toast(e.message, true); } };

// Collapsible settings sections. Every <h3>/<h4> heading in a settings tab, with
// the content up to the next heading, becomes a <details> section. Tabs render
// (and re-render) freely; an observer wraps whatever they draw. Sections start
// collapsed, so a tab opens as a short list of headings; the ones you open are
// remembered per tab. A heading with data-open (fresh results, say) starts open.
const OPEN_KEY = 'settings.open';
const opened = new Set((() => { try { return JSON.parse(localStorage.getItem(OPEN_KEY) || '[]'); } catch { return []; } })());
// Counts in headings ("SSH hosts (2)") do not change the key.
const sectKey = (title) => S.settingsTab + ':' + title.replace(/\d+/g, '#').replace(/\s+/g, ' ').trim();
function setOpened(key, open) {
  open ? opened.add(key) : opened.delete(key);
  try { localStorage.setItem(OPEN_KEY, JSON.stringify([...opened])); } catch {}
}
function wrapSections(root, tag, stops) {
  for (const h of [...root.querySelectorAll(tag)]) {
    if (h.closest('summary, .no-collapse')) continue;
    const parent = h.parentNode;
    const det = document.createElement('details');
    det.className = 'sect sect-' + tag;
    const key = sectKey(h.textContent);
    det.open = h.hasAttribute('data-open') || opened.has(key);
    const sum = document.createElement('summary');
    parent.insertBefore(det, h);
    sum.appendChild(h);
    det.appendChild(sum);
    // Take the following siblings up to the next heading, a block holding one, or
    // a .sect-break (a block that fills in its own sections later).
    while (det.nextSibling) {
      const n = det.nextSibling;
      if (n.nodeType === 1 && (n.matches(stops + ', .sect-break') || n.querySelector(stops))) break;
      det.appendChild(n);
    }
    det.addEventListener('toggle', () => setOpened(key, det.open));
  }
}
function collapsify(root) {
  wrapSections(root, 'h3', 'h3');
  wrapSections(root, 'h4', 'h3, h4');
}
let settingsObserver;
function watchSettings() {
  const body = $('#settings-body');
  if (!body) return;
  settingsObserver?.disconnect();
  let queued = false;
  settingsObserver = new MutationObserver(() => {
    if (queued) return;
    queued = true;
    queueMicrotask(() => { queued = false; collapsify(body); });
  });
  settingsObserver.observe(body, { childList: true, subtree: true });
}

async function renderSettingsTab(tab) {
  watchSettings();
  S.settingsTab = tab;
  $$('#modal [data-tab]').forEach((b) => b.setAttribute('aria-selected', b.dataset.tab === tab));
  const el = $('#settings-body');
  if (tab === 'workspaces') {
    const wsSel = S.settingsWS || S.boot.workspaces[0]?.id || '';
    const w = S.boot.workspaces.find((x) => x.id === wsSel) || { id: '', name: '', shortcut: {}, github: {}, notion: { sources: [] }, environments: [], identities: [], secrets: {} };
    const env = (w.environments || []).find((e) => (e.kind || 'local') === 'local') || { id: 'local', host: 'local', kind: 'local', roots: [], enabled: true };
    const me = (w.identities || []).find((i) => i.me) || {};
    const src = w.notion?.sources || [];
    el.innerHTML = `<div class="line"><label for="ws-pick">Workspace</label> <select id="ws-pick">${S.boot.workspaces.map((x) => `<option value="${esc(x.id)}" ${x.id === w.id ? 'selected' : ''}>${esc(x.name)}</option>`).join('')}<option value="">+ New workspace</option></select>
      ${w.demo ? '<span class="basis">demo fixtures</span>' : ''} <button class="btn small" type="button" id="ws-setup">Set up credentials…</button></div>
      <p class="faint">Credentials are kept server-side in: ${esc(S.boot.secret_backend || '')}. They are never sent back to the browser.</p>
      <form id="ws-form" class="form">
        <label for="f-id">ID</label><input type="text" id="f-id" class="mono" value="${esc(w.id)}" ${w.id ? 'readonly' : ''} required pattern="[a-z0-9_-]+">
        <label for="f-name">Name</label><input type="text" id="f-name" value="${esc(w.name)}">
        <label for="f-sync">Sync every (minutes)</label><input type="text" id="f-sync" value="${esc(w.sync_minutes || 5)}">
        <section class="full"><h3>Shortcut</h3><div class="form">
          <label for="f-sc-en">Enabled</label><input type="checkbox" id="f-sc-en" ${w.shortcut?.enabled ? 'checked' : ''}>
          <label for="f-sc-w">Allow changes (state, owner, comments)</label><input type="checkbox" id="f-sc-w" ${w.shortcut?.allow_writes ? 'checked' : ''}>
          <label for="f-sc-tok">API token ${w.secrets?.shortcut ? '<span class="basis">set</span>' : ''}</label><input type="password" id="f-sc-tok" placeholder="${w.secrets?.shortcut ? '•••• (leave blank to keep)' : 'Shortcut API token'}" autocomplete="off">
          <label for="f-sc-owner">Owner (mention name)</label><input type="text" id="f-sc-owner" class="mono" value="${esc(w.shortcut?.owner || '')}">
          <label for="f-sc-wf">Workflow</label><input type="text" id="f-sc-wf" value="${esc(w.shortcut?.workflow || '')}">
          <label for="f-sc-ready">Ready states (queue)</label><textarea id="f-sc-ready">${esc(lines(w.shortcut?.ready_states))}</textarea>
          <label for="f-sc-active">Active states</label><textarea id="f-sc-active">${esc(lines(w.shortcut?.active_states))}</textarea>
          <label for="f-sc-epic">Upcoming epic states</label><textarea id="f-sc-epic">${esc(lines(w.shortcut?.epic_states))}</textarea>
          <label for="f-sc-team">Include team stories in active epics</label><input type="checkbox" id="f-sc-team" ${w.shortcut?.include_team ? 'checked' : ''}>
        </div></section>
        <section class="full"><h3>GitHub</h3><div class="form">
          <label for="f-gh-en">Enabled</label><input type="checkbox" id="f-gh-en" ${w.github?.enabled ? 'checked' : ''}>
          <label for="f-gh-w">Allow changes (comment, review, re-run, merge)</label><input type="checkbox" id="f-gh-w" ${w.github?.allow_writes ? 'checked' : ''}>
          <label for="f-gh-tok">Token ${w.secrets?.github ? '<span class="basis">set</span>' : ''}</label><input type="password" id="f-gh-tok" placeholder="${w.secrets?.github ? '•••• (leave blank to keep)' : 'Fine-grained token (see README for permissions)'}" autocomplete="off">
          <label for="f-gh-gh">Use <code>gh auth token</code> if no token</label><input type="checkbox" id="f-gh-gh" ${w.github?.use_gh ? 'checked' : ''}>
          <label for="f-gh-login">My login</label><input type="text" id="f-gh-login" class="mono" value="${esc(w.github?.login || '')}">
          <label for="f-gh-repos">Repositories (owner/name)</label><textarea id="f-gh-repos" class="mono">${esc(lines(w.github?.repos))}</textarea>
        </div></section>
        <section class="full"><h3>Notion (configured data sources only)</h3><div class="form">
          <label for="f-no-en">Enabled</label><input type="checkbox" id="f-no-en" ${w.notion?.enabled ? 'checked' : ''}>
          <label for="f-no-w">Allow changes (status, comments)</label><input type="checkbox" id="f-no-w" ${w.notion?.allow_writes ? 'checked' : ''}>
          <label for="f-no-tok">Integration token ${w.secrets?.notion ? '<span class="basis">set</span>' : ''}</label><input type="password" id="f-no-tok" placeholder="${w.secrets?.notion ? '•••• (leave blank to keep)' : 'Internal integration secret'}" autocomplete="off">
          <label class="full">Data sources — one per line: <code>data_source_id | name | title prop | status prop | owner prop | priority prop | Shortcut-epic prop | date prop | active values; | next values;</code></label>
          <textarea id="f-no-src" class="full mono">${esc(src.map((s) => [s.id, s.name, s.title_prop, s.status_prop, s.owner_prop, s.priority_prop, s.epic_prop, s.date_prop, (s.active_values || []).join(';'), (s.next_values || []).join(';')].join(' | ')).join('\n'))}</textarea>
        </div></section>
        <section class="full"><h3>Execution environment (primary Linux host)</h3><div class="form">
          <label for="f-env-id">Environment id</label><input type="text" id="f-env-id" class="mono" value="${esc(env.id)}">
          <label for="f-env-profile">Claude profile (CLAUDE_CONFIG_DIR; blank = ~/.claude)</label><input type="text" id="f-env-profile" class="mono" value="${esc(env.profile || '')}">
          <label for="f-env-roots">Allowed checkout roots</label><textarea id="f-env-roots" class="mono">${esc(lines(env.roots))}</textarea>
          <label for="f-env-en">Enabled</label><input type="checkbox" id="f-env-en" ${env.enabled ? 'checked' : ''}>
          <p class="full faint">Remote hosts are added under Settings → Remote, as SSH environments.</p>
        </div></section>
        <section class="full"><h3>Identities</h3><div class="form">
          <label for="f-me-sc">My Shortcut mention name</label><input type="text" id="f-me-sc" class="mono" value="${esc(me.shortcut || '')}">
          <label for="f-me-gh">My GitHub login</label><input type="text" id="f-me-gh" class="mono" value="${esc(me.github || '')}">
          <label for="f-me-no">My Notion name</label><input type="text" id="f-me-no" value="${esc(me.notion || '')}">
        </div></section>
        <div class="full line"><button class="btn primary" type="submit">Save</button> ${w.id ? `<button class="btn" type="button" id="ws-sync">Sync now</button> <button class="btn danger" type="button" id="ws-delete">Delete workspace</button>` : ''}
          ${w.demo ? `<button class="btn" type="button" id="ws-demo-fail" title="Simulate an unauthorised GitHub connector">Toggle simulated GitHub failure</button>` : ''}</div>
      </form>`;
    $('#ws-setup').onclick = () => openSetup(w.id && !w.demo ? w.id : '');
    $('#ws-pick').onchange = (e) => { S.settingsWS = e.target.value; again('workspaces'); };
    $('#ws-form').onsubmit = (e) => { e.preventDefault(); saveWorkspace(w); };
    $('#ws-sync') && ($('#ws-sync').onclick = () => api('/api/sync', { workspace: w.id }).then(() => toast('Sync started')).catch((e) => toast(e.message, true)));
    $('#ws-delete') && ($('#ws-delete').onclick = guard(async () => {
      if (!confirm(`Delete workspace “${w.name}” and its cached data, queue order and links? This cannot be undone.`)) return;
      await api('/api/workspaces/delete', { id: w.id }); S.settingsWS = ''; await reboot(); again('workspaces');
    }));
    $('#ws-demo-fail') && ($('#ws-demo-fail').onclick = guard(async () => {
      S.demoFail = !S.demoFail;
      await api('/api/demo/fail', { workspace: w.id, provider: 'github', fail: S.demoFail });
      toast(S.demoFail ? 'GitHub now fails as unauthorised; cached data stays visible' : 'GitHub failure cleared');
    }));
  } else if (tab === 'checkouts') {
    renderCheckouts(el);
  } else if (tab === 'workstreams') {
    const streams = S.boot.workstreams || [];
    el.innerHTML = `<p class="faint">A workstream filters a workspace by Shortcut epic ids, labels, repositories, worktree paths or explicit items. Linked PRs, stories and projects follow.</p>
      ${streams.map((s) => `<h3>${esc(s.name || s.id)}</h3>${streamForm(s)}`).join('') || '<p class="faint">No workstreams yet.</p>'}
      <details class="add"><summary>Add a workstream</summary>${streamForm({ id: '', workspace: S.boot.workspaces[0]?.id || '', name: '' })}</details>`;
    $$('.stream-form').forEach((f) => { f.onsubmit = (e) => { e.preventDefault(); saveStream(f); }; });
    $$('[data-del-stream]').forEach((b) => { b.onclick = guard(async () => { await api('/api/workstreams/delete', { id: b.dataset.delStream }); await reboot(); again('workstreams'); }); });
  } else if (tab === 'claude') {
    const c = S.boot.capabilities || {};
    const h = S.boot.hooks || {};
    el.innerHTML = `<dl class="kv"><dt>Claude CLI</dt><dd class="mono">${esc(c.claude_path || 'not found')} ${esc(c.claude_version || '')}</dd>
      <dt>claude agents --json</dt><dd>${c.agents_json ? '<span class="st ok">available</span>' : `<span class="st bad">unavailable</span> ${esc(c.agents_error || '')}`}</dd>
      <dt>Agent SDK bridge</dt><dd>${c.bridge ? '<span class="st ok">installed</span>' : `<span class="st bad">unavailable</span> ${esc(c.bridge_reason || '')}`}</dd>
      <dt>Hooks</dt><dd>${h.installed ? `<span class="st ok">installed</span> (${h.events} handlers in <span class="mono">${esc(h.path)}</span>)` : '<span class="st idle">not installed</span>'} ${h.events_received ? '· events received' : '· no events received yet'}</dd>
      <dt>Account-wide coverage</dt><dd>${esc(c.account_wide || '')}</dd><dt>Checked</dt><dd>${time(c.checked_at)}</dd></dl>
      <div class="line"><button class="btn" id="cl-rescan">Re-detect now</button>
        <button class="btn" id="cl-hooks">${h.installed ? 'Reinstall hooks' : 'Install lifecycle hooks'}</button>
        ${h.installed ? '<button class="btn" id="cl-unhooks">Remove hooks</button>' : ''}
        <button class="btn danger" id="cl-clear">Clear cached session content</button></div>
      <h3>Claude Code tools for this dashboard (MCP)</h3>
      <p>The <strong>✦ Claude</strong> panel (key <kbd>c</kbd>) already has them. To use them from Claude Code in a terminal too, add the agent-workstream MCP server once:</p>
      <div class="line" id="cl-mcp"><span class="faint">Loading…</span></div>
      <p class="faint">Claude can then read your focus queue, tickets and agents, start and message agents (after asking you), and open things in this dashboard while it is open.</p>
      <p class="faint">Hooks add http handlers to your Claude user settings (a timestamped backup is written first). They only report lifecycle, permission and subagent events to this loopback dashboard; they never answer prompts and do not block Claude if the dashboard is down.</p>
      <h3>Capability matrix</h3>
      <table class="matrix"><thead><tr><th>Session type</th><th>Discovery</th><th>Live status</th><th>Read</th><th>Control</th><th>Browser handoff</th><th>Via</th></tr></thead>
      <tbody>${(c.matrix || []).map((m) => `<tr><th scope="row">${esc(m.type)}</th><td>${esc(m.discovery)}</td><td>${esc(m.status)}</td><td>${esc(m.read)}</td><td>${esc(m.control)}</td><td>${esc(m.handoff)}</td><td>${esc(m.via)}${m.notes ? `<br><span class="faint">${esc(m.notes)}</span>` : ''}</td></tr>`).join('')}</tbody></table>`;
    api('/api/mcp').then((m) => { const x = $('#cl-mcp'); if (x) x.innerHTML = `<code class="mono">${esc(m.command)}</code> <button class="small" data-copy="${esc(m.command)}">copy</button>`; }).catch(() => {});
    $('#cl-rescan').onclick = guard(async () => { await api('/api/claude/refresh', {}); await reboot(); again('claude'); });
    $('#cl-hooks').onclick = guard(async () => {
      if (!confirm('Add agent-workstream http hooks to your Claude user settings (~/.claude/settings.json)? A backup is written first.')) return;
      try { const r = await api('/api/hooks/install', {}); toast('Hooks installed in ' + r.path); } catch (e) { toast(e.message, true); }
      await reboot(); again('claude');
    });
    $('#cl-unhooks') && ($('#cl-unhooks').onclick = guard(async () => { await api('/api/hooks/uninstall', {}); await reboot(); again('claude'); }));
    $('#cl-clear').onclick = guard(async () => { if (!confirm('Delete cached transcripts, last outputs and decided request inputs?')) return; await api('/api/sessions/clear-content', {}); toast('Cleared cached session content'); });
  } else if (tab === 'remote') {
    renderRemoteTab(el);
  } else if (tab === 'network') {
    const n = S.boot.lan || {};
    el.innerHTML = !n.enabled
      ? `<p>The dashboard is only served on this machine's loopback address. To reach it from other devices, set <code>AGENT_WORKSTREAM_ADDR=0.0.0.0:7788</code> in <code>~/.config/agent-workstream/env</code> (the installer does this) and restart the service. Other devices then get it over HTTPS on the same port, after signing in with a password; this machine keeps <code>http://127.0.0.1:7788</code>.</p>`
      : `<dl class="kv"><dt>Address</dt><dd class="mono">https://&lt;this machine&gt;:${esc((n.addr || '').split(':').pop())}/</dd>
          <dt>Certificate</dt><dd>${n.custom_cert ? 'your certificate' : 'self-signed: your browser will warn once; check that it shows this SHA-256 fingerprint'}<br><span class="mono small">${esc((n.fingerprint || '').match(/../g)?.join(':') || '')}</span></dd>
          <dt>Password</dt><dd>${n.password_set ? '<span class="st ok">set</span>' : '<span class="st bad">not set: network sign-in is disabled</span>'}</dd></dl>
        ${n.via_network ? `<p class="faint">The password can only be changed on the machine itself (loopback address or <code>agent-workstream web-password</code>).</p><button class="btn" id="net-logout">Sign out</button>`
        : `<form id="net-pw" class="form"><label for="net-pw1">New password (12+ characters)</label><input type="password" id="net-pw1" autocomplete="new-password" minlength="12" required>
            <label for="net-pw2">Repeat</label><input type="password" id="net-pw2" autocomplete="new-password" minlength="12" required>
            <div class="full line"><button class="btn primary" type="submit">Set password</button> <span class="faint">Signs out every browser connected over the network.</span></div></form>`}`;
    $('#net-logout') && ($('#net-logout').onclick = async () => { await api('/logout', {}).catch(() => {}); location.href = '/login'; });
    $('#net-pw') && ($('#net-pw').onsubmit = async (e) => {
      e.preventDefault();
      if ($('#net-pw1').value !== $('#net-pw2').value) { toast('The passwords differ', true); return; }
      try { await api('/api/web-password', { password: $('#net-pw1').value }); toast('Password set'); await reboot(); again('network'); } catch (err) { toast(err.message, true); }
    });
  } else if (tab === 'updates') {
    renderUpdates(el);
  } else if (tab === 'diag') {
    let d;
    try { d = await api('/api/diagnostics'); } catch (e) { d = { error: e.message }; }
    if (S.settingsTab !== tab) return;
    el.innerHTML = `<pre class="mono">${esc(JSON.stringify(d, null, 2))}</pre>`;
  } else if (tab === 'keys') {
    el.innerHTML = `<dl class="kv">${[['/', 'Search'], ['0–9', 'Switch workspace (0 = All)'], ['[ / ]', 'Previous / next workspace'], ['s', 'Focus workstream switcher'], ['j / k', 'Move selection in a list'],
      ['Enter', 'Open detail'], ['Esc', 'Close detail / dialog'], ['r', 'Refresh all sources'],
      ['t', 'Toggle theme'], [',', 'Settings'], ['n', 'New Claude session'], ['a', 'Agents: running and recent sessions'], ['c', 'Claude assistant: open, or jump to its input; again to close'], ['e', 'Collapse or expand the epics bar']].map(([k, v]) => `<dt><kbd class="mono">${esc(k)}</kbd></dt><dd>${esc(v)}</dd>`).join('')}</dl>`;
  }
}

// ---------------------------------------------------------------- updates
// The service checks for releases every few hours; the header shows a button
// when a newer one is out, and Settings → Updates installs it.
async function loadUpdate() {
  try { S.update = await api('/api/update'); } catch { return; }
  const u = S.update, b = $('#btn-update');
  b.hidden = !u.available || !!S.updating;
  b.textContent = `Update to ${u.latest}`;
  if (S.settingsTab === 'updates' && !$('#modal').hidden) again('updates');
}

function renderUpdates(el) {
  const u = S.update || {};
  const when = u.checked_at ? ago(u.checked_at) : 'not yet';
  let state;
  if (S.updating) state = `<p><span class="spin" aria-hidden="true"></span> Installing ${esc(S.updating)}… the dashboard restarts and reloads by itself.</p>`;
  else if (!u.release) state = `<p>This is a source build (<span class="mono">${esc(u.current || '')}</span>), so it is not offered releases. Update it with <span class="mono">git pull && ./scripts/install.sh</span>, or switch to releases with <span class="mono">agent-workstream upgrade</span>.</p>`;
  else if (u.available) state = `<p><b>${esc(u.latest)}</b> is available. You have ${esc(u.current)}. <a href="${esc(u.url)}" target="_blank" rel="noopener">Release notes</a></p>
    <p><button class="btn primary" id="up-install">Install ${esc(u.latest)}</button> <span class="faint">Downloads the release, checks its checksum and restarts the service. Settings and data are kept.</span></p>`;
  else if (u.latest) state = `<p>You have the latest release, <b>${esc(u.current)}</b>.</p>`;
  else state = `<p>Version <b>${esc(u.current || '')}</b>.</p>`;
  el.innerHTML = `${state}
    <dl class="kv"><dt>Automatic checks</dt><dd>${u.enabled ? 'every 6 hours' : 'off (AGENT_WORKSTREAM_NO_UPDATE_CHECK is set)'}</dd>
    <dt>Last checked</dt><dd>${esc(when)}${u.error ? ` · <span class="err">${esc(u.error)}</span>` : ''}</dd></dl>
    ${u.release ? '<p><button class="small" id="up-check">Check now</button></p>' : ''}
    <p class="faint">From a terminal: <span class="mono">agent-workstream upgrade --check</span> and <span class="mono">agent-workstream upgrade</span>.</p>`;
  $('#up-check') && ($('#up-check').onclick = guard(async () => {
    $('#up-check').disabled = true;
    S.update = await api('/api/update/check', {});
    loadUpdate(); again('updates');
  }));
  $('#up-install') && ($('#up-install').onclick = guard(async () => installUpdate(u.latest)));
}

async function installUpdate(tag) {
  const r = await api('/api/update/install', { version: tag });
  S.updating = tag;
  $('#btn-update').hidden = true;
  again('updates');
  toast(`Installing ${tag}…`);
  const until = Date.now() + 5 * 60 * 1000;
  const poll = async () => {
    try {
      const u = await api('/api/update');
      if (u.current === tag) { toast(`Updated to ${tag}`); setTimeout(() => location.reload(), 800); return; }
    } catch { /* restarting */ }
    if (Date.now() > until) { S.updating = ''; again('updates'); toast(`The update has not finished after 5 minutes. See ${r.log}`, true); return; }
    setTimeout(poll, 3000);
  };
  setTimeout(poll, 3000);
}

// ---------------------------------------------------------------- checkouts
function localEnvs() {
  const out = [];
  for (const w of S.boot.workspaces) for (const e of w.environments || []) if (e.enabled && !out.some((x) => x.id === e.id)) out.push(e);
  return out;
}

function checkoutLine(c, o = {}) {
  return `<span class="ck-main"><b>${esc(c.label || c.path.split('/').pop())}</b> <span class="mono faint">${esc(c.path)}</span></span>
    <span class="ck-meta">${o.best ? '<span class="st ok">best match</span> ' : ''}${[o.env !== false && c.env, c.repo, c.branch && '⎇ ' + c.branch, c.unsaved && 'not saved', c.missing && 'missing', c.busy?.length && 'agent running'].filter(Boolean).map((x) => `<span class="basis">${esc(x)}</span>`).join(' ')}</span>`;
}

async function renderCheckouts(el, found) {
  let list;
  try { list = (await api('/api/checkouts')).checkouts || []; } catch (e) { if (S.settingsTab === 'checkouts') el.textContent = e.message; return; }
  if (S.settingsTab !== 'checkouts') return;
  const envs = localEnvs();
  const have = new Set(list.map((c) => c.env + '\0' + c.path));
  const fresh = (found || []).filter((c) => !have.has(c.env + '\0' + c.path));
  el.innerHTML = `<p class="faint">Existing checkouts, worktrees or other directories where agents can start. When you pick up work, the best match for the story or PR (same repository, a branch for it) is suggested. Each path must be inside its environment's approved roots.</p>
    ${list.length ? `<ul class="ck-list">${list.map((c, i) => `<li>${checkoutLine(c)}<button class="btn small" type="button" data-ck-del="${i}">Remove</button></li>`).join('')}</ul>` : '<p class="faint">No checkouts saved yet.</p>'}
    <div class="line">${envs.filter((e) => (e.kind || 'local') === 'local').map((e) => `<button class="btn" type="button" data-ck-find="${esc(e.id)}">Find checkouts in ${esc(e.id)}</button>`).join(' ')}</div>
    ${found ? (fresh.length ? `<h3 data-open>Found ${fresh.length}</h3>
      <div class="line ck-tools"><input type="search" id="ck-filter" placeholder="Filter by repository, path or branch" aria-label="Filter found checkouts" list="ck-repos" value="${esc(S.ckFilter || '')}">
        <datalist id="ck-repos">${[...new Set(fresh.map((c) => c.repo).filter(Boolean))].sort().map((r) => `<option value="${esc(r)}">`).join('')}</datalist>
        <button class="btn small" type="button" id="ck-all">Select all</button> <button class="btn small" type="button" id="ck-none">Unselect all</button>
        <span class="faint" id="ck-count" aria-live="polite"></span></div>
      <ul class="ck-list">${fresh.map((c, i) => `<li data-ck-row="${i}"><label class="ck-pick"><input type="checkbox" data-ck-new="${i}" checked> ${checkoutLine(c)}</label></li>`).join('')}</ul>
      <div class="line"><button class="btn primary" type="button" id="ck-add-found">Add selected</button></div>` : '<p class="faint">No new checkouts found.</p>') : ''}
    <details class="add"><summary>Add a checkout by path</summary>
    <form id="ck-form" class="form">
      <label for="ck-env">Environment</label><select id="ck-env">${envs.map((e) => `<option value="${esc(e.id)}">${esc(e.id)}${e.kind === 'ssh' ? ' (ssh)' : ''} — ${esc((e.roots || []).join(', '))}</option>`).join('')}</select>
      <label for="ck-path">Directory</label><input type="text" id="ck-path" class="mono" required placeholder="/home/me/code/repo">
      <label for="ck-label">Name (optional)</label><input type="text" id="ck-label">
      <div class="full"><button class="btn primary" type="submit">Add checkout</button></div></form></details>`;
  const save = async (next) => {
    try { await api('/api/checkouts', { checkouts: next.map(({ env, path, label, repo }) => ({ env, path, label, repo })) }); toast('Checkouts saved'); renderCheckouts(el, found); } catch (e) { toast(e.message, true); }
  };
  $$('[data-ck-del]', el).forEach((b) => { b.onclick = () => save(list.filter((_, i) => i !== +b.dataset.ckDel)); });
  $$('[data-ck-find]', el).forEach((b) => {
    b.onclick = async () => {
      b.disabled = true;
      try { const r = await api('/api/checkouts/discover', { env: b.dataset.ckFind }); renderCheckouts(el, r.checkouts || []); } catch (e) { toast(e.message, true); b.disabled = false; }
    };
  });
  // Found checkouts: filter by repository (owner/name from origin), path, name
  // or branch. Select all / Unselect all and Add selected act on the rows shown.
  const shown = (i) => !$(`[data-ck-row="${i}"]`, el).hidden;
  const picked = () => fresh.filter((_, i) => shown(i) && $(`[data-ck-new="${i}"]`, el).checked);
  const recount = () => {
    const n = fresh.filter((_, i) => shown(i)).length;
    const k = picked().length;
    $('#ck-count', el).textContent = `${k} of ${n} selected${n < fresh.length ? ` (${fresh.length - n} hidden by the filter)` : ''}`;
    $('#ck-add-found', el).disabled = !k;
    $('#ck-add-found', el).textContent = k ? `Add ${k} selected` : 'Add selected';
  };
  const applyFilter = () => {
    const q = (S.ckFilter || '').toLowerCase().trim();
    fresh.forEach((c, i) => {
      const hay = [c.repo, c.path, c.label, c.branch].filter(Boolean).join(' ').toLowerCase();
      $(`[data-ck-row="${i}"]`, el).hidden = !!q && !q.split(/\s+/).every((w) => hay.includes(w));
    });
    recount();
  };
  const setShown = (on) => { fresh.forEach((_, i) => { if (shown(i)) $(`[data-ck-new="${i}"]`, el).checked = on; }); recount(); };
  if ($('#ck-filter', el)) {
    $('#ck-filter', el).oninput = (e) => { S.ckFilter = e.target.value; applyFilter(); };
    $('#ck-all', el).onclick = () => setShown(true);
    $('#ck-none', el).onclick = () => setShown(false);
    $$('[data-ck-new]', el).forEach((b) => { b.onchange = recount; });
    $('#ck-add-found', el).onclick = () => save([...list, ...picked()]);
    applyFilter();
  }
  $('#ck-form', el).onsubmit = (e) => { e.preventDefault(); save([...list, { env: $('#ck-env').value, path: $('#ck-path').value.trim(), label: $('#ck-label').value.trim() }]); };
}

// ---------------------------------------------------------------- remote hosts
function sshEnvs() {
  const out = [];
  for (const w of S.boot.workspaces) for (const e of w.environments || []) if (e.kind === 'ssh') out.push({ ...e, ws: w.id, wsName: w.name });
  return out;
}

function remoteStatus(envID) {
  return ((S.boot.capabilities || {}).remotes || []).find((r) => r.kind === 'ssh' && r.env === envID);
}

function remoteBadge(st, enabled) {
  if (!enabled) return '<span class="st idle">disabled</span>';
  if (!st) return '<span class="st idle">not connected yet</span>';
  if (st.connected) return `<span class="st ok">connected</span>${st.persistent ? ' <span class="faint">sessions survive disconnects</span>' : ''}`;
  const since = st.down_since ? ` since ${esc(new Date(st.down_since).toLocaleTimeString())}` : '';
  const next = st.retry_at ? `; next attempt ${esc(new Date(st.retry_at).toLocaleTimeString())}` : '';
  if (st.persistent) return `<span class="st warn">reconnecting</span> <span class="faint">unreachable${since}${next}; sessions keep running on the host. ${esc(st.error || '')}</span>`;
  return `<span class="st bad">unreachable</span> <span class="faint">${esc(st.error || '')}${next}</span>`;
}

// loadText summarises a host's capacity: "16 CPUs · load 3.2 · 12.0 GiB free · 2 dashboard sessions".
function loadText(l) {
  if (!l) return '';
  const parts = [`${l.cpus} CPU${l.cpus === 1 ? '' : 's'}`];
  if (l.load1 >= 0) parts.push(`load ${l.load1.toFixed(1)}`);
  if (l.mem_avail_mb) parts.push(`${(l.mem_avail_mb / 1024).toFixed(1)} GiB free`);
  parts.push(`${l.hosted} dashboard session${l.hosted === 1 ? '' : 's'}`);
  return parts.join(' · ');
}

function installText(i) {
  if (!i) return '';
  const head = i.running ? 'Installing…' : i.error ? 'Install failed' : 'Installed';
  const when = i.at ? ` (${i.auto ? 'automatic, ' : ''}${ago(i.at)})` : '';
  const last = (i.steps || []).slice(-1)[0] || '';
  return `<dt>agent-workstream</dt><dd>${esc(head + when)}${i.running && last ? ': ' + esc(last) : ''}${i.error ? `<br><span class="bad">${esc(i.error)}</span>` : ''}${i.warning ? `<br><span class="faint">${esc(i.warning)}</span>` : ''}</dd>`;
}

function renderRemoteTab(el) {
  const envs = sshEnvs();
  const editing = envs.find((e) => e.id === S.editEnv) || null;
  const e = editing || { id: '', ws: S.boot.workspaces.find((w) => !w.demo)?.id || S.boot.workspaces[0]?.id || '', enabled: true, kind: 'ssh', roots: [], ssh: { host: '', host_key_policy: 'strict', hook_port: 7789 } };
  const t = e.ssh || {};
  const rows = envs.map((x) => {
    const st = remoteStatus(x.id);
    const h = st?.hello;
    return `<div class="card"><div class="line"><strong class="mono">${esc(x.id)}</strong> ${remoteBadge(st, x.enabled)} <span class="faint">workspace ${esc(x.wsName)}</span></div>
      <dl class="kv"><dt>Target</dt><dd class="mono">${esc(st?.target || x.ssh?.host || '')}</dd>
      ${h ? `<dt>Host</dt><dd class="mono">${esc(h.host)} · ${esc(h.os)}/${esc(h.arch)} · agent-workstream ${esc(h.version)}</dd>
      <dt>Claude</dt><dd>${esc(h.claude_version || 'not found')} · agents --json ${h.agents_json ? 'yes' : 'no: ' + esc(h.agents_error || '')}</dd>
      <dt>Control</dt><dd>${h.bridge ? 'Agent SDK bridge installed: sessions can be started and controlled' : 'no bridge: ' + esc(h.bridge_reason || '') + ' (discovery only)'}</dd>
      <dt>Hook relay</dt><dd>${h.hook_listen ? 'listening on the host at ' + esc(h.hook_listen) : esc(h.hook_error || 'off')}</dd>
      ${(h.roots || []).length ? `<dt>Host-side roots</dt><dd class="mono">${esc(h.roots.join(', '))}</dd>` : ''}` : ''}
      ${h?.update_pending ? '<dt>Update</dt><dd>A newer agent-workstream is installed; the host switches to it when its sessions finish.</dd>' : ''}
      ${st?.load ? `<dt>Capacity</dt><dd>${esc(loadText(st.load))}</dd>` : ''}
      <dt>Allowed roots</dt><dd class="mono">${esc((x.roots || []).join(', '))}</dd>
      ${st?.last_ok ? `<dt>Last contact</dt><dd>${esc(ago(st.last_ok))}</dd>` : ''}
      ${installText(st?.install)}</dl>
      <div class="line"><button class="btn" data-env-test="${esc(x.id)}">Test connection</button>
        <button class="btn" data-env-install="${esc(x.id)}" ${st?.install?.running ? 'disabled' : ''}>${st?.install?.running ? 'Installing…' : (h ? 'Update agent-workstream on host' : 'Install agent-workstream on host')}</button>
        <button class="btn" data-env-hooks="install" data-env="${esc(x.id)}">Install hooks on host</button>
        <button class="btn" data-env-hooks="uninstall" data-env="${esc(x.id)}">Remove hooks</button>
        <button class="btn" data-env-edit="${esc(x.id)}">Edit</button>
        <button class="btn danger" data-env-del="${esc(x.id)}" data-env-ws="${esc(x.ws)}">Remove</button></div></div>`;
  }).join('');
  el.innerHTML = `<h3>SSH hosts (${envs.length})</h3>
    <p class="faint">The dashboard runs <code>agent-workstream node</code> on the host through your <code>ssh</code> client: traffic is encrypted and authenticated by SSH, the host key must already be known (unless you choose accept-new), and agent and port forwarding stay off. ~/.ssh/config aliases, keys and ProxyJump apply. The node runs a fixed set of operations, not a shell.</p>
    <p class="faint"><strong>Nothing to install by hand.</strong> When you add a host, the dashboard copies agent-workstream to <code>~/.local/bin</code> on it, with the Agent SDK bridge (and Node.js, if the host has none), and updates them when this dashboard is updated. Only Claude Code must be installed and logged in on the host. Turn off <em>Install and update agent-workstream on the host automatically</em> to do this yourself with <code>agent-workstream remote setup &lt;host&gt;</code>.</p>
    ${rows || '<p class="faint">No SSH hosts yet.</p>'}
    <details class="add" id="env-add" ${editing ? 'open' : ''}><summary>${editing ? 'Edit ' + esc(e.id) : 'Add an SSH host'}</summary>
    <form id="env-form" class="form">
      <label for="e-ws">Workspace</label><select id="e-ws" ${editing ? 'disabled' : ''}>${S.boot.workspaces.map((w) => `<option value="${esc(w.id)}" ${w.id === e.ws ? 'selected' : ''}>${esc(w.name)}</option>`).join('')}</select>
      <label for="e-id">Environment id</label><input type="text" id="e-id" class="mono" value="${esc(e.id)}" ${editing ? 'readonly' : ''} required pattern="[a-z0-9_-]+">
      <label for="e-host">SSH host or ~/.ssh/config alias</label><input type="text" id="e-host" class="mono" value="${esc(t.host || '')}" required>
      <label for="e-user">User (optional)</label><input type="text" id="e-user" class="mono" value="${esc(t.user || '')}">
      <label for="e-port">Port (optional)</label><input type="text" id="e-port" class="mono" value="${esc(t.port || '')}" inputmode="numeric">
      <label for="e-key">Identity file (optional)</label><input type="text" id="e-key" class="mono" value="${esc(t.identity_file || '')}" placeholder="~/.ssh/id_agent_workstream">
      <label for="e-jump">ProxyJump (optional)</label><input type="text" id="e-jump" class="mono" value="${esc(t.proxy_jump || '')}" placeholder="user@bastion:22">
      <label for="e-hk">Host key</label><select id="e-hk"><option value="strict" ${t.host_key_policy !== 'accept-new' ? 'selected' : ''}>must already be in known_hosts</option><option value="accept-new" ${t.host_key_policy === 'accept-new' ? 'selected' : ''}>accept on first connection, then pin</option></select>
      <label for="e-cmd">agent-workstream on the host</label><input type="text" id="e-cmd" class="mono" value="${esc(t.command || '')}" placeholder="~/.local/bin/agent-workstream">
      <label for="e-hookport">Hook relay port on the host (0 = off)</label><input type="text" id="e-hookport" class="mono" value="${esc(t.hook_port ?? 0)}" inputmode="numeric">
      <label for="e-persist">Keep sessions running when the connection drops (re-attach on reconnect)</label><input type="checkbox" id="e-persist" ${t.no_persist ? '' : 'checked'}>
      <label for="e-autoresume">Resume sessions that were working when the host restarted</label><input type="checkbox" id="e-autoresume" ${t.auto_resume ? 'checked' : ''}>
      <label for="e-autoinstall">Install and update agent-workstream on the host automatically</label><input type="checkbox" id="e-autoinstall" ${t.no_auto_install ? '' : 'checked'}>
      <label for="e-profile">Claude profile on the host (blank = ~/.claude)</label><input type="text" id="e-profile" class="mono" value="${esc(e.profile || '')}">
      <label for="e-roots">Allowed checkout roots on the host</label><textarea id="e-roots" class="mono" required>${esc(lines(e.roots))}</textarea>
      <label for="e-en">Enabled</label><input type="checkbox" id="e-en" ${e.enabled ? 'checked' : ''}>
      <div class="full line"><button class="btn primary" type="submit">${editing ? 'Save' : 'Add host'}</button>${editing ? ' <button class="btn" type="button" id="env-cancel">Cancel</button>' : ''}</div>
    </form>
    <p class="faint">Least privilege: give the dashboard its own key and restrict it on the host in <code>~/.ssh/authorized_keys</code>, for example <code class="mono">restrict,command="~/.local/bin/agent-workstream node --roots ~/src --hook-listen 127.0.0.1:7789" ssh-ed25519 AAAA…</code>. The service has no ssh-agent by default; use a dedicated key or set SSH_AUTH_SOCK in its env file.</p></details>
    <div id="peers-section" class="sect-break"></div>`;
  $('#env-form').onsubmit = async (ev) => {
    ev.preventDefault();
    const v = (id) => $('#' + id).value.trim();
    const env = { ...(editing || {}), id: v('e-id'), kind: 'ssh', host: v('e-host'), profile: v('e-profile'), roots: splitLines(v('e-roots')), enabled: $('#e-en').checked,
      ssh: { host: v('e-host'), user: v('e-user'), port: parseInt(v('e-port'), 10) || 0, identity_file: v('e-key'), proxy_jump: v('e-jump'), host_key_policy: v('e-hk'), command: v('e-cmd'), hook_port: parseInt(v('e-hookport'), 10) || 0,
        no_persist: !$('#e-persist').checked, auto_resume: $('#e-autoresume').checked, no_auto_install: !$('#e-autoinstall').checked } };
    delete env.ws; delete env.wsName;
    try {
      await api('/api/environments', { workspace: editing ? editing.ws : v('e-ws'), environment: env });
      toast('Saved. Connecting…');
      S.editEnv = '';
      await reboot();
      again('remote');
    } catch (err) { toast(err.message, true); }
  };
  $('#env-cancel') && ($('#env-cancel').onclick = () => { S.editEnv = ''; again('remote'); });
  $$('[data-env-edit]', el).forEach((b) => { b.onclick = () => { S.editEnv = b.dataset.envEdit; again('remote'); }; });
  if (editing) requestAnimationFrame(() => $('#env-add')?.scrollIntoView({ block: 'start', behavior: 'smooth' }));
  $$('[data-env-del]', el).forEach((b) => {
    b.onclick = async (ev) => {
      ev.stopPropagation();
      if (!confirm(`Remove SSH host “${b.dataset.envDel}”? Sessions the dashboard started there are stopped.`)) return;
      try { await api('/api/environments/delete', { workspace: b.dataset.envWs, id: b.dataset.envDel }); await reboot(); again('remote'); } catch (err) { toast(err.message, true); }
    };
  });
  $$('[data-env-test]', el).forEach((b) => {
    b.onclick = async () => {
      b.disabled = true; b.textContent = 'Connecting…';
      try { const r = await api('/api/environments/test', { id: b.dataset.envTest }); toast('Connected to ' + (r.status.host || r.status.target)); } catch (err) { toast(err.message, true); }
      await reboot(); again('remote');
    };
  });
  $$('[data-env-install]', el).forEach((b) => {
    b.onclick = async () => {
      b.disabled = true; b.textContent = 'Installing…';
      try {
        const r = await api('/api/environments/install', { id: b.dataset.envInstall });
        toast(r.result.warning ? 'Installed, with a warning: ' + r.result.warning : (r.result.changed ? 'agent-workstream installed on the host' : 'The host is up to date'), !!r.result.warning);
      } catch (err) { toast(err.message, true); }
      await reboot(); again('remote');
    };
  });
  $$('[data-env-hooks]', el).forEach((b) => {
    b.onclick = async () => {
      const install = b.dataset.envHooks === 'install';
      if (install && !confirm('Add agent-workstream http hooks to Claude settings on the host? They post to the node on the host\'s loopback, which relays them here over SSH. A backup is written first.')) return;
      try { const r = await api('/api/environments/hooks', { id: b.dataset.env, op: b.dataset.envHooks }); toast((install ? 'Hooks installed in ' : 'Hooks removed from ') + r.path); } catch (err) { toast(err.message, true); }
    };
  });
  if (typeof renderPeers === 'function') renderPeers($('#peers-section'));
}

async function renderPeers(el) {
  let p;
  try { p = await api('/api/peers'); } catch (err) { if (el.isConnected) el.innerHTML = `<p class="faint">${esc(err.message)}</p>`; return; }
  if (!el.isConnected || S.settingsTab !== 'remote') return;
  const status = (id) => (p.status || []).find((r) => r.kind === 'peer' && r.env === 'peer:' + id);
  const pretty = (fp) => (fp || '').replace(/(.{4})(?=.)/g, '$1 ');
  const peerRows = (p.peers || []).map((x) => {
    const st = status(x.id);
    const badge = !x.enabled ? '<span class="st idle">disabled</span>' : !st ? '<span class="st idle">not connected yet</span>'
      : st.connected ? `<span class="st ok">connected</span> ${st.control ? '<span class="basis">control granted</span>' : '<span class="basis">read-only</span>'}`
        : `<span class="st bad">unreachable</span> <span class="faint">${esc(st.error || '')}</span>`;
    return `<div class="card"><div class="line"><strong>${esc(x.name)}</strong> <span class="mono faint">${esc(x.id)}</span> ${badge}</div>
      <dl class="kv"><dt>Address</dt><dd class="mono">${esc(x.addr)}</dd><dt>Pinned fingerprint</dt><dd class="mono">${esc(pretty(x.fingerprint))}</dd>
      ${st?.host ? `<dt>Host</dt><dd class="mono">${esc(st.host)}</dd>` : ''}${st?.last_ok ? `<dt>Last contact</dt><dd>${esc(ago(st.last_ok))}</dd>` : ''}</dl>
      <div class="line"><button class="btn" data-peer-test="${esc(x.id)}">Test connection</button>
      <button class="btn" data-peer-edit="${esc(x.id)}">Edit</button>
      <button class="btn danger" data-peer-del="${esc(x.id)}">Remove</button></div></div>`;
  }).join('');
  const grantRows = (p.grants || []).map((g) => `<li><strong>${esc(g.name)}</strong> ${g.control ? '<span class="basis">control</span>' : '<span class="basis">read-only</span>'}
      <span class="mono faint">${esc(pretty(g.fingerprint))}</span> <button class="small" data-grant-del="${esc(g.fingerprint)}">Revoke</button></li>`).join('');
  const ed = (p.peers || []).find((x) => x.id === S.editPeer) || null;
  const e = ed || { id: '', name: '', addr: '', fingerprint: '', enabled: true, workspace: '' };
  el.innerHTML = `<h3>Other agent-workstream instances (${(p.peers || []).length})</h3>
    <p class="faint">Mirror the sessions of another agent-workstream instance (on another machine) and, if it allows, control them. The other instance stays in charge of its sessions and applies its own roots and checks. Traffic is mutual TLS 1.3, and both sides pin each other's certificate fingerprint, so no certificate authority is involved.</p>
    <dl class="kv"><dt>This instance</dt><dd class="mono">${p.fingerprint ? esc(p.pretty) : esc(p.error || 'no identity')}</dd>
      <dt>Peer listener</dt><dd>${p.listen ? `<span class="mono">${esc(p.listen)}</span>` : 'off. Start with <code>--peer-listen 0.0.0.0:7790</code> (or AGENT_WORKSTREAM_PEER_LISTEN in the env file) to let allowed instances connect here.'}</dd></dl>
    <h4>Pair</h4>
    <p class="faint">Paired instances mirror each other: each dashboard shows the other's sessions and environments and, with control, can start and answer agents there. Pairing needs the 6-digit PIN the other instance shows.</p>
    <div id="pair-here" class="card"></div>
    <div class="card"><div class="line"><strong>Nearby</strong> <button class="btn small" type="button" id="nearby-scan">Scan</button></div><div id="nearby-list" aria-live="polite"><p class="faint">Scanning…</p></div>
      <details class="add"><summary>Pair by address</summary><form id="pair-addr-form" class="form">
        <label for="pa-addr">Address (host:port of its peer listener)</label><input type="text" id="pa-addr" class="mono" placeholder="box.local:7790" required>
        <div class="full"><button class="btn" type="submit">Pair…</button></div></form></details>
      <div id="pair-inline"></div></div>
    <h4>Mirrored here (${(p.peers || []).length})</h4>${peerRows || '<p class="faint">None.</p>'}
    <details class="add" ${ed ? 'open' : ''}><summary>${ed ? 'Edit ' + esc(ed.id) : 'Add an instance by fingerprint'}</summary>
    <form id="peer-form" class="form">
      <label for="p-id">Peer id</label><input type="text" id="p-id" class="mono" value="${esc(e.id)}" ${ed ? 'readonly' : ''} required pattern="[a-z0-9_-]+">
      <label for="p-name">Name</label><input type="text" id="p-name" value="${esc(e.name)}">
      <label for="p-addr">Address (host:port of its peer listener)</label><input type="text" id="p-addr" class="mono" value="${esc(e.addr)}" required>
      <label for="p-fp">Its fingerprint (<code>agent-workstream peer id</code> there)</label><input type="text" id="p-fp" class="mono" value="${esc(pretty(e.fingerprint))}" required>
      <label for="p-ws">Show its sessions in</label><select id="p-ws"><option value="">(by repository / path)</option>${S.boot.workspaces.map((w) => `<option value="${esc(w.id)}" ${w.id === e.workspace ? 'selected' : ''}>${esc(w.name)}</option>`).join('')}</select>
      <label for="p-en">Enabled</label><input type="checkbox" id="p-en" ${e.enabled ? 'checked' : ''}>
      <div class="full line"><button class="btn primary" type="submit">${ed ? 'Save' : 'Add instance'}</button>${ed ? ' <button class="btn" type="button" id="peer-cancel">Cancel</button>' : ''}</div></form></details>
    <h4>Allowed to connect here (${(p.grants || []).length})</h4>
    <ul class="plain">${grantRows || '<li class="faint">No instance is allowed.</li>'}</ul>
    <details class="add"><summary>Allow an instance by fingerprint</summary>
    <form id="grant-form" class="form">
      <label for="g-name">Name</label><input type="text" id="g-name" required>
      <label for="g-fp">Its fingerprint</label><input type="text" id="g-fp" class="mono" required>
      <label for="g-ctl">Allow control</label><input type="checkbox" id="g-ctl">
      <p class="full faint">Read-only lets it see sessions, requests and transcripts. Control also lets it start and resume sessions in this instance's environments and roots, send messages, interrupt, and answer prompts.</p>
      <div class="full"><button class="btn primary" type="submit">Allow</button></div></form></details>`;
  const v = (id) => $('#' + id).value.trim();
  renderPairHere($('#pair-here'), p);
  scanNearby($('#nearby-list'));
  $('#nearby-scan').onclick = () => scanNearby($('#nearby-list'));
  $('#pair-addr-form').onsubmit = (ev) => { ev.preventDefault(); pairDialog({ name: v('pa-addr'), addr: v('pa-addr') }); };
  $('#peer-form').onsubmit = async (ev) => {
    ev.preventDefault();
    try {
      await api('/api/peers', { id: v('p-id'), name: v('p-name'), addr: v('p-addr'), fingerprint: v('p-fp'), workspace: v('p-ws'), enabled: $('#p-en').checked });
      S.editPeer = ''; toast('Saved. Connecting…');
      setTimeout(guard(async () => { await reboot(); again('remote'); }), 1500);
    } catch (err) { toast(err.message, true); }
  };
  $('#peer-cancel') && ($('#peer-cancel').onclick = () => { S.editPeer = ''; again('remote'); });
  $('#grant-form').onsubmit = async (ev) => {
    ev.preventDefault();
    const ctl = $('#g-ctl').checked;
    if (ctl && !confirm('Allow this instance to start sessions and answer Claude prompts here?')) return;
    try { await api('/api/peer-grants', { name: v('g-name'), fingerprint: v('g-fp'), control: ctl }); toast('Allowed'); renderPeers(el); } catch (err) { toast(err.message, true); }
  };
  $$('[data-grant-del]', el).forEach((b) => { b.onclick = guard(async () => { if (!confirm('Revoke this instance? Its next request is refused.')) return; await api('/api/peer-grants/delete', { fingerprint: b.dataset.grantDel }); renderPeers(el); }); });
  $$('[data-peer-edit]', el).forEach((b) => { b.onclick = () => { S.editPeer = b.dataset.peerEdit; renderPeers(el); }; });
  $$('[data-peer-del]', el).forEach((b) => { b.onclick = guard(async () => { if (!confirm('Stop mirroring this instance? Its mirrored sessions are removed here.')) return; await api('/api/peers/delete', { id: b.dataset.peerDel }); setTimeout(guard(async () => { await reboot(); again('remote'); }), 500); }); });
  $$('[data-peer-test]', el).forEach((b) => {
    b.onclick = async () => {
      b.disabled = true; b.textContent = 'Connecting…';
      try { const r = await api('/api/peers/test', { id: b.dataset.peerTest }); toast('Connected to ' + (r.status.host || r.status.target) + (r.status.control ? ' (control granted)' : ' (read-only)')); } catch (err) { toast(err.message, true); }
      await reboot(); again('remote');
    };
  });
}

// "Allow pairing" on this instance: show a PIN for another instance to enter.
async function renderPairHere(el, p) {
  if (!el?.isConnected) return;
  let st;
  try { st = await api('/api/peers/pairing'); } catch (err) { el.innerHTML = `<p class="faint">${esc(err.message)}</p>`; return; }
  if (!el.isConnected) return;
  clearTimeout(S.pairPoll);
  if (st.open) {
    const left = Math.max(0, Math.round((new Date(st.until) - Date.now()) / 1000));
    el.innerHTML = `<div class="line"><strong>Accepting pairing</strong> <span class="faint">for ${Math.floor(left / 60)}:${String(left % 60).padStart(2, '0')}, ${st.attempts_left} attempt(s) left</span></div>
      ${st.pin ? `<p>Enter this PIN on the other instance (Settings → Remote → Nearby → Pair…):</p><p class="pin mono" aria-label="PIN ${esc(st.pin.split('').join(' '))}">${esc(st.pin.slice(0, 3))} ${esc(st.pin.slice(3))}</p>` : '<p class="faint">The PIN is shown on this machine only (http://127.0.0.1).</p>'}
      <p class="faint">The paired instance may ${st.control ? '<strong>view and control</strong>' : '<strong>view</strong>'} sessions here.</p>
      <button class="btn" type="button" id="pair-close">Stop pairing</button>`;
    $('#pair-close').onclick = guard(async () => { await api('/api/peers/pairing', { open: false }); renderPairHere(el, p); });
    S.pairPoll = setTimeout(() => renderPairHere(el, p), 2000);
    return;
  }
  if (st.last && Date.now() - new Date(st.last.at) < 60000 && S.pairSeen !== st.last.at) {
    S.pairSeen = st.last.at;
    toast('Paired with ' + st.last.name);
    setTimeout(guard(async () => { await reboot(); again('remote'); }), 1000);
  }
  el.innerHTML = st.listen
    ? `<div class="line"><strong>Pair this instance</strong></div>
      <p class="faint">Shows a PIN for 5 minutes. Another instance enters it to pair; both then mirror each other.${st.network ? '' : ' This peer listener is on loopback only, so instances on other machines can reach it only through a tunnel.'}</p>
      <label><input type="checkbox" id="pair-ctl" checked> The paired instance may control sessions here (start agents, send messages, answer prompts)</label>
      <div class="line"><button class="btn primary" type="button" id="pair-open">Allow pairing</button></div>`
    : `<p class="faint">Other instances cannot reach this one: the peer listener is off. Add <code>AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790</code> to <code>~/.config/agent-workstream/env</code> and restart the service (or reinstall with <code>--peer</code>). You can still pair with an instance that shows a PIN; it is then mirrored here only.</p>`;
  const open = $('#pair-open');
  if (open) open.onclick = guard(async () => { await api('/api/peers/pairing', { open: true, control: $('#pair-ctl').checked }); renderPairHere(el, p); });
}

async function scanNearby(el) {
  if (!el?.isConnected) return;
  el.innerHTML = '<p class="faint">Scanning…</p>';
  let r;
  try { r = await api('/api/peers/nearby'); } catch (err) { if (el.isConnected) el.innerHTML = `<p class="faint">${esc(err.message)}</p>`; return; }
  if (!el.isConnected) return;
  const rows = r.found.map((f) => {
    const state = f.mirrored && f.allowed ? '<span class="st ok">paired</span>' : f.mirrored ? '<span class="st ok">mirrored</span>' : f.allowed ? '<span class="basis">allowed here</span>' : '';
    return `<li><strong>${esc(f.name)}</strong> <span class="mono faint">${esc(f.addr)}</span> <span class="faint">${esc(f.version || '')}</span> ${state}
      ${f.pairing ? '<span class="st warn">accepting pairing</span>' : ''}
      <button class="small" type="button" data-pair-addr="${esc(f.addr)}" data-pair-name="${esc(f.name)}">${f.mirrored ? 'Pair again…' : 'Pair…'}</button></li>`;
  }).join('');
  el.innerHTML = rows ? `<ul class="plain">${rows}</ul>`
    : '<p class="faint">No other instances found. Instances appear when their peer listener is on a network address and multicast reaches this machine (on WSL, use mirrored networking). Otherwise pair by address.</p>';
  $$('[data-pair-addr]', el).forEach((b) => { b.onclick = () => pairDialog({ name: b.dataset.pairName, addr: b.dataset.pairAddr }); });
}

// pairDialog asks for the PIN another instance shows, inside the Nearby card
// (Settings is itself a dialog).
function pairDialog(f) {
  const el = $('#pair-inline');
  if (!el) return;
  el.innerHTML = `<form id="pair-form" class="form card">
    <p class="full"><strong>Pair with ${esc(f.name)}</strong></p>
    <p class="full faint">On ${esc(f.name)}, open Settings → Remote and choose <strong>Allow pairing</strong>. Enter the PIN it shows.</p>
    <label for="pair-pin">PIN</label><input id="pair-pin" class="mono pin-input" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9 ]{6,7}" maxlength="7" required>
    <label class="full"><input type="checkbox" id="pair-me-ctl" checked> ${esc(f.name)} may control sessions here (start agents, send messages, answer prompts)</label>
    <div id="pair-out" class="full" aria-live="polite"></div>
    <div class="full line"><button class="btn primary" type="submit">Pair</button> <button class="btn" type="button" id="pair-cancel">Cancel</button></div></form>`;
  $('#pair-pin').focus();
  $('#pair-cancel').onclick = () => { el.innerHTML = ''; };
  $('#pair-form').onsubmit = async (ev) => {
    ev.preventDefault();
    const btn = ev.submitter; if (btn) btn.disabled = true;
    $('#pair-out').innerHTML = '<p class="faint">Pairing…</p>';
    try {
      const r = await api('/api/peers/pair', { addr: f.addr, pin: $('#pair-pin').value, control: $('#pair-me-ctl').checked });
      toast('Paired with ' + r.name);
      el.innerHTML = `<div class="card"><p><span class="st ok">paired</span> with <strong>${esc(r.name)}</strong>.</p><ul class="plain">
        <li>Here: its sessions and environments are mirrored${r.control ? ' and you can control them' : ', read-only'}.</li>
        <li>There: ${r.mirrored ? `this instance is mirrored${r.granted ? ' and can be controlled' : ', read-only'}` : 'this instance is not mirrored (its peer listener is not on a network address)'}.</li></ul></div>`;
      setTimeout(guard(async () => { await reboot(); again('remote'); }), 2500);
      return;
    } catch (err) { $('#pair-out').innerHTML = `<span class="st bad">not paired</span> ${esc(err.message)}`; }
    if (btn) btn.disabled = false;
  };
}

function streamForm(s) {
  return `<form class="form stream-form card" data-id="${esc(s.id)}">
    <label>ID</label><input type="text" name="id" class="mono" value="${esc(s.id)}" ${s.id ? 'readonly' : ''} required pattern="[a-z0-9_-]+">
    <label>Workspace</label><select name="workspace">${S.boot.workspaces.map((w) => `<option value="${esc(w.id)}" ${w.id === s.workspace ? 'selected' : ''}>${esc(w.name)}</option>`).join('')}</select>
    <label>Name</label><input type="text" name="name" value="${esc(s.name)}" required>
    <label>Shortcut epic ids</label><input type="text" name="epic_ids" class="mono" value="${esc((s.epic_ids || []).join(', '))}">
    <label>Labels</label><input type="text" name="labels" value="${esc((s.labels || []).join(', '))}">
    <label>Repositories</label><input type="text" name="repos" class="mono" value="${esc((s.repos || []).join(', '))}">
    <label>Worktree path prefixes</label><input type="text" name="paths" class="mono" value="${esc((s.paths || []).join(', '))}">
    <div class="full line"><button class="btn primary" type="submit">${s.id ? 'Save' : 'Add'}</button>${s.id ? ` <button class="btn danger" type="button" data-del-stream="${esc(s.id)}">Delete</button>` : ''}</div></form>`;
}

async function saveStream(f) {
  const v = (n) => f.elements[n].value.trim();
  const s = { id: v('id'), workspace: v('workspace'), name: v('name'), epic_ids: splitLines(v('epic_ids')), labels: splitLines(v('labels')), repos: splitLines(v('repos')), paths: splitLines(v('paths')) };
  const old = (S.boot.workstreams || []).find((x) => x.id === s.id);
  if (old) s.item_ids = old.item_ids;
  try { await api('/api/workstreams', s); toast('Saved'); await reboot(); again('workstreams'); } catch (e) { toast(e.message, true); }
}

async function saveWorkspace(prev) {
  const v = (id) => $('#' + id).value.trim();
  const c = (id) => $('#' + id).checked;
  const sources = v('f-no-src').split('\n').map((l) => l.split('|').map((x) => x.trim())).filter((p) => p[0]).map((p) => ({
    id: p[0], name: p[1] || '', title_prop: p[2] || '', status_prop: p[3] || '', owner_prop: p[4] || '', priority_prop: p[5] || '', epic_prop: p[6] || '', date_prop: p[7] || '',
    active_values: (p[8] || '').split(';').map((x) => x.trim()).filter(Boolean), next_values: (p[9] || '').split(';').map((x) => x.trim()).filter(Boolean),
  }));
  const envs = [...(prev.environments || [])];
  let li = envs.findIndex((e) => (e.kind || 'local') === 'local');
  if (li < 0) { envs.unshift({}); li = 0; }
  envs[li] = { ...envs[li], id: v('f-env-id') || 'local', host: envs[li].host || 'local', kind: 'local', profile: v('f-env-profile'), roots: splitLines(v('f-env-roots')), enabled: c('f-env-en') };
  const ws = {
    ...prev, id: v('f-id'), name: v('f-name') || v('f-id'), sync_minutes: Math.max(1, parseInt(v('f-sync'), 10) || 5),
    shortcut: { ...prev.shortcut, enabled: c('f-sc-en'), owner: v('f-sc-owner'), workflow: v('f-sc-wf'), ready_states: splitLines(v('f-sc-ready')), active_states: splitLines(v('f-sc-active')), epic_states: splitLines(v('f-sc-epic')), include_team: c('f-sc-team'), allow_writes: c('f-sc-w') },
    github: { ...prev.github, enabled: c('f-gh-en'), use_gh: c('f-gh-gh'), login: v('f-gh-login'), repos: splitLines(v('f-gh-repos')), allow_writes: c('f-gh-w') },
    notion: { ...prev.notion, enabled: c('f-no-en'), sources, allow_writes: c('f-no-w') },
    environments: envs,
    identities: [{ name: 'Me', me: true, shortcut: v('f-me-sc'), github: v('f-me-gh'), notion: v('f-me-no') }],
  };
  delete ws.secrets;
  try {
    await api('/api/workspaces', ws);
    for (const [p, f] of [['shortcut', 'f-sc-tok'], ['github', 'f-gh-tok'], ['notion', 'f-no-tok']]) {
      const t = $('#' + f).value.trim();
      if (t) await api('/api/secrets', { workspace: ws.id, provider: p, value: t });
    }
    toast('Saved. Syncing…');
    api('/api/sync', { workspace: ws.id }).catch(() => {});
    S.settingsWS = ws.id;
    await reboot();
    again('workspaces');
  } catch (e) { toast(e.message, true); }
}

async function reboot() {
  S.boot = await api('/api/bootstrap');
  renderSwitcher();
  await loadOverview();
}

// envCapacity is a short note on how busy an environment's host is, for
// choosing where to run one more agent.
function envCapacity(e) {
  const caps = S.boot.capabilities || {};
  let l = null;
  if (e.kind === 'ssh') {
    const st = remoteStatus(e.id);
    if (st && !st.connected) return ' · unreachable';
    l = st?.load;
  } else if (!e.peer_name) l = caps.local_load;
  if (!l) return '';
  const busy = l.load1 >= 0 && l.cpus ? ` · ${Math.round((100 * l.load1) / l.cpus)}% CPU busy` : '';
  return ` · ${l.hosted} agent${l.hosted === 1 ? '' : 's'}${busy}`;
}

function openNewSession(opts = {}) {
  const envs = [];
  for (const w of S.boot.workspaces) for (const e of w.environments || []) if (e.enabled && !envs.some((x) => x.id === e.id)) envs.push({ ...e, ws: w.id });
  for (const e of S.boot.peer_envs || []) envs.push({ ...e, ws: e.workspace || '', label: `${e.remote_env} on ${e.peer_name} (${e.host})` });
  const env0 = envs.find((e) => e.ws === (S.ws === 'all' ? envs[0]?.ws : S.ws)) || envs[0];
  openModal(opts.resume ? 'Resume Claude session' : 'New Claude session', `
    <form id="ns-form" class="form">
      ${opts.resume || opts.cwd ? '' : '<div class="full" id="ns-where"></div>'}
      <div class="full form-sub" id="ns-other">
      <label for="ns-env">Environment</label><select id="ns-env">${envs.map((e) => `<option value="${esc(e.id)}" data-ws="${esc(e.ws)}" ${e === env0 ? 'selected' : ''}>${e.label ? esc(e.label) : esc(e.id)}${e.kind === 'ssh' ? ' (ssh ' + esc(e.ssh?.host || e.host || '') + ')' : ''} — ${esc((e.roots || []).join(', '))}${esc(envCapacity(e))}</option>`).join('')}</select>
      <label for="ns-cwd">Working directory</label><input type="text" id="ns-cwd" class="mono" value="${esc(opts.cwd || (env0?.roots || [])[0] || '')}">
      </div>
      ${opts.resume ? `<label>Resume session</label><span class="mono">${esc(opts.resume)}</span>` : ''}
      <label for="ns-name">Name</label><input type="text" id="ns-name" maxlength="80" value="${esc(opts.name || '')}" placeholder="${opts.resume ? 'Keep current name' : opts.link ? 'Default: the ticket’s ref and title' : 'Default: the prompt’s first line'}">
      <label for="ns-prompt">Prompt</label><textarea id="ns-prompt" ${opts.resume ? '' : 'required'} placeholder="${opts.resume ? 'Optional message to send on resume' : 'What should Claude do?'}">${esc(opts.prompt || '')}</textarea>
      <label for="ns-mode">Permission mode</label><select id="ns-mode"><option value="auto" selected>auto (approve routine actions, ask about risky ones)</option><option value="default">default (ask for approvals)</option><option value="acceptEdits">acceptEdits</option><option value="plan">plan</option></select>
      <p class="full faint">Runs with your Claude settings and permission rules via the Agent SDK. Approvals Claude still needs (all of them outside auto mode) and questions appear here for an explicit decision. The directory must be inside the environment's approved roots.</p>
      <div class="full"><button class="btn primary ns-go" type="submit" id="ns-go">${opts.resume ? 'Resume' : 'Start'}</button> <span class="faint" id="ns-auto"></span></div></form>`);
  const prompt = $('#ns-prompt');
  fitPrompt(prompt);
  prompt.addEventListener('input', () => fitPrompt(prompt));
  const where = $('#ns-where') ? fillWhere(opts.link || '') : Promise.resolve();
  // A prefilled prompt and a chosen checkout start by themselves after 5s
  // unless you touch the dialog.
  if (!opts.resume && (opts.prompt || '').trim()) {
    where.then(() => {
      const pick = $('input[name="ns-where"]:checked');
      if (!pick || pick.value === 'other' || !$('#ns-form')?.isConnected) return;
      autoStart($('#ns-form'), 5);
    });
  }
  $('#ns-form').onsubmit = async (e) => {
    e.preventDefault();
    const pick = $('input[name="ns-where"]:checked');
    const ck = pick && pick.value !== 'other' ? JSON.parse(pick.value) : null;
    const env = ck ? ck.env : $('#ns-env').value;
    const cwd = ck ? ck.path : $('#ns-cwd').value.trim();
    if (!cwd) { toast('Choose a checkout or enter a directory', true); return; }
    const sel = [...$('#ns-env').options].find((o) => o.value === env);
    try {
      const s = await api('/api/sessions/start', { env, cwd, prompt: $('#ns-prompt').value, name: $('#ns-name').value.trim(), resume: opts.resume || '',
        permission_mode: $('#ns-mode').value, workspace: sel?.dataset.ws || '', link_item: opts.link || '' });
      closeModal();
      toast('Session starting');
      await loadOverview();
      openSession(s.id);
    } catch (err) { toast(err.message, true); }
  };
}

function fitPrompt(el) {
  el.style.height = 'auto';
  el.style.height = Math.min(el.scrollHeight + 4, Math.round(window.innerHeight * 0.5)) + 'px';
}

// Counts down on the Start button, then submits. Any key, click or edit in
// the dialog, or closing it, cancels.
function autoStart(form, secs) {
  const btn = $('#ns-go', form), note = $('#ns-auto', form), modal = $('#modal');
  let left = secs, timer = 0;
  const show = () => { btn.textContent = `Start in ${left}s`; btn.classList.add('counting'); btn.style.setProperty('--left', left / secs); note.textContent = 'Click or press any key to stay here.'; };
  const stop = () => {
    clearInterval(timer);
    ['pointerdown', 'keydown', 'input'].forEach((t) => modal.removeEventListener(t, stop, true));
    if (form.isConnected) { btn.textContent = 'Start'; btn.classList.remove('counting'); note.textContent = ''; }
  };
  ['pointerdown', 'keydown', 'input'].forEach((t) => modal.addEventListener(t, stop, true));
  show();
  timer = setInterval(() => {
    if (!form.isConnected || modal.hidden) { stop(); return; }
    left -= 1;
    if (left > 0) { show(); return; }
    stop();
    form.requestSubmit();
  }, 1000);
}

// Sessions a dashboard restart cut off mid-task carry on when the page loads.
async function resumeInterrupted() {
  let r;
  try { r = await api('/api/sessions/resume-pending', {}); } catch { return; }
  const n = r.resumed.length, f = r.failed.length;
  if (!n && !f) return;
  toast(`${n ? `Resumed ${n} session${n === 1 ? '' : 's'} interrupted by a restart` : ''}${n && f ? '; ' : ''}${f ? `${f} could not resume (see the session)` : ''}`, !!f);
  await loadOverview();
}

// ---------------------------------------------------------------- worktrees left by finished sessions
// Asks once per page when a session ends and leaves a new worktree behind.
async function checkWorkEnvs() {
  clearTimeout(checkWorkEnvs.t);
  checkWorkEnvs.t = setTimeout(async () => {
    let r;
    try { r = await api('/api/workenvs'); } catch { return; }
    const list = r.workenvs || [];
    const first = !S.weSeen;
    S.weSeen = S.weSeen || new Set();
    const fresh = list.filter((w) => !S.weSeen.has(w.path));
    list.forEach((w) => S.weSeen.add(w.path));
    const changed = JSON.stringify((S.weList || []).map((w) => w.path)) !== JSON.stringify(list.map((w) => w.path));
    S.weList = list;
    if (changed && S.drawer?.type === 'session') refreshSession(false);
    if (first || !fresh.length) return;
    if ($('#modal').hidden && !/^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName || '')) openCleanup(fresh[0].session_id);
    else toast(`A finished session left ${fresh.length === 1 ? 'a worktree' : fresh.length + ' worktrees'} behind. See Focus to keep or clean up.`);
  }, 1500);
}

async function openCleanup(sessionId = '') {
  let r;
  try { r = await api('/api/workenvs?detail=1' + (sessionId ? '&session=' + encodeURIComponent(sessionId) : '')); } catch (e) { toast(e.message, true); return; }
  let list = r.workenvs || [];
  if (!list.length && sessionId) { openCleanup(); return; }
  const render = () => {
    if (!list.length) { closeModal(); toast('All worktrees sorted'); return; }
    openModal('Keep or clean up worktrees', `<p class="faint">These worktrees were created while a session ran, and the session has ended. Keep one as a checkout to start future work there, or remove it. Removing runs <code>git worktree remove</code>: the branch and its commits stay, and git refuses if there are uncommitted changes.</p>
      <ul class="we-list">${list.map((w, i) => `<li>
        <div class="ck-main"><b>${esc(w.path.split('/').pop())}</b> <span class="mono faint">${esc(w.path)}</span></div>
        <div class="ck-meta">${[w.repo, w.branch && '⎇ ' + w.branch].filter(Boolean).map((x) => `<span class="basis">${esc(x)}</span>`).join(' ')}
          ${w.dirty ? '<span class="st warn">uncommitted changes</span>' : w.dirty === false ? '<span class="st ok">clean</span>' : ''}
          <span class="faint">from ${esc(w.session_name || w.session_id)} · ${esc(ago(w.created))}</span></div>
        ${w.changes ? `<details><summary class="faint">Changes</summary><pre class="mono">${esc(w.changes)}</pre></details>` : ''}
        <div class="line we-acts"><label class="sr" for="we-name-${i}">Name</label><input type="text" id="we-name-${i}" value="${esc(w.path.split('/').pop())}" placeholder="Name">
          <button class="btn primary small" type="button" data-we="keep" data-i="${i}">Keep as checkout</button>
          <button class="btn danger small" type="button" data-we="remove" data-i="${i}" ${w.dirty ? 'disabled title="Commit or stash the changes first, or keep it"' : ''}>Remove</button>
          <button class="btn small" type="button" data-we="dismiss" data-i="${i}">Leave it, don't ask again</button></div></li>`).join('')}</ul>`);
    $$('[data-we]').forEach((b) => {
      b.onclick = async () => {
        const w = list[+b.dataset.i], action = b.dataset.we;
        if (action === 'remove' && !confirm(`Remove the worktree at ${w.path}? The branch ${w.branch || ''} and its commits stay.`)) return;
        b.disabled = true;
        try {
          await api('/api/workenvs', { action, env: w.env, path: w.path, label: action === 'keep' ? $(`#we-name-${b.dataset.i}`).value.trim() : '' });
          toast(action === 'keep' ? 'Saved as a checkout' : action === 'remove' ? 'Worktree removed' : 'Left as it is');
          list = list.filter((x) => x !== w);
          S.weList = (S.weList || []).filter((x) => x.path !== w.path);
          render();
        } catch (e) { toast(e.message, true); b.disabled = false; }
      };
    });
  };
  render();
}

// "Where" picker: saved checkouts ranked for the item being picked up.
async function fillWhere(link) {
  const box = $('#ns-where');
  let r;
  try { r = await api('/api/checkouts' + (link ? '?item=' + encodeURIComponent(link) : '')); } catch { return; }
  if (!box.isConnected) return;
  const list = r.checkouts || [];
  if (!list.length) {
    box.innerHTML = '<p class="faint">Tip: save your existing checkouts and worktrees to pick one here. <button class="btn small" type="button" id="ns-ck-setup">Set up checkouts…</button></p>';
    $('#ns-ck-setup').onclick = () => openSettings('checkouts');
    return;
  }
  const key = (c) => c.env + '\0' + c.path;
  const multiEnv = new Set(list.map((c) => c.env)).size > 1;
  const first = list.find((c) => key(c) === r.suggested) || list.find((c) => !c.missing && !c.busy?.length) || list[0];
  const opt = (c) => `<label class="ck-opt${c.missing ? ' off' : ''}"><input type="radio" name="ns-where" value="${esc(JSON.stringify({ env: c.env, path: c.path }))}" ${c === first ? 'checked' : ''} ${c.missing ? 'disabled' : ''}>
      ${checkoutLine(c, { env: multiEnv, best: key(c) === r.suggested })}${c === first && c.why?.length ? `<span class="faint ck-why">${esc(c.why.join(' · '))}</span>` : ''}</label>`;
  const top = [first, ...list.filter((c) => c !== first)].slice(0, 3);
  const rest = list.filter((c) => !top.includes(c));
  box.innerHTML = `<fieldset class="ck-where"><legend>Where</legend>${top.map(opt).join('')}
    ${rest.length ? `<details class="ck-rest"><summary>${rest.length} more checkout${rest.length > 1 ? 's' : ''}</summary>${rest.map(opt).join('')}</details>` : ''}
    <label class="ck-opt"><input type="radio" name="ns-where" value="other"> Other directory…</label></fieldset>`;
  const sync = () => { $('#ns-other').hidden = $('input[name="ns-where"]:checked')?.value !== 'other'; };
  $$('input[name="ns-where"]', box).forEach((x) => { x.onchange = sync; });
  sync();
}

// ---------------------------------------------------------------- events
document.addEventListener('click', async (e) => {
  const t = e.target;
  if (t.closest('a')) return;
  const ws = t.closest('#ws-tabs [data-ws]');
  if (ws) { selectWorkspace(ws.dataset.ws); return; }
  const sync = t.closest('[data-sync]');
  if (sync) {
    const src = sync.dataset.sync;
    watchSync([src]);
    api('/api/sync', { workspace: S.ws, source: src }).then(() => toast('Refreshing ' + srcName(src) + '…')).catch((er) => { delete S.syncWatch[src]; renderSync(S.ov?.sync || []); toast(er.message, true); });
    return;
  }
  const dec = t.closest('[data-decide]');
  if (dec) { decide(dec); return; }
  const link = t.closest('[data-link]');
  if (link) { try { await api('/api/links', JSON.parse(link.dataset.link)); toast('Saved'); await loadOverview(); S.drawer?.type === 'item' ? openItem(S.drawer.id, false) : refreshSession(true); } catch (er) { toast(er.message, true); } return; }
  if (t.closest('#rc-save')) { saveRemoteControl(); return; }
  if (t.closest('#gh-login')) { ghLogin(); return; }
  if (t.closest('#gh-recheck')) { loadGh(true); return; }
  if (t.closest('#gh-cancel')) { try { await api('/api/gh/login/cancel', {}); } catch (er) { toast(er.message, true); } loadGh(true); return; }
  if (t.closest('#rc-clear')) { saveRemoteControl(''); return; }
  const copy = t.closest('[data-copy]');
  if (copy) { navigator.clipboard?.writeText(copy.dataset.copy).then(() => toast('Copied')); return; }
  const start = t.closest('[data-start]');
  if (start) { const { ref, title } = start.dataset; openNewSession({ link: start.dataset.start, prompt: ref ? `Work on ${ref}: ${title}` : '', name: ref ? `${ref} ${title}` : '' }); return; }
  const resume = t.closest('[data-resume]');
  if (resume) { openNewSession({ resume: resume.dataset.resume, cwd: resume.dataset.cwd }); return; }
  if (t.id === 'btn-link-session') { linkSession(); return; }
  if (t.id === 'btn-link-item') { linkItem(t.dataset.src); return; }
  const act = t.closest('[data-act]');
  if (act && S.drawer?.type === 'session') { sessionAct(act.dataset.act); return; }
  const tab = t.closest('[data-tab]');
  if (tab) { renderSettingsTab(tab.dataset.tab); return; }
  if (t.closest('button') && !t.closest('[data-item],[data-session]')) return;
  const row = t.closest('[data-item],[data-session]');
  if (row) {
    if (row.closest('#search-results')) { closeSearch(); $('#search').value = ''; }
    selectRow(row);
    row.dataset.session ? openSession(row.dataset.session) : openItem(row.dataset.item);
  }
});

function selectRow(row) {
  $$('.row.selected').forEach((r) => r.classList.remove('selected'));
  if (row.dataset.key) { S.selected = row.dataset.key; row.classList.add('selected'); }
}

async function linkSession() {
  const q = $('#link-target').value.trim();
  if (!q) return;
  const hits = (await api(`/api/search?q=${encodeURIComponent(q)}&ws=all`).catch(() => [])) || [];
  const items = hits.filter((h) => h.type !== 'session');
  const hit = items.find((h) => h.ref.toLowerCase() === q.toLowerCase()) || (items.length === 1 ? items[0] : null);
  if (!hit) { toast(items.length ? `Ambiguous: ${items.slice(0, 5).map((h) => h.ref).join(', ')}` : 'No matching ticket', true); return; }
  try {
    await api('/api/links', { src: hit.id, dst: S.drawer.id, kind: 'session', origin: 'manual' });
    toast(`Linked to ${hit.ref}`);
    await loadOverview();
    refreshSession(true);
  } catch (e) { toast(e.message, true); }
}

async function sessionAct(act) {
  const id = S.drawer.id;
  try {
    if (act === 'send') {
      const el = $('#composer-text'), txt = el?.value || '';
      if (!txt.trim() || S.sending) return;
      S.sending = true;
      el.value = ''; growInput(el);
      try { await api('/api/sessions/send', { id, text: txt }); S.hist = null; } catch (e) {
        const c = $('#composer-text'); // put the message back to retry
        if (c && !c.value) { c.value = txt; growInput(c); }
        throw e;
      } finally { S.sending = false; }
    } else if (act === 'interrupt') {
      await api('/api/sessions/interrupt', { id });
      toast('Interrupt sent');
    } else if (act === 'close') {
      if (!confirm('End dashboard control? The conversation is kept and can be resumed.')) return;
      await api('/api/sessions/close', { id });
    }
    setTimeout(() => refreshSession(false), 300);
  } catch (e) { toast(e.message, true); }
}

$('#stream-select').addEventListener('change', (e) => selectWorkspace(S.ws, e.target.value));
$('#drawer-close').onclick = closeDrawer;
$('#drawer-title').addEventListener('click', (e) => { if (e.target.closest('#sd-rename')) renameSession(); });
$('#drawer-title').addEventListener('dblclick', (e) => { if (e.target.closest('.sd-name')) renameSession(); });
function setWide(on) {
  document.body.classList.toggle('drawer-wide', on);
  $('#drawer-wide').setAttribute('aria-pressed', on);
  $('#drawer-wide').title = on ? 'Narrow panel' : 'Widen panel';
  try { localStorage.setItem('drawer.wide', on ? '1' : ''); } catch {}
}
$('#drawer-wide').onclick = () => setWide(!document.body.classList.contains('drawer-wide'));
setWide((() => { try { return localStorage.getItem('drawer.wide') === '1'; } catch { return false; } })());
$('#modal-close').onclick = closeModal;
$('#modal').addEventListener('click', (e) => { if (e.target.id === 'modal') closeModal(); });
$('#btn-settings').onclick = () => openSettings();
$('#btn-update').onclick = () => openSettings('updates');
$('#btn-theme').onclick = () => { const next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark'; applyTheme(next); api('/api/settings', { theme: next }).catch(() => {}); };
$('#btn-refresh').onclick = () => syncNow();
$('#search').addEventListener('input', () => { clearTimeout(searchTimer); searchTimer = setTimeout(doSearch, 120); });
$('#search').addEventListener('keydown', (e) => {
  if (e.key === 'ArrowDown') { e.preventDefault(); moveSearch(1); }
  else if (e.key === 'ArrowUp') { e.preventDefault(); moveSearch(-1); }
  else if (e.key === 'Enter') { const o = $$('#search-results [role=option]')[S.searchSel]; if (o) o.click(); }
  else if (e.key === 'Escape') { closeSearch(); e.target.blur(); }
});
$('#search').addEventListener('blur', () => setTimeout(closeSearch, 150));
document.addEventListener('keydown', (e) => {
  if (e.key === 'F2' && S.drawer?.type === 'session' && $('#sd-rename')) { e.preventDefault(); renameSession(); return; }
  if (e.target.id === 'composer-text' && consoleKey(e)) return;
  if (requestKey(e)) return;
  const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);
  if (e.key === 'Escape' && typing && e.target.closest('#drawer, #assistant')) { e.target.blur(); return; } // keep the panel and what was typed
  if (e.key === 'Escape') { if (!$('#agents-pop').hidden) { toggleAgents(false); $('#btn-agents').focus(); } else if (!$('#modal').hidden) closeModal(); else if (S.drawer) closeDrawer(); return; }
  if (!$('#modal').hidden) {
    if (e.key === 'Tab') { // keep focus inside the dialog
      const f = $$('#modal button, #modal input, #modal select, #modal textarea, #modal [tabindex]').filter((x) => !x.disabled && x.offsetParent);
      if (f.length && e.shiftKey && document.activeElement === f[0]) { e.preventDefault(); f[f.length - 1].focus(); }
      else if (f.length && !e.shiftKey && document.activeElement === f[f.length - 1]) { e.preventDefault(); f[0].focus(); }
    }
    return;
  }
  const row = e.target.closest?.('.row');
  if (row && e.key === 'Enter') { e.preventDefault(); row.click(); return; }
  if (typing || e.ctrlKey || e.metaKey || e.altKey) return;
  const tabs = ['all', ...S.boot.workspaces.map((w) => w.id)];
  if (/^[0-9]$/.test(e.key) && tabs[+e.key]) { selectWorkspace(tabs[+e.key]); return; }
  switch (e.key) {
    case '/': e.preventDefault(); $('#search').focus(); break;
    case 'a': e.preventDefault(); toggleAgents(); break;
    case '[': case ']': { const i = tabs.indexOf(S.ws); selectWorkspace(tabs[(i + (e.key === ']' ? 1 : -1) + tabs.length) % tabs.length]); break; }
    case 's': e.preventDefault(); $('#stream-select').focus(); break;
    case 'j': case 'k': {
      // Focus steps (their main button), constellation lists, drawer rows.
      const steps = $$('main .fx-step').map((li) => $('.fx-acts .btn, .fx-row > .btn', li)).filter(Boolean);
      const rows = [...steps, ...$$('main .row, main .fitem, #drawer .row')].filter((r) => r.offsetParent);
      const i = rows.indexOf(document.activeElement);
      const n = rows[Math.max(0, Math.min(rows.length - 1, i + (e.key === 'j' ? 1 : -1)))];
      if (n) { n.focus(); selectRow(n); }
      break;
    }
    case 'r': $('#btn-refresh').click(); break;
    case 't': $('#btn-theme').click(); break;
    case ',': openSettings(); break;
    case 'n': openNewSession(); break;
    case 'e': toggleEpicsFold(); break;
    // c opens the panel, or jumps to its input when it is open; c again closes it.
    case 'c': e.preventDefault(); if (assistantOpen() && !$('#assistant').contains(document.activeElement)) focusAssistant(); else toggleAssistant(); break;
    case '?': openSettings('keys'); break;
  }
});

boot().then(() => {
  loadUpdate();
  const m = location.hash.match(/[#&](item|session)=([^&]+)/);
  if (m) (m[1] === 'item' ? openItem : openSession)(decodeURIComponent(m[2]), false);
}).catch((e) => banner('Failed to start: ' + e.message));

// The drawer and sticky columns sit below the top bar, whose height follows the font size.
{
  const bar = $('.top');
  // On phones the bar wraps to three rows and only the last one (search and
  // agents) stays stuck: --top-stick is how far the rows above it scroll away.
  const setTop = () => {
    const root = document.documentElement.style;
    root.setProperty('--top-h', bar.offsetHeight + 'px');
    root.setProperty('--top-stick', -Math.max(0, $('.search').offsetTop - 6) + 'px');
  };
  new ResizeObserver(setTop).observe(bar);
  setTop();
}

// Phones: keep the full-screen drawer and dialogs inside the area the
// on-screen keyboard leaves visible, so the console input stays in view.
if (window.visualViewport) {
  const vv = window.visualViewport, root = document.documentElement.style;
  const fit = () => {
    // Pinch zoom also shrinks the visual viewport; leave the layout alone then.
    if (Math.abs(vv.scale - 1) > 0.01) { root.removeProperty('--vv-h'); root.removeProperty('--vv-top'); return; }
    root.setProperty('--vv-h', vv.height + 'px');
    root.setProperty('--vv-top', vv.offsetTop + 'px');
  };
  vv.addEventListener('resize', fit);
  vv.addEventListener('scroll', fit);
  fit();
}
