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
  if (!res.ok) throw Object.assign(new Error(data.error), { applied: data.applied || [] });
  return data;
}

const state = {
  info: null,
  tree: [],
  open: new Set(),
  browse: {}, // per table: offset, limit, sort, dir, filters, search, hidden columns
  pending: {},
  struct: {},
  sql: '',
};

// What the connected database can do, and what its parts are called (engine.go).
const engine = () => state.info.engine;
// Each kind of database keeps its own editor text and history.
const storeKey = (name) => 'pgpeek.' + name + (engine().id === 'postgres' ? '' : '.' + engine().id);

// ---------- routing: #/db/schema/kind/name/tab ----------

function route() {
  const [db, schema, kind, name, tab, at] = location.hash.slice(2).split('/').map(decodeURIComponent);
  return { db: db || state.info.current, schema: schema || '', kind: kind || '', name: name || '', tab: tab || '', at: at || '' };
}

function href(r) {
  // at is a place in the schema map, which only that tab has.
  return '#/' + [r.db, r.schema, r.kind, r.name, r.tab, ...(r.at && r.tab === 'diagram' ? [r.at] : [])].map((s) => encodeURIComponent(s || '')).join('/');
}

function go(change) {
  const next = href({ ...route(), ...change });
  if (next === location.hash) render();
  else location.hash = next;
}

// ---------- tree ----------

const KIND_ICONS = { table: 'table', view: 'view', matview: 'view', foreign: 'table', sequence: 'sequence', function: 'function', type: 'type', trigger: 'play', key: 'key' };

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
    const groups = engine().groups.map(({ key, label, kind }) => {
      const items = (s[key] || []).filter((o) => !q || o.name.toLowerCase().includes(q));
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
        icon(KIND_ICONS[kind]),
        h('span', { class: 'name' }, o.name),
        o.rows != null && o.rows >= 0 && h('span', { class: 'count' }, short(o.rows)));
      }));
    });
    if (q && !groups.some(Boolean)) return null;
    const id = 'schema/' + s.name;
    const open = q ? true : s.name === engine().defaultSchema || state.tree.length === 1 ? !state.open.has(id) : state.open.has(id) || r.schema === s.name;
    return branch(id, s.name, s.tables.length, open, () => [
      h('div', { class: 'node' + (r.schema === s.name && !r.kind ? ' sel' : ''), onclick: () => go({ schema: s.name, kind: '', name: '', tab: '' }) },
        icon('diagram'), h('span', { class: 'name' }, engine().tabs[''].includes('Diagram') ? 'Diagram & overview' : 'Overview')),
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
    if (engine().sizes) loadSizes(r.db, state.tree);
  } catch (e) {
    $('#tree').replaceChildren(h('div', { class: 'error' }, e.message));
  }
}

// Fills in row counts and sizes where the database is slow to give them.
async function loadSizes(db, tree) {
  const sizes = await api('sizes', { db }).catch(() => []);
  if (tree !== state.tree) return;
  const of = new Map(sizes.map((o) => [o.name, o]));
  for (const s of tree) for (const t of s.tables) Object.assign(t, of.get(t.name));
  if ($('#tabs .sel')?.textContent === 'Overview') render();
  else renderTree();
}

// ---------- page frame ----------

const tabsFor = (r) => (r.kind || r.schema ? engine().tabs[r.kind] : null) || ['SQL'];

let renderSeq = 0;

async function render() {
  const r = route();
  if (state.treeDb !== r.db) await loadTree();
  else renderTree();
  $('#database').value = r.db;

  const schema = state.tree.find((s) => s.name === r.schema);
  let label = r.name;
  if (r.kind === 'function' || r.kind === 'type') {
    label = schema?.[r.kind + 's']?.find((o) => o.oid === r.name)?.name || r.name;
  }
  const crumb = (k, v) => v && [h('span', { class: 'sep' }, icon('right')), k + ': ', h('b', null, v)];
  $('#crumbs').replaceChildren(...[
    state.info.product + ' ', h('b', null, state.info.version), ' @ ', state.info.host,
    crumb('Database', r.db), r.schema !== r.db && crumb('Schema', r.schema), crumb(r.kind || 'Object', label),
  ].flat().filter(Boolean));
  document.title = (label || r.schema || r.db) + ' · pgpeek';

  const tabs = tabsFor(r);
  const tab = tabs.find((t) => t.toLowerCase() === r.tab) || tabs[0];
  $('#tabs').replaceChildren(...tabs.map((t) =>
    h('a', { href: href({ ...r, tab: t.toLowerCase(), at: '' }), class: t === tab ? 'sel' : '' }, t === 'SQL' ? engine().lang : t)));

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

const NUMERIC = /^((tiny|small|medium|big|var)?int(eger)?|numeric|decimal|real|double|float|long|oid|counter|seconds)\b(?!.*\|)/i;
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

const tableKey = (r) => JSON.stringify([r.db, r.schema, r.kind, r.name]);
const browseState = (r) => (state.browse[tableKey(r)] ||= { offset: 0, limit: 50, sort: '', dir: 'asc', filters: [], search: '', hidden: new Set() });
// Unsaved edits, kept while paging and switching tables.
const pendingFor = (r) => (state.pending[tableKey(r)] ||= { updates: new Map(), deletes: new Map(), inserts: [] });
const changeCount = (p) => p.updates.size + p.deletes.size + p.inserts.length;
const target = (r) => ({ db: r.db, schema: r.schema, table: r.name, kind: r.kind });

// Table structure rarely changes, so paging does not fetch it again.
function structure(r) {
  const key = tableKey(r);
  return (state.struct[key] ||= api('structure', target(r)).catch((e) => { delete state.struct[key]; throw e; }));
}

function rowParams(r, b) {
  return { ...target(r), sort: b.sort, dir: b.dir, filters: JSON.stringify(b.filters), search: b.search };
}

async function browse(r) {
  const b = browseState(r);
  const [data, meta] = await Promise.all([
    api('rows', { ...rowParams(r, b), limit: b.limit, offset: b.offset }),
    r.kind === 'sequence' ? { columns: [], fks: [] } : structure(r),
  ]);
  const p = pendingFor(r);
  const writable = state.info.write && engine().editable.includes(r.kind);
  const editable = writable && data.pk.length > 0;
  const info = Object.fromEntries(meta.columns.map((c) => [c.name, c]));
  const index = Object.fromEntries(data.columns.map((c, i) => [c.name, i]));
  const shown = () => data.columns.filter((c) => !b.hidden.has(c.name));
  const keyOf = (row) => Object.fromEntries(data.pk.map((c) => [c, cellText(row[index[c]])]));
  const selected = new Set(); // row ids ticked on this page

  // Single-column foreign keys become links to the referenced row.
  const fks = {};
  for (const f of meta.fks) {
    if (f.columns.length !== 1) continue;
    fks[f.columns[0]] = (value) => {
      const to = { ...r, db: f.db || r.db, schema: f.schema, name: f.table, kind: 'table', tab: 'browse' };
      Object.assign(browseState(to), { offset: 0, search: '', filters: [{ column: f.refColumns[0], op: '=', value }] });
      go(to);
    };
  }

  // Columns that name another object, such as Redis keys.
  for (const [column, kind] of Object.entries(data.links || {})) {
    fks[column] = (value) => go({ ...r, kind, name: value, tab: 'browse' });
  }

  const holder = h('div', { class: 'scroll' });
  const actions = h('div', { class: 'row' });
  const error = h('div', { class: 'error', hidden: true });
  const fail = (e) => { error.textContent = e.message; error.hidden = false; };

  // ----- cell editing -----

  function editor(td, col, current, commit) {
    if (td.querySelector('.edit')) return;
    const c = info[col.name];
    let input;
    const bool = engine().booleans && col.type === 'boolean';
    if (c?.enum || bool) {
      const options = c?.enum || ['true', 'false'];
      input = h('select', null, h('option', { value: '' }, '—'), options.map((v) => h('option', { value: v }, v)));
      if (bool && current != null) current = /^t/.test(current) ? 'true' : 'false';
    } else if (/json|xml|\[\]|object|array|</.test(col.type) || String(current ?? '').length > 60 || String(current ?? '').includes('\n')) {
      input = h('textarea', { rows: 4 });
    } else {
      input = h('input', { type: 'text' });
    }
    input.value = current ?? '';
    const start = input.value;
    let done = false;
    const finish = (value, move) => {
      if (done) return;
      done = true;
      commit(value);
      draw();
      if (move) {
        const cells = [...holder.querySelectorAll('td[data-edit]')];
        const at = cells.findIndex((el) => el.dataset.edit === td.dataset.edit);
        cells[at + move]?.ondblclick();
      }
    };
    // An untouched cell stays as it was (and NULL stays NULL).
    const result = () => (input.value === start ? undefined : input.value);
    input.onkeydown = (e) => {
      if (e.key === 'Escape') finish(undefined);
      else if (e.key === 'Tab') { e.preventDefault(); finish(result(), e.shiftKey ? -1 : 1); }
      else if (e.key === 'Enter' && (input.tagName !== 'TEXTAREA' || e.metaKey || e.ctrlKey)) { e.preventDefault(); finish(result()); }
    };
    const nul = c && !c.notnull && h('button', { type: 'button', onmousedown: (e) => { e.preventDefault(); finish(null); } }, 'NULL');
    const box = h('div', { class: 'edit' }, input, nul);
    box.onfocusout = (e) => { if (!box.contains(e.relatedTarget)) finish(result()); };
    td.replaceChildren(box);
    input.focus();
    input.select?.();
  }

  // ----- grid -----

  function existingRow(row, n) {
    const locked = !editable || data.pk.some((c) => typeof row[index[c]] === 'object');
    const key = locked ? null : keyOf(row);
    const id = key ? JSON.stringify(key) : String(n);
    const update = p.updates.get(id);
    const deleted = p.deletes.has(id);
    const tick = editable && h('input', {
      type: 'checkbox', checked: selected.has(id), disabled: locked || deleted,
      onchange: (e) => { e.target.checked ? selected.add(id) : selected.delete(id); toolbar(); },
    });

    return h('tr', { class: deleted ? 'deleted' : '', 'data-id': id },
      editable && h('td', { class: 'tick' }, tick),
      shown().map((col) => {
        const i = index[col.name];
        const changed = update && col.name in update.values;
        const v = changed ? update.values[col.name] : row[i];
        const fk = fks[col.name];
        let td;
        if (fk && v !== null && !changed) {
          td = h('td', { class: 'fk' }, h('a', { href: '#', onclick: (e) => { e.preventDefault(); fk(cellText(v)); } }, cellText(v)));
        } else {
          td = cell(v, col);
        }
        if (changed) td.classList.add('changed');
        if (!locked && !deleted && !info[col.name]?.generated && !info[col.name]?.locked) {
          td.dataset.edit = id + col.name;
          td.title = 'Double-click to edit';
          td.ondblclick = async () => {
            let current = v;
            // Long values are shortened in the grid: load the whole one first.
            if (current !== null && typeof current === 'object') {
              try {
                const full = await api('row', { ...target(r), key: id });
                current = full.rows[0][full.columns.findIndex((x) => x.name === col.name)];
              } catch (e) { return fail(e); }
            }
            editor(td, col, current, (value) => {
              if (value === undefined) return;
              const u = p.updates.get(id) || { key, values: {} };
              if (value === row[i]) delete u.values[col.name];
              else u.values[col.name] = value;
              Object.keys(u.values).length ? p.updates.set(id, u) : p.updates.delete(id);
            });
          };
        }
        return td;
      }));
  }

  function newRow(values, n) {
    return h('tr', { class: 'added' },
      editable || writable ? h('td', { class: 'tick' }, h('button', { class: 'icon', title: 'Discard this record', onclick: () => { p.inserts.splice(n, 1); draw(); } }, icon('close'))) : null,
      shown().map((col) => {
        const set = col.name in values;
        const td = set ? cell(values[col.name], col) : h('td', { class: 'null' }, info[col.name]?.default ? 'default' : 'NULL');
        if (!info[col.name]?.generated) {
          td.dataset.edit = 'new' + n + col.name;
          td.ondblclick = () => editor(td, col, values[col.name], (value) => {
            if (value !== undefined) values[col.name] = value;
          });
        }
        return td;
      }));
  }

  function draw() {
    const columns = shown();
    const all = h('input', {
      type: 'checkbox',
      onchange: (e) => {
        selected.clear();
        if (e.target.checked) data.rows.forEach((row) => selected.add(JSON.stringify(keyOf(row))));
        draw();
      },
    });
    all.checked = data.rows.length > 0 && selected.size === data.rows.length;
    const { scrollTop, scrollLeft } = holder;
    holder.replaceChildren(h('table', null,
      h('thead', null, h('tr', null,
        writable && h('th', { class: 'tick' }, editable && all),
        columns.map((c) => h('th', {
          class: engine().sort ? 'sortable' : '',
          onclick: () => {
            if (!engine().sort) return;
            b.dir = b.sort === c.name && b.dir === 'asc' ? 'desc' : 'asc';
            b.sort = c.name;
            page(0);
          },
        }, data.pk.includes(c.name) && icon('key'), c.name, b.sort === c.name && icon(b.dir === 'desc' ? 'sortDown' : 'up'),
        h('small', null, c.type))))),
      h('tbody', null, p.inserts.map(newRow), data.rows.map(existingRow))));
    Object.assign(holder, { scrollTop, scrollLeft });
    toolbar();
  }

  // ----- toolbar -----

  async function save() {
    error.hidden = true;
    const changes = [
      ...[...p.deletes.values()].map((key) => ({ action: 'delete', key })),
      ...[...p.updates.values()].map((u) => ({ action: 'update', key: u.key, values: u.values })),
      ...p.inserts.map((values) => ({ action: 'insert', values })),
    ];
    try {
      await api('change', null, { ...target(r), changes });
      saved();
    } catch (e) {
      // Some servers cannot undo a batch: forget the edits that were saved, so
      // that saving again does not repeat them.
      const ids = [...p.deletes.keys()].map((id) => [p.deletes, id]).concat([...p.updates.keys()].map((id) => [p.updates, id]));
      const applied = new Set(e.applied);
      ids.forEach(([map, id], i) => applied.has(i) && map.delete(id));
      p.inserts = p.inserts.filter((_, i) => !applied.has(ids.length + i));
      if (applied.size) { state.failed = e; await render(); } else fail(e);
    }
  }

  function saved() {
    delete state.pending[tableKey(r)];
    delete state.struct[tableKey(r)];
    return render();
  }

  // Documents have fields the grid does not show, so they can be edited whole.
  function editDocument(id) {
    const text = h('textarea', { class: 'doc', spellcheck: 'false' });
    const note = h('div', { class: 'error', hidden: true });
    const submit = async () => {
      const change = id ? { action: 'replace', key: JSON.parse(id), doc: text.value } : { action: 'insert', doc: text.value };
      try {
        await api('change', null, { ...target(r), changes: [change] });
        $('#dialog').close();
        delete state.struct[tableKey(r)];
        await render();
      } catch (e) { note.textContent = e.message; note.hidden = false; }
    };
    text.value = '{\n  \n}';
    const open = () => dialog(id ? 'Edit document' : 'New document', text, note,
      h('div', { class: 'row' }, h('button', { class: 'primary', onclick: submit }, 'Save'),
        h('span', { class: 'muted' }, 'Accepts ObjectId("…"), ISODate("…") and NumberLong(…).')));
    if (!id) return open();
    api('row', { ...target(r), key: id }).then((full) => { text.value = full.doc; open(); }).catch(fail);
  }

  function toolbar() {
    const n = changeCount(p);
    actions.replaceChildren(...[
      writable && h('button', { onclick: () => { p.inserts.unshift({}); draw(); holder.scrollTop = 0; } }, icon('plus'), 'Add record'),
      writable && engine().documents && !selected.size && h('button', { onclick: () => editDocument() }, icon('plus'), 'Add JSON'),
      engine().documents && selected.size === 1 && h('button', { onclick: () => editDocument([...selected][0]) }, 'Edit JSON'),
      selected.size > 0 && h('button', {
        class: 'danger',
        onclick: () => {
          for (const id of selected) { p.deletes.set(id, JSON.parse(id)); p.updates.delete(id); }
          selected.clear();
          draw();
        },
      }, icon('trash'), `Delete ${selected.size}`),
      selected.size > 0 && h('button', {
        onclick: () => {
          for (const row of data.rows) {
            if (!selected.has(JSON.stringify(keyOf(row)))) continue;
            const copy = {};
            data.columns.forEach((c, i) => {
              const def = info[c.name] || {};
              const auto = def.identity || (def.locked && def.default) || def.generated || /^nextval\(/.test(def.default || '');
              if (!auto && typeof row[i] !== 'object') copy[c.name] = row[i];
              else if (!auto && row[i] === null) copy[c.name] = null;
            });
            p.inserts.push(copy);
          }
          selected.clear();
          draw();
        },
      }, icon('copy'), 'Duplicate'),
      n > 0 && h('button', { class: 'primary', onclick: save }, `Save ${n} change${n > 1 ? 's' : ''}`),
      n > 0 && h('button', { onclick: () => { delete state.pending[tableKey(r)]; render(); } }, 'Discard'),
    ].filter(Boolean));
  }

  const page = (offset) => { b.offset = Math.max(0, offset); render(); };

  const search = h('input', { type: 'search', placeholder: 'Search rows', value: b.search });
  search.onkeydown = (e) => { if (e.key === 'Enter') { b.search = search.value; page(0); } };
  search.onsearch = () => { if (search.value !== b.search) { b.search = search.value; page(0); } };

  const panel = h('div', { class: 'panel', hidden: true });
  const toggle = (name, build) => () => {
    const open = panel.dataset.name !== name || panel.hidden;
    panel.hidden = !open;
    panel.dataset.name = name;
    if (open) panel.replaceChildren(build());
  };

  const filterForm = () => {
    const rows = h('div');
    const fields = [];
    const add = (f = { column: data.columns[0].name, op: '=', value: '' }) => {
      const column = h('select', null, data.columns.map((c) => h('option', { value: c.name, selected: c.name === f.column }, c.name)));
      const op = h('select', null, engine().ops.map((o) => h('option', { value: o, selected: o === f.op }, o)));
      const value = h('input', { type: 'text', value: f.value, placeholder: 'value' });
      const field = { column, op, value };
      const line = h('div', { class: 'row' }, column, op, value,
        h('button', { type: 'button', class: 'icon', onclick: () => { fields.splice(fields.indexOf(field), 1); line.remove(); } }, icon('close')));
      fields.push(field);
      rows.append(line);
    };
    (b.filters.length ? b.filters : [undefined]).forEach((f) => add(f));
    return h('form', {
      onsubmit: (e) => {
        e.preventDefault();
        b.filters = fields.map((f) => ({ column: f.column.value, op: f.op.value, value: f.value.value }));
        page(0);
      },
    }, rows, h('div', { class: 'row' },
      h('button', { type: 'button', onclick: () => add() }, icon('plus'), 'Condition'),
      h('button', { class: 'primary', type: 'submit' }, 'Apply'),
      h('button', { type: 'button', onclick: () => { b.filters = []; page(0); } }, 'Clear')));
  };

  const columnList = () => h('div', { class: 'columns' }, data.columns.map((c) => h('label', null,
    h('input', {
      type: 'checkbox', checked: !b.hidden.has(c.name),
      onchange: (e) => { e.target.checked ? b.hidden.delete(c.name) : b.hidden.add(c.name); draw(); },
    }), ' ' + c.name)));

  const total = data.total === null ? 'many' : data.exact ? data.total.toLocaleString() : data.capped ? 'over 100,000' : '~' + data.total.toLocaleString();
  const last = data.offset + data.rows.length;

  draw();
  if (state.failed) { fail(state.failed); state.failed = null; }
  return [
    h('div', { class: 'bar' },
      engine().ops && h('button', { onclick: toggle('filters', filterForm) }, icon('filter'), b.filters.length ? `Filters (${b.filters.length})` : 'Filters'),
      h('button', { onclick: toggle('columns', columnList) }, icon('columns'), 'Columns'),
      engine().search && search,
      actions,
      h('div', { class: 'row pager' },
      h('span', { class: 'muted' }, `${data.rows.length ? `${data.offset + 1}–${last}` : '0'} of ${total} · ${data.ms} ms`),
      h('select', { onchange: (e) => { b.limit = Number(e.target.value); page(0); } },
        [25, 50, 100, 250, 500].map((n) => h('option', { value: n, selected: n === b.limit }, `${n} rows`))),
      h('button', { disabled: b.offset === 0, onclick: () => page(b.offset - b.limit), title: 'Previous page' }, icon('left')),
      h('button', { disabled: !data.more, onclick: () => page(b.offset + b.limit), title: 'Next page' }, icon('right')),
      h('button', { title: 'Reload', onclick: () => render() }, icon('refresh')))),
    panel,
    error,
    data.note && h('div', { class: 'bar muted' }, data.note),
    writable && !editable && h('div', { class: 'bar muted' }, 'No primary key: records can be added, but not edited or deleted here. Use the ' + engine().lang + ' tab.'),
    holder,
  ];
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
        s.indexes.map((i) => [i.name, i.def, bytes(i.size), String(i.scans ?? '')]), [1])),
      section('Constraints', s.constraints, () => objectTable(['Name', 'Definition'], s.constraints.map((c) => [c.name, c.def]), [1])),
      section('Referenced by', s.referencedBy, () => objectTable(['Table', 'Constraint', 'Definition'],
        s.referencedBy.map((c) => [c.from, c.name, c.def]), [2])));
  },

  async Info(r) {
    const s = await structure(r);
    const size = (k) => k.endsWith('Bytes');
    return h('div', { class: 'scroll pad' },
      h('h3', null, 'Storage and activity'),
      objectTable(['Property', 'Value'], (Array.isArray(s.stats) ? s.stats : Object.entries(s.stats)).map(([k, v]) => [k, v == null ? '—' : size(k) ? bytes(v) : String(v)])),
      section('Privileges', s.privileges, () => objectTable(['Role', 'Privileges'], s.privileges.map((p) => [p.grantee, p.privileges]), [1])));
  },

  async Definition(r) {
    const text = await api('definition', r.kind === 'function' || r.kind === 'type'
      ? { ...target(r), oid: r.name } : target(r));
    return h('div', { class: 'scroll pad' }, h('pre', null, text));
  },

  Export(r) {
    const b = browseState(r);
    const link = (format) => h('a', { href: '/api/export?' + new URLSearchParams({ ...rowParams(r, b), format }), download: '' },
      h('button', null, `Download ${format.toUpperCase()}`));
    return h('div', { class: 'pad' },
      h('p', null, b.filters.length || b.search ? 'Exports the rows matching your current search.' : 'Exports every row.'),
      h('div', { class: 'row' }, link('csv'), link('json')));
  },

  SQL(r) {
    const q = engine().quote;
    const quote = (s) => (engine().id === 'mongodb' ? JSON.stringify(s) : q + s.replaceAll(q, q + q) + q);
    const template = engine().template && ['table', 'view', 'matview', 'foreign', 'sequence'].includes(r.kind)
      ? engine().template.replace(/\{(schema|table)\}/g, (_, part) => quote(part === 'schema' ? r.schema : r.name)) : null;
    const editor = h('textarea', { id: 'sql', spellcheck: 'false' });
    editor.value = state.sql;
    const out = h('div', { class: 'scroll' });
    const status = h('span', { class: 'muted' });
    let result = null;
    const history = () => JSON.parse(localStorage.getItem(storeKey('history')) || '[]');
    const past = h('select', { onchange: () => { if (past.value) { editor.value = history()[past.value]; editor.oninput(); } past.value = ''; } });
    const listHistory = () => past.replaceChildren(h('option', { value: '' }, 'History'),
      ...history().map((q, i) => h('option', { value: i }, q.replace(/\s+/g, ' ').slice(0, 80))));

    const run = async (explain = '') => {
      // Run the selection if there is one.
      const sql = editor.value.slice(editor.selectionStart, editor.selectionEnd).trim() || editor.value.trim();
      if (!sql) return;
      status.textContent = 'Running…';
      try {
        const d = await api('query', null, { db: r.db, sql, explain });
        localStorage.setItem(storeKey('history'), JSON.stringify([sql, ...history().filter((q) => q !== sql)].slice(0, 50)));
        listHistory();
        result = d.columns ? d : null;
        download.disabled = !result;
        status.textContent = `${d.command} · ${d.ms} ms${d.truncated ? ' · showing first 1,000 rows' : ''}`;
        if (!d.columns) out.replaceChildren(h('div', { class: 'pad muted' }, 'Done.'));
        else if (explain && d.columns.length === 1) out.replaceChildren(h('pre', { class: 'pad' }, d.rows.map((row) => cellText(row[0])).join('\n')));
        else out.replaceChildren(grid(d.columns, d.rows));
        // The statement may have changed tables.
        const reload = /^[SC]QL$/.test(engine().lang) ? /\b(create|alter|drop)\b/i.test(sql) : true;
        if (!explain && state.info.write && reload) { state.struct = {}; await loadTree(); }
      } catch (e) {
        status.textContent = '';
        out.replaceChildren(h('div', { class: 'error' }, e.message));
      }
    };

    const download = h('button', {
      disabled: true,
      onclick: () => {
        const esc = (v) => (v === null ? '' : /[",\n\r]/.test(cellText(v)) ? '"' + cellText(v).replaceAll('"', '""') + '"' : cellText(v));
        const csv = [result.columns.map((c) => esc(c.name)), ...result.rows.map((row) => row.map(esc))].map((l) => l.join(',')).join('\n');
        h('a', { href: URL.createObjectURL(new Blob([csv], { type: 'text/csv' })), download: 'result.csv' }).click();
      },
    }, icon('download'), 'CSV');
    listHistory();
    editor.oninput = () => { state.sql = editor.value; localStorage.setItem(storeKey('sql'), state.sql); };
    editor.onkeydown = (e) => { if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) { e.preventDefault(); run(); } };
    return [
      editor,
      h('div', { class: 'bar' },
        h('button', { class: 'primary', onclick: () => run() }, icon('play'), 'Run', h('kbd', null, '⌘ Enter')),
        (engine().explain || []).map((name) => h('button', { onclick: () => run(name) }, name)),
        past,
        template && h('button', { onclick: () => { editor.value = template; editor.oninput(); run(); } }, `Query ${r.name}`),
        download,
        h('span', { class: 'grow' }), status),
      engine().hint && h('div', { class: 'hint muted' }, engine().hint),
      out,
    ];
  },

  Overview(r) {
    const s = state.tree.find((x) => x.name === r.schema);
    if (!s) throw new Error('Schema not found');
    const link = (t) => h('a', { href: href({ ...r, kind: 'table', name: t.name, tab: 'browse' }) }, t.name);
    const tables = [...(s.tables || [])].sort((a, b) => (b.size || 0) - (a.size || 0));
    const sized = tables.some((t) => t.size != null);
    const label = engine().groups[0].label;
    return h('div', { class: 'scroll pad' },
      h('p', { class: 'muted' }, `${tables.length} ${label.toLowerCase()}` + (sized ? ` · ${bytes(tables.reduce((n, t) => n + (t.size || 0), 0))} (largest first)` : '')),
      objectTable([label, 'Rows (estimate)', 'Size'], tables.map((t) => [
        link(t), t.rows == null ? '—' : t.rows >= 0 ? t.rows.toLocaleString() : 'not analyzed', t.partitioned ? 'partitioned' : bytes(t.size),
      ])));
  },

  Diagram,
};

// ---------- schema diagram ----------

// Long type names would push the column's name out of the card.
const shortType = (t) => t.replace(/^"(.*)"$/, '$1').replace('character varying', 'varchar').replace('double precision', 'double')
  .replace(/^(timestamp|time)(\(\d\))? without time zone/, '$1$2').replace(/^(timestamp|time)(\(\d\))? with time zone/, '$1tz$2');

async function Diagram(r) {
  const key = JSON.stringify(['diagram', r.db, r.schema]);
  const d = await (state.struct[key] ||= api('diagram', { db: r.db, schema: r.schema }).catch((e) => { delete state.struct[key]; throw e; }));
  if (!d.tables.length) return h('div', { class: 'pad muted' }, 'No tables in this schema.');
  const large = d.tables.length > 25;
  if (r.at ? r.at !== 'all' : large) return SchemaMap({ ...r, tab: 'diagram' }, d);
  // In a large schema, links that most tables have show only on hover.
  const shared = large ? schemaMap(d).shared : new Set();

  // Put referenced tables to the left of the tables that point at them.
  const level = Object.fromEntries(d.tables.map((t) => [t.name, 0]));
  for (let pass = 0; pass < 6; pass++) {
    for (const l of d.links) {
      if (l.from !== l.to) level[l.from] = Math.max(level[l.from], Math.min(level[l.to] + 1, 6));
    }
  }
  const linked = new Set(d.links.flatMap((l) => [l.from, l.to]));

  const canvas = h('div', { class: 'diagram' });
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  canvas.append(svg);

  const cards = {};
  const columns = [];
  let col = -1, y = 0, previous = null;
  const ordered = [...d.tables].sort((a, b) =>
    (linked.has(b.name) - linked.has(a.name)) || level[a.name] - level[b.name] || a.name.localeCompare(b.name));
  for (const t of ordered) {
    const height = 30 + t.columns.length * 19;
    const group = linked.has(t.name) ? level[t.name] : 'loose';
    if (group !== previous || y + height > 1400) { col++; y = 16; previous = group; }
    const el = h('div', { class: 'card', style: `left:${16 + col * 290}px;top:${y}px` },
      h('h4', { title: 'Drag to move, double-click to browse' }, t.name),
      t.columns.map((c) => h('div', { class: [c.pk && 'pk', c.fk && 'fk'].filter(Boolean).join(' '), 'data-col': c.name },
        h('span', { title: c.name }, c.name), h('span', { title: c.type }, shortType(c.type)))));
    cards[t.name] = el;
    columns.push(el);
    y += height + 18;
  }
  canvas.append(...columns);

  const paths = d.links.map((l) => {
    const p = document.createElementNS('http://www.w3.org/2000/svg', 'path');
    if (shared.has(l.to)) p.classList.add('quiet');
    svg.append(p);
    return { ...l, p };
  });

  const draw = () => {
    for (const { from, to, column, p } of paths) {
      const a = cards[from], b = cards[to];
      const right = a.offsetLeft > b.offsetLeft;
      const x1 = a.offsetLeft + (right ? 0 : a.offsetWidth);
      const x2 = b.offsetLeft + (right ? b.offsetWidth : 0);
      // Start at the foreign key column, end at the referenced table's title.
      const fk = [...a.children].find((el) => el.dataset.col === column);
      const y1 = a.offsetTop + (fk ? fk.offsetTop + 10 : 14), y2 = b.offsetTop + 14;
      const bend = right ? -60 : 60;
      p.setAttribute('d', `M${x1},${y1} C${x1 + bend},${y1} ${x2 - bend},${y2} ${x2},${y2}`);
    }
    const w = Math.max(...columns.map((c) => c.offsetLeft + c.offsetWidth)) + 40;
    const height = Math.max(...columns.map((c) => c.offsetTop + c.offsetHeight)) + 40;
    canvas.style.width = w + 'px';
    canvas.style.height = height + 'px';
  };

  for (const [name, el] of Object.entries(cards)) {
    el.onmouseenter = () => paths.forEach((l) => l.p.classList.toggle('hot', l.from === name || l.to === name));
    el.onmouseleave = () => paths.forEach((l) => l.p.classList.remove('hot'));
    const title = el.firstChild;
    title.ondblclick = () => go({ kind: 'table', name, tab: 'browse' });
    title.onpointerdown = (e) => {
      const dx = e.clientX - el.offsetLeft, dy = e.clientY - el.offsetTop;
      title.setPointerCapture(e.pointerId);
      title.onpointermove = (m) => {
        el.style.left = Math.max(0, m.clientX - dx) + 'px';
        el.style.top = Math.max(0, m.clientY - dy) + 'px';
        draw();
      };
      title.onpointerup = () => { title.onpointermove = null; };
    };
  }

  // Cards can only be measured once they are in the page.
  requestAnimationFrame(draw);
  const bar = d.tables.length > 12 && h('div', { class: 'bar' },
    h('span', { class: 'muted' }, shared.size ? `Point at a table to see its links to ${[...shared].join(', ')}` : ''),
    h('span', { class: 'grow' }), h('button', { onclick: () => go({ at: 'map' }) }, 'Show map'));
  return [bar, h('div', { class: 'scroll' }, canvas)];
}

// ---------- start ----------

async function start() {
  state.info = await api('info');
  state.sql = localStorage.getItem(storeKey('sql')) || engine().starter;
  const mode = $('#mode');
  mode.textContent = state.info.write ? 'WRITE' : 'READ-ONLY';
  mode.className = state.info.write ? 'write' : '';
  $('#database').replaceChildren(...state.info.databases.map((d) => h('option', { value: d }, d)));
  $('#database').onchange = (e) => go({ db: e.target.value, schema: '', kind: '', name: '', tab: '' });
  $('#find').oninput = renderTree;
  $('#refresh').replaceChildren(icon('refresh'));
  $('#refresh').onclick = () => { state.treeDb = null; state.struct = {}; render(); };
  window.onbeforeunload = () => (Object.values(state.pending).some(changeCount) ? true : undefined);
  window.onhashchange = () => { $('#dialog').close(); render(); };
  if (!location.hash) {
    history.replaceState(null, '', href({ db: state.info.current, schema: engine().defaultSchema }));
  }
  render();
}

start().catch((e) => $('#view').replaceChildren(h('div', { class: 'error' }, e.message)));
