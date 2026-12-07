// The assistant panel: a Claude session that reads and drives this
// dashboard through the agent-workstream MCP server. It docks to the left,
// right or bottom edge; the choice and size are kept in this browser.
let C; // helpers from app.js
const A = { id: '', controllable: false, fresh: false, after: 0, busy: false, sending: false, poll: null, seq: 0 };
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const DOCKS = ['left', 'bottom', 'right'];
const EXAMPLES = ['What needs me right now?', 'Which agents are waiting for me?', 'Open the ticket I should work on next', 'Start an agent on this ticket'];

export function initAssistant(ctx) {
  C = ctx;
  const el = document.createElement('aside');
  el.id = 'assistant';
  el.className = 'assistant';
  el.hidden = true;
  el.setAttribute('aria-label', 'Claude assistant');
  el.innerHTML = `
    <div class="as-resize" title="Drag to resize" aria-hidden="true"></div>
    <div class="as-head">
      <h2>Claude</h2><span class="as-state faint" id="as-state"></span>
      <div class="as-dock" role="group" aria-label="Dock the panel">
        <button class="icon small" data-dock="left" title="Dock left" aria-label="Dock left">◧</button>
        <button class="icon small" data-dock="bottom" title="Dock bottom" aria-label="Dock bottom">⬓</button>
        <button class="icon small" data-dock="right" title="Dock right" aria-label="Dock right">◨</button>
      </div>
      <button class="small" id="as-new" title="Start a new conversation">New chat</button>
      <button class="icon" id="as-close" aria-label="Close Claude panel (c)" title="Close (c)">✕</button>
    </div>
    <div class="console as-console" id="as-console" aria-live="polite"><div id="as-transcript"></div><div id="as-live"></div></div>
    <div id="as-pending" class="as-pending"></div>
    <div class="con-input as-input"><span class="con-ps" aria-hidden="true">›</span><label class="sr" for="as-text">Ask Claude</label>
      <textarea id="as-text" rows="1" spellcheck="false" placeholder="Ask Claude about your work, or tell it what to open…"></textarea>
      <button class="btn primary small" id="as-send">Send</button><button class="small" id="as-stop" hidden>Stop</button></div>`;
  document.body.appendChild(el);
  setDock(localStorage.getItem('assistantDock') || 'right', false);
  const size = JSON.parse(localStorage.getItem('assistantSize') || '{}');
  if (size.w) document.documentElement.style.setProperty('--as-w', size.w + 'px');
  if (size.h) document.documentElement.style.setProperty('--as-h', size.h + 'px');

  $('#as-close').onclick = () => toggleAssistant(false);
  $('#as-new').onclick = newChat;
  $('#as-send').onclick = send;
  $('#as-stop').onclick = () => A.id && C.api('/api/sessions/interrupt', { id: A.id }).catch((e) => C.toast(e.message, true));
  $$('[data-dock]', el).forEach((b) => { b.onclick = () => setDock(b.dataset.dock); });
  const ta = $('#as-text');
  ta.addEventListener('input', () => C.growInput(ta));
  ta.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); send(); }
    else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); toggleAssistant(false); }
  });
  el.addEventListener('click', (e) => {
    const ex = e.target.closest('[data-example]');
    if (ex) { ta.value = ex.dataset.example; C.growInput(ta); ta.focus(); }
  });
  wireResize(el);
  // Reopened on load: focus the input unless the page put focus somewhere (a dialog).
  if (localStorage.getItem('assistantOpen') === '1') toggleAssistant(true, document.activeElement === document.body);
}

export function assistantOpen() { return !$('#assistant')?.hidden; }

export function toggleAssistant(open = !assistantOpen(), focus = true) {
  const el = $('#assistant');
  el.hidden = !open;
  document.body.classList.toggle('assistant-open', open);
  localStorage.setItem('assistantOpen', open ? '1' : '0');
  $('#btn-assistant')?.setAttribute('aria-expanded', String(open));
  if (open) {
    load();
    if (focus) focusInput();
  } else {
    clearInterval(A.poll); A.poll = null;
  }
}

// focusInput puts the caret at the end of the message box once the panel is laid out.
export function focusInput() {
  requestAnimationFrame(() => {
    const ta = $('#as-text');
    if (!ta || $('#assistant').hidden) return;
    ta.focus();
    ta.setSelectionRange(ta.value.length, ta.value.length);
  });
}

function setDock(d, save = true) {
  if (!DOCKS.includes(d)) d = 'right';
  document.body.classList.remove(...DOCKS.map((x) => 'as-dock-' + x));
  document.body.classList.add('as-dock-' + d);
  $$('#assistant [data-dock]').forEach((b) => b.setAttribute('aria-pressed', String(b.dataset.dock === d)));
  if (save) localStorage.setItem('assistantDock', d);
}

// Drag the inner edge to resize: width when docked at a side, height at the bottom.
function wireResize(el) {
  const h = $('.as-resize', el);
  h.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    h.setPointerCapture(e.pointerId);
    const dock = DOCKS.find((d) => document.body.classList.contains('as-dock-' + d));
    const root = document.documentElement.style;
    const move = (ev) => {
      if (dock === 'bottom') root.setProperty('--as-h', Math.max(160, Math.min(window.innerHeight - 120, window.innerHeight - ev.clientY)) + 'px');
      else root.setProperty('--as-w', Math.max(280, Math.min(window.innerWidth - 300, dock === 'left' ? ev.clientX : window.innerWidth - ev.clientX)) + 'px');
    };
    const up = () => {
      h.removeEventListener('pointermove', move);
      h.removeEventListener('pointerup', up);
      localStorage.setItem('assistantSize', JSON.stringify({ w: el.offsetWidth, h: el.offsetHeight }));
    };
    h.addEventListener('pointermove', move);
    h.addEventListener('pointerup', up);
  });
}

async function load() {
  if (!A.fresh) {
    try {
      const a = await C.api('/api/assistant');
      if (a.id !== A.id) { A.id = a.id; A.after = 0; $('#as-transcript').innerHTML = ''; }
      A.controllable = a.controllable;
    } catch { /* shown on send */ }
  }
  await refreshAssistant(true);
}

function emptyState() {
  return `<div class="as-empty"><p>Ask about your tickets, PRs and agents, or have Claude open things here, start agents and answer their questions. Claude asks before it changes anything.</p>
    <div class="as-examples">${EXAMPLES.map((x) => `<button class="small" data-example="${C.esc(x)}">${C.esc(x)}</button>`).join('')}</div>
    <p class="faint">Use the same tools from Claude Code in a terminal: <span id="as-mcp"></span></p></div>`;
}

export async function refreshAssistant(full = false) {
  if (!assistantOpen()) return;
  const seq = ++A.seq;
  if (!A.id) {
    if ($('#as-transcript .as-empty')) return;
    $('#as-transcript').innerHTML = emptyState();
    $('#as-pending').innerHTML = ''; $('#as-live').innerHTML = ''; $('#as-state').textContent = '';
    setBusy(false);
    C.api('/api/mcp').then((m) => { const x = $('#as-mcp'); if (x) x.innerHTML = `<code>${C.esc(m.command)}</code> <button class="small" data-copy="${C.esc(m.command)}">copy</button>`; }).catch(() => {});
    return;
  }
  let d;
  try { d = await C.api(`/api/session?id=${encodeURIComponent(A.id)}&after=${full ? 0 : A.after}`); } catch (e) {
    if (seq === A.seq) $('#as-state').textContent = e.message;
    return;
  }
  if (seq !== A.seq) return;
  const s = d.row;
  if (s.id !== A.id) A.id = s.id;
  A.controllable = s.controllable;
  const con = $('#as-console');
  const atBottom = con.scrollTop + con.clientHeight >= con.scrollHeight - 20;
  const tr = $('#as-transcript');
  if (full || tr.querySelector('.as-empty')) tr.innerHTML = '';
  const shown = +(tr.querySelector('.t:last-child')?.dataset.seq || 0);
  tr.insertAdjacentHTML('beforeend', d.transcript.filter((t) => !t.seq || t.seq > shown).map(C.consoleLine).join(''));
  A.after = Math.max(A.after, shown, ...d.transcript.map((t) => t.seq || 0));
  const busy = s.live && s.status === 'running';
  $('#as-live').innerHTML = busy ? '<div class="con-live"><span class="con-cursor"></span> working…</div>' : '';
  $('#as-state').textContent = s.controllable ? (s.status === 'waiting_approval' ? 'needs you' : busy ? 'working' : 'ready') : 'paused · send to resume';
  const pending = d.requests.filter((r) => r.state === 'pending');
  const box = $('#as-pending');
  // Keep a half-answered card while its request is still pending.
  const ids = pending.map((r) => r.id).join(',');
  if (box.dataset.ids !== ids) { box.innerHTML = pending.map((r) => C.requestCard(r, s.controllable)).join(''); box.dataset.ids = ids; }
  if (atBottom || full) con.scrollTop = con.scrollHeight;
  setBusy(busy);
}

function setBusy(busy) {
  A.busy = busy;
  $('#as-stop').hidden = !busy;
  // The panel listens to live updates; poll too while Claude works, in case one is missed.
  if (busy && !A.poll) A.poll = setInterval(() => refreshAssistant(false), 2000);
  if (!busy && A.poll) { clearInterval(A.poll); A.poll = null; }
}

async function send() {
  const ta = $('#as-text');
  const text = ta.value.trim();
  if (!text || A.sending) return;
  A.sending = true;
  $('#as-send').disabled = true;
  try {
    const r = await C.api('/api/assistant/start', { prompt: text, fresh: A.fresh });
    ta.value = ''; C.growInput(ta);
    if (r.id !== A.id) { A.id = r.id; A.after = 0; }
    A.fresh = false;
    await refreshAssistant(true);
    setBusy(true);
  } catch (e) { C.toast(e.message, true); }
  A.sending = false;
  $('#as-send').disabled = false;
  ta.focus();
}

function newChat() {
  A.fresh = true; A.id = ''; A.after = 0;
  $('#as-pending').dataset.ids = '';
  refreshAssistant(true);
  $('#as-text').focus();
}
