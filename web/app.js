'use strict';
// replaymap client: frames come from /api/history (past) and /api/stream (live).
// Every frame gets a full state snapshot up front, so scrubbing just shows another snapshot.

const $ = s => document.querySelector(s);
const SVGNS = 'http://www.w3.org/2000/svg';
const params = new URLSearchParams(location.search);
if (params.get('theme')) document.documentElement.dataset.theme = params.get('theme');
if (params.get('embed')) document.body.classList.add('embed');

const LIVE_CAP = 1800;          // live frames kept in memory for quick scrubbing
const NW = 160;                 // node width
let NH = 44;                    // node height; shrinks when a column holds many nodes
let cfg, byId = {}, pos = {}, nodeEl = {}, edgeEl = {}, declared = new Set(), groupIdx = {};
const live = { frames: [], snaps: [], step: 1000 };
let view = live, idx = -1, mode = 'follow', timer = null, speed = 1, pending = [], connected = false;
let sel = null;                 // Set of selected node ids (plus .edge / .group / .tag), or null

function el(tag, attrs, parent) {
  const e = document.createElementNS(SVGNS, tag);
  for (const k in attrs) e.setAttribute(k, attrs[k]);
  if (parent) parent.appendChild(e);
  return e;
}
function h(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

/* ---------- layout: columns by tier, ordered by the barycentre of neighbours ---------- */
function layout() {
  const tiers = [...new Set(cfg.nodes.map(n => n.tier))].sort((a, b) => a - b);
  const cols = tiers.map(t => cfg.nodes.filter(n => n.tier === t));
  const nb = {};
  cfg.nodes.forEach(n => { nb[n.id] = new Set(); });
  const link = (a, b) => { if (nb[a] && nb[b]) { nb[a].add(b); nb[b].add(a); } };
  cfg.nodes.forEach(n => { (n.needs || []).forEach(d => link(n.id, d)); if (n.relay) link(n.id, n.relay); });
  const rank = {};
  const setRanks = col => col.forEach((n, i) => { rank[n.id] = (i + 0.5) / col.length; });
  cols.forEach(setRanks);
  const sweep = (col, other) => {
    const ids = new Set(other.map(n => n.id));
    const keyed = col.map(n => {
      const xs = [...nb[n.id]].filter(x => ids.has(x)).map(x => rank[x]);
      return [xs.length ? xs.reduce((a, b) => a + b, 0) / xs.length : rank[n.id], n];
    });
    keyed.sort((a, b) => a[0] - b[0]);
    col.splice(0, col.length, ...keyed.map(k => k[1]));
    setRanks(col);
  };
  for (let it = 0; it < 3; it++) {
    for (let i = 1; i < cols.length; i++) sweep(cols[i], cols[i - 1]);
    for (let i = cols.length - 2; i >= 0; i--) sweep(cols[i], cols[i + 1]);
  }
  const tallest = Math.max(1, ...cols.map(c => c.length));   // no nodes yet: discovery has not seen a call
  const compact = tallest > 9;
  NH = compact ? 30 : 44;
  const rowH = NH + (compact ? 10 : 24), colGap = 250, padX = 46, padY = 22;
  cols.forEach((col, ci) => col.forEach((n, j) => {
    pos[n.id] = { x: padX + NW / 2 + ci * colGap, y: padY + NH / 2 + (tallest - col.length) * rowH / 2 + j * rowH, compact };
  }));
  return { w: padX * 2 + NW + (cols.length - 1) * colGap, h: padY * 2 + tallest * rowH - (rowH - NH) };
}

function buildGraph() {
  const svg = $('#map');
  const { w, h: hh } = layout();
  svg.setAttribute('viewBox', `0 0 ${w} ${hh}`);
  svg.style.width = '100%';
  svg.style.minWidth = Math.round(w * 0.8) + 'px';
  svg.style.maxWidth = Math.round(w * 1.4) + 'px';
  svg.style.margin = '0 auto';
  const gE = el('g', { id: 'edges' }, svg), gN = el('g', {}, svg);
  svg.addEventListener('click', ev => { if (!ev.target.closest('.node, .edge')) select(null); });

  const groups = [...new Set(cfg.nodes.map(n => n.group).filter(Boolean))];
  groups.forEach((g, i) => { groupIdx[g] = i % 8; });
  if (groups.length > 1) {
    const box = $('#groups');
    box.hidden = false;
    groups.forEach(g => {
      const b = h('button');
      b.dataset.group = g;
      b.appendChild(h('i', 'gc' + groupIdx[g]));
      b.appendChild(document.createTextNode(g));
      b.addEventListener('click', () => {
        const ids = cfg.nodes.filter(n => n.group === g).map(n => n.id);
        select(sel && sel.group === g ? null : Object.assign(new Set(ids), { group: g }));
      });
      box.appendChild(b);
    });
  }

  // One button per tag: a click focuses the map on it, a second click clears it.
  const tags = [...new Set(cfg.nodes.flatMap(n => n.tags || []))];
  if (tags.length) {
    const box = $('#tags');
    box.hidden = false;
    tags.forEach(tag => {
      const ids = cfg.nodes.filter(n => (n.tags || []).includes(tag)).map(n => n.id);
      const b = h('button');
      b.dataset.tag = tag;
      b.appendChild(document.createTextNode('#' + tag));
      b.appendChild(h('span', 'cnt', ids.length));
      b.addEventListener('click', () => select(sel && sel.tag === tag ? null : Object.assign(new Set(ids), { tag })));
      box.appendChild(b);
    });
  }

  cfg.nodes.forEach(n => {
    const p = pos[n.id];
    const g = el('g', { class: 'node unknown', transform: `translate(${p.x} ${p.y})`, tabindex: 0, role: 'button' }, gN);
    el('title', {}, g).textContent = `${n.title}${n.title !== n.id ? ' (' + n.id + ')' : ''}${n.group ? ' · ' + n.group : ''}${(n.tags || []).map(x => ' #' + x).join('')}`;
    const x = -NW / 2, y = -NH / 2;
    if (n.kind === 'worker') {
      const c = 9; // a worker has cut corners
      el('path', { class: 'shape', d: `M${x + c} ${y}H${-x - c}L${-x} ${y + c}V${-y - c}L${-x - c} ${-y}H${x + c}L${x} ${-y - c}V${y + c}Z` }, g);
    } else {
      el('rect', { class: 'shape', x, y, width: NW, height: NH, rx: n.kind === 'store' ? NH / 2 : 5 }, g);
    }
    if (n.group) el('rect', { class: 'gc' + groupIdx[n.group], x: x + 16, y: NH / 2 - 5, width: NW - 32, height: 2.5, rx: 1.2 }, g);
    el('circle', { class: 'dot', cx: x + 16, cy: 0, r: 4.5 }, g);
    // A role is shown in place of the note; in a compact column it follows the name.
    const twoLine = (n.note || n.has_role) && !p.compact;
    const name = el('text', { class: 'name', x: x + 28, y: twoLine ? -3 : 4.5 }, g);
    el('tspan', {}, name).textContent = n.title.length > 15 ? n.title.slice(0, 14) + '…' : n.title;
    const sub = twoLine ? el('text', { class: 'sub', x: x + 28, y: 11 }, g) : null;
    if (sub) sub.textContent = n.note || '';
    const roleInline = n.has_role && !twoLine ? el('tspan', { class: 'role', dx: 6 }, name) : null;
    // a node with a gauge shows it under the replica count
    const twoRight = n.gauge && !p.compact;
    const rep = el('text', { class: 'rep', x: NW / 2 - 12, y: twoRight ? -3 : 4.5 }, g);
    const gv = twoRight ? el('text', { class: 'sub gv', x: NW / 2 - 12, y: 11 }, g) : null;
    const pick = () => select(sel && sel.size === 1 && sel.has(n.id) ? null : new Set([n.id]));
    g.addEventListener('click', pick);
    g.addEventListener('keydown', ev => { if (ev.key === 'Enter') pick(); });
    nodeEl[n.id] = { g, rep, gv, sub, roleInline };
    (n.needs || []).forEach(d => declared.add(n.id + '>' + d));
    if (n.relay) declared.add(n.id + '>' + n.relay);
  });
  window.gE = gE;
}

function ensureEdge(key) {
  if (key in edgeEl) return edgeEl[key];
  const [from, to] = key.split('>');
  const a = pos[from], b = pos[to];
  if (!a || !b) return (edgeEl[key] = null); // an edge to a node that is not in the topology
  const tip = 7;
  let d, arrow, lx, ly;
  if (b.x > a.x) {
    const x1 = a.x + NW / 2, x2 = b.x - NW / 2 - tip, c = (x2 - x1) / 2;
    d = `M${x1} ${a.y}C${x1 + c} ${a.y} ${x2 - c} ${b.y} ${x2} ${b.y}`;
    arrow = `${x2},${b.y - 4.5} ${x2},${b.y + 4.5} ${x2 + tip},${b.y}`;
    lx = (x1 + x2) / 2; ly = (a.y + b.y) / 2 + 3;
  } else if (b.x < a.x) {
    const x1 = a.x - NW / 2, x2 = b.x + NW / 2 + tip, c = (x1 - x2) / 2;
    d = `M${x1} ${a.y}C${x1 - c} ${a.y} ${x2 + c} ${b.y} ${x2} ${b.y}`;
    arrow = `${x2},${b.y - 4.5} ${x2},${b.y + 4.5} ${x2 - tip},${b.y}`;
    lx = (x1 + x2) / 2; ly = (a.y + b.y) / 2 + 3;
  } else { // same column: an arc on the right
    const x1 = a.x + NW / 2, x2 = b.x + NW / 2 + tip, bulge = 30 + Math.min(50, Math.abs(b.y - a.y) * 0.15);
    d = `M${x1} ${a.y}C${x1 + bulge} ${a.y} ${x2 + bulge} ${b.y} ${x2} ${b.y}`;
    arrow = `${x2},${b.y - 4.5} ${x2},${b.y + 4.5} ${x2 - tip},${b.y}`;
    lx = x1 + bulge * 0.75 + 4; ly = (a.y + b.y) / 2 + 3;
  }
  const g = el('g', { class: 'edge', tabindex: 0, role: 'button' }, window.gE);
  el('title', {}, g).textContent = `${byId[from].title} → ${byId[to].title}`;
  // A wide invisible stroke along the line takes the clicks.
  el('path', { class: 'hit', d }, g);
  // The first click focuses the edge, the second clears it.
  const pick = ev => { ev.stopPropagation(); select(sel && sel.edge === key ? null : Object.assign(new Set([from, to]), { edge: key })); };
  g.addEventListener('click', pick);
  g.addEventListener('keydown', ev => { if (ev.key === 'Enter') pick(ev); });
  const base = el('g', { class: 'base' }, g);
  el('path', { d }, base); el('polygon', { points: arrow }, base);
  const hot = el('g', { class: 'hot' }, g);
  const hp = el('path', { d, pathLength: 100 }, hot); el('polygon', { points: arrow }, hot);
  const label = el('text', { x: lx, y: ly }, g);
  const main = el('tspan', {}, label), bad = el('tspan', { class: 'bad' }, label);
  return (edgeEl[key] = { g, hot, hp, main, bad, from, to, kind: byId[to].kind === 'store' ? 'store' : 'ok' });
}

/* ---------- frames → snapshots ---------- */
// A hole in the history: replaymap was not running (or could not write) for longer than a couple of frames.
const gapBefore = (prev, f, step) => prev && f.t - prev.t > Math.max(step * 2.5, 3000) ? f.t - prev.t : 0;
function nextSnap(prev, f, step) {
  let nodes, edges;
  if (f.k || !prev) {
    nodes = {}; edges = {};
    (f.s || []).forEach(s => { edges[s[0] + '>' + s[1]] = { t: s[2], ok: s[3], fail: s[4], us: s[5] || 0 }; });
  } else {
    nodes = Object.assign({}, prev.nodes); edges = Object.assign({}, prev.edges);
  }
  Object.assign(nodes, f.n || {});
  let ok = 0, fail = 0, down = 0;
  (f.e || []).forEach(e => { edges[e[0] + '>' + e[1]] = { t: f.t, ok: e[2], fail: e[3], us: e[4] || 0 }; ok += e[2]; fail += e[3]; });
  for (const id in nodes) if (!nodes[id].x && nodes[id].u === 0 && byId[id]) down++;
  return { t: f.t, nodes, edges, ok, fail, down, gap: gapBefore(prev, f, step) };
}
function makeBuf(frames, step) {
  const snaps = [];
  frames.forEach((f, i) => snaps.push(nextSnap(snaps[i - 1], f, step)));
  return { frames, snaps, step };
}
function appendLive(f) {
  const n = live.frames.length;
  if (n && f.t <= live.frames[n - 1].t) return;
  live.frames.push(f);
  live.snaps.push(nextSnap(live.snaps[n - 1], f, live.step));
  let trimmed = false;
  if (live.frames.length > LIVE_CAP) { live.frames.shift(); live.snaps.shift(); trimmed = true; }
  if (view !== live) return;
  if (mode === 'follow') { idx = live.snaps.length - 1; render(true); }
  else { if (trimmed) idx = Math.max(0, idx - 1); updateTransport(); drawStrip(); }
}

/* ---------- rendering ---------- */
function nodeCls(n, S) {
  // An external node has a state only when it has reachability checks.
  if (n.kind === 'external' && !n.probed) return 'ext';
  const s = S.nodes[n.id];
  return !s || s.x ? 'unknown' : s.u === 0 ? 'down' : s.u < s.w || gaugeHot(n, s) ? 'degraded' : 'up';
}
// A gauge is "hot" once it reaches the warn threshold.
const gaugeHot = (n, s) => !!(n.gauge && n.gauge.warn && s && s.h && (s.v || 0) >= n.gauge.warn);
function fmtGaugeVal(n, s) {
  const v = s.v || 0, g = n.gauge;
  if (g.unit !== 's') return v + (g.unit ? ' ' + g.unit : '');
  return v === 0 ? '0' + t('uS') : v < 90 ? fmtUS(Math.round(v * 1e6)) : fmtSpan(v * 1000);
}
const fmtGauge = (n, s) => n.gauge.name + ' ' + fmtGaugeVal(n, s);
const pad = n => String(n).padStart(2, '0');
function fmtT(ms) {
  const d = new Date(ms), now = new Date();
  const time = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  return d.toDateString() === now.toDateString() ? time : `${pad(d.getDate())}.${pad(d.getMonth() + 1)} ${time}`;
}
function fmtSpan(ms) {
  const s = Math.round(ms / 1000);
  return s < 90 ? s + t('uS') : s < 5400 ? Math.round(s / 60) + t('uMin') : s < 129600 ? Math.round(s / 3600) + t('uH') : Math.round(s / 86400) + t('uD');
}
// Latency arrives in microseconds.
function fmtUS(us) {
  if (us < 1000) return us + ' µs';
  const ms = us / 1000;
  return ms < 10 ? ms.toFixed(1) + ' ms' : ms < 1000 ? Math.round(ms) + ' ms' : (ms / 1000).toFixed(ms < 10000 ? 2 : 1) + ' s';
}
const targetDown = (to, S) => !!byId[to] && nodeCls(byId[to], S) === 'down';
const isSlow = (e, to) => !!(e.us && byId[to] && byId[to].slow_us && e.us >= byId[to].slow_us);

function select(set) {
  sel = set;
  syncURL();
  document.querySelectorAll('#groups button').forEach(b => b.classList.toggle('on', !!(sel && sel.group === b.dataset.group)));
  document.querySelectorAll('#tags button').forEach(b => b.classList.toggle('on', !!(sel && sel.tag === b.dataset.tag)));
  render(false);
}

function render(fire) {
  const S = view.snaps[idx];
  updateTransport();
  drawStrip();
  if (!S) return;
  const keys = new Set(declared);
  for (const k in S.edges) keys.add(k);
  const near = new Set(sel || []);
  // With an edge in focus only its two ends stay; with nodes selected their neighbours stay as well.
  if (sel && !sel.edge) keys.forEach(k => { const [a, b] = k.split('>'); if (sel.has(a) || sel.has(b)) { near.add(a); near.add(b); } });
  const edgeDim = (k, E) => !sel ? false : sel.edge ? k !== sel.edge : !(sel.has(E.from) || sel.has(E.to));

  let up = 0, down = 0, unk = 0;
  const rows = [];
  cfg.nodes.forEach((n, order) => {
    const cls = nodeCls(n, S), s = S.nodes[n.id], N = nodeEl[n.id];
    if (cls === 'down') down++; else if (cls === 'unknown') unk++; else if (cls !== 'ext') up++;
    N.g.setAttribute('class', `node ${cls}${n.kind === 'external' ? ' outer' : ''}${sel && sel.has(n.id) ? ' sel' : ''}${sel && !near.has(n.id) ? ' dim' : ''}`);
    N.rep.textContent = cls === 'ext' || cls === 'unknown' ? '' : `${s.u}/${s.w}`;
    const role = n.has_role && s && !s.x ? s.r || '' : '';
    if (n.has_role && N.sub) N.sub.textContent = role || n.note || '';
    // a compact node has one line: with a role shown, the gauge value appears only when over the threshold
    const hot = gaugeHot(n, s);
    if (N.roleInline) N.roleInline.textContent = hot ? '' : role;
    if (!N.gv && n.gauge && s && s.h && cls !== 'unknown' && (hot || !(N.roleInline && role))) N.rep.textContent = `${fmtGaugeVal(n, s)} · ${s.u}/${s.w}`;
    if (N.gv) {
      N.gv.textContent = s && s.h && cls !== 'unknown' ? fmtGauge(n, s) : '';
      N.gv.setAttribute('class', 'sub gv' + (gaugeHot(n, s) ? ' hot' : ''));
    }
    rows.push({ n, cls, s, order, sev: { down: 0, degraded: 1, up: 2, unknown: 3, ext: 4 }[cls] });
  });

  let active = 0;
  keys.forEach(k => { const e = S.edges[k]; if (e && e.t === S.t) active++; });
  for (const k in edgeEl) if (edgeEl[k] && !keys.has(k)) edgeEl[k].g.setAttribute('class', 'edge hide');
  keys.forEach(k => {
    const E = ensureEdge(k);
    if (!E) return;
    const e = S.edges[k], dim = (edgeDim(k, E) ? ' dim' : '') + (sel && sel.edge === k ? ' sel' : '');
    if (!e) {
      E.g.setAttribute('class', 'edge declared' + dim);
      E.hot.style.opacity = 0; E.main.textContent = ''; E.bad.textContent = '';
      return;
    }
    const age = Math.round((S.t - e.t) / view.step), now = age <= 0, stuck = e.fail > 0 && e.ok === 0, total = e.ok + e.fail;
    const slow = isSlow(e, E.to);
    // Nothing is measured on an edge into a node that is down when only that node counts its calls:
    // such an edge would quietly turn grey. It is drawn as cut off instead.
    const cut = !now && !stuck && targetDown(E.to, S);
    E.g.setAttribute('class', `edge ${stuck ? 'fail stuck' : cut ? 'cut' : slow ? 'slow' : E.kind}${dim}`);
    E.hp.setAttribute('stroke-width', (2 + Math.min(4, Math.log2(total || 1) * 0.7)).toFixed(2));
    E.hot.setAttribute('class', 'hot' + (now ? ' now' : ''));
    if (now && fire) { void E.hp.getBoundingClientRect(); E.hot.setAttribute('class', 'hot now fire'); }
    E.hot.style.opacity = Math.max(0, 1 - age / cfg.fade);
    const shown = sel && !edgeDim(k, E);
    const labelled = now && (total > 1 || e.fail) && (active <= 30 || shown);
    // Latency is shown when over the threshold or when the edge belongs to the selected node.
    const lat = now && e.us && (slow || shown) ? fmtUS(e.us) : '';
    E.main.textContent = stuck ? '' : [labelled ? total : '', lat].filter(Boolean).join(' · ');
    E.bad.textContent = labelled && e.fail ? (stuck ? '' : ' ') + e.fail + '✕' : '';
  });

  // node list: what is down comes first
  rows.sort((a, b) => a.sev - b.sev || a.order - b.order);
  const roster = $('#roster');
  roster.textContent = '';
  rows.forEach(r => {
    const li = h('li', r.cls);
    li.appendChild(h('span', 'pip'));
    const twin = cfg.nodes.some(o => o !== r.n && o.title === r.n.title); // postgres primary / postgres standby
    const tag = (r.s && !r.s.x && r.s.r) || (twin && r.n.note) || '';
    li.appendChild(h('span', 'n', r.n.title + (tag ? ' · ' + tag : '')));
    li.appendChild(h('span', 'r', r.cls === 'ext' ? t('external') : r.cls === 'unknown' ? '—' : `${r.s.u}/${r.s.w}` + (r.cls === 'down' ? ' ' + t('offline') : '')));
    li.addEventListener('click', () => select(new Set([r.n.id])));
    roster.appendChild(li);
  });
  const tally = $('#tally');
  tally.textContent = '';
  [['u', t('online') + ' ' + up], ['d', t('offline') + ' ' + down], ['q', unk ? t('noData') + ' ' + unk : '']].forEach(t => { if (t[1]) tally.appendChild(h('span', t[0], t[1])); });

  renderLog();
  renderDetail(S);
}

function renderLog() {
  const out = [], F = view.frames, SN = view.snaps;
  for (let i = idx; i >= 0 && i > idx - 900 && out.length < 12; i--) {
    const f = F[i], prev = SN[i - 1];
    if (!prev) break;
    if (SN[i].gap) out.push([f.t, 'c-warn', t('gap', fmtSpan(SN[i].gap))]);
    (f.e || []).forEach(e => {
      const key = e[0] + '>' + e[1];
      if (e[3] > 0) out.push([f.t, 'c-fail', `${e[0]} → ${e[1]} · ` + (e[2] ? t('failuresOf', e[3], e[2] + e[3]) : t('failures', e[3]))]);
      else if (!prev.edges[key]) out.push([f.t, byId[e[1]] && byId[e[1]].kind === 'store' ? 'c-store' : 'c-ok', `${e[0]} → ${e[1]} · ${t('firstCall')}`]);
    });
    for (const id in (f.n || {})) {
      const a = prev.nodes[id], b = f.n[id];
      if (byId[id] && gaugeHot(byId[id], b) !== gaugeHot(byId[id], a)) out.push([f.t, gaugeHot(byId[id], b) ? 'c-warn' : 'c-ok', `${id} · ${fmtGauge(byId[id], b)}`]);
      if (byId[id] && b.r && a && a.r && a.r !== b.r) out.push([f.t, 'c-warn', `${id} · ${a.r} → ${b.r}`]);
      if (b.x || (a && a.u === b.u && !a.x)) continue;
      if (b.u === 0) out.push([f.t, 'c-fail', `${id} ${t('offline')} · 0/${b.w}`]);
      else out.push([f.t, b.u < b.w ? 'c-muted' : 'c-ok', `${id} ${b.u < b.w ? t('partial') : t('online')} · ${b.u}/${b.w}`]);
    }
  }
  const log = $('#log');
  log.textContent = '';
  out.slice(0, 12).forEach(r => {
    const li = h('li');
    li.appendChild(h('span', 'f', fmtT(r[0]).slice(-8)));
    li.appendChild(h('span', r[1], r[2]));
    log.appendChild(li);
  });
  if (!out.length) log.appendChild(h('li', 'empty', t('noEvents')));
}

function renderDetail(S) {
  const box = $('#detail');
  if (!sel || (sel.size !== 1 && !sel.edge)) { box.hidden = true; return; }
  box.hidden = false;
  const body = $('#detailBody');
  body.textContent = '';
  if (sel.edge) { // an edge in focus: its last calls
    const [a, b] = sel.edge.split('>'), e = S.edges[sel.edge];
    body.appendChild(h('p', '', `${byId[a].title} → ${byId[b].title}`));
    if (!e) body.appendChild(h('p', 'c-muted', t('notSeen')));
    else {
      const slow = isSlow(e, b);
      body.appendChild(h('p', e.fail && !e.ok ? 'c-fail' : slow ? 'c-warn' : 'c-muted',
        `${t('ago', fmtSpan(S.t - e.t))} · ${e.ok + e.fail}` + (e.fail ? ` (${e.fail}✕)` : '') + (e.us ? ` · p95 ${fmtUS(e.us)}` : '')));
      if (e.t !== S.t && targetDown(b, S)) body.appendChild(h('p', 'c-fail', t('cutNote', byId[b].title)));
    }
    return;
  }
  const id = [...sel][0], n = byId[id], cls = nodeCls(n, S), s = S.nodes[id];
  const state = t({ ext: 'stExt', unknown: 'stUnknown', down: 'stDown', degraded: 'stDegraded', up: 'stUp' }[cls]);
  const count = !s || s.x ? '' : n.kind === 'external' ? t('endpoints', s.u, s.w) : t('replicas', s.u, s.w);
  body.appendChild(h('p', '', `${n.title}${n.title !== id ? ' (' + id + ')' : ''} — ${state}` + count));
  if (s && !s.x && s.r) body.appendChild(h('p', '', t('role', s.r)));
  if ((n.tags || []).length) body.appendChild(h('p', 'c-muted', n.tags.map(x => '#' + x).join(' ')));
  if (n.gauge && s && s.h) body.appendChild(h('p', gaugeHot(n, s) ? 'c-warn' : '', fmtGauge(n, s)));
  const ul = h('ul');
  const line = (k, arrow, other) => {
    const e = S.edges[k], li = h('li');
    li.appendChild(h('span', '', `${arrow} ${other}`));
    if (!e) li.appendChild(h('span', 'c-muted', t('notSeen')));
    else li.appendChild(h('span', e.fail && !e.ok || (e.t !== S.t && targetDown(k.split('>')[1], S)) ? 'c-fail' : isSlow(e, k.split('>')[1]) ? 'c-warn' : 'c-muted', `${t('ago', fmtSpan(S.t - e.t))} · ${e.ok + e.fail}` + (e.fail ? ` (${e.fail}✕)` : '') + (e.us ? ` · p95 ${fmtUS(e.us)}` : '')));
    ul.appendChild(li);
  };
  const keys = new Set(declared);
  for (const k in S.edges) keys.add(k);
  [...keys].sort().forEach(k => { const [a, b] = k.split('>'); if (a === id && byId[b]) line(k, '→', b); });
  [...keys].sort().forEach(k => { const [a, b] = k.split('>'); if (b === id && byId[a]) line(k, '←', a); });
  body.appendChild(ul);
}

function drawStrip() {
  const c = $('#strip'), w = c.clientWidth, hh = 34, dpr = window.devicePixelRatio || 1;
  if (!w) return;
  if (c.width !== Math.round(w * dpr)) { c.width = Math.round(w * dpr); c.height = hh * dpr; }
  const ctx = c.getContext('2d'), css = getComputedStyle(document.documentElement);
  const col = name => css.getPropertyValue(name).trim();
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, w, hh);
  const SN = view.snaps, n = SN.length;
  if (!n) return;
  let peak = 1;
  SN.forEach(s => { peak = Math.max(peak, s.ok + s.fail); });
  const bw = w / n, bar = Math.max(1, bw - (bw > 3 ? 1 : 0));
  SN.forEach((s, i) => {
    const total = s.ok + s.fail, x = i * bw;
    if (total) {
      const full = 3 + (hh - 9) * Math.log1p(total) / Math.log1p(peak);
      ctx.fillStyle = col('--idle');
      ctx.fillRect(x, hh - 5 - full, bar, full);
      if (s.fail) { ctx.fillStyle = col('--fail'); ctx.fillRect(x, hh - 5 - full, bar, Math.max(2, full * s.fail / total)); }
    }
    if (s.down) { ctx.fillStyle = col('--fail'); ctx.fillRect(x, hh - 3, Math.max(1, bw), 3); }
  });
  // A hole in the history: a dashed line between the two frames around it.
  ctx.strokeStyle = col('--warn');
  ctx.lineWidth = 1.5;
  ctx.setLineDash([3, 3]);
  SN.forEach((s, i) => {
    if (!s.gap) return;
    ctx.beginPath(); ctx.moveTo(i * bw, 0); ctx.lineTo(i * bw, hh); ctx.stroke();
  });
  ctx.setLineDash([]);
  ctx.fillStyle = col('--fg');
  ctx.fillRect(Math.round((idx + 0.5) * bw), 0, 1.5, hh);
}

/* ---------- the address of the page follows what is shown: a paused moment can be sent as a link ---------- */
let urlTimer = null;
function syncURL() {
  clearTimeout(urlTimer);
  urlTimer = setTimeout(() => {
    const p = new URLSearchParams(location.search);
    ['at', 'win', 'to', 'sel'].forEach(k => p.delete(k));
    const S = view.snaps[idx];
    // Following live or playing back, the moment keeps moving: there is nothing to pin.
    if (S && mode === 'paused') {
      p.set('at', S.t);
      if (view.win) { p.set('win', view.win); p.set('to', view.to); }
    }
    if (sel && sel.edge) p.set('sel', sel.edge);
    else if (sel && sel.size === 1 && !sel.group && !sel.tag) p.set('sel', [...sel][0]);
    const q = p.toString(), next = location.pathname + (q ? '?' + q : '');
    if (next !== location.pathname + location.search) history.replaceState(null, '', next);
  }, 250);
}
// Opens what a link points at: ?at=<ms> alone is ±5 minutes around the moment; with win and to, that window.
async function openLink() {
  const at = +params.get('at'), win = params.get('win'), to = +params.get('to');
  if (at > 0) {
    if (to > 0 && [...$('#win').options].some(o => o.value === win && win !== '0')) {
      $('#win').value = win;
      const d = new Date(to - new Date(to).getTimezoneOffset() * 60000);
      $('#until').value = d.toISOString().slice(0, 16);
      await loadWindow(undefined, { to, at });
    } else await loadWindow(at);
  }
  const s = params.get('sel');
  if (s && s.includes('>') && s.split('>').every(id => byId[id])) select(Object.assign(new Set(s.split('>')), { edge: s }));
  else if (s && byId[s]) select(new Set([s]));
}

function updateTransport() {
  syncURL();
  const n = view.snaps.length, S = view.snaps[idx], m = $('#mode');
  $('#scrub').max = Math.max(0, n - 1);
  $('#scrub').value = Math.max(0, idx);
  $('#count').textContent = S ? `${fmtT(S.t)} · ${t('frameOf', idx + 1, n)}` + (S.gap ? ' · ' + t('gap', fmtSpan(S.gap)) : '') : t('noFrames');
  $('#play').textContent = mode === 'paused' ? t('play') : t('pause');
  $('#golive').hidden = view === live && mode === 'follow';
  $('#zoom').hidden = !(S && view.step > cfg.tick_ms);
  const stepNote = view.step > cfg.tick_ms ? ' · ' + t('frameIs', fmtSpan(view.step)) : '';
  if (view === live && mode === 'follow') {
    m.textContent = connected ? t('liveMode') + (cfg.demo ? ' · ' + t('demo') : '') : t('lost');
    m.className = 'mode ' + (connected ? 'live' : 'lost');
  } else {
    m.textContent = (view === live ? t('paused') : t('history')) + (S ? ' · ' + fmtT(S.t) : '') + stepNote;
    m.className = 'mode';
  }
}

/* ---------- transport ---------- */
function setMode(next) {
  mode = next;
  clearInterval(timer);
  timer = next === 'playing' ? setInterval(() => {
    if (idx < view.snaps.length - 1) { idx++; render(true); }
    else setMode(view === live ? 'follow' : 'paused');
  }, Math.max(40, 1000 / speed)) : null;
  updateTransport();
}
function go(i, fire) {
  if (!view.snaps.length) return;
  if (mode !== 'paused') setMode('paused');
  idx = Math.max(0, Math.min(view.snaps.length - 1, i));
  render(fire);
}
function goLive() {
  view = live;
  $('#win').value = '0';
  $('#until').disabled = true;
  idx = live.snaps.length - 1;
  setMode('follow');
  render(false);
}
async function fetchHistory(from, to, step) {
  const r = await fetch(`api/history?from=${Math.round(from)}&to=${Math.round(to)}&step=${step}`);
  if (!r.ok) throw new Error('history: ' + r.status);
  return r.json();
}
async function loadWindow(center, link) {
  const win = +$('#win').value;
  if (!win && center === undefined) return goLive();
  $('#until').disabled = false;
  // A link carries the exact end of its window; the field keeps minutes only.
  const until = link ? link.to : $('#until').value ? new Date($('#until').value).getTime() : Date.now();
  // The step keeps a window within ~700 frames; "Detail" loads 10 minutes without merging.
  const from = center !== undefined ? center - 300000 : until - win * 1000;
  const to = center !== undefined ? center + 300000 : until;
  const step = center !== undefined ? 0 : ({ 900: 0, 3600: 5000, 21600: 30000, 86400: 120000, 604800: 900000 }[win] || 0);
  setMode('paused');
  $('#mode').textContent = t('loading');
  try {
    const res = await fetchHistory(from, to, step);
    view = makeBuf(res.frames, res.step_ms);
    if (center === undefined) { view.win = win; view.to = Math.round(to); }
    idx = view.snaps.length - 1;
    const at = center !== undefined ? center : link ? link.at : undefined;
    if (at !== undefined) view.snaps.forEach((s, i) => { if (s.t <= at) idx = i; });
    render(false);
  } catch (err) {
    $('#mode').textContent = t('historyFailed');
    $('#mode').className = 'mode lost';
  }
}

async function start() {
  cfg = await (await fetch('api/config')).json();
  setLang(params.get('lang') || cfg.lang || 'en');
  const title = (cfg.title ? cfg.title + ' · ' : 'replaymap · ') + t('callmap');
  document.title = title;
  $('#title').textContent = title;
  cfg.nodes.forEach(n => { byId[n.id] = n; });
  // Versions in the corner: replaymap itself and, when installed with the Helm chart, the chart.
  const ver = v => (/^\d/.test(v) ? 'v' : '') + v;
  $('#ver').textContent = [cfg.app ? ver(cfg.app) : '', cfg.chart ? t('chart') + ' ' + cfg.chart : ''].filter(Boolean).join(' · ');
  $('#ver').title = 'replaymap ' + (cfg.app || '');
  if (cfg.grafana_url) { $('#grafana').href = cfg.grafana_url; $('#grafana').hidden = false; }
  buildGraph();

  // Open the stream first and queue its frames, then load history: no gap between the two.
  const es = new EventSource('api/stream');
  es.onopen = () => { connected = true; updateTransport(); };
  es.onerror = () => { connected = false; updateTransport(); };
  // A page built from another config version reloads itself.
  es.addEventListener('config', ev => { if (cfg.version && ev.data !== cfg.version) location.reload(); });
  es.onmessage = ev => { const f = JSON.parse(ev.data); if (pending) pending.push(f); else appendLive(f); };
  try {
    const res = await fetchHistory(Date.now() - 600000, Date.now() + 5000, 0);
    const buf = makeBuf(res.frames, cfg.tick_ms);
    live.frames = buf.frames; live.snaps = buf.snaps;
  } catch (err) { /* works without history too: frames will come from the stream */ }
  live.step = cfg.tick_ms;
  idx = live.snaps.length - 1;
  const queued = pending;
  pending = null;
  queued.forEach(appendLive);
  render(false);

  $('#play').addEventListener('click', () => {
    if (mode !== 'paused') return setMode('paused');
    const last = view.snaps.length - 1;
    if (view === live && idx >= last) return setMode('follow');
    if (idx >= last) idx = 0;
    setMode('playing');
  });
  $('#back').addEventListener('click', () => go(idx - 1, false));
  $('#fwd').addEventListener('click', () => go(idx + 1, true));
  $('#scrub').addEventListener('input', ev => go(+ev.target.value, false));
  $('#strip').addEventListener('click', ev => {
    const r = ev.target.getBoundingClientRect();
    go(Math.floor((ev.clientX - r.left) / r.width * view.snaps.length), false);
  });
  $('#speed').addEventListener('change', ev => { speed = +ev.target.value; if (mode === 'playing') setMode('playing'); });
  $('#golive').addEventListener('click', goLive);
  $('#win').addEventListener('change', () => loadWindow());
  $('#until').addEventListener('change', () => loadWindow());
  $('#zoom').addEventListener('click', () => loadWindow(view.snaps[idx].t));
  $('#unsel').addEventListener('click', () => select(null));
  // ?tag=core opens the map focused on a tag.
  const startTag = params.get('tag');
  if (startTag) document.querySelectorAll('#tags button').forEach(b => { if (b.dataset.tag === startTag) b.click(); });
  await openLink();
  window.addEventListener('resize', drawStrip);
  document.addEventListener('keydown', ev => {
    if (/^(INPUT|SELECT|BUTTON)$/.test(ev.target.tagName)) return;
    if (ev.key === ' ') { ev.preventDefault(); $('#play').click(); }
    if (ev.key === 'ArrowRight') go(idx + 1, true);
    if (ev.key === 'ArrowLeft') go(idx - 1, false);
    if (ev.key === 'Escape') select(null);
  });
}
start().catch(err => { $('#mode').textContent = t('error', err.message); $('#mode').className = 'mode lost'; });
