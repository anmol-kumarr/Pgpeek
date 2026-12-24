package main

// PostgreSQL catalog queries. Each returns exactly one JSON value.

const sqlInfo = `select json_build_object(
  'version', current_setting('server_version'),
  'user', current_user,
  'tables', (select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace
              where c.relkind in ('r', 'p') and not c.relispartition
                and n.nspname not in ('pg_catalog', 'information_schema')),
  'databases', (select coalesce(json_agg(datname order by datname), '[]')
                  from pg_database
                 where datallowconn and not datistemplate
                   and has_database_privilege(datname, 'CONNECT')))`

// The whole tree for one database in a single round trip.
const sqlTree = `
with ns as (
  select oid, nspname from pg_namespace
   where nspname !~ '^pg_(toast|temp)' and nspname not in ('pg_catalog', 'information_schema')
     and has_schema_privilege(oid, 'USAGE')
), rel as (
  select c.relnamespace, c.relkind, c.relname,
         json_build_object('name', c.relname,
           'rows', case when c.relkind in ('r', 'm') then c.reltuples::bigint end,
           'size', case when c.relkind in ('r', 'm') then pg_total_relation_size(c.oid) end,
           'partitioned', c.relkind = 'p') as j
    from pg_class c join ns on ns.oid = c.relnamespace
   where c.relkind in ('r', 'p', 'v', 'm', 'f', 'S') and not c.relispartition
)
select coalesce(json_agg(json_build_object(
  'name', ns.nspname,
  'tables', (select coalesce(json_agg(j order by relname), '[]') from rel where relnamespace = ns.oid and relkind in ('r', 'p')),
  'views', (select coalesce(json_agg(j order by relname), '[]') from rel where relnamespace = ns.oid and relkind = 'v'),
  'matviews', (select coalesce(json_agg(j order by relname), '[]') from rel where relnamespace = ns.oid and relkind = 'm'),
  'foreign', (select coalesce(json_agg(j order by relname), '[]') from rel where relnamespace = ns.oid and relkind = 'f'),
  'sequences', (select coalesce(json_agg(j order by relname), '[]') from rel where relnamespace = ns.oid and relkind = 'S'),
  'functions', (select coalesce(json_agg(json_build_object('name', p.proname, 'oid', p.oid::text,
                    'args', pg_get_function_identity_arguments(p.oid)) order by p.proname), '[]')
                  from pg_proc p where p.pronamespace = ns.oid and p.prokind in ('f', 'p')
                   and not exists (select 1 from pg_depend d where d.objid = p.oid and d.deptype = 'e')),
  'types', (select coalesce(json_agg(json_build_object('name', t.typname, 'oid', t.oid::text) order by t.typname), '[]')
              from pg_type t where t.typnamespace = ns.oid and t.typtype in ('e', 'd', 'c', 'r')
               and (t.typrelid = 0 or exists (select 1 from pg_class c where c.oid = t.typrelid and c.relkind = 'c'))
               and not exists (select 1 from pg_depend d where d.objid = t.oid and d.deptype = 'e'))
) order by ns.nspname <> 'public', ns.nspname), '[]')
from ns`

// $1 is a quoted, schema-qualified relation name.
const sqlStructure = `
with t as (select $1::text::regclass as oid)
select json_build_object(
 'columns', (select coalesce(json_agg(json_build_object(
      'name', a.attname, 'type', format_type(a.atttypid, a.atttypmod), 'notnull', a.attnotnull,
      'default', pg_get_expr(d.adbin, d.adrelid),
      'identity', a.attidentity <> '', 'generated', a.attgenerated <> '',
      'enum', (select json_agg(enumlabel order by enumsortorder) from pg_enum where enumtypid = a.atttypid),
      'comment', col_description(a.attrelid, a.attnum)) order by a.attnum), '[]')
    from pg_attribute a left join pg_attrdef d on d.adrelid = a.attrelid and d.adnum = a.attnum, t
   where a.attrelid = t.oid and a.attnum > 0 and not a.attisdropped),
 'pk', (select coalesce(json_agg(a.attname order by k.ord), '[]')
    from t, pg_index i, unnest(i.indkey::int2[]) with ordinality k(attnum, ord), pg_attribute a
   where i.indrelid = t.oid and i.indisprimary and a.attrelid = t.oid and a.attnum = k.attnum),
 'indexes', (select coalesce(json_agg(json_build_object('name', c.relname, 'def', pg_get_indexdef(i.indexrelid),
      'size', pg_relation_size(i.indexrelid), 'scans', pg_stat_get_numscans(i.indexrelid)) order by c.relname), '[]')
    from pg_index i join pg_class c on c.oid = i.indexrelid, t where i.indrelid = t.oid),
 'constraints', (select coalesce(json_agg(json_build_object('name', conname, 'def', pg_get_constraintdef(c.oid)) order by contype, conname), '[]')
    from pg_constraint c, t where c.conrelid = t.oid and c.contype <> 'n'),
 'fks', (select coalesce(json_agg(json_build_object(
      'columns', (select json_agg(attname order by k.ord) from unnest(c.conkey) with ordinality k(n, ord) join pg_attribute on attrelid = c.conrelid and attnum = k.n),
      'schema', n.nspname, 'table', r.relname,
      'refColumns', (select json_agg(attname order by k.ord) from unnest(c.confkey) with ordinality k(n, ord) join pg_attribute on attrelid = c.confrelid and attnum = k.n))), '[]')
    from pg_constraint c join pg_class r on r.oid = c.confrelid join pg_namespace n on n.oid = r.relnamespace, t
   where c.conrelid = t.oid and c.contype = 'f'),
 'referencedBy', (select coalesce(json_agg(json_build_object('name', conname, 'from', conrelid::regclass::text, 'def', pg_get_constraintdef(c.oid))), '[]')
    from pg_constraint c, t where c.confrelid = t.oid and c.contype = 'f'),
 'privileges', (select coalesce(json_agg(json_build_object('grantee', grantee, 'privileges', p)), '[]') from (
      select coalesce(nullif(pg_get_userbyid(x.grantee), 'unknown (OID=0)'), 'PUBLIC') as grantee,
             string_agg(x.privilege_type, ', ' order by x.privilege_type) as p
        from t, pg_class c, aclexplode(coalesce(c.relacl, acldefault('r', c.relowner))) x
       where c.oid = t.oid group by x.grantee) g),
 'stats', (select json_build_object('owner', pg_get_userbyid(c.relowner), 'estimatedRows', c.reltuples::bigint,
      'tableBytes', pg_table_size(c.oid), 'indexBytes', pg_indexes_size(c.oid), 'totalBytes', pg_total_relation_size(c.oid),
      'liveTuples', s.n_live_tup, 'deadTuples', s.n_dead_tup, 'seqScans', s.seq_scan, 'indexScans', s.idx_scan,
      'lastVacuum', greatest(s.last_vacuum, s.last_autovacuum), 'lastAnalyze', greatest(s.last_analyze, s.last_autoanalyze))
    from t join pg_class c on c.oid = t.oid left join pg_stat_all_tables s on s.relid = c.oid))`

// Schema diagram: every table with its columns and foreign keys.
const sqlDiagram = `
with rel as (
  select c.oid, c.relname from pg_class c join pg_namespace n on n.oid = c.relnamespace
   where n.nspname = $1 and c.relkind in ('r', 'p') and not c.relispartition
)
select json_build_object(
 'tables', (select coalesce(json_agg(json_build_object('name', rel.relname, 'columns',
      (select coalesce(json_agg(json_build_object('name', a.attname, 'type', format_type(a.atttypid, a.atttypmod),
          'pk', exists (select 1 from pg_index i where i.indrelid = rel.oid and i.indisprimary and a.attnum = any(i.indkey::int2[])),
          'fk', exists (select 1 from pg_constraint k where k.conrelid = rel.oid and k.contype = 'f' and a.attnum = any(k.conkey))
        ) order by a.attnum), '[]')
         from pg_attribute a where a.attrelid = rel.oid and a.attnum > 0 and not a.attisdropped)) order by rel.relname), '[]') from rel),
 'links', (select coalesce(json_agg(json_build_object('from', a.relname, 'to', b.relname,
      'column', (select attname from pg_attribute where attrelid = a.oid and attnum = k.conkey[1]))), '[]')
    from pg_constraint k join rel a on a.oid = k.conrelid join rel b on b.oid = k.confrelid where k.contype = 'f'))`

const sqlViewDef = `select to_json(case c.relkind when 'v' then 'CREATE VIEW ' else 'CREATE MATERIALIZED VIEW ' end
  || $1::text || E' AS\n' || pg_get_viewdef(c.oid, true))
  from pg_class c where c.oid = $1::text::regclass`

const sqlFunctionDef = `select to_json(pg_get_functiondef($1::text::oid))`

const sqlTypeDef = `select to_json(case t.typtype
  when 'e' then 'CREATE TYPE ' || t.oid::regtype || ' AS ENUM (' ||
      (select string_agg(quote_literal(enumlabel), ', ' order by enumsortorder) from pg_enum where enumtypid = t.oid) || ');'
  when 'd' then 'CREATE DOMAIN ' || t.oid::regtype || ' AS ' || format_type(t.typbasetype, t.typtypmod) ||
      case when t.typnotnull then ' NOT NULL' else '' end ||
      coalesce((select string_agg(' ' || pg_get_constraintdef(oid), '') from pg_constraint where contypid = t.oid), '') || ';'
  when 'c' then 'CREATE TYPE ' || t.oid::regtype || E' AS (\n' ||
      (select string_agg('  ' || quote_ident(attname) || ' ' || format_type(atttypid, atttypmod), E',\n' order by attnum)
         from pg_attribute where attrelid = t.typrelid and attnum > 0 and not attisdropped) || E'\n);'
  else 'Range type ' || t.oid::regtype
  end) from pg_type t where t.oid = $1::text::oid`
