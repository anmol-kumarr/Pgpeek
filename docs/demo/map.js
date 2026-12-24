'use strict';

// The schema map, for schemas with too many tables to draw at once. It shows
// groups of tables first, then one group, then one table and its neighbours.

// ---------- sorting tables into groups ----------

const words = (name) => name.replace(/([\p{Ll}\d])(\p{Lu})/gu, '$1_$2').split(/[^\p{L}\p{M}\d]+/u).filter(Boolean);
const singular = (w) => w.toLowerCase().replace(/ies$/, 'y').replace(/(x|ch|sh|ss)es$/, '$1').replace(/([^su])s$/, '$1');

// schemaMap prepares the answer of /api/diagram:
//   tables: name -> { name, columns, out: [{ to, column }], in: [{ from, column }], group }
//   groups: [{ name, tables, links: other group's name -> count }], largest first
//   shared: tables that so many others link to that drawing the links says nothing
function schemaMap(d) {
  const tables = new Map(d.tables.map((t) => [t.name, { ...t, out: [], in: [], group: null }]));
  for (const l of d.links) {
    if (l.from === l.to || !tables.has(l.from) || !tables.has(l.to)) continue;
    tables.get(l.from).out.push(l);
    tables.get(l.to).in.push(l);
  }
  const all = [...tables.values()];
  const users = (t) => new Set(t.in.map((l) => l.from)).size;
  const shared = new Set(all.filter((t) => users(t) >= Math.max(10, all.length / 4)).map((t) => t.name));

  // Group by the first word of the name, ignoring words that most tables start with.
  const split = new Map(all.map((t) => [t, words(t.name)]));
  const count = (list) => list.reduce((m, k) => m.set(k, (m.get(k) || 0) + 1), new Map());
  const top = (m) => [...m].sort((a, b) => b[1] - a[1] || String(a[0]).localeCompare(b[0]))[0];
  for (let pass = 0; pass < 2 && all.length > 10; pass++) {
    const [word, n] = top(count(all.map((t) => split.get(t)[0] || '')));
    if (n <= all.length / 2) break;
    for (const [t, w] of split) if (w[0] === word && w.length > 1) split.set(t, w.slice(1));
  }
  const key = new Map(all.map((t) => [t.name, singular(split.get(t)[0] || t.name)]));
  const sizes = count([...key.values()]);
  const label = new Map(all.map((t) => [t.name, sizes.get(key.get(t.name)) >= 3 ? 'w:' + key.get(t.name) : 't:' + t.name]));

  // The rest join the group they have most links with, or form groups of their own.
  const rest = all.filter((t) => label.get(t.name)[0] === 't');
  for (let pass = 0; pass < 8; pass++) {
    let moved = false;
    for (const t of rest) {
      const near = [...t.out.map((l) => l.to), ...t.in.map((l) => l.from)].filter((n) => !shared.has(n) && !shared.has(t.name));
      if (!near.length) continue;
      const votes = count(near.map((n) => label.get(n)));
      const [best, n] = top(votes);
      if (n > (votes.get(label.get(t.name)) || 0)) { label.set(t.name, best); moved = true; }
    }
    if (!moved) break;
  }

  const byLabel = new Map();
  for (const t of all) byLabel.set(label.get(t.name), [...(byLabel.get(label.get(t.name)) || []), t]);
  let groups = [], other = [];
  for (const [id, list] of [...byLabel].sort((a, b) => b[1].length - a[1].length)) {
    if (list.length < 3 || groups.length >= 32) { other.push(...list); continue; }
    const name = id[0] === 'w'
      ? top(count(list.filter((t) => 'w:' + key.get(t.name) === id).map((t) => split.get(t)[0])))[0]
      : [...list].sort((a, b) => b.in.length - a.in.length)[0].name;
    groups.push({ name, tables: list });
  }
  if (other.length) groups.push({ name: !groups.length ? 'all tables' : groups.some((g) => g.name === 'other') ? 'other tables' : 'other', tables: other });
  for (const g of groups) {
    g.links = new Map();
    for (const t of g.tables) t.group = g;
  }
  for (const t of all) {
    for (const l of t.out) {
      const a = t.group, b = tables.get(l.to).group;
      if (a === b || shared.has(l.to)) continue;
      a.links.set(b, (a.links.get(b) || 0) + 1);
      b.links.set(a, (b.links.get(a) || 0) + 1);
    }
  }
  return { tables, groups, shared, users, links: d.links.length };
}

// ---------- drawing helpers ----------

function s(tag, props, ...kids) {
  const el = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (k.startsWith('on')) el[k] = v;
    else if (v !== false && v != null) el.setAttribute(k, v);
  }
  el.append(...kids.flat(Infinity).filter((c) => c != null && c !== false));
  return el;
}

const plural = (n, word) => `${n.toLocaleString()} ${word}${n === 1 ? '' : 's'}`;
const curve = (x1, y1, x2, y2) => `M${x1},${y1} C${(x1 + x2) / 2},${y1} ${(x1 + x2) / 2},${y2} ${x2},${y2}`;

// spread moves positions apart until they are gap apart, staying within lo..hi if they fit.
function spread(wanted, gap, lo, hi) {
  const order = wanted.map((y, i) => [y, i]).sort((a, b) => a[0] - b[0]);
  const out = [];
  let last = lo - gap;
  for (const [y, i] of order) out[i] = last = Math.max(y, last + gap);
  let next = Math.max(hi, lo + gap * (wanted.length - 1)) + gap;
  for (const [, i] of order.reverse()) out[i] = next = Math.min(out[i], next - gap);
  return out;
}

// Highlights everything tagged with an item while the pointer or focus is on it.
function highlight(svg, items) {
  const set = (id) => {
    svg.classList.toggle('dim', id != null);
    for (const [el, ids] of items) el.classList.toggle('on', id != null && ids.includes(id));
  };
  return (id) => ({ onpointerenter: () => set(id), onpointerleave: () => set(null), onfocus: () => set(id), onblur: () => set(null) });
}

const press = (fn) => ({ tabindex: 0, role: 'button', onclick: fn, onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); fn(); } } });

// ---------- the three levels ----------

const openGroup = (g) => go({ at: 'g:' + g.name });
const openTable = (name) => go({ at: 't:' + name });

function drawGroups(box, m) {
  const W = Math.max(box.clientWidth, 640), H = Math.max(box.clientHeight, 520);
  const R = Math.min(H / 2 - 36, W / 2 - 190), base = R * 0.6, long = R * 0.34, ring = R * 0.42;
  const at = (r, a) => [r * Math.cos(a), r * Math.sin(a)];
  const svg = s('svg', { class: 'map', width: W, height: H, viewBox: `${-W / 2} ${-H / 2} ${W} ${H}` });
  const parts = [];
  const on = highlight(svg, parts);
  const tag = (el, ...ids) => { parts.push([el, ids]); return el; };

  const gap = Math.min(0.05, 2 / m.groups.length);
  const weight = (g) => Math.max(g.tables.length, m.tables.size / 90, 2);
  const step = (2 * Math.PI - gap * m.groups.length) / m.groups.reduce((n, g) => n + weight(g), 0);
  const most = Math.max(...[...m.tables.values()].map((t) => t.columns.length), 1);
  let a = -Math.PI / 2;
  const spots = m.groups.map((g) => {
    const from = a, to = a + step * weight(g);
    a = to + gap;
    return { g, from, to, mid: (from + to) / 2 };
  });
  const spot = new Map(spots.map((p) => [p.g, p]));

  // Lines through the middle join groups.
  const pairs = [];
  for (const g of m.groups) for (const [o, n] of g.links) if (m.groups.indexOf(o) > m.groups.indexOf(g)) pairs.push([g, o, n]);
  pairs.sort((x, y) => y[2] - x[2]);
  for (const [g, o, n] of pairs.slice(0, 200)) {
    const [x1, y1] = at(ring, spot.get(g).mid), [x2, y2] = at(ring, spot.get(o).mid);
    svg.append(tag(s('path', { class: 'join', d: `M${x1},${y1} Q0,0 ${x2},${y2}`, 'stroke-width': Math.min(1 + Math.log2(n) * 0.7, 5) }), g, o));
  }

  const labels = [];
  for (const { g, from, to, mid } of spots) {
    const [nx, ny] = at(ring, mid);
    const node = s('g', { class: 'group', 'aria-label': `${g.name}, ${plural(g.tables.length, 'table')}`, ...press(() => openGroup(g)), ...on(g) });
    tag(node, g, ...g.links.keys());
    // One bar for each table; a longer bar has more columns.
    const width = (to - from) / g.tables.length;
    const bars = [...g.tables].sort((x, y) => y.columns.length - x.columns.length);
    const placed = bars.map((_, i) => (i % 2 ? 1 : -1) * Math.ceil(i / 2)).map((p, i, l) => [p, bars[i]]).sort((x, y) => x[0] - y[0]);
    placed.forEach(([, t], i) => {
      const angle = from + (i + 0.5) * width;
      const [x1, y1] = at(base, angle), [x2, y2] = at(base + 5 + (long - 5) * Math.sqrt(t.columns.length / most), angle);
      const [cx, cy] = at((ring + base) / 2, mid), [dx, dy] = at((ring + base) / 2, angle);
      node.append(
        s('path', { class: 'fan', d: `M${nx},${ny} C${cx},${cy} ${dx},${dy} ${x1},${y1}` }),
        s('path', { class: 'bar', d: `M${x1},${y1}L${x2},${y2}`, 'stroke-width': Math.max(1, Math.min(width * base * 0.62, 9)) }));
    });
    const [ax, ay] = at(R, from), [bx, by] = at(R, to), wide = to - from > Math.PI ? 1 : 0;
    const [ix, iy] = at(ring - 14, from), [jx, jy] = at(ring - 14, to);
    node.append(
      s('path', { class: 'rim', d: `M${ax},${ay} A${R},${R} 0 ${wide} 1 ${bx},${by}` }),
      s('circle', { class: 'node', cx: nx, cy: ny, r: Math.min(5 + Math.sqrt(g.tables.length), 13) }),
      s('path', { class: 'hit', d: `M${ix},${iy} L${ax},${ay} A${R},${R} 0 ${wide} 1 ${bx},${by} L${jx},${jy}Z` }));
    svg.append(node);
    labels.push({ g, node, mid, right: Math.cos(mid) >= 0 });
  }

  // Names go down both sides, joined to their group by a thin line.
  for (const right of [true, false]) {
    const list = labels.filter((l) => l.right === right), sign = right ? 1 : -1;
    const ys = spread(list.map((l) => (R + 14) * Math.sin(l.mid)), Math.min(36, (H - 30) / list.length), 22 - H / 2, H / 2 - 22);
    list.forEach((l, i) => {
      const y = ys[i], x = sign * (Math.sqrt(Math.max(0, (R + 26) ** 2 - y * y)) + 26);
      const px = sign * Math.max(Math.abs(x), R * 0.35);
      const [ex, ey] = at(R + 2, l.mid);
      l.node.append(
        s('path', { class: 'lead', d: `M${ex},${ey} L${px - sign * 6},${y - 3}` }),
        s('text', { x: px, y, 'text-anchor': right ? 'start' : 'end' },
          s('tspan', { class: 'name' }, l.g.name), s('tspan', { class: 'sub', dx: 7 }, l.g.tables.length)));
    });
  }
  return svg;
}

// follow lists a group's tables so that each comes soon after one it links to.
function follow(g, shared) {
  const inside = (name, list, end) => list.filter((l) => !shared.has(l.to)).map((l) => l[end]).filter((n) => names.has(n) && n !== name);
  const names = new Map(g.tables.map((t) => [t.name, t]));
  const out = [], seen = new Set();
  const visit = (t) => {
    if (seen.has(t.name)) return;
    seen.add(t.name);
    out.push(t);
    for (const n of [...new Set(inside(t.name, t.in, 'from'))].sort()) visit(names.get(n));
  };
  const parents = (t) => inside(t.name, t.out, 'to').length, children = (t) => inside(t.name, t.in, 'from').length;
  const order = [...g.tables].sort((a, b) => a.name.localeCompare(b.name));
  for (const t of order) if (!parents(t) && children(t)) visit(t);
  for (const t of order) if (children(t)) visit(t);
  order.forEach(visit);
  return out;
}

function drawGroup(box, m, g) {
  const rows = follow(g, m.shared), gap = 28;
  const named = Math.max(...rows.map((t) => t.name.length)) * 7.6 + 100;
  const left = 190, end = left + named, W = Math.max(box.clientWidth, end + 320), chipX = Math.max(end + 130, W - 210);
  const others = [...g.links.keys()];
  const H = Math.max(rows.length * gap + 40, others.length * 32 + 40, box.clientHeight);
  const top = Math.max(20, (H - rows.length * gap) / 2), y = (i) => top + (i + 0.5) * gap;
  const row = new Map(rows.map((t, i) => [t.name, i]));

  const svg = s('svg', { class: 'map', width: W, height: H });
  const parts = [];
  const on = highlight(svg, parts);
  const tag = (el, ...ids) => { parts.push([el, ids]); return el; };

  const toOther = new Map(); // table and other group -> count
  for (const t of rows) {
    for (const [l, n] of [...t.out.map((l) => [l, l.to]), ...t.in.map((l) => [l, l.from])]) {
      if (m.shared.has(l.to)) continue;
      if (row.has(n)) {
        if (n !== l.to) continue; // drawn once, from the table that has the column
        const y1 = y(row.get(t.name)), y2 = y(row.get(n)), bend = Math.min(26 + Math.abs(y2 - y1) * 0.42, 172);
        svg.append(
          tag(s('path', { class: 'join', d: `M${left - 8},${y1} C${left - bend},${y1} ${left - bend},${y2} ${left - 8},${y2}` }), t.name, n),
          tag(s('circle', { class: 'end', cx: left - 8, cy: y2, r: 3 }), t.name, n));
      } else {
        const o = m.tables.get(n).group, id = t.name + '\n' + o.name;
        toOther.set(id, { t, o, n: (toOther.get(id)?.n || 0) + 1 });
      }
    }
  }

  const near = (o) => { const l = [...toOther.values()].filter((x) => x.o === o); return l.reduce((n, x) => n + y(row.get(x.t.name)), 0) / l.length; };
  const chipY = spread(others.map(near), 32, 22, H - 22);
  for (const { t, o, n } of toOther.values()) {
    svg.append(tag(s('path', { class: 'join out', d: curve(end + 4, y(row.get(t.name)), chipX - 8, chipY[others.indexOf(o)]), 'stroke-width': Math.min(1 + Math.log2(n) * 0.6, 4) }), t.name, o));
  }

  rows.forEach((t, i) => {
    const near = [...t.out.map((l) => l.to), ...t.in.map((l) => l.from)];
    svg.append(tag(s('g', { class: 'item', ...press(() => openTable(t.name)), ...on(t.name) },
      s('rect', { x: left - 2, y: y(i) - gap / 2 + 1, width: named + 4, height: gap - 2, rx: 6 }),
      s('text', { x: left + 8, y: y(i) + 4.5 }, s('tspan', { class: 'name' }, t.name)),
      s('text', { class: 'sub', x: end - 8, y: y(i) + 4.5, 'text-anchor': 'end' }, plural(t.columns.length, 'column'))),
    t.name, ...near, ...near.map((n) => m.tables.get(n).group).filter((o) => o !== g)));
  });
  others.forEach((o, i) => {
    svg.append(tag(s('g', { class: 'item', ...press(() => openGroup(o)), ...on(o) },
      s('rect', { x: chipX - 8, y: chipY[i] - 14, width: 200, height: 28, rx: 6 }),
      s('circle', { class: 'node', cx: chipX + 6, cy: chipY[i], r: 4.5 }),
      s('text', { x: chipX + 19, y: chipY[i] + 4.5 }, s('tspan', { class: 'name' }, o.name), s('tspan', { class: 'sub', dx: 7 }, plural(g.links.get(o), 'link')))),
    o, ...rows.filter((t) => toOther.has(t.name + '\n' + o.name)).map((t) => t.name)));
  });
  return svg;
}

function drawTable(box, m, t) {
  // Several columns may link the same two tables.
  const merge = (links, end) => {
    const by = new Map();
    for (const l of links) by.set(l[end], [...(by.get(l[end]) || []), l.column]);
    return [...by].map(([name, cols]) => ({ name, cols })).sort((a, b) => a.name.localeCompare(b.name));
  };
  const to = merge(t.out, 'to'), from = merge(t.in, 'from');
  const wires = [];
  const pill = (x, side) => {
    const el = h('button', { class: 'pill link', title: `${x.name} (${x.cols.join(', ')})`, onclick: () => openTable(x.name) }, h('b', null, x.name), h('small', null, x.cols.join(', ')));
    wires.push({ el, side, cols: x.cols });
    return el;
  };

  let uses = from.map((x) => pill(x, 'in'));
  if (from.length > 12) { // too many to read at once: fold them by group
    wires.splice(wires.length - uses.length);
    const by = new Map();
    for (const x of from) { const g = m.tables.get(x.name).group; by.set(g, [...(by.get(g) || []), x]); }
    uses = [...by].sort((a, b) => b[1].length - a[1].length).map(([g, list]) => {
      const head = h('summary', { class: 'pill' }, icon('right'), h('b', null, g.name), h('small', null, plural(list.length, 'table')));
      const fold = h('details', { ontoggle: () => draw() }, head, list.map((x) => pill(x, 'in')));
      wires.push({ el: head, side: 'in', cols: [] });
      return fold;
    });
  }
  const card = h('div', { class: 'card focus' }, h('h4', null, t.name),
    t.columns.map((c) => h('div', { class: [c.pk && 'pk', c.fk && 'fk'].filter(Boolean).join(' '), 'data-col': c.name },
      h('span', { title: c.name }, c.name), h('span', { title: c.type }, shortType(c.type)))));
  const svg = s('svg', { class: 'wires' });
  const note = (text) => h('p', { class: 'muted' }, text);
  const root = h('div', { class: 'around' }, svg,
    h('div', null, h('h3', null, 'Points to'), to.length ? to.map((x) => pill(x, 'out')) : note('Nothing')),
    h('div', null, card),
    h('div', null, h('h3', null, from.length ? `Used by ${plural(from.length, 'table')}` : 'Used by'), from.length ? uses : note('Nothing')));

  function draw() {
    const o = root.getBoundingClientRect();
    if (!o.width) return;
    const mid = (el) => { const b = el.getBoundingClientRect(); return { left: b.left - o.left, right: b.right - o.left, y: b.top - o.top + b.height / 2 }; };
    const title = mid(card.firstChild), paths = [];
    for (const w of wires) {
      if (w.el.matches('details:not([open]) > .pill:not(summary)')) continue; // inside a closed fold
      const p = mid(w.el);
      if (w.side === 'in') { paths.push([w.el, curve(title.right, title.y, p.left, p.y)]); continue; }
      for (const c of w.cols) {
        const col = [...card.children].find((x) => x.dataset.col === c);
        paths.push([w.el, curve(p.right, p.y, title.left, col ? mid(col).y : title.y)]);
      }
    }
    svg.replaceChildren(...paths.map(([el, d]) => {
      const path = s('path', { class: 'join', d });
      el.addEventListener('pointerenter', () => path.classList.add('on'));
      el.addEventListener('pointerleave', () => path.classList.remove('on'));
      return path;
    }));
  }
  root.redraw = draw;
  return root;
}

// ---------- page ----------

function SchemaMap(r, d) {
  const m = schemaMap(d);
  const kind = r.at.slice(0, 2), name = r.at.slice(2);
  const table = kind === 't:' ? m.tables.get(name) : null;
  const group = table ? table.group : kind === 'g:' ? m.groups.find((g) => g.name === name) : null;
  const up = table ? () => openGroup(group) : group ? () => go({ at: 'map' }) : null;

  const box = h('div', { class: 'scroll mapbox' });
  const side = h('div', { class: 'mapside' });
  const item = (text, n, onclick) => h('button', { onclick }, h('span', null, text), n != null && h('small', null, n));
  const mostUsed = (list) => {
    const used = [...list].filter((t) => t.in.length).sort((a, b) => m.users(b) - m.users(a) || a.name.localeCompare(b.name));
    return used.length > 0 && [h('h3', null, 'Most used tables'), used.slice(0, 12).map((t) => item(t.name, m.users(t), () => openTable(t.name)))];
  };

  function about() {
    if (table) {
      const open = (tab) => go({ kind: 'table', name: table.name, tab, at: '' });
      return [
        h('h2', null, table.name),
        h('p', { class: 'muted' }, `${plural(table.columns.length, 'column')} · in ${group.name}`),
        h('div', { class: 'row' }, h('button', { class: 'primary', onclick: () => open('browse') }, 'Browse rows'), h('button', { onclick: () => open('structure') }, 'Structure')),
        h('h3', null, `More in ${group.name}`),
        group.tables.filter((t) => t !== table).sort((a, b) => a.name.localeCompare(b.name)).map((t) => item(t.name, null, () => openTable(t.name))),
      ];
    }
    if (group) {
      const uses = [...m.shared].map((n) => [n, group.tables.filter((t) => t.out.some((l) => l.to === n)).length]).filter((x) => x[1]);
      return [
        h('h2', null, group.name),
        h('p', { class: 'muted' }, `${plural(group.tables.length, 'table')}. Lines on the left join tables in this group. Lines on the right go to other groups.`),
        uses.length && [h('h3', null, 'Also link to, not drawn'), uses.map(([n, c]) => item(n, plural(c, 'table'), () => openTable(n)))],
        mostUsed(group.tables),
      ];
    }
    const hidden = [...m.shared];
    return [
      h('h2', null, `${plural(m.tables.size, 'table')} in ${plural(m.groups.length, 'group')}`),
      h('p', { class: 'muted' }, `Each bar is a table; a longer bar has more columns. ${m.links ? 'Lines through the middle join groups whose tables link to each other.' : 'There are no lines, because no table here has a foreign key.'} Click a group to open it.`),
      hidden.length && h('p', { class: 'muted' }, `Links to ${hidden.join(', ')} are not drawn, because so many tables have them.`),
      h('h3', null, 'Groups'),
      m.groups.map((g) => item(g.name, g.tables.length, () => openGroup(g))),
      mostUsed(m.tables.values()),
      h('p', { class: 'muted' }, 'Tables are grouped by the first word of their name. The rest join the group they link to most.'),
    ];
  }

  const list = h('div', { class: 'maplist' });
  const fill = () => {
    const q = find.value.trim().toLowerCase();
    if (!q) { list.replaceChildren(...about().flat(Infinity).filter(Boolean)); return []; }
    const hits = [...m.tables.values()].filter((t) => t.name.toLowerCase().includes(q))
      .sort((a, b) => b.name.toLowerCase().startsWith(q) - a.name.toLowerCase().startsWith(q) || a.name.localeCompare(b.name));
    list.replaceChildren(h('p', { class: 'muted' }, plural(hits.length, 'table')), ...hits.slice(0, 100).map((t) => item(t.name, t.group.name, () => openTable(t.name))));
    return hits;
  };
  const find = h('input', { type: 'search', placeholder: 'Find a table', 'aria-label': 'Find a table', oninput: fill, onkeydown: (e) => {
    const hits = e.key === 'Enter' && fill();
    if (hits?.length) openTable(hits[0].name);
  } });
  side.append(find, list);
  fill();

  const crumb = (text, onclick) => (onclick ? h('button', { onclick }, text) : h('b', null, text));
  const bar = h('div', { class: 'bar' },
    h('div', { class: 'trail' }, crumb('Map', up && (() => go({ at: 'map' }))),
      group && [h('span', { class: 'muted' }, '/'), crumb(group.name, table && (() => openGroup(group)))],
      table && [h('span', { class: 'muted' }, '/'), crumb(table.name)]),
    h('span', { class: 'grow' }),
    up && h('button', { onclick: up }, 'Back', h('kbd', null, 'Esc')),
    h('button', { onclick: () => go({ at: 'all' }) }, 'Show every column'));

  const view = h('div', { class: 'mapview' }, box, side);
  const keys = (e) => {
    if (!view.isConnected) return removeEventListener('keydown', keys);
    if (e.key === 'Escape' && up && !$('#dialog').open && !(e.target === find && find.value)) up();
  };
  addEventListener('keydown', keys);

  // The drawing depends on the space it gets.
  let width = 0, height = 0;
  new ResizeObserver(() => {
    if (Math.abs(box.clientWidth - width) < 2 && Math.abs(box.clientHeight - height) < 2) return;
    [width, height] = [box.clientWidth, box.clientHeight];
    if (table && box.firstChild) return box.firstChild.redraw();
    box.replaceChildren(table ? drawTable(box, m, table) : group ? drawGroup(box, m, group) : drawGroups(box, m));
    box.firstChild.redraw?.();
    if (!group) box.scrollLeft = (box.scrollWidth - box.clientWidth) / 2;
  }).observe(box);
  return [bar, view];
}
