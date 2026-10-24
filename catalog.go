package main

// Catalog queries. Each returns exactly one JSON value.

const sqlInfo = `select json_build_object(
  'version', current_setting('server_version'),
  'user', current_user,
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
