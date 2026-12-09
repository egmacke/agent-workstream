// Focus view: one ordered path through the work. Fixes to work already in
// flight come first, then clearing blockers, then new work. Blockers and
// new work follow the user's epic priority (drag to reorder, or use the
// buttons). A capacity line marks where new work starts once the user
// has as many stories in flight as their limit allows.
//
// No inline scripts or style attributes (CSP): dynamic sizes are set
// through CSSOM after render.

let C; // helpers from app.js
const X = { data: null, epic: '', filter: '', fold: localStorage.getItem('focus.fold') === '1', drag: '', unassigned: false, nav: false };
const KIND = {
  need: { tag: 'Needs you', cls: 'need' },
  progress: { tag: 'In progress', cls: 'progress' },
  blocked: { tag: 'Unblocks', cls: 'blocked' },
  next: { tag: 'New work', cls: 'next' },
};
// Primary action per step code: label and what it does.
const ACT = {
  answer: ['Open session', 'session'],
  continue: ['Continue with agent', 'agent'],
  fix_ci: ['Fix with agent', 'agent'],
  rebase: ['Rebase with agent', 'agent'],
  respond: ['Open PR', 'url'],
  merge: ['Open PR', 'url'],
  request_review: ['Open PR', 'url'],
  review: ['Open PR', 'url'],
  get_reviews: ['Open PR', 'url'],
  finish: ['Start agent', 'agent'],
  start: ['Start agent', 'agent'],
  assign: ['Open in Shortcut', 'url'],
  ask: ['Open in Shortcut', 'url'],
  check: ['Open story', 'item'],
  cleanup: ['Keep or clean up', 'cleanup'],
};

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (v) => C.esc(v);
const store = (k, d) => { try { return JSON.parse(localStorage.getItem(k)) ?? d; } catch { return d; } };

export function initFocus(ctx) {
  C = ctx;
  X.unassigned = localStorage.getItem('focus.unassigned') === '1';
  const el = $('#focus-view');
  el.addEventListener('click', onClick);
  el.addEventListener('toggle', (e) => { if (e.target.classList?.contains('fx-susp')) X.suspOpen = e.target.open; }, true);
  // The Skip menu closes on a click elsewhere or Escape.
  document.addEventListener('click', (e) => { $$('.fx-skip[open]').forEach((m) => { if (!m.contains(e.target)) m.open = false; }); });
  document.addEventListener('keydown', (e) => {
    const m = $('.fx-skip[open]');
    if (e.key === 'Escape' && m) { e.stopPropagation(); m.open = false; $('summary', m).focus(); }
  }, true);
  el.addEventListener('keydown', (e) => {
    if ((e.key === 'Enter' || e.key === ' ') && e.target.matches?.('[data-fsel]')) { e.preventDefault(); e.target.click(); }
  });
  el.addEventListener('dragstart', onDragStart);
  el.addEventListener('dragover', onDragOver);
  el.addEventListener('dragleave', (e) => e.target.closest?.('[data-epic-row]')?.classList.remove('drop'));
  el.addEventListener('drop', onDrop);
  el.addEventListener('dragend', () => { X.drag = ''; $$('.fx-epic', el).forEach((r) => r.classList.remove('dragging', 'drop')); });
  // Drop stale "done" marks after a week.
  const done = store('focus.done', {}), cut = Date.now() - 7 * 864e5;
  for (const k of Object.keys(done)) if (done[k] < cut) delete done[k];
  localStorage.setItem('focus.done', JSON.stringify(done));
  // "Do this now" used to skip every step above the chosen one, which hid
  // them at the bottom of the list. Clear those skips once.
  if (!localStorage.getItem('focus.v2')) { localStorage.removeItem('focus.skip'); localStorage.setItem('focus.v2', '1'); }
}

// toggleEpicsFold folds the epics column into a bar, or expands it (key e).
export function toggleEpicsFold() {
  if (!X.data || $('#focus-view').hidden) return;
  X.fold = !X.fold;
  localStorage.setItem('focus.fold', X.fold ? '1' : '0');
  render();
}

export async function refreshFocus() {
  const ws = C.ws(), seq = (X.seq = (X.seq || 0) + 1);
  let d;
  try {
    d = await C.api('/api/focus?ws=' + encodeURIComponent(ws) + (X.unassigned ? '&unassigned=1' : ''));
  } catch (e) {
    if (seq !== X.seq) return;
    // A background refresh of what is already shown keeps it and says so.
    if (X.data && X.ws === ws && $('#focus-view').childElementCount) C.toast('Could not refresh your focus: ' + e.message, true);
    else $('#focus-view').innerHTML = `<p class="empty">Could not load your focus: ${esc(e.message)}</p>`;
    return;
  }
  if (seq !== X.seq) return; // a newer request (e.g. another workspace) is on its way
  X.data = d; X.ws = ws;
  clearTimeout(X.backTimer);
  const next = Math.min(...(d.suspended || []).map((x) => +new Date(x.until)));
  if (Number.isFinite(next)) X.backTimer = setTimeout(refreshFocus, Math.min(Math.max(next - Date.now() + 1000, 1000), 2 ** 31 - 1));
  if (X.epic && !X.data.epics.some((e) => e.id === X.epic)) X.epic = '';
  render();
}

function epicName(id) {
  const e = X.data.epics.find((x) => x.id === id);
  return e ? e.title : 'Other epic';
}

// visibleSteps applies done/skip marks, the epic scope and the filter.
function visibleSteps() {
  const done = store('focus.done', {}), skip = store('focus.skip', {});
  let steps = X.data.steps.filter((s) => !done[s.key]);
  if (X.epic) steps = steps.filter((s) => s.epics.includes(X.epic));
  if (X.filter) steps = steps.filter((s) => s.kind === X.filter);
  // Work an agent is already doing goes after work nobody has picked up.
  // A step you chose with "Do this now" leads; the others keep their order.
  const now = localStorage.getItem('focus.now') || '';
  const kept = steps.filter((s) => !skip[s.key]);
  const order = kept.filter((s) => !busy(s)).concat(kept.filter(busy), steps.filter((s) => skip[s.key]));
  const i = order.findIndex((s) => s.key === now);
  return i > 0 ? [order[i], ...order.slice(0, i), ...order.slice(i + 1)] : order;
}

// busy: live agents cover every item of the step.
function busy(st) {
  return !!st.agents?.length && (st.items.length === 0 || st.items.every((r) => r.agent));
}

// When Shortcut and GitHub data was last refreshed, with a manual refresh.
function updated() {
  const si = C.syncInfo();
  const when = si.running ? 'Refreshing…' : si.at ? `Updated ${C.ago(si.at)}` : 'Not synced yet';
  return `<span class="fx-upd${si.error ? ' err' : ''}" title="Shortcut and GitHub refresh every few minutes, and when you come back to this tab.">${esc(when)}${si.error ? ' · a source failed' : ''}
    <button type="button" class="linkish" data-fsync ${si.running ? 'disabled' : ''}>Refresh now</button></span>`;
}

// Always-visible filter: All shows every step plus work in progress.
function filterBar(d) {
  const inScope = (list) => (X.epic ? list.filter((x) => (x.epics || [x.epic]).includes(X.epic)) : list);
  const done = store('focus.done', {});
  const steps = inScope(d.steps.filter((s) => !done[s.key]));
  const opts = [['', 'All', steps.length], ['need', 'Needs you', steps.filter((s) => s.kind === 'need').length],
    ['progress', 'In progress', steps.filter((s) => s.kind === 'progress').length],
    ['blocked', 'Unblocks', steps.filter((s) => s.kind === 'blocked').length], ['next', 'New work', steps.filter((s) => s.kind === 'next').length]];
  return `<div class="fx-filters" role="group" aria-label="Show">${opts.map(([k, l, n]) =>
    `<button type="button" data-ffilter="${k}" aria-pressed="${X.filter === k}">${l} <span class="fx-n">${n}</span></button>`).join('')}</div>`;
}

// One click back into any live or recently ended session.
function sessionStrip(list) {
  if (!list.length) return '';
  const word = (a) => !a.live ? `ended ${C.ago(a.at)}` : a.status === 'running' ? 'working' : a.status === 'waiting_input' || a.status === 'waiting_approval' ? 'waits for you' : 'idle';
  const cls = (a) => !a.live ? 'ended' : a.status === 'running' ? 'working' : a.status === 'waiting_input' || a.status === 'waiting_approval' ? 'waiting' : 'idle';
  return `<div class="fx-sessions" role="group" aria-label="Your sessions"><span class="fx-sessions-h">Your sessions</span>
    ${list.map((a) => `<button type="button" class="fx-sess ${cls(a)}" data-fsess="${esc(a.session_id)}" title="Open ${esc(a.name || a.session_id)}${a.item_title ? ' — ' + esc(a.item_title) : ''}">
      <span class="fx-agent-dot" aria-hidden="true"></span><span class="fx-sess-n">${esc(a.ref || a.name || 'session')}</span><span class="fx-sess-s">${esc(word(a))}</span></button>`).join('')}</div>`;
}

function agentBadge(st) {
  if (!st.agents?.length) return '';
  const waiting = st.agents.some((a) => a.status !== 'running');
  const n = st.agents.length;
  return `<button type="button" class="fx-agent ${waiting ? 'waiting' : 'working'}" data-fsess="${esc(st.agents[0].session_id)}" title="Open ${esc(st.agents[0].name || 'the agent session')}">
    <span class="fx-agent-dot" aria-hidden="true"></span>${waiting ? (n > 1 ? `${n} agents, one waits for you` : 'Agent waits for you') : (n > 1 ? `${n} agents working` : 'Agent working')}</button>`;
}

function render() {
  const d = X.data, el = $('#focus-view');
  if (!d.epics.length && !d.steps.length && !d.suspended?.length) {
    el.innerHTML = `<div class="flow-empty"><h2>Nothing assigned to you</h2><p class="faint">No open Shortcut stories are assigned to you in this workspace. Check your Shortcut owner name in Settings.</p></div>`;
    return;
  }
  const steps = visibleSteps();
  // Every step shows: a filter's count always matches its list.
  const shown = steps;
  const s = d.summary, full = s.in_flight >= s.limit;
  const firstStart = shown.findIndex((x) => x.starts);
  const ep = X.epic ? d.epics.find((e) => e.id === X.epic) : null;

  // In an epic the big number is the epic's; the overall total stays underneath.
  const stat = (key, label, value, hint, cls, total) => {
    const inner = `<span class="fx-stat-l">${label}</span><span class="fx-stat-v">${esc(value)}${total !== undefined ? `<span class="fx-stat-t"> of ${esc(total)}</span>` : ''}</span><span class="fx-stat-h">${esc(hint)}</span>`;
    return key ? `<button type="button" class="fx-stat ${cls}" data-ffilter="${key}" aria-pressed="${X.filter === key}">${inner}</button>` : `<div class="fx-stat ${cls}">${inner}</div>`;
  };
  const here = ep ? ep.counts.need + ep.counts.moving : 0;
  const needSteps = d.steps.filter((x) => x.kind === 'need').length;
  const stats = ep
    ? [stat('need', 'Needs you', ep.counts.need, 'in this epic', 'need', s.need),
      stat('blocked', 'Blocked', ep.counts.blocked, 'in this epic', 'blocked', s.blocked),
      stat('next', 'Ready', ep.counts.todo, 'in this epic', 'next', s.ready),
      stat('', 'Room', full ? 'Full' : s.limit - s.in_flight, `${here} of your ${s.in_flight_stories} started stories are here`, full ? 'need' : 'ok')]
    : [stat('need', 'Needs you', s.need, `stories, in ${needSteps} step${needSteps === 1 ? '' : 's'}`, 'need'), stat('blocked', 'Blocked', s.blocked, `by ${s.blocked_roots} thing${s.blocked_roots === 1 ? '' : 's'}`, 'blocked'),
      stat('next', 'Ready', s.ready, 'yours, not started', 'next'), stat('', 'Room', full ? 'Full' : s.limit - s.in_flight, `${s.in_flight} in flight · limit ${s.limit}`, full ? 'need' : 'ok')];

  let n = 0;
  const rows = [];
  shown.forEach((st, j) => {
    if (j === firstStart && full) rows.push(gateRow(s));
    n++;
    rows.push(stepRow(st, n, j === 0, full && firstStart >= 0 && j >= firstStart, j === shown.length - 1));
  });

  // Folded (wide screens): the column becomes a narrow bar with each epic's
  // rank, so you can still switch epic; the steps get the room.
  const mini = d.epics.map((e, i) => `<button type="button" class="fx-mini-e" data-epic="${esc(e.id)}" aria-pressed="${X.epic === e.id}" title="#${i + 1} ${esc(e.title)} · ${e.counts.need} need you · ${e.open} open"><span class="fx-mini-c">${esc(e.short || i + 1)}</span>${e.counts.need ? `<span class="fx-mini-b" aria-label="${e.counts.need} need you">${e.counts.need}</span>` : ''}</button>`).join('');
  el.innerHTML = `<div class="fx${X.fold ? ' folded' : ''}">
    <nav class="fx-nav${X.nav ? ' open' : ''}${X.fold ? ' folded' : ''}" aria-label="Epics">
      <div class="fx-nav-head">${X.fold ? '' : `<span class="fx-nav-title">Epics</span><span class="fx-n">${d.epics.length}</span>`}
        <button type="button" class="fx-fold" data-ffold aria-expanded="${!X.fold}" aria-controls="fx-nav-body" title="${X.fold ? 'Expand epics (e)' : 'Collapse epics to a bar (e)'}" aria-label="${X.fold ? 'Expand epics' : 'Collapse epics'}"><span aria-hidden="true">${X.fold ? '⇥' : '⇤'}</span></button></div>
      ${X.fold ? `<div class="fx-mini" role="group" aria-label="Epics by priority"><button type="button" class="fx-mini-e all" data-epic="" aria-pressed="${!X.epic}" title="All epics · ${d.steps.length} steps"><span class="fx-mini-c">All</span></button>${mini}</div>` : ''}
      <div class="fx-nav-top"><button type="button" class="fx-all" data-epic="" aria-pressed="${!X.epic}"><span>All epics</span><span class="fx-n">${d.steps.length} steps</span></button>
        <button type="button" class="fx-nav-tog" data-fnav aria-expanded="${X.nav}" aria-controls="fx-nav-body">Epics and priority <span class="fx-n">${d.epics.length}</span><span class="fx-caret" aria-hidden="true">▾</span></button></div>
      <div class="fx-nav-body" id="fx-nav-body">
      <div class="fx-nav-h"><span>Your priority</span><span class="faint"><span class="fx-dragword">drag or </span>use ↑ ↓</span></div>
      <ol class="fx-epics" aria-label="Epic priority">${d.epics.map(epicRow).join('')}</ol>
      ${hiddenEpics(d)}
      <p class="fx-note faint">Blockers and new work follow this order. Fixing work already in flight always comes first.</p>
      <label class="fx-un"><input type="checkbox" data-unassigned ${X.unassigned ? 'checked' : ''}> Include unassigned stories in these epics</label>
      </div>
    </nav>
    <section class="fx-main" aria-label="Focus">
      ${ep ? `<div class="fx-scope"><h2>${esc(ep.title)}</h2><span class="faint">${esc(ep.ref)} · ${ep.open} open · ${ep.counts.done} done</span><span class="fx-sp"></span>
        ${ep.id !== 'none' ? `<button type="button" class="btn" data-map="${esc(ep.id)}">Map</button>${C.safeURL(ep.url) ? `<a class="btn" href="${esc(ep.url)}" target="_blank" rel="noopener">Shortcut ↗</a>` : ''}` : ''}
        <button type="button" class="btn" data-fhide="${esc(ep.id)}" title="${HIDE_TIP}">Hide epic</button>
        <button type="button" class="btn" data-epic="">All epics</button></div>` : ''}
      <div class="fx-stats" role="group" aria-label="Summary">${stats.join('')}</div>
      ${sessionStrip(d.sessions || [])}
      <div class="fx-hrow"><h2 class="fx-h">${ep ? 'Focus in this epic' : 'Your focus, in order'}</h2>${updated()}</div>
      ${filterBar(d)}
      <p class="fx-sub faint">${X.filter ? 'Filtered. Choose All to see everything again.' : ep ? 'Same order as the full list, limited to this epic. Capacity counts all your work.' : 'Finish what is in flight, then clear blockers, then start new work. Mark a step done and the next one moves up.'}</p>
      ${rows.length ? `<ol class="fx-steps">${rows.join('')}</ol>` : `<p class="empty">Nothing here needs you.${X.epic || X.filter ? ' <button type="button" class="linkish" data-ffilter="">Show all</button>' : ''}</p>`}
      ${suspendedList(d)}
    </section></div>`;
  // Bar widths through CSSOM (CSP forbids style attributes).
  $$('[data-w]', el).forEach((b) => { b.style.flexGrow = b.dataset.w; });
}

function epicRow(e, i) {
  const c = e.counts, on = X.epic === e.id;
  // Long-running epics have thousands done; keep the bar about open work.
  const done = Math.min(c.done, Math.max(e.open, 1) * 2);
  const seg = [['need', c.need], ['blocked', c.blocked], ['moving', c.moving], ['todo', c.todo], ['done', done]].filter((x) => x[1] > 0)
    .map(([k, v]) => `<span class="fx-seg ${k}" data-w="${v}"></span>`).join('');
  const sum = [c.need ? `${c.need} need you` : '', c.blocked ? `${c.blocked} blocked` : '', `${e.open} open`].filter(Boolean).join(' · ');
  const last = i === X.data.epics.length - 1;
  return `<li class="fx-epic${i === 0 ? ' primary' : ''}" draggable="true" data-epic-row="${esc(e.id)}">
    <span class="fx-handle" aria-hidden="true" title="Drag to reorder"><span class="fx-grip">⋮⋮</span><span class="fx-rank">${i + 1}</span></span>
    <div class="fx-epic-b">
      <button type="button" class="fx-epic-pick" data-epic="${esc(e.id)}" aria-pressed="${on}">
        <span class="fx-epic-t">${e.short && e.short !== '—' ? `<span class="fx-epic-code mono">${esc(e.short)}</span>` : ''}<span class="fx-epic-n">${esc(e.title)}</span><span class="fx-n${e.steps ? '' : ' none'}">${e.steps ? e.steps + (e.steps === 1 ? ' step' : ' steps') : '—'}</span></span>
        ${i === 0 ? '<span class="fx-primary">Primary focus</span>' : ''}
        <span class="fx-bar" aria-hidden="true">${seg}</span>
        <span class="fx-sum">${esc(sum)}${e.agents ? ` · <span class="fx-epic-agents"><span class="fx-agent-dot" aria-hidden="true"></span>${e.agents} agent${e.agents === 1 ? '' : 's'} working</span>` : ''}</span>
      </button>
      <span class="fx-move">
        <button type="button" class="btn tiny" data-move="up" data-id="${esc(e.id)}" ${i === 0 ? 'disabled' : ''} aria-label="Raise priority of ${esc(e.title)}">↑</button>
        <button type="button" class="btn tiny" data-move="down" data-id="${esc(e.id)}" ${last ? 'disabled' : ''} aria-label="Lower priority of ${esc(e.title)}">↓</button>
        ${i > 0 ? `<button type="button" class="btn tiny" data-move="top" data-id="${esc(e.id)}" aria-label="Make ${esc(e.title)} primary focus">Make primary</button>` : ''}
        <button type="button" class="btn tiny" data-fhide="${esc(e.id)}" title="${HIDE_TIP}" aria-label="Hide ${esc(e.title)}">Hide</button>
      </span>
    </div></li>`;
}

const HIDE_TIP = 'Hide all your stories in this epic from your focus, and from work in progress, until you show it again';

// hiddenEpics: epics put on hold, each with a way back.
function hiddenEpics(d) {
  const list = (d.suspended || []).filter((x) => x.epic);
  if (!list.length) return '';
  return `<div class="fx-hidden"><div class="fx-nav-h"><span>Hidden</span><span class="fx-n">${list.length}</span></div>
    <ul aria-label="Hidden epics">${list.map((x) => `<li><span class="fx-hidden-t"><span class="fx-epic-n">${esc(x.title)}</span>
      <span class="faint">${x.stories} ${x.stories === 1 ? 'story' : 'stories'}</span></span>
      <button type="button" class="btn tiny" data-fresume="${esc(JSON.stringify([x.id]))}" aria-label="Show ${esc(x.title)} again">Show</button></li>`).join('')}</ul></div>`;
}

function gateRow(s) {
  return `<li class="fx-step gate"><span class="fx-rail" aria-hidden="true"><span class="fx-line gate"></span></span>
    <div class="fx-gate">
      <div class="fx-gate-h"><span></span><strong>Capacity line</strong><span></span></div>
      <p>You have ${s.in_flight} things in flight${s.stacks ? ` (${s.in_flight_stories} stories; each of your ${s.stacks} PR stack${s.stacks === 1 ? '' : 's'} counts once)` : ''}; your limit is ${s.limit}. Steps below this line start new work. Leave them until you are under the limit, or hand them to a free agent (${Math.max(0, s.agent_slots - s.agents_running)} of ${s.agent_slots} slots free).</p>
      <div class="fx-limit"><span>Limit on work in flight</span>
        <button type="button" class="btn tiny" data-limit="-1" aria-label="Lower limit">−</button><span class="mono">${s.limit}</span>
        <button type="button" class="btn tiny" data-limit="1" aria-label="Raise limit">+</button></div>
    </div></li>`;
}

// Names where a link goes: "synap#402 on GitHub", "sc-123 in Shortcut".
function linkLabel(url) {
  let u;
  try { u = new URL(url); } catch { return 'link'; }
  let m;
  if (u.hostname === 'github.com' && (m = u.pathname.match(/^\/[^/]+\/([^/]+)\/(?:pull|issues)\/(\d+)/))) return `${m[1]}#${m[2]} on GitHub`;
  if (u.hostname === 'github.com') return 'GitHub';
  if (/shortcut\.com$/.test(u.hostname)) {
    if ((m = u.pathname.match(/\/story\/(\d+)/))) return `sc-${m[1]} in Shortcut`;
    if ((m = u.pathname.match(/\/epic\/(\d+)/))) return `the epic in Shortcut`;
    return 'Shortcut';
  }
  if (/notion\.(so|site)$/.test(u.hostname)) return 'the page in Notion';
  return u.hostname;
}

// The primary button says exactly what it does.
function actLabel(st) {
  const [label, kind] = ACT[st.code] || ['Open', 'url'];
  if (kind === 'url' && C.safeURL(st.url)) return [`Open ${linkLabel(st.url)} ↗`, `Opens ${st.url} in a new tab`];
  if (kind === 'item' && st.items[0]) return [`Show ${st.items[0].ref.split(' · ')[0]} details`, 'Opens the details panel here'];
  if (kind === 'session') return ['Open agent session', 'Opens the session waiting for you'];
  if (kind === 'agent') return [label + '…', 'Opens the new-session dialog with a suggested prompt and checkout; it starts after 5 seconds unless you touch it'];
  if (kind === 'cleanup') return [label + '…', 'Opens a dialog to keep or remove each worktree'];
  return [label, ''];
}

const SUSPEND = [['5m', '5 minutes'], ['15m', '15 minutes'], ['1h', '1 hour'], ['4h', '4 hours'], ['1d', '1 day'], ['1w', '1 week']];
const HOLD_TIP = 'Out of your focus and of work in progress until you resume it';

// skipMenu: move the step to the end of the list, suspend it for a while,
// or put it on hold until you resume it. Suspended and on-hold work is out
// of the list and does not count toward work in progress.
function skipMenu(st) {
  return `<details class="fx-skip"><summary class="btn" title="Move to the end, put aside for a while, or put on hold">Skip for now ▾</summary>
    <div class="fx-skip-pop" role="menu">${skipItems(st)}</div></details>`;
}

function skipItems(st) {
  return `<button type="button" role="menuitem" data-fskip="${esc(st.key)}">Move to the end of the list</button>
      <button type="button" role="menuitem" data-fsuspend="hold" data-key="${esc(st.key)}" title="${HOLD_TIP}">Put on hold <span class="faint">(until you resume it)</span></button>
      <div class="fx-skip-h">Suspend for <span class="faint">(leaves your work in progress)</span></div>
      ${SUSPEND.map(([k, l]) => `<button type="button" role="menuitem" data-fsuspend="${k}" data-key="${esc(st.key)}">${l}</button>`).join('')}`;
}

// moreMenu: the actions for a step that is not Now, behind one "…" button:
// make it Now, mark it done, or skip it (the same choices as Skip for now).
function moreMenu(st, below) {
  return `<details class="fx-skip fx-more"><summary class="btn" title="Do this now, mark done or skip" aria-label="More actions for ${esc(st.title)}">…</summary>
    <div class="fx-skip-pop" role="menu">
      <button type="button" role="menuitem" data-ffocus="${esc(st.key)}" title="Moves this step to the top, as Now">${below ? 'Start anyway' : 'Do this now'}</button>
      <button type="button" role="menuitem" data-fdone="${esc(st.key)}">Mark done</button>
      <div class="fx-skip-h">Skip for now</div>
      ${skipItems(st)}
    </div></details>`;
}

const until = (ts) => {
  const s = Math.max(0, (new Date(ts) - Date.now()) / 1000);
  return s < 3600 ? `${Math.max(1, Math.round(s / 60))}m` : s < 86400 ? `${Math.round(s / 3600)}h` : `${Math.round(s / 86400)}d`;
};

// One suspension covers all of a step's stories; they share an end time,
// which keys the step's title kept in this browser.
const suspKey = (ts) => String(Math.floor(+new Date(ts) / 1000));

// suspendedList: what you put aside, one row per suspension, with when it comes back.
function suspendedList(d) {
  const list = d.suspended || [];
  if (!list.length) return '';
  const labels = store('focus.suspLabels', {});
  const groups = new Map();
  for (const x of list) {
    // Work on hold is listed (and resumed) one by one.
    const k = x.hold ? 'hold:' + x.id : suspKey(x.until);
    if (!groups.has(k)) groups.set(k, []);
    groups.get(k).push(x);
  }
  const rows = [...groups.entries()].map(([k, xs]) => {
    const title = xs[0].epic ? `Epic: ${xs[0].title} (${xs[0].stories} ${xs[0].stories === 1 ? 'story' : 'stories'})`
      : labels[k] || (xs.length === 1 ? xs[0].title : `${xs.length} stories`);
    const refs = xs.filter((x) => x.ref).map((x) => `<button type="button" class="chip mono" data-fitem="${esc(x.id)}" title="${esc(x.title)}">${esc(x.ref)}</button>`).join(' ');
    return `<li><span class="fx-susp-t"><span class="fx-susp-n">${esc(title)}</span>${refs ? `<span class="fx-susp-r">${refs}</span>` : ''}</span>
      ${xs[0].hold ? '<span class="faint">on hold</span>' : `<span class="faint" title="${esc(new Date(xs[0].until).toLocaleString())}">back in ${esc(until(xs[0].until))}</span>`}
      <button type="button" class="btn tiny" data-fresume="${esc(JSON.stringify(xs.map((x) => x.id)))}">${xs[0].epic ? 'Show again' : 'Resume now'}</button></li>`;
  });
  return `<details class="fx-susp"${X.suspOpen ? ' open' : ''}><summary>On hold and suspended <span class="fx-n">${groups.size}</span></summary><ul>${rows.join('')}</ul></details>`;
}

// stepRow draws a step: the first as the Now card, the one you selected as
// a full card in its own place (selecting does not change the order), and
// the rest as compact rows you can click to select.
function stepRow(st, n, now, below, last) {
  const sel = !now && X.sel === st.key;
  const k = KIND[st.kind] || KIND.need;
  const [label, tip] = actLabel(st);
  const epics = st.epics.filter((e) => e !== X.epic && e !== 'none');
  const etags = X.epic ? '' : epics.map((e) => {
    const i = X.data.epics.findIndex((x) => x.id === e);
    return `<span class="fx-etag">${i >= 0 ? '#' + (i + 1) + ' ' : ''}${esc(epicName(e))}</span>`;
  }).join('');
  const items = (X.epic ? st.items.filter((r) => r.epic === X.epic) : st.items);
  const chips = items.slice(0, 8).map((r) => `<button type="button" class="chip mono${r.agent ? ' on ' + r.agent : ''}" data-fitem="${esc(r.id)}" title="${esc(r.title)}${r.agent ? ' (an agent is on it)' : ''}">${r.agent ? '<span class="fx-agent-dot" aria-hidden="true"></span>' : ''}${esc(r.ref)}</button>`).join('')
    + (items.length > 8 ? `<span class="faint">+${items.length - 8}</span>` : '');
  const part = X.epic && items.length < st.items.length ? `${items.length} of ${st.items.length} ${items.length === 1 ? 'is' : 'are'} in this epic. ` : '';
  const hasURL = !!C.safeURL(st.url);
  const kind = (ACT[st.code] || [])[1];
  const taken = busy(st);
  const rail = `<span class="fx-rail" aria-hidden="true">${last ? '' : `<span class="fx-line ${below ? 'gate' : k.cls}"></span>`}${now ? `<span class="fx-pulse ${k.cls}"></span>` : ''}<span class="fx-dot ${k.cls}${now ? ' now' : ''}">${n}</span></span>`;
  if (now || sel) {
    return `<li class="fx-step${now ? ' now' : ' sel'}${below ? ' below' : ''}">${rail}<div class="fx-card"${sel ? ` data-fsel="${esc(st.key)}" tabindex="-1"` : ''}>
      <div class="fx-tags">${now ? '<strong class="fx-now">Now</strong>' : `<strong class="fx-now fx-selnote">Step ${n}</strong>`}<span class="fx-tag ${k.cls}">${k.tag}</span>${agentBadge(st)}${etags}</div>
      <h3>${esc(st.title)}</h3><p class="fx-why">${part}${esc(st.why)}</p>
      ${st.first ? `<p class="fx-first"><strong>Why first:</strong> ${esc(st.first)}</p>` : ''}
      ${chips ? `<div class="fx-chips">${chips}</div>` : ''}
      <div class="fx-acts">
        ${taken ? `<button type="button" class="btn primary" data-fsess="${esc(st.agents[0].session_id)}" title="Opens the agent already working on this">Open agent session</button>` : `<button type="button" class="btn primary" data-fact="${esc(st.key)}" title="${esc(tip)}">${esc(label)}</button>`}
        ${kind === 'agent' && hasURL ? `<a class="btn" href="${esc(st.url)}" target="_blank" rel="noopener" title="Opens ${esc(st.url)} in a new tab">Open ${esc(linkLabel(st.url))} ↗</a>` : ''}
        ${sel ? `<button type="button" class="btn" data-ffocus="${esc(st.key)}" title="Moves this step to the top, as Now">${below ? 'Start anyway' : 'Do this now'}</button>` : ''}
        <button type="button" class="btn" data-fdone="${esc(st.key)}">Mark done</button>
        ${skipMenu(st)}
        ${sel ? `<button type="button" class="btn fx-unsel" data-fsel="${esc(st.key)}" title="Show this step as a row again">Collapse</button>` : ''}
      </div></div></li>`;
  }
  return `<li class="fx-step${below ? ' below' : ''}${taken ? ' taken' : ''}">${rail}<div class="fx-row" data-fsel="${esc(st.key)}" tabindex="0" aria-expanded="false" title="Show the full card">
    <div class="fx-row-b"><div class="fx-tags"><span class="fx-tag ${k.cls}">${k.tag}</span>${store('focus.skip', {})[st.key] ? '<span class="fx-tag skipped" title="You skipped this; Do this now brings it back">skipped</span>' : ''}${agentBadge(st)}<span class="fx-title">${esc(st.title)}</span></div>
      <p class="fx-why">${part}${esc(st.why)}</p>${etags ? `<div class="fx-tags">${etags}</div>` : ''}</div>
    <div class="fx-row-acts">${taken ? `<button type="button" class="btn" data-fsess="${esc(st.agents[0].session_id)}" title="Opens the agent already working on this">Open agent session</button>` : ''}${moreMenu(st, below)}</div></div></li>`;
}

// ------------------------------------------------------------------ events

async function onClick(e) {
  const t = e.target;
  const step = (key) => X.data.steps.find((s) => s.key === key);
  const b = t.closest('[data-epic],[data-fnav],[data-ffold],[data-fsuspend],[data-fresume],[data-fhide],[data-ffilter],[data-fact],[data-fdone],[data-fskip],[data-ffocus],[data-fitem],[data-fsess],[data-fsync],[data-move],[data-limit],[data-map],[data-unassigned],[data-fsel]');
  if (!b) {
    // Wide screens: a click on the epics sidebar's empty space (not an epic,
    // control or text you are selecting) collapses or expands it.
    if (t.closest('.fx-nav') && !t.closest('.fx-epic, a, button, input, label, select, textarea')
      && matchMedia('(min-width: 901px)').matches && !String(getSelection())) toggleEpicsFold();
    return;
  }
  const ds = b.dataset;
  if ('unassigned' in ds) {
    X.unassigned = b.checked;
    localStorage.setItem('focus.unassigned', X.unassigned ? '1' : '0');
    await refreshFocus();
    $('[data-unassigned]')?.focus();
    return;
  }
  // Small screens fold the epic list away (CSS); it closes again once an epic is chosen.
  if ('fsel' in ds) {
    // Links, menus and text you are selecting keep their own behavior.
    if (t !== b && t.closest('a, details, input, label, select, textarea')) return;
    if (String(getSelection())) return;
    X.sel = X.sel === ds.fsel ? '' : ds.fsel;
    render();
    $(`#focus-view [data-fsel="${CSS.escape(ds.fsel)}"]`)?.focus();
    return;
  }
  if ('ffold' in ds) { toggleEpicsFold(); $('#focus-view [data-ffold]')?.focus(); return; }
  if ('fnav' in ds) { X.nav = !X.nav; render(); $('#focus-view [data-fnav]')?.focus(); return; }
  if ('epic' in ds) { X.epic = ds.epic; X.filter = ''; X.nav = false; render(); ($$(`#focus-view [data-epic="${CSS.escape(ds.epic)}"]`).find((x) => x.offsetParent) || $('#focus-view .fx-scope [data-epic]'))?.focus(); return; }
  if ('ffilter' in ds) { X.filter = X.filter === ds.ffilter ? '' : ds.ffilter; render(); $(`#focus-view .fx-filters [data-ffilter="${ds.ffilter}"]`)?.focus(); return; }
  if (ds.fitem) { C.openItem(ds.fitem); return; }
  if (ds.fsess) { C.openSession(ds.fsess); return; }
  if ('fsync' in ds) { b.disabled = true; b.textContent = 'Refreshing…'; C.syncNow(); return; }
  if (ds.map) { C.showView('const', { id: ds.map }); return; }
  if (ds.fdone || ds.fskip) {
    const key = ds.fdone || ds.fskip, name = ds.fdone ? 'focus.done' : 'focus.skip';
    const m = store(name, {});
    m[key] = Date.now();
    localStorage.setItem(name, JSON.stringify(m));
    if (localStorage.getItem('focus.now') === key) localStorage.removeItem('focus.now');
    render();
    $('#focus-view [data-fact]')?.focus();
    C.toast(ds.fdone ? 'Marked done. It comes back if anything changes.' : 'Moved to the end');
    return;
  }
  if (ds.fhide) {
    const name = ds.fhide === 'none' ? 'Stories with no epic' : epicName(ds.fhide);
    try {
      await C.api('/api/focus/suspend', { ids: [ds.fhide], for: 'hold' });
      if (X.epic === ds.fhide) X.epic = '';
      C.toast(`${name} hidden. Show it again from Hidden in the epics list.`);
      await refreshFocus();
      $('#focus-view [data-fact]')?.focus();
    } catch (er) { C.toast(er.message, true); }
    return;
  }
  if (ds.fsuspend || ds.fresume) {
    const st = ds.fsuspend && step(ds.key);
    // Stories are suspended one by one (so the step's work leaves WIP);
    // a step with none is suspended by its key.
    const ids = ds.fresume ? JSON.parse(ds.fresume) : (st?.items?.length ? st.items.map((r) => r.id) : [ds.key]);
    try {
      const res = await C.api('/api/focus/suspend', { ids, for: ds.fsuspend || 'none' });
      if (st && ds.fsuspend !== 'hold') {
        const labels = store('focus.suspLabels', {}), now = Date.now() / 1000;
        for (const k of Object.keys(labels)) if (+k < now) delete labels[k];
        labels[suspKey(res.until)] = st.title;
        localStorage.setItem('focus.suspLabels', JSON.stringify(labels));
      }
      C.toast(ds.fresume ? 'Back in your focus' : ds.fsuspend === 'hold' ? 'On hold until you resume it; it no longer counts toward work in progress' : `Suspended for ${SUSPEND.find((x) => x[0] === ds.fsuspend)[1]}`);
      if (ds.fsuspend && localStorage.getItem('focus.now') === ds.key) localStorage.removeItem('focus.now');
      await refreshFocus();
      $('#focus-view [data-fact]')?.focus();
    } catch (er) { C.toast(er.message, true); }
    return;
  }
  if (ds.ffocus) {
    // Make this step "now": it moves to the top; every other step stays, in order.
    const skip = store('focus.skip', {});
    delete skip[ds.ffocus];
    localStorage.setItem('focus.skip', JSON.stringify(skip));
    localStorage.setItem('focus.now', ds.ffocus);
    render();
    $('#focus-view [data-fact]')?.focus();
    return;
  }
  if (ds.fact) { runStep(step(ds.fact)); return; }
  if (ds.move) { moveEpic(ds.id, ds.move); return; }
  if (ds.limit) {
    const limit = Math.max(1, X.data.summary.limit + Number(ds.limit));
    try { await C.api('/api/focus/limits', { wip: limit }); } catch (er) { C.toast(er.message, true); return; }
    X.data.summary.limit = limit;
    render();
    $(`#focus-view [data-limit="${ds.limit}"]`)?.focus();
  }
}

function runStep(st) {
  if (!st) return;
  const [, kind] = ACT[st.code] || ['', 'url'];
  if (kind === 'session' && st.session_id) { C.openSession(st.session_id); return; }
  if (kind === 'cleanup') { C.openCleanup(); return; }
  if (kind === 'agent') {
    if (st.agents?.length && !confirm(`${st.agents.length === 1 ? 'An agent is' : st.agents.length + ' agents are'} already working on part of this. Start another one anyway?`)) { C.openSession(st.agents[0].session_id); return; }
    C.openNewSession({ prompt: st.prompt || st.title, link: st.link || '' });
    return;
  }
  if (kind === 'item' && st.items[0]) { C.openItem(st.items[0].id); return; }
  if (C.safeURL(st.url)) window.open(st.url, '_blank', 'noopener');
  else if (st.items[0]) C.openItem(st.items[0].id);
}

async function saveOrder(ids) {
  // Optimistic: reorder locally, then save and reload.
  const by = Object.fromEntries(X.data.epics.map((e) => [e.id, e]));
  X.data.epics = ids.map((id) => by[id]).filter(Boolean);
  render();
  try {
    await C.api('/api/focus/priority', { ids });
    await refreshFocus();
  } catch (er) { C.toast(er.message, true); await refreshFocus(); }
}

function moveEpic(id, dir) {
  const ids = X.data.epics.map((e) => e.id), i = ids.indexOf(id);
  if (i < 0) return;
  ids.splice(i, 1);
  const to = dir === 'top' ? 0 : dir === 'up' ? Math.max(0, i - 1) : Math.min(ids.length, i + 1);
  ids.splice(to, 0, id);
  saveOrder(ids).then(() => {
    const sel = dir === 'top' ? `[data-epic="${CSS.escape(id)}"]` : `[data-move="${dir}"][data-id="${CSS.escape(id)}"]`;
    ($(`#focus-view ${sel}:not([disabled])`) || $(`#focus-view [data-epic="${CSS.escape(id)}"]`))?.focus();
  });
}

function onDragStart(e) {
  const row = e.target.closest?.('[data-epic-row]');
  if (!row) return;
  X.drag = row.dataset.epicRow;
  row.classList.add('dragging');
  e.dataTransfer.effectAllowed = 'move';
  e.dataTransfer.setData('text/plain', X.drag);
}

function onDragOver(e) {
  const row = e.target.closest?.('[data-epic-row]');
  if (!row || !X.drag) return;
  e.preventDefault();
  $$('#focus-view .fx-epic.drop').forEach((r) => r !== row && r.classList.remove('drop'));
  if (row.dataset.epicRow !== X.drag) row.classList.add('drop');
}

function onDrop(e) {
  const row = e.target.closest?.('[data-epic-row]');
  if (!row || !X.drag) return;
  e.preventDefault();
  const target = row.dataset.epicRow, drag = X.drag;
  X.drag = '';
  if (target === drag) return;
  const orig = X.data.epics.map((x) => x.id);
  const down = orig.indexOf(drag) < orig.indexOf(target);
  const ids = orig.filter((x) => x !== drag);
  ids.splice(ids.indexOf(target) + (down ? 1 : 0), 0, drag);
  saveOrder(ids);
}
