// Flow views: the stream overview (work by stage, one ribbon per
// workstream) and the constellation (one epic, its stories, their agents
// and pull requests; blocked stories hang off what blocks them).
// Everything is generated SVG; no inline styles or scripts (CSP), and
// animations stop under prefers-reduced-motion.

const STAGES = ['Plan', 'Track', 'Build', 'Review', 'Ship'];
const UNITS = ['projects', 'stories', 'sessions', 'PRs', 'shipped'];
const PALETTE = ['#38bdf8', '#a78bfa', '#2dd4bf', '#818cf8', '#a3e635', '#22d3ee', '#e879f9', '#94a3b8', '#60a5fa', '#c084fc', '#4ade80', '#cbd5e1'];
const ST_LABEL = { run: 'In progress', wait: 'Needs you', blocked: 'Blocked', idle: 'Not started', done: 'Done' };
const KIND_LABEL = { story: 'Story', epic: 'Epic', project: 'Project', pr: 'Pull request', session: 'Agent session' };
const VW = 1400, VH = 470, TOP = 56, BAND_H = 400, X = [40, 360, 680, 1000, 1348];

let C; // helpers from app.js
const F = { view: 'flow', data: null, sel: '', stage: -1, cdata: null, cid: '', csel: '', blockers: false, layout: null };

export function initFlow(ctx) {
  C = ctx;
  F.view = localStorage.getItem('view') || 'flow';
  $('#flow-view').addEventListener('click', onFlowClick);
  $('#const-view').addEventListener('click', onConstClick);
}

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (v) => C.esc(v);
const n2 = (v) => Math.round(v * 10) / 10;

export function currentView() { return F.view; }

// showView switches between flow, lists and constellation.
export async function showView(view, opts = {}) {
  F.view = view;
  if (view !== 'const') localStorage.setItem('view', view);
  $('#lists-view').hidden = view !== 'lists';
  $('#flow-view').hidden = view !== 'flow';
  $('#const-view').hidden = view !== 'const';
  $$('[data-view]').forEach((b) => b.setAttribute('aria-selected', String(b.dataset.view === (view === 'const' ? 'flow' : view))));
  if (view === 'flow') await refreshFlow();
  if (view === 'const') await openConstellation(opts.id || F.cid, opts.sel || '');
}

// refresh redraws the open view after a change, keeping keyboard focus on
// the same control when it still exists.
export async function refresh() {
  const a = document.activeElement, root = a?.closest?.('#flow-view, #const-view');
  const keep = root && ['data-fsel', 'data-fstage', 'data-cnode', 'data-epic', 'data-blockers', 'data-back']
    .filter((k) => a.hasAttribute(k)).map((k) => `[${k}="${CSS.escape(a.getAttribute(k))}"]`).join('');
  const cls = root && a.classList[0] ? '.' + CSS.escape(a.classList[0]) : '';
  if (F.view === 'flow') await refreshFlow();
  else if (F.view === 'const' && F.cid) await loadConstellation(false);
  if (keep) $(`#${root.id} ${cls}${keep}`)?.focus();
}

// ------------------------------------------------------------ stream overview

async function refreshFlow() {
  try {
    F.data = await C.api('/api/flow?ws=' + encodeURIComponent(C.ws()));
  } catch (e) {
    $('#flow-view').innerHTML = `<p class="empty">Could not load the flow: ${esc(e.message)}</p>`;
    return;
  }
  const groups = F.data.groups;
  if (!groups.some((g) => g.key === F.sel)) { F.sel = groups[0]?.key || ''; F.stage = -1; }
  renderFlow();
}

function renderFlow() {
  const groups = F.data.groups;
  const el = $('#flow-view');
  if (!groups.length) {
    el.innerHTML = `<div class="flow-empty"><h2>Nothing in flight</h2><p class="faint">No active stories, pull requests or agents in this workspace. Configure sources and workstreams in Settings.</p></div>`;
    return;
  }
  const selIdx = Math.max(0, groups.findIndex((g) => g.key === F.sel));
  const g = groups[selIdx];
  const color = (i) => PALETTE[i % PALETTE.length];
  // Geometry: one band per group at each stage, stacked; ribbons join a
  // group's bands at neighbouring stages.
  const gap = groups.length > 8 ? 6 : 12;
  const cols = STAGES.map((_, s) => groups.reduce((a, x) => a + x.stages[s].length, 0));
  const U = Math.min(14, (BAND_H - gap * (groups.length - 1)) / Math.max(1, ...cols));
  const pos = STAGES.map((_, s) => {
    const hs = groups.map((x) => { const n = x.stages[s].length; return n ? Math.max(n * U, 3) : 1.5; });
    let y = TOP + (BAND_H - hs.reduce((a, b) => a + b, 0) - gap * (groups.length - 1)) / 2;
    return hs.map((h) => { const p = { y0: y, y1: y + h }; y += h + gap; return p; });
  });
  let ribbons = '', bars = '', hits = [];
  groups.forEach((x, i) => {
    const on = i === selIdx;
    for (let s = 0; s < 4; s++) {
      const a = pos[s][i], b = pos[s + 1][i], x1 = X[s] + 12, x2 = X[s + 1], m = (x1 + x2) / 2;
      const d = `M${x1} ${n2(a.y0)} C ${m} ${n2(a.y0)}, ${m} ${n2(b.y0)}, ${x2} ${n2(b.y0)} L ${x2} ${n2(b.y1)} C ${m} ${n2(b.y1)}, ${m} ${n2(a.y1)}, ${x1} ${n2(a.y1)} Z`;
      ribbons += `<path d="${d}" fill="${color(i)}" class="rib${on ? ' on' : ''}"/>`;
      const live = on && x.stages[s + 1].some((it) => it.status === 'run' || it.status === 'wait');
      if (live) {
        const ya = n2((a.y0 + a.y1) / 2), yb = n2((b.y0 + b.y1) / 2);
        ribbons += `<path d="M${x1} ${ya} C ${m} ${ya}, ${m} ${yb}, ${x2} ${yb}" fill="none" stroke="${color(i)}" class="flowline"/>`;
      }
    }
    for (let s = 0; s < 5; s++) {
      const p = pos[s][i], items = x.stages[s];
      const cls = 'bar' + (on ? ' on' : '') + (on && s === F.stage ? ' picked' : '');
      bars += `<rect x="${X[s]}" y="${n2(p.y0)}" width="12" height="${n2(p.y1 - p.y0)}" rx="3" fill="${color(i)}" class="${cls}"/>`;
      const bl = items.filter((it) => it.status === 'blocked').length, wt = items.filter((it) => it.status === 'wait').length;
      if (bl) bars += `<rect x="${X[s]}" y="${n2(p.y1 - bl * U)}" width="12" height="${n2(bl * U)}" rx="3" class="notch blocked${on ? '' : ' dim'}"/>`;
      if (wt) bars += `<rect x="${X[s]}" y="${n2(p.y1 - (bl + wt) * U)}" width="12" height="${n2(wt * U)}" rx="3" class="notch wait${on ? '' : ' dim'}"/>`;
      if (items.length) hits.push({ g: x.key, s, y: p.y0, h: p.y1 - p.y0, label: `${x.name}, ${STAGES[s].toLowerCase()}: ${items.length}` });
    }
  });
  let heads = '';
  STAGES.forEach((name, s) => {
    const anchor = s === 0 ? 'start' : s === 4 ? 'end' : 'middle', tx = s === 0 ? X[s] : s === 4 ? X[s] + 12 : X[s] + 6;
    heads += `<text x="${tx}" y="22" text-anchor="${anchor}" class="stage-h">${name.toUpperCase()}</text><text x="${tx}" y="40" text-anchor="${anchor}" class="stage-n">${cols[s]} ${UNITS[s]}</text>`;
  });
  let pile = '';
  if (g.pile) {
    const p = pos[g.pile.stage][selIdx], w = g.pile.text.length * 7 + 28, y = n2((p.y0 + p.y1) / 2);
    const x0 = g.pile.stage === 4 ? X[4] - w - 14 : X[g.pile.stage] + 24;
    pile = `<g transform="translate(${x0} ${y})"><rect x="0" y="-15" width="${w}" height="30" rx="15" class="pile${/blocked/.test(g.pile.text) ? '' : ' wait'}"/><text x="14" y="5" class="pile-t${/blocked/.test(g.pile.text) ? '' : ' wait'}">${esc(g.pile.text)}</text></g>`;
  }
  const dup = (x) => groups.filter((y) => y.name === x.name).length > 1;
  const label = (x) => x.name + (dup(x) && x.workspace ? ' · ' + C.wsName(x.workspace) : '');
  const chips = groups.map((x, i) => `<button type="button" class="fchip" data-fsel="${esc(x.key)}" aria-pressed="${i === selIdx}">
      <svg width="16" height="8" aria-hidden="true"><rect width="16" height="8" rx="4" fill="${color(i)}"/></svg>${esc(label(x))}
      <span class="faint">${x.total}</span>${x.waiting ? `<span class="fbadge wait">${x.waiting}</span>` : ''}${x.blocked ? `<span class="fbadge blocked">${x.blocked}</span>` : ''}</button>`).join('');
  el.innerHTML = `<div class="flow-wrap">
    <section class="flow-main" aria-label="Work by stage">
      <div class="flow-head"><h2>Where the work is</h2>
        <p class="faint">Ribbon width is how much sits at each stage. Amber needs you; rose is blocked. Select a workstream or one of its stages.</p></div>
      <div class="fchips" role="group" aria-label="Workstreams">${chips}</div>
      <div class="flow-canvas">
        <svg viewBox="0 0 ${VW} ${VH}" class="flow-svg" aria-hidden="true">${ribbons}${bars}${heads}${pile}</svg>
        ${hits.map((h, i) => `<button type="button" class="fhit" data-fsel="${esc(h.g)}" data-fstage="${h.s}" data-hit="${i}" aria-label="${esc(h.label)}"></button>`).join('')}
      </div>
      <div class="flow-legend" aria-hidden="true"><span><i class="lg wait"></i>Needs you</span><span><i class="lg blocked"></i>Blocked</span><span><i class="lg run"></i>Moving</span></div>
      ${F.data.merged ? `<p class="faint">${F.data.merged} smaller groups are folded into Other.</p>` : ''}
    </section>
    <aside class="flow-side" aria-label="Selected workstream">${flowSide(g, color(selIdx))}</aside></div>`;
  // Hit targets over the bars (positions via CSSOM: CSP forbids inline styles).
  $$('.fhit', el).forEach((b) => {
    const h = hits[+b.dataset.hit];
    b.style.left = ((X[h.s] - 14) / VW * 100) + '%';
    b.style.width = (40 / VW * 100) + '%';
    b.style.top = ((h.y - 3) / VH * 100) + '%';
    b.style.height = (Math.max(h.h + 6, 14) / VH * 100) + '%';
  });
}

function flowSide(g, color) {
  const max = Math.max(1, ...g.stages.map((s) => s.length));
  const byStage = g.stages.map((items, s) => `<li><span class="mono ${s === F.stage ? '' : 'faint'}">${STAGES[s]}</span>
      <svg viewBox="0 0 100 8" preserveAspectRatio="none" class="minibar" aria-hidden="true"><rect width="100" height="8" rx="4" class="track"/><rect width="${n2(items.length / max * 100)}" height="8" rx="4" fill="${color}"/></svg>
      <span>${items.length}</span></li>`).join('');
  const all = g.stages.flat();
  const list = F.stage >= 0 ? g.stages[F.stage] : all.filter((x) => x.status === 'wait' || x.status === 'blocked');
  const title = F.stage >= 0 ? `${STAGES[F.stage]} · ${list.length}` : `Needs you or blocked · ${list.length}`;
  const epics = (g.epics || []).slice(0, 6).map((e) => `<button type="button" class="const-open" data-epic="${esc(e.id)}">
      <svg width="30" height="20" viewBox="0 0 34 20" aria-hidden="true"><circle cx="17" cy="10" r="3" class="c-core"/><circle cx="17" cy="10" r="8" class="c-orbit"/><circle cx="25" cy="5" r="2" class="c-sat"/><circle cx="7" cy="14" r="2" class="c-sat"/></svg>
      <span>${esc(e.title)}</span></button>`).join('');
  return `<div><div class="eyebrow">${esc(g.kind === 'workstream' ? 'Workstream' : g.kind === 'epic' ? 'Epic' : 'Unsorted')}${C.ws() === 'all' && g.workspace ? ' · ' + esc(C.wsName(g.workspace)) : ''}</div>
      <h2 class="side-title">${esc(g.name)}</h2>
      <div class="faint">${g.total} items · ${g.agents} ${g.agents === 1 ? 'agent' : 'agents'} · ${g.waiting} need you · ${g.blocked} blocked</div></div>
    ${epics ? `<div class="const-list"><h3>Open constellation</h3>${epics}</div>` : ''}
    <div><h3>By stage</h3><ul class="bystage">${byStage}</ul></div>
    <div><h3>${esc(title)}${F.stage >= 0 ? ' <button type="button" class="small" data-fstage-clear>show what needs you</button>' : ''}</h3>
      ${list.length ? `<ul class="flist">${list.slice(0, 60).map(flowItem).join('')}</ul>` : '<p class="faint">Nothing here.</p>'}</div>`;
}

function dot(status) {
  return `<svg width="12" height="12" aria-hidden="true"><circle cx="6" cy="6" r="4.5" class="dot ${esc(status)}"/></svg>`;
}

function flowItem(x) {
  const open = x.kind === 'session' ? `data-session="${esc(x.id)}"` : `data-item="${esc(x.id)}"`;
  return `<li><button type="button" class="fitem ${esc(x.status)}" ${open}>${dot(x.status)}
      <span><span class="mono faint">${esc(x.ref)}</span> ${esc(x.title)}${x.note ? `<span class="fnote">${esc(x.note)}</span>` : ''}</span></button></li>`;
}

function onFlowClick(e) {
  const t = e.target;
  const ep = t.closest('[data-epic]');
  if (ep) { e.stopPropagation(); showView('const', { id: ep.dataset.epic }); return; }
  if (t.closest('[data-fstage-clear]')) { e.stopPropagation(); F.stage = -1; renderFlow(); return; }
  const sel = t.closest('[data-fsel]');
  if (sel) {
    e.stopPropagation();
    const st = sel.dataset.fstage;
    F.stage = st === undefined ? -1 : +st;
    F.sel = sel.dataset.fsel;
    renderFlow();
    const again = $(`#flow-view [data-fsel="${CSS.escape(F.sel)}"]${st === undefined ? ':not([data-fstage])' : `[data-fstage="${st}"]`}`);
    if (again) again.focus();
  }
}

// ------------------------------------------------------------ constellation

export async function openConstellation(id, sel = '') {
  if (!id) return;
  if (id !== F.cid) { F.csel = ''; F.blockers = false; }
  F.cid = id;
  if (sel) F.csel = sel;
  if (F.view !== 'const') {
    F.view = 'const';
    $('#lists-view').hidden = true; $('#flow-view').hidden = true; $('#const-view').hidden = false;
  }
  history.replaceState(null, '', '#epic=' + encodeURIComponent(id));
  await loadConstellation(true);
}

async function loadConstellation(focus) {
  try {
    F.cdata = await C.api('/api/constellation?id=' + encodeURIComponent(F.cid));
  } catch (e) {
    $('#const-view').innerHTML = `<p class="empty">Could not load this epic: ${esc(e.message)} <button type="button" class="small" data-back>Back to the overview</button></p>`;
    return;
  }
  const ids = new Set([F.cdata.root.id, ...F.cdata.nodes.map((n) => n.id)]);
  if (!ids.has(F.csel)) F.csel = F.cdata.root.id;
  F.layout = layoutConst(F.cdata);
  renderConst();
  if (focus) $('#const-view h2')?.focus();
}

// layoutConst places the epic at the centre. Distance grows with how
// blocked a story is: unblocked stories and blockers on the inner ring, a
// story waiting on one a step further out. Pull requests and agents sit
// just outside their story; shipped stories on the outermost ring. Each
// branch gets an angular sector sized by how much hangs off it.
function layoutConst(c) {
  const kids = {};
  for (const n of c.nodes) (kids[n.parent] ||= []).push(n);
  // The inner ring grows with the number of stories on it, so labels fit.
  const inner = (kids[c.root.id] || []).filter((n) => n.ring === 'story').length;
  const R0 = Math.max(150, Math.round(inner * 92 / (2 * Math.PI))), STEP = 130, SAT = 92;
  const maxDepth = Math.max(0, ...c.nodes.filter((n) => n.ring === 'story').map((n) => n.depth));
  const shippedR = R0 + maxDepth * STEP + SAT + 70;
  const weight = {};
  const w = (n) => {
    if (weight[n.id] !== undefined) return weight[n.id];
    let v = n.ring === 'satellite' ? 0.7 : 1;
    for (const k of kids[n.id] || []) v += w(k);
    return (weight[n.id] = v);
  };
  const order = { blocked: 0, wait: 1, run: 2, idle: 3, done: 4 };
  const sortKids = (arr) => arr.slice().sort((a, b) => (a.ring === 'satellite') - (b.ring === 'satellite') || (order[a.status] ?? 5) - (order[b.status] ?? 5) || a.ref.localeCompare(b.ref));
  const pos = {};
  pos[c.root.id] = { x: 0, y: 0, r: 0, a: 0 };
  const place = (n, a0, a1, parentR) => {
    const a = (a0 + a1) / 2;
    let r;
    if (n.ring === 'shipped') r = shippedR;
    else if (n.ring === 'satellite') r = parentR + SAT;
    else r = R0 + n.depth * STEP;
    pos[n.id] = { x: r * Math.cos(a), y: r * Math.sin(a), r, a };
    const ks = sortKids(kids[n.id] || []);
    const total = ks.reduce((s, k) => s + w(k), 0) || 1;
    // Children share the parent's sector, but never wider than it needs.
    // A lone child of a node labelled to its side is nudged off the
    // radial line so it does not sit on the parent's label.
    const span = Math.min(a1 - a0, Math.max(0.35, ks.length * 0.28));
    const side = Math.abs(Math.cos(a)) > 0.3 && ks.length % 2 === 1;
    let cur = a - span / 2 + (side ? Math.min(0.24, (a1 - a0) / 2) / (ks.length === 1 ? 1 : 2) : 0);
    for (const k of ks) { const da = span * w(k) / total; place(k, cur, cur + da, r); cur += da; }
  };
  const top = sortKids(kids[c.root.id] || []);
  const total = top.reduce((s, k) => s + w(k), 0) || 1;
  let cur = -Math.PI / 2 - (Math.PI * 2 * w(top[0] || { id: '_' }) / total) / 2;
  for (const n of top) { const da = Math.PI * 2 * w(n) / total; place(n, cur, cur + da, 0); cur += da; }
  const far = Math.max(shippedR, ...Object.values(pos).map((p) => p.r)) + 130;
  return { pos, size: far * 2, half: far, kids, rings: { R0, STEP, maxDepth, shippedR } };
}

function lineage(c, sel) {
  const byId = Object.fromEntries(c.nodes.map((n) => [n.id, n]));
  const on = new Set([sel]);
  for (let p = byId[sel]?.parent; p; p = byId[p]?.parent) on.add(p);
  const down = (id) => (F.layout.kids[id] || []).forEach((k) => { on.add(k.id); down(k.id); });
  down(sel);
  for (const b of c.blocks) {
    if (!b.open) continue;
    if (b.dst === sel) on.add(b.src);
    if (b.src === sel) on.add(b.dst);
  }
  return on;
}

function renderConst() {
  const c = F.cdata, L = F.layout, h = L.half;
  const byId = Object.fromEntries(c.nodes.map((n) => [n.id, n]));
  byId[c.root.id] = c.root;
  const P = (id) => { const p = L.pos[id]; return p ? { x: n2(p.x + h), y: n2(p.y + h) } : null; };
  const on = F.blockers ? new Set(c.blocks.filter((b) => b.open).flatMap((b) => [b.src, b.dst])) : lineage(c, F.csel);
  const lit = (id) => on.has(id) || (!F.blockers && id === c.root.id);
  // Stars and rings: generated, deterministic.
  let seed = 7;
  const rnd = () => { seed = (seed * 16807) % 2147483647; return (seed - 1) / 2147483646; };
  let stars = '';
  for (let i = 0; i < Math.round(L.size * L.size / 9000); i++) stars += `<circle cx="${n2(rnd() * L.size)}" cy="${n2(rnd() * L.size)}" r="${rnd() < 0.85 ? 0.8 : 1.5}" class="star${rnd() < 0.25 ? ' tw' : ''}" opacity="${n2(0.15 + rnd() * 0.45)}"/>`;
  let rings = '';
  for (let d = 0; d <= L.rings.maxDepth; d++) rings += `<circle cx="${h}" cy="${h}" r="${L.rings.R0 + d * L.rings.STEP}" class="ring${d ? ' outer' : ''}"/>`;
  rings += `<circle cx="${h}" cy="${h}" r="${L.rings.shippedR}" class="ring shipped"/>`;
  // Edges: epic → story, story → PR/agent, outside blockers dashed, and
  // "blocks" tethers (also for extra blockers that are not the parent).
  const radius = (n) => (n.ring === 'satellite' ? 14 : n.ring === 'shipped' ? 12 : n.external ? 16 : 20);
  const trim = (a, ra, b, rb) => {
    const dx = b.x - a.x, dy = b.y - a.y, l = Math.hypot(dx, dy) || 1;
    return `M${n2(a.x + dx / l * ra)} ${n2(a.y + dy / l * ra)} L ${n2(b.x - dx / l * rb)} ${n2(b.y - dy / l * rb)}`;
  };
  let edges = '';
  for (const n of c.nodes) {
    if (n.via === 'blocks') continue; // drawn as a tether below
    const a = P(n.parent), b = P(n.id);
    if (!a || !b) continue;
    const ra = n.parent === c.root.id ? 40 : radius(byId[n.parent] || {}), live = (n.status === 'run' || n.status === 'wait') && lit(n.id) && lit(n.parent) && !F.blockers;
    const cls = n.via === 'outside' ? 'edge outside' : 'edge';
    edges += `<g class="fade${lit(n.id) && lit(n.parent) ? '' : ' dim'}"><path d="${trim(a, ra, b, radius(n) + 2)}" class="${cls}"/>${live ? `<path d="${trim(a, ra, b, radius(n) + 2)}" class="flowline ${n.status}"/>` : ''}</g>`;
  }
  for (const bk of c.blocks) {
    if (!bk.open || !byId[bk.src] || !byId[bk.dst]) continue;
    const a = P(bk.src), b = P(bk.dst);
    if (!a || !b) continue;
    // Bulge sideways (up, or left for a vertical tether): node labels
    // sit below or to the right of chain nodes, so the pill stays clear.
    const mx = (a.x + b.x) / 2, my = (a.y + b.y) / 2, sl = Math.hypot(b.x - a.x, b.y - a.y) || 1;
    let nx = -(b.y - a.y) / sl, ny = (b.x - a.x) / sl;
    if (Math.abs(ny) >= Math.abs(nx) ? ny > 0 : nx > 0) { nx = -nx; ny = -ny; }
    const qx = n2(mx + nx * 34), qy = n2(my + ny * 34);
    const ra = radius(byId[bk.src]) + 3, rb = radius(byId[bk.dst]) + 3;
    const l1 = Math.hypot(qx - a.x, qy - a.y) || 1, l2 = Math.hypot(b.x - qx, b.y - qy) || 1;
    const d = `M${n2(a.x + (qx - a.x) / l1 * ra)} ${n2(a.y + (qy - a.y) / l1 * ra)} Q ${qx} ${qy} ${n2(b.x - (b.x - qx) / l2 * rb)} ${n2(b.y - (b.y - qy) / l2 * rb)}`;
    const since = bk.since ? 'blocks · ' + C.ago(bk.since).replace(' ago', '') : 'blocks';
    const tx = n2((a.x + 2 * qx + b.x) / 4), ty = n2((a.y + 2 * qy + b.y) / 4), tw = since.length * 6.2 + 16;
    edges += `<g class="fade${lit(bk.src) && lit(bk.dst) ? '' : ' dim'}"><path d="${d}" class="tether"/>
      <g transform="translate(${tx} ${ty})"><rect x="${n2(-tw / 2)}" y="-10" width="${n2(tw)}" height="20" rx="10" class="tether-pill"/><text y="4" text-anchor="middle" class="tether-t">${esc(since)}</text></g></g>`;
  }
  // Bodies.
  const glyph = { story: 'S', pr: 'PR', session: 'A', epic: 'E', project: 'P' };
  let bodies = '';
  const hits = [];
  for (const n of c.nodes) {
    const p = P(n.id), r = radius(n), lp = L.pos[n.id], cos = Math.cos(lp.a);
    // Labels go outward for leaves. A node in the middle of a branch (it
    // has children, or hangs off a blocker) labels across the branch
    // instead, so the label does not sit on the line. Sibling satellites
    // label away from each other.
    let anchor = cos > 0.3 ? 'start' : cos < -0.3 ? 'end' : 'middle';
    let ly = anchor === 'middle' ? (Math.sin(lp.a) < 0 ? -r - 20 : r + 16) : -1;
    const pp = L.pos[n.parent];
    const chain = n.via === 'blocks' || (L.kids[n.id] || []).some((k) => k.ring !== 'satellite');
    if (chain) {
      if (Math.abs(cos) > 0.6) { anchor = 'middle'; ly = r + 16; } else { anchor = 'start'; ly = -1; }
    } else if (n.ring === 'satellite' && anchor === 'middle' && pp && (L.kids[n.parent] || []).filter((k) => k.ring === 'satellite').length > 1) {
      anchor = lp.x > pp.x ? 'start' : 'end'; ly = -1;
    }
    const lx = anchor === 'start' ? r + 8 : anchor === 'end' ? -r - 8 : 0;
    const selC = n.id === F.csel ? ' sel' : '';
    const live = n.kind === 'session' && n.status === 'run' && lit(n.id);
    const max = n.ring === 'satellite' ? 26 : chain && anchor === 'middle' ? 22 : 34;
    const title = n.title.length > max ? n.title.slice(0, max - 1) + '…' : n.title;
    const sub = n.kind === 'session' ? n.ref : n.ref + (n.status === 'blocked' ? ' · blocked' : '') + (n.external && n.epic ? ' · ' + n.epic : n.external ? ' · outside' : '');
    bodies += `<g transform="translate(${p.x} ${p.y})" class="fade body ${esc(n.status)}${lit(n.id) ? '' : ' dim'}${n.external ? ' ext' : ''}${selC}">
      ${live ? `<circle r="${r}" class="pulse"/>` : ''}<circle r="${r}" class="orb"/>
      <text y="4" text-anchor="middle" class="glyph">${glyph[n.kind] || '·'}</text>
      ${n.status === 'blocked' ? `<g transform="translate(${n2(r * 0.72)} ${n2(-r * 0.72)})" class="lock"><circle r="8"/><rect x="-3.5" y="-1" width="7" height="5.5" rx="1"/><path d="M-2.2 -1 V-2.8 a2.2 2.2 0 0 1 4.4 0 V-1"/></g>` : ''}
      <text x="${lx}" y="${ly}" text-anchor="${anchor}" class="nlabel">${esc(title)}</text>
      <text x="${lx}" y="${ly + 14}" text-anchor="${anchor}" class="nsub">${esc(sub)}</text></g>`;
    hits.push({ id: n.id, x: p.x, y: p.y, r, label: `${KIND_LABEL[n.kind] || n.kind} ${n.ref}: ${n.title}, ${ST_LABEL[n.status] || n.status}` });
  }
  const root = c.root;
  bodies += `<g transform="translate(${h} ${h})" class="body root${F.csel === root.id ? ' sel' : ''}"><circle r="70" class="glow"/><circle r="38" class="orb"/>
    <text y="-4" text-anchor="middle" class="glyph">${root.kind === 'project' ? 'PROJECT' : 'EPIC'}</text>
    <text y="12" text-anchor="middle" class="rlabel">${esc(root.title.length > 13 ? root.title.slice(0, 12) + '…' : root.title)}</text></g>`;
  hits.push({ id: root.id, x: h, y: h, r: 38, label: `${KIND_LABEL[root.kind]} ${root.ref}: ${root.title}` });
  const nBlocked = c.nodes.filter((n) => n.status === 'blocked').length;
  const el = $('#const-view');
  el.innerHTML = `<div class="flow-wrap">
    <section class="flow-main" aria-label="${esc(root.title)} constellation">
      <div class="const-head">
        <button type="button" class="small" data-back>← Overview</button>
        <h2 tabindex="-1">${esc(root.title)}</h2><span class="mono faint">${esc(root.ref)}</span>
        <span class="spacer"></span>
        <span class="faint">Inner ring: stories · further out: blocked behind another · outer: shipped</span>
        ${nBlocked ? `<button type="button" class="small blockers-btn" data-blockers aria-pressed="${F.blockers}">Blockers · ${nBlocked}</button>` : ''}
      </div>
      <div class="flow-canvas const-canvas">
        <svg viewBox="0 0 ${n2(L.size)} ${n2(L.size)}" class="const-svg" aria-hidden="true">${stars}${rings}${edges}${bodies}</svg>
        ${hits.map((x, i) => `<button type="button" class="chit" data-cnode="${esc(x.id)}" data-hit="${i}" aria-label="${esc(x.label)}" aria-pressed="${x.id === F.csel}"></button>`).join('')}
      </div>
      ${c.hidden ? `<p class="faint">${c.hidden} more items are not drawn.</p>` : ''}
    </section>
    <aside class="flow-side" aria-label="Selected">${constSide(c, byId)}</aside></div>`;
  $$('.chit', el).forEach((b) => {
    const x = hits[+b.dataset.hit], pad = x.r + 6;
    b.style.left = ((x.x - pad) / L.size * 100) + '%';
    b.style.top = ((x.y - pad) / L.size * 100) + '%';
    b.style.width = b.style.height = (pad * 2 / L.size * 100) + '%';
  });
}

function constSide(c, byId) {
  const n = byId[F.csel] || c.root;
  const blockedBy = c.blocks.filter((b) => b.open && b.dst === n.id);
  const holding = c.blocks.filter((b) => b.open && b.src === n.id && byId[b.dst]);
  const card = (b) => {
    const x = byId[b.src] || { ref: '', title: 'not visible to this dashboard' };
    return `<article class="blk">
      <div class="blk-top"><span class="mono">${esc(x.ref)}</span><span>${b.since ? 'blocking for ' + esc(C.ago(b.since).replace(' ago', '')) : ''}</span></div>
      <div class="blk-title">${esc(x.title)}</div>
      <dl class="kv">${x.state ? `<dt>State</dt><dd>${esc(x.state)}</dd>` : ''}${x.owners?.length ? `<dt>Owner</dt><dd>${esc(x.owners.join(', '))}</dd>` : ''}
        ${x.external ? `<dt>Where</dt><dd>${esc(x.epic || 'outside this epic')}</dd>` : ''}
        ${x.latest ? `<dt>Latest</dt><dd>${esc(x.latest)}${x.latest_by ? ` <span class="faint">— ${esc(x.latest_by)}, ${esc(C.ago(x.latest_at))}</span>` : ''}</dd>` : ''}</dl>
      <div class="line">${byId[b.src] ? `<button type="button" class="small" data-cnode="${esc(b.src)}">Show</button> <button type="button" class="small" data-item="${esc(b.src)}">Details and actions</button>` : ''}
        ${C.safeURL(x.url) ? `<a class="small" href="${esc(x.url)}" target="_blank" rel="noopener noreferrer">Open in Shortcut ↗</a>` : ''}</div></article>`;
  };
  const related = [];
  if (n.parent && byId[n.parent]) related.push(byId[n.parent]);
  if (n.id !== c.root.id && !n.parent) related.push(c.root);
  for (const k of F.layout.kids[n.id] || []) related.push(k);
  const open = n.kind === 'session' ? `data-session="${esc(n.id)}"` : `data-item="${esc(n.id)}"`;
  return `<div><div class="eyebrow">${esc(KIND_LABEL[n.kind] || n.kind)} · ${esc(n.ref)}</div>
      <h2 class="side-title">${esc(n.title)}</h2>
      <div class="line">${dot(n.status)} ${esc(ST_LABEL[n.status] || n.status)}${n.state ? ` <span class="faint">(${esc(n.state)})</span>` : ''}</div>
      ${n.note ? `<p class="faint">${esc(n.note)}</p>` : ''}</div>
    ${blockedBy.length ? `<section class="blk-sec"><h3 class="blk-h">Blocked by</h3>${blockedBy.map(card).join('')}</section>` : ''}
    ${holding.length ? `<section><h3 class="blk-h">Holding up</h3><ul class="flist">${holding.map((b) => `<li><button type="button" class="fitem blocked" data-cnode="${esc(b.dst)}">${dot('blocked')}<span><span class="mono faint">${esc(byId[b.dst].ref)}</span> ${esc(byId[b.dst].title)}${b.since ? `<span class="fnote">for ${esc(C.ago(b.since).replace(' ago', ''))}</span>` : ''}</span></button></li>`).join('')}</ul></section>` : ''}
    ${n.owners?.length ? `<dl class="kv"><dt>Owner</dt><dd>${esc(n.owners.join(', '))}</dd></dl>` : ''}
    ${!blockedBy.length && n.latest ? `<dl class="kv"><dt>Latest</dt><dd>${esc(n.latest)}</dd></dl>` : ''}
    <div class="line"><button type="button" class="btn primary" ${open}>${n.kind === 'session' ? 'Open session' : 'Details and actions'}</button>
      ${C.safeURL(n.url) ? `<a class="btn" href="${esc(n.url)}" target="_blank" rel="noopener noreferrer">Open ↗</a>` : ''}</div>
    ${related.length ? `<div><h3>In its orbit · ${related.length}</h3><ul class="flist">${related.map((r) => `<li><button type="button" class="fitem ${esc(r.status)}" data-cnode="${esc(r.id)}">${dot(r.status)}<span><span class="mono faint">${esc(r.ref)}</span> ${esc(r.title)}</span></button></li>`).join('')}</ul></div>` : ''}`;
}

function onConstClick(e) {
  const t = e.target;
  if (t.closest('[data-back]')) { e.stopPropagation(); history.replaceState(null, '', location.pathname); showView('flow'); return; }
  if (t.closest('[data-blockers]')) { e.stopPropagation(); F.blockers = !F.blockers; renderConst(); $('#const-view [data-blockers]')?.focus(); return; }
  const nd = t.closest('[data-cnode]');
  if (nd) {
    e.stopPropagation();
    F.csel = nd.dataset.cnode;
    renderConst();
    $(`#const-view .chit[data-cnode="${CSS.escape(F.csel)}"]`)?.focus();
  }
}
