'use strict';

// Stands in for the pgpeek program on the demo page. It answers the same
// requests as sqldb.go and sqlite.go, from a SQLite database held in the page.
(() => {
  const NAME = 'shop.db', CELL = 300, ROWS = 1000, COUNT = 100000;
  const network = window.fetch.bind(window);
  const objects = `select name, type from pragma_table_list
    where schema = 'main' and type <> 'shadow' and name not like 'sqlite|_%' escape '|' order by name`;

  const opening = (async () => {
    const [SQL, file] = await Promise.all([
      initSqlJs({ locateFile: (f) => 'lib/' + f }),
      network(NAME).then((r) => { if (!r.ok) throw new Error('The sample database could not be loaded'); return r.arrayBuffer(); }),
    ]);
    const db = new SQL.Database(new Uint8Array(file));
    db.run('pragma foreign_keys = on');
    return db;
  })();
  opening.catch(() => {}); // reported by the first request
  let db;

  // ---------- helpers ----------

  const quote = (name) => '"' + name.replaceAll('"', '""') + '"';
  const cell = (col) => `case typeof(${col}) when 'blob' then '0x' || hex(${col}) else cast(${col} as text) end`;
  const utf8 = new TextEncoder(), text8 = new TextDecoder();

  const show = (v) => (v == null ? null : v instanceof Uint8Array ? '0x' + [...v].map((b) => b.toString(16).padStart(2, '0')).join('').toUpperCase() : String(v));
  function clip(v, limit) {
    if (v === null || !limit) return v;
    const b = utf8.encode(v);
    if (b.length <= limit) return v;
    let end = limit;
    while (end > 0 && (b[end] & 0xc0) === 0x80) end--;
    return { v: text8.decode(b.subarray(0, end)), n: b.length };
  }

  function select(sql, args = []) {
    const q = db.prepare(sql, args);
    try {
      const rows = [];
      while (q.step()) rows.push(q.get().map(show));
      return rows;
    } finally { q.free(); }
  }

  function fieldsOf(table) {
    const rows = select('select name, type, "notnull", dflt_value, pk, hidden from pragma_table_xinfo(?) where hidden <> 1 order by cid', [table]);
    if (!rows.length) throw new Error('no such table: ' + table);
    const pk = rows.filter((r) => +r[4] > 0).sort((a, b) => a[4] - b[4]).map((r) => r[0]);
    const fields = rows.map(([name, type, notnull, def, , hidden]) => ({
      name, type, notnull: notnull !== '0', default: def, identity: pk.length === 1 && pk[0] === name && /^integer$/i.test(type),
      generated: hidden !== '0', locked: false, enum: null, comment: '',
    }));
    return { fields, pk };
  }

  // Untyped columns keep each value's own type; the others convert text themselves.
  const typeless = (type) => type === '' || /^any$|blob/i.test(type);
  const number = /^-?(0|[1-9]\d*)(\.\d+)?([eE][-+]?\d+)?$/;
  const store = (f, v) => (v !== null && typeless(f.type) && number.test(v) ? Number(v) : v);
  const equals = (f, col) => (typeless(f.type) ? cell(col) : col) + ' = ?';

  function clauses(q, fields, pk) {
    const conds = [], args = [], by = [];
    for (const f of JSON.parse(q.filters || '[]')) {
      const field = fields.find((x) => x.name === f.column);
      const op = { '=': '=', '!=': '<>', '<': '<', '>': '>', '<=': '<=', '>=': '>=', like: 'like', 'is null': 'is null', 'is not null': 'is not null' }[f.op];
      if (!field || !op) throw new Error(`bad filter on "${f.column}"`);
      const col = 't.' + quote(f.column);
      if (op.startsWith('is ')) { conds.push(`${col} ${op}`); continue; }
      conds.push(op === 'like' ? cell(col) + ' like ?' : op === '=' ? equals(field, col) : `${col} ${op} ?`);
      args.push(op === 'like' || op === '=' ? f.value : store(field, f.value));
    }
    if (q.search) {
      conds.push('(' + fields.map((f) => cell('t.' + quote(f.name)) + " like ? escape '|'").join(' or ') + ')');
      for (const _ of fields) args.push('%' + q.search.replace(/[|%_]/g, '|$&') + '%');
    }
    if (fields.some((f) => f.name === q.sort)) by.push('t.' + quote(q.sort) + (q.dir === 'desc' ? ' desc' : ' asc'));
    for (const name of pk) if (name !== q.sort) by.push('t.' + quote(name));
    return { where: conds.length ? ' where ' + conds.join(' and ') : '', order: by.length ? ' order by ' + by.join(', ') : '', args };
  }

  const list = (fields) => fields.map((f) => cell('t.' + quote(f.name)) + ' as ' + quote(f.name)).join(', ');
  const from = (table) => ` from main.${quote(table)} t`;
  const columns = (fields) => fields.map(({ name, type }) => ({ name, type }));

  function byKey(fields, pk, key) {
    if (!pk.length) throw new Error('this table has no primary key, so a single row cannot be identified');
    return {
      where: ' where ' + pk.map((name) => {
        if (key[name] == null) throw new Error(`missing key column "${name}"`);
        return equals(fields.find((f) => f.name === name), quote(name));
      }).join(' and '),
      args: pk.map((name) => key[name]),
    };
  }

  // ---------- requests ----------

  function keysOf(table) {
    const fks = [];
    let last;
    for (const [id, to, col, ref] of select('select id, "table", "from", "to" from pragma_foreign_key_list(?) order by id, seq', [table])) {
      if (id !== last) { fks.push({ columns: [], schema: 'main', table: to, refColumns: [] }); last = id; }
      fks.at(-1).columns.push(col);
      if (ref) fks.at(-1).refColumns.push(ref);
    }
    for (const f of fks) if (!f.refColumns.length) f.refColumns = fieldsOf(f.table).pk;
    return fks;
  }

  const get = {
    info: () => ({
      product: 'SQLite', version: select('select sqlite_version()')[0][0], user: '', host: 'this page', current: NAME, databases: [NAME],
      tables: select("select 1 from sqlite_master where type = 'table' and name not like 'sqlite|_%' escape '|'").length, write: true,
      engine: {
        id: 'sqlite', lang: 'SQL',
        groups: [{ key: 'tables', label: 'Tables', kind: 'table' }, { key: 'views', label: 'Views', kind: 'view' }, { key: 'triggers', label: 'Triggers', kind: 'trigger' }],
        tabs: { '': ['Overview', 'Diagram', 'SQL'], table: ['Browse', 'Structure', 'SQL', 'Export', 'Definition', 'Info'], trigger: ['Definition', 'SQL'], view: ['Browse', 'Structure', 'SQL', 'Export', 'Definition'] },
        editable: ['table'], ops: ['=', '!=', '<', '>', '<=', '>=', 'like', 'is null', 'is not null'], search: true, sort: true, booleans: false, documents: false,
        explain: ['Explain'], template: 'select * from {table} limit 100;', quote: '"', hint: '', defaultSchema: 'main', sizes: false,
        starter: 'select r.name as artist, sum(i.quantity) as sold\nfrom order_items i\njoin albums a on a.id = i.album_id\njoin artists r on r.id = a.artist_id\ngroup by r.name\norder by sold desc;',
      },
    }),

    tree() {
      const all = select(objects), triggers = select("select name from sqlite_master where type = 'trigger' order by name");
      const pick = (view) => all.filter((o) => (o[1] === 'view') === view).map(([name]) => ({ name }));
      return [{
        name: 'main', tables: pick(false), ...(pick(true).length && { views: pick(true) }),
        ...(triggers.length && { triggers: triggers.map(([name]) => ({ name })) }),
      }];
    },

    rows(q) {
      const start = performance.now(), limit = +q.limit || 50, offset = +q.offset || 0;
      const { fields, pk } = fieldsOf(q.table);
      const { where, order, args } = clauses(q, fields, pk);
      const rows = select(`select ${list(fields)}${from(q.table)}${where}${order} limit ${limit} offset ${offset}`, args);
      const total = +select(`select count(*) from (select 1${from(q.table)}${where} limit ${COUNT + 1})`, args)[0][0];
      const exact = total <= COUNT;
      return {
        columns: columns(fields), rows: rows.map((r) => r.map((v) => clip(v, CELL))), pk, total, exact, capped: !exact,
        more: exact ? offset + rows.length < total : rows.length === limit, offset, limit, ms: Math.round(performance.now() - start),
      };
    },

    row(q) {
      const { fields, pk } = fieldsOf(q.table);
      const { where, args } = byKey(fields, pk, JSON.parse(q.key));
      const rows = select(`select ${list(fields)}${from(q.table)}${where}`, args);
      if (!rows.length) throw new Error('row not found');
      return { columns: columns(fields).map((c) => ({ ...c, type: '' })), rows, command: '', truncated: false, ms: 0 };
    },

    structure(q) {
      const { fields, pk } = fieldsOf(q.table);
      const fks = keysOf(q.table);
      const indexes = select(`select l.name, l.origin,
          (select group_concat(coalesce(name, '<expression>'), ', ') from pragma_index_info(l.name)),
          (select sql from sqlite_master where type = 'index' and name = l.name)
        from pragma_index_list(?) l order by l.name`, [q.table])
        .map(([name, origin, cols, sql]) => ({ name, def: sql || `${{ pk: 'PRIMARY KEY', u: 'UNIQUE' }[origin]} (${cols})`, size: null }));
      const referencedBy = select(`select m.name, group_concat(f."from", ', '), group_concat(coalesce(f."to", ''), ', ')
          from sqlite_master m, pragma_foreign_key_list(m.name) f
         where m.type = 'table' and lower(f."table") = lower(?) group by m.name, f.id`, [q.table])
        .map(([name, cols, refs]) => ({ name: '', from: name, def: `FOREIGN KEY (${cols}) REFERENCES ${q.table} (${refs})` }));
      const pragma = (name) => select('pragma ' + name)[0][0];
      const page = +pragma('page_size');
      return {
        columns: fields, pk, indexes, fks, referencedBy, privileges: [],
        constraints: fks.map((f) => ({ name: 'foreign key', def: `FOREIGN KEY (${f.columns.join(', ')}) REFERENCES ${f.table} (${f.refColumns.join(', ')})` })),
        stats: [['file', NAME], ['databaseBytes', page * pragma('page_count')], ['freeBytes', page * pragma('freelist_count')], ['pageBytes', page],
          ['journalMode', pragma('journal_mode')], ['encoding', pragma('encoding')]],
      };
    },

    diagram() {
      const tables = select(objects).filter((o) => o[1] === 'table').map(([name]) => {
        const { fields, pk } = fieldsOf(name), fks = keysOf(name);
        return { name, fks, columns: fields.map((f) => ({ name: f.name, type: f.type, pk: pk.includes(f.name), fk: fks.some((k) => k.columns.includes(f.name)) })) };
      });
      return {
        tables: tables.map(({ name, columns }) => ({ name, columns })),
        links: tables.flatMap((t) => t.fks.map((k) => ({ from: t.name, to: k.table, column: k.columns[0] }))),
      };
    },

    definition: (q) => select("select sql from sqlite_master where name = ? and type in ('table', 'view', 'trigger')", [q.table])[0][0] + ';',
  };

  function apply(table, fields, pk, { action, key, values = {} }) {
    const set = fields.filter((f) => f.name in values);
    const args = set.map((f) => store(f, values[f.name]));
    const rel = 'main.' + quote(table), names = set.map((f) => quote(f.name));
    let sql = `insert into ${rel} ` + (set.length ? `(${names.join(', ')}) values (${names.map(() => '?').join(', ')})` : 'default values');
    if (action !== 'insert') {
      const at = byKey(fields, pk, key);
      if (action === 'update' && !set.length) return;
      sql = (action === 'delete' ? `delete from ${rel}` : `update ${rel} set ${names.map((n) => n + ' = ?').join(', ')}`) + at.where;
      args.splice(action === 'delete' ? 0 : args.length, action === 'delete' ? args.length : 0, ...at.args);
    }
    db.run(sql, args);
    if (db.getRowsModified() !== 1) throw new Error(`expected to change 1 row, would change ${db.getRowsModified()}`);
  }

  const post = {
    change({ table, changes }) {
      const { fields, pk } = fieldsOf(table);
      db.run('begin immediate');
      try {
        for (const c of changes) {
          try { apply(table, fields, pk, c); } catch (e) { throw new Error(`could not ${c.action} row, nothing was saved: ${e.message}`); }
        }
        db.run('commit');
      } catch (e) {
        db.run('rollback');
        throw e;
      }
      return { ok: true };
    },

    query({ sql, explain }) {
      const start = performance.now(), changed = () => +select('select total_changes()')[0][0], before = changed();
      let out = { columns: null, rows: [], truncated: false };
      try {
        for (const q of db.iterateStatements(explain ? 'explain query plan ' + sql : sql)) {
          const names = q.getColumnNames(), types = names.map(() => ''), rows = [];
          let truncated = false;
          while (q.step()) {
            if (rows.length === ROWS) { truncated = true; continue; }
            const values = q.get();
            values.forEach((v, i) => { types[i] ||= typeof v === 'number' ? (Number.isInteger(v) ? 'integer' : 'real') : v === null ? '' : v instanceof Uint8Array ? 'blob' : 'text'; });
            rows.push(values.map((v) => clip(show(v), CELL * 10)));
          }
          if (names.length) out = { columns: names.map((name, i) => ({ name, type: types[i] })), rows, truncated };
        }
      } finally {
        try { db.run('rollback'); } catch { /* no transaction was left open */ }
        db.run('pragma foreign_keys = on');
      }
      out.command = out.columns ? `${out.rows.length} rows` : `OK · ${changed() - before} rows affected`;
      out.ms = Math.round(performance.now() - start);
      if (explain) {
        const depth = { 0: 0 };
        out.rows = out.rows.map(([id, parent, , detail]) => { const d = depth[parent] ?? 0; depth[id] = d + 1; return ['  '.repeat(d) + detail]; });
        Object.assign(out, { columns: [{ name: 'plan', type: 'text' }], command: 'Plan' });
      }
      return out;
    },
  };

  window.fetch = async (url, options = {}) => {
    const u = new URL(url, location.href);
    if (!u.pathname.startsWith('/api/')) return network(url, options);
    const name = u.pathname.slice(5);
    try {
      db ||= await opening;
      const out = options.body ? post[name](JSON.parse(options.body)) : get[name](Object.fromEntries(u.searchParams));
      return Response.json(out);
    } catch (e) {
      return Response.json({ error: e.message }, { status: 400 });
    }
  };

  // Export links point at the program, so build the file here instead.
  document.addEventListener('click', (e) => {
    const a = e.target.closest?.('a[href^="/api/export"]');
    if (!a) return;
    e.preventDefault();
    const q = Object.fromEntries(new URL(a.href).searchParams);
    const { fields, pk } = fieldsOf(q.table);
    const { where, order, args } = clauses(q, fields, pk);
    const rows = select(`select ${list(fields)}${from(q.table)}${where}${order}`, args);
    const json = q.format === 'json';
    const numeric = (f, v) => /^(tiny|small|medium|big)?int|^(integer|real|double|float|decimal|numeric)/i.test(f.type) && number.test(v);
    const csv = (v) => (v === null ? '' : /[",\r\n]|^\s/.test(v) ? '"' + v.replaceAll('"', '""') + '"' : v);
    const body = json
      ? '[' + rows.map((r) => '{' + r.map((v, i) => JSON.stringify(fields[i].name) + ':' + (v !== null && numeric(fields[i], v) ? v : JSON.stringify(v))).join(',') + '}').join(',\n') + ']\n'
      : [fields.map((f) => f.name), ...rows].map((r) => r.map(csv).join(',')).join('\n') + '\n';
    const file = URL.createObjectURL(new Blob([body], { type: json ? 'application/json' : 'text/csv' }));
    Object.assign(document.createElement('a'), { href: file, download: `${q.table}.${q.format}` }).click();
    setTimeout(() => URL.revokeObjectURL(file), 10000);
  });

  if (!location.hash) history.replaceState(null, '', `#/${NAME}/main/table/albums/browse`);
})();
