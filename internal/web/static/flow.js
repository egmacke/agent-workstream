// Views: focus (the ordered work list, focus.js) and the
// constellation (one epic, its stories, their agents and pull requests;
// blocked stories hang off what blocks them).
// Everything is generated SVG; no inline styles or scripts (CSP), and
// animations stop under prefers-reduced-motion.

const ST_LABEL = { run: 'In progress', wait: 'Needs you', blocked: 'Blocked', idle: 'Not started', done: 'Done' };
const KIND_LABEL = { story: 'Story', epic: 'Epic', project: 'Project', pr: 'Pull request', session: 'Agent session' };

import { initFocus, refreshFocus } from './focus.js';

let C; // helpers from app.js
const F = { view: 'focus', cdata: null, cid: '', csel: '', blockers: false, layout: null };

export function initFlow(ctx) {
  C = ctx;
  F.view = 'focus';
  initFocus(ctx);
  $('#const-view').addEventListener('click', onConstClick);
}

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (v) => C.esc(v);
const n2 = (v) => Math.round(v * 10) / 10;

export function currentView() { return F.view; }

// showView switches between focus and constellation.
export async function showView(view, opts = {}) {
  if (view !== 'const') view = 'focus';
  F.view = view;
  $('#focus-view').hidden = view !== 'focus';
  $('#const-view').hidden = view !== 'const';
  if (view === 'focus') await refreshFocus();
  if (view === 'const') await openConstellation(opts.id || F.cid, opts.sel || '');
}

// refresh redraws the open view after a change, keeping keyboard focus on
// the same control when it still exists.
export async function refresh() {
  const a = document.activeElement, root = a?.closest?.('#focus-view, #const-view');
  const keep = root && ['data-cnode', 'data-epic', 'data-blockers', 'data-back', 'data-ffilter', 'data-move', 'data-id', 'data-limit', 'data-unassigned', 'data-fmore']
    .filter((k) => a.hasAttribute(k)).map((k) => `[${k}="${CSS.escape(a.getAttribute(k))}"]`).join('');
  const cls = root && a.classList[0] ? '.' + CSS.escape(a.classList[0]) : '';
  if (F.view === 'focus') await refreshFocus();
  else if (F.view === 'const' && F.cid) await loadConstellation(false);
  if (keep) $(`#${root.id} ${cls}${keep}`)?.focus();
}

function dot(status) {
  return `<svg width="12" height="12" aria-hidden="true"><circle cx="6" cy="6" r="4.5" class="dot ${esc(status)}"/></svg>`;
}


// ------------------------------------------------------------ constellation

export async function openConstellation(id, sel = '') {
  if (!id) return;
  if (id !== F.cid) { F.csel = ''; F.blockers = false; }
  F.cid = id;
  if (sel) F.csel = sel;
  if (F.view !== 'const') {
    F.view = 'const';
    $('#focus-view').hidden = true; $('#const-view').hidden = false;
  }
  history.replaceState(null, '', '#epic=' + encodeURIComponent(id));
  await loadConstellation(true);
}

async function loadConstellation(focus) {
  const id = F.cid, seq = (F.seq = (F.seq || 0) + 1);
  let d;
  try {
    d = await C.api('/api/constellation?id=' + encodeURIComponent(id));
  } catch (e) {
    if (seq !== F.seq) return;
    // A background refresh keeps the map on screen.
    if (!focus && F.cdata && F.cdataId === id) { C.toast('Could not refresh this epic: ' + e.message, true); return; }
    $('#const-view').innerHTML = `<p class="empty">Could not load this epic: ${esc(e.message)} <button type="button" class="small" data-back>Back to the overview</button></p>`;
    return;
  }
  if (seq !== F.seq) return; // a newer load is on its way
  F.cdata = d; F.cdataId = id;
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
  // Narrow screens draw the map wider than the panel and pan it sideways:
  // start centred on the root, then keep the position across re-renders.
  const was = $('.flow-main', el);
  const pan = was && was.dataset.root === root.id ? was.scrollLeft : null;
  el.innerHTML = `<div class="flow-wrap">
    <section class="flow-main" data-root="${esc(root.id)}" aria-label="${esc(root.title)} constellation">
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
  const fm = $('.flow-main', el);
  fm.scrollLeft = pan ?? (fm.scrollWidth - fm.clientWidth) / 2;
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
  if (t.closest('[data-back]')) { e.stopPropagation(); history.replaceState(null, '', location.pathname); showView('focus'); return; }
  if (t.closest('[data-blockers]')) { e.stopPropagation(); F.blockers = !F.blockers; renderConst(); $('#const-view [data-blockers]')?.focus(); return; }
  const nd = t.closest('[data-cnode]');
  if (nd) {
    e.stopPropagation();
    F.csel = nd.dataset.cnode;
    renderConst();
    $(`#const-view .chit[data-cnode="${CSS.escape(F.csel)}"]`)?.focus();
  }
}
