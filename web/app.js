'use strict';

const $ = (s) => document.querySelector(s);

// h builds DOM nodes; strings always become text nodes, so data cannot inject HTML.
function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (k.startsWith('on')) el[k] = v;
    else if (v !== false && v != null) el.setAttribute(k, v === true ? '' : v);
  }
  el.append(...kids.flat(Infinity).filter((c) => c != null && c !== false));
  return el;
}

// Line icons on a 24px grid, drawn in the current text colour.
const ICONS = {
  key: 'M15.5 7.5a4 4 0 1 1-8 0 4 4 0 0 1 8 0M11.5 11.5V21M11.5 17h3M11.5 21h3',
  refresh: 'M20 11a8 8 0 1 0-.6 4M20 4v7h-7',
  left: 'M15 6l-6 6 6 6',
  right: 'M9 6l6 6-6 6',
  down: 'M6 9l6 6 6-6',
  up: 'M12 19V5M6 11l6-6 6 6',
  sortDown: 'M12 5v14M6 13l6 6 6-6',
  close: 'M6 6l12 12M18 6L6 18',
  plus: 'M12 5v14M5 12h14',
  filter: 'M4 5h16l-6 7v6l-4 2v-8z',
  columns: 'M4 4h16v16H4zM10 4v16M15 4v16',
  trash: 'M4 7h16M9 7V4h6v3M6 7l1 13h10l1-13M10 11v5M14 11v5',
  copy: 'M9 9h11v11H9zM5 15H4V4h11v1',
  diagram: 'M3 4h7v5H3zM14 15h7v5h-7zM6.5 9v8.5H14',
  table: 'M4 5h16v14H4zM4 10h16M10 10v9',
  view: 'M2 12s4-7 10-7 10 7 10 7-4 7-10 7S2 12 2 12M15 12a3 3 0 1 1-6 0 3 3 0 0 1 6 0',
  sequence: 'M10 4L8 20M16 4l-2 16M5 9h15M4 15h15',
  function: 'M14 4c-4 0-3 6-4 10s-1 6-4 6M7 10h8',
  type: 'M5 6V4h14v2M12 4v16M9 20h6',
  schema: 'M3 6h6l2 2h10v11H3z',
  play: 'M7 5l12 7-12 7z',
  download: 'M12 4v11M7 10l5 5 5-5M5 20h14',
};

function icon(name) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('class', 'i i-' + name);
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS(ns, 'path');
  path.setAttribute('d', ICONS[name]);
  svg.append(path);
  return svg;
}

async function api(path, params, body) {
  const url = '/api/' + path + (params ? '?' + new URLSearchParams(params) : '');
  const res = await fetch(url, {
    method: body ? 'POST' : 'GET',
    headers: { 'X-Pgpeek': '1', ...(body && { 'Content-Type': 'application/json' }) },
    body: body && JSON.stringify(body),
  });
  const data = await res.json();
  if (!res.ok) throw new Error(data.error);
  return data;
}

const state = {
  info: null,
  tree: [],
  open: new Set(),
  browse: {}, // per table: offset, limit, sort, dir, filters, search, hidden columns
  pending: {},
  struct: {},
  sql: localStorage.getItem('pgpeek.sql') || 'select now();',
};

// ---------- routing: #/db/schema/kind/name/tab ----------

function route() {
  const [db, schema, kind, name, tab] = location.hash.slice(2).split('/').map(decodeURIComponent);
  return { db: db || state.info.current, schema: schema || '', kind: kind || '', name: name || '', tab: tab || '' };
}

function href(r) {
  return '#/' + [r.db, r.schema, r.kind, r.name, r.tab].map((s) => encodeURIComponent(s || '')).join('/');
}

function go(change) {
  const next = href({ ...route(), ...change });
  if (next === location.hash) render();
  else location.hash = next;
}

// ---------- tree ----------

const GROUPS = [
  ['tables', 'Tables', 'table'],
  ['views', 'Views', 'view'],
  ['matviews', 'Materialized views', 'matview'],
  ['foreign', 'Foreign tables', 'foreign'],
  ['sequences', 'Sequences', 'sequence'],
  ['functions', 'Functions', 'function'],
  ['types', 'Types', 'type'],
];

const GROUP_ICONS = { table: 'table', view: 'view', matview: 'view', foreign: 'table', sequence: 'sequence', function: 'function', type: 'type' };

const short = (n) => (n < 1000 ? String(n) : new Intl.NumberFormat('en', { notation: 'compact' }).format(n));

function bytes(n) {
  if (n == null) return '';
  const units = ['B', 'kB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return `${i ? n.toFixed(1) : n} ${units[i]}`;
}

function branch(key, label, count, open, kids) {
  return [
    h('div', { class: 'node', onclick: () => { state.open.has(key) ? state.open.delete(key) : state.open.add(key); renderTree(); } },
      h('span', { class: 'caret' }, icon(open ? 'down' : 'right')),
      h('span', { class: 'name' }, label),
      h('span', { class: 'count' }, String(count))),
    open && h('div', { class: 'kids' }, kids()),
  ];
}

function renderTree() {
  const r = route();
  const q = $('#find').value.trim().toLowerCase();
  const nodes = state.tree.map((s) => {
    const groups = GROUPS.map(([key, label, kind]) => {
      const items = s[key].filter((o) => !q || o.name.toLowerCase().includes(q));
      if (!items.length) return null;
      const id = s.name + '/' + key;
      // "tables" starts open; its key being in the set means the user closed it.
      const open = q ? true : key === 'tables' ? !state.open.has(id) : state.open.has(id);
      return branch(id, label, items.length, open, () => items.map((o) => {
        const name = o.oid || o.name;
        const sel = r.schema === s.name && r.kind === kind && r.name === name;
        return h('div', {
          class: 'node' + (sel ? ' sel' : ''),
          title: o.args != null ? `${o.name}(${o.args})` : o.size != null ? `${o.name} · ${bytes(o.size)}` : o.name,
          onclick: () => go({ schema: s.name, kind, name, tab: '' }),
        },
        icon(GROUP_ICONS[kind]),
        h('span', { class: 'name' }, o.name),
        o.rows >= 0 && h('span', { class: 'count' }, short(o.rows)));
      }));
    });
    if (q && !groups.some(Boolean)) return null;
    const id = 'schema/' + s.name;
    const open = q ? true : s.name === 'public' ? !state.open.has(id) : state.open.has(id) || r.schema === s.name;
    return branch(id, s.name, s.tables.length, open, () => [
      h('div', { class: 'node' + (r.schema === s.name && !r.kind ? ' sel' : ''), onclick: () => go({ schema: s.name, kind: '', name: '', tab: '' }) },
        icon('diagram'), h('span', { class: 'name' }, 'Diagram & overview')),
      groups,
    ]);
  });
  $('#tree').replaceChildren(...nodes.flat(Infinity).filter(Boolean));
}

async function loadTree() {
  const r = route();
  $('#tree').replaceChildren(h('div', { class: 'muted' }, 'Loading…'));
  try {
    state.tree = await api('tree', { db: r.db });
    state.treeDb = r.db;
    renderTree();
  } catch (e) {
    $('#tree').replaceChildren(h('div', { class: 'error' }, e.message));
  }
}

// ---------- page frame ----------

function tabsFor(kind) {
  switch (kind) {
    case 'table':
    case 'foreign': return ['Browse', 'Structure', 'SQL', 'Export', 'Info'];
    case 'view': return ['Browse', 'Structure', 'SQL', 'Export', 'Definition'];
    case 'matview': return ['Browse', 'Structure', 'SQL', 'Export', 'Definition', 'Info'];
    case 'sequence': return ['Browse', 'SQL'];
    case 'function':
    case 'type': return ['Definition', 'SQL'];
    default: return r_hasSchema() ? ['Overview', 'Diagram', 'SQL'] : ['SQL'];
  }
}
const r_hasSchema = () => Boolean(route().schema);

let renderSeq = 0;

async function render() {
  const r = route();
  if (state.treeDb !== r.db) await loadTree();
  else renderTree();
  $('#database').value = r.db;

  const schema = state.tree.find((s) => s.name === r.schema);
  let label = r.name;
  if (r.kind === 'function' || r.kind === 'type') {
    label = schema?.[r.kind + 's'].find((o) => o.oid === r.name)?.name || r.name;
  }
  const crumb = (k, v) => v && [h('span', { class: 'sep' }, icon('right')), k + ': ', h('b', null, v)];
  $('#crumbs').replaceChildren(...[
    'PostgreSQL ', h('b', null, state.info.version), ' @ ', state.info.host,
    crumb('Database', r.db), crumb('Schema', r.schema), crumb(r.kind || 'Object', label),
  ].flat().filter(Boolean));
  document.title = (label || r.schema || r.db) + ' · pgpeek';

  const tabs = tabsFor(r.kind).filter((t) => VIEWS[t]);
  const tab = tabs.find((t) => t.toLowerCase() === r.tab) || tabs[0];
  $('#tabs').replaceChildren(...tabs.map((t) =>
    h('a', { href: href({ ...r, tab: t.toLowerCase() }), class: t === tab ? 'sel' : '' }, t)));

  const view = h('div', { id: 'view' }, h('div', { class: 'pad muted' }, 'Loading…'));
  $('#view').replaceWith(view);
  const seq = ++renderSeq;
  try {
    const content = await VIEWS[tab]({ ...r, label });
    if (seq === renderSeq) {
      view.replaceChildren(...[content].flat().filter(Boolean));
      view.dispatchEvent(new Event('mounted'));
    }
  } catch (e) {
    if (seq === renderSeq) view.replaceChildren(h('div', { class: 'error' }, e.message));
  }
}

// ---------- grid ----------

const NUMERIC = /^(smallint|integer|bigint|numeric|real|double precision|oid)$/;
const cellText = (v) => (v !== null && typeof v === 'object' ? v.v : v);

function cell(v, col) {
  if (v === null) return h('td', { class: 'null' }, 'NULL');
  const long = typeof v === 'object';
  const text = long ? v.v + '…' : v;
  const td = h('td', { class: NUMERIC.test(col.type) ? 'num' : long || text.length > 50 ? 'long' : '' }, text);
  if (td.className === 'long') td.title = 'Double-click to view';
  td.ondblclick = () => showValue(col.name, v);
  return td;
}

function showValue(title, v) {
  let text = cellText(v);
  if (typeof v !== 'object') {
    try { if (/^[[{]/.test(text)) text = JSON.stringify(JSON.parse(text), null, 2); } catch { /* not JSON */ }
  }
  dialog(title, h('pre', null, text), typeof v === 'object' && h('p', { class: 'muted' }, `Shortened: ${bytes(v.n)} in total. Open the row (edit) or export to see all of it.`));
}

function dialog(title, ...body) {
  const d = $('#dialog');
  d.replaceChildren(h('div', { class: 'row' }, h('b', { style: 'flex:1' }, title), h('button', { onclick: () => d.close() }, 'Close')),
    ...body.flat().filter(Boolean));
  d.showModal();
}

function grid(columns, rows, { onSort, sort, dir, actions, fks } = {}) {
  return h('table', null,
    h('thead', null, h('tr', null,
      actions && h('th'),
      columns.map((c) => h('th', { class: onSort ? 'sortable' : '', onclick: onSort && (() => onSort(c.name)) },
        c.name, sort === c.name && icon(dir === 'desc' ? 'sortDown' : 'up'), h('small', null, c.type))))),
    h('tbody', null, rows.map((row) => h('tr', null,
      actions && h('td', null, actions(row)),
      row.map((v, i) => {
        const fk = fks?.[columns[i].name];
        if (fk && v !== null) {
          return h('td', { class: 'fk' }, h('a', { href: '#', onclick: (e) => { e.preventDefault(); fk(cellText(v)); } }, cellText(v)));
        }
        return cell(v, columns[i]);
      })))));
}

// ---------- tables ----------

const tableKey = (r) => [r.db, r.schema, r.name].join('.');
const browseState = (r) => (state.browse[tableKey(r)] ||= { offset: 0, limit: 50, sort: '', dir: 'asc', filters: [], search: '' });
const target = (r) => ({ db: r.db, schema: r.schema, table: r.name });

function rowParams(r, b) {
  return { ...target(r), sort: b.sort, dir: b.dir, filters: JSON.stringify(b.filters), search: b.search };
}

async function browse(r) {
  const b = browseState(r);
  const data = await api('rows', { ...rowParams(r, b), limit: b.limit, offset: b.offset });
  const page = (offset) => { b.offset = Math.max(0, offset); render(); };
  const search = h('input', { type: 'search', placeholder: 'Search rows', value: b.search });
  search.onkeydown = (e) => { if (e.key === 'Enter') { b.search = search.value; page(0); } };
  const last = data.offset + data.rows.length;
  return [
    h('div', { class: 'bar' },
      search,
      h('div', { class: 'row pager' },
        h('span', { class: 'muted' }, `${last} of ${data.total.toLocaleString()} · ${data.ms} ms`),
        h('button', { disabled: b.offset === 0, onclick: () => page(b.offset - b.limit), title: 'Previous page' }, icon('left')),
        h('button', { disabled: data.rows.length < b.limit, onclick: () => page(b.offset + b.limit), title: 'Next page' }, icon('right')))),
    h('div', { class: 'scroll' }, grid(data.columns, data.rows, {
      sort: b.sort, dir: b.dir,
      onSort: (col) => { b.dir = b.sort === col && b.dir === 'asc' ? 'desc' : 'asc'; b.sort = col; page(0); },
    })),
  ];
}

// Table structure rarely changes, so paging does not fetch it again.
function structure(r) {
  const key = tableKey(r);
  return (state.struct[key] ||= api('structure', target(r)).catch((e) => { delete state.struct[key]; throw e; }));
}

// ---------- other tabs ----------

const objectTable = (heads, rows, wrap = []) => h('table', null,
  h('thead', null, h('tr', null, heads.map((t) => h('th', null, t)))),
  h('tbody', null, rows.map((row) => h('tr', null, row.map((v, i) => h('td', { class: wrap.includes(i) ? 'wrap' : '' }, v ?? ''))))));

const section = (title, rows, build) => rows.length > 0 && [h('h3', null, title), build()];

const VIEWS = {
  Browse: browse,

  async Structure(r) {
    const s = await structure(r);
    return h('div', { class: 'scroll pad' },
      objectTable(['#', 'Column', 'Type', 'Null', 'Default', 'Key', 'Comment'], s.columns.map((c, i) => [
        String(i + 1), h('b', null, c.name), c.type, c.notnull ? 'NO' : 'YES',
        c.generated ? `generated: ${c.default}` : c.identity ? 'identity' : c.default,
        [s.pk.includes(c.name) && 'PK', s.fks.filter((f) => f.columns.includes(c.name)).map((f) => `→ ${f.table}`)].flat().filter(Boolean).join(' '),
        c.comment,
      ]), [4, 6]),
      section('Indexes', s.indexes, () => objectTable(['Name', 'Definition', 'Size', 'Scans'],
        s.indexes.map((i) => [i.name, i.def, bytes(i.size), String(i.scans)]), [1])),
      section('Constraints', s.constraints, () => objectTable(['Name', 'Definition'], s.constraints.map((c) => [c.name, c.def]), [1])),
      section('Referenced by', s.referencedBy, () => objectTable(['Table', 'Constraint', 'Definition'],
        s.referencedBy.map((c) => [c.from, c.name, c.def]), [2])));
  },

  async Info(r) {
    const s = await structure(r);
    const size = (k) => k.endsWith('Bytes');
    return h('div', { class: 'scroll pad' },
      h('h3', null, 'Storage and activity'),
      objectTable(['Property', 'Value'], Object.entries(s.stats).map(([k, v]) => [k, v == null ? '—' : size(k) ? bytes(v) : String(v)])),
      section('Privileges', s.privileges, () => objectTable(['Role', 'Privileges'], s.privileges.map((p) => [p.grantee, p.privileges]), [1])));
  },

  async Definition(r) {
    const text = await api('definition', r.kind === 'function' || r.kind === 'type'
      ? { db: r.db, kind: r.kind, oid: r.name } : { ...target(r), kind: r.kind });
    return h('div', { class: 'scroll pad' }, h('pre', null, text));
  },

  Overview(r) {
    const s = state.tree.find((x) => x.name === r.schema);
    if (!s) throw new Error('Schema not found');
    const link = (t) => h('a', { href: href({ ...r, kind: 'table', name: t.name, tab: 'browse' }) }, t.name);
    const tables = [...s.tables].sort((a, b) => (b.size || 0) - (a.size || 0));
    return h('div', { class: 'scroll pad' },
      h('p', { class: 'muted' }, `${tables.length} tables · ${bytes(tables.reduce((n, t) => n + (t.size || 0), 0))} (largest first)`),
      objectTable(['Table', 'Rows (estimate)', 'Size'], tables.map((t) => [
        link(t), t.rows >= 0 ? t.rows.toLocaleString() : 'not analyzed', t.partitioned ? 'partitioned' : bytes(t.size),
      ])));
  },

};

// ---------- start ----------

async function start() {
  state.info = await api('info');
  const mode = $('#mode');
  mode.textContent = state.info.write ? 'WRITE' : 'READ-ONLY';
  mode.className = state.info.write ? 'write' : '';
  $('#database').replaceChildren(...state.info.databases.map((d) => h('option', { value: d }, d)));
  $('#database').onchange = (e) => go({ db: e.target.value, schema: '', kind: '', name: '', tab: '' });
  $('#find').oninput = renderTree;
  $('#refresh').replaceChildren(icon('refresh'));
  $('#refresh').onclick = () => { state.treeDb = null; state.struct = {}; render(); };
  window.onhashchange = () => { $('#dialog').close(); render(); };
  if (!location.hash) {
    history.replaceState(null, '', href({ db: state.info.current, schema: 'public' }));
  }
  render();
}

start().catch((e) => $('#view').replaceChildren(h('div', { class: 'error' }, e.message)));
