-- 003_v0_2.sql — quotas, relation targets, per-column sort, field indexes, deferred usage.
-- Applied by Ensure on top of 001+002, or as the tail of the full script. Idempotent:
-- everything is CREATE OR REPLACE / IF NOT EXISTS, and no function changes its signature,
-- so re-running 002 and then this file always ends in the same state.
--
-- Errors raised here: MD003 type_mismatch, MD005 quota, MD006 not_found, MD007 bad_spec.

-- ---------------------------------------------------------------------------
-- Typed values
-- ---------------------------------------------------------------------------

-- text → date/timestamptz casts depend on the session's DateStyle and TimeZone, so Postgres
-- refuses them in an index, and rightly: two sessions could disagree about a stored value.
-- These helpers pin both settings (UTC, month before day). The unambiguous ISO spellings
-- skip the SET, which costs more than the cast itself.
CREATE OR REPLACE FUNCTION {{schema}}._parse_date(v text) RETURNS date
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE SET DateStyle = 'ISO, MDY' SET TimeZone = 'UTC' AS $$
BEGIN RETURN v::date; END $$;

CREATE OR REPLACE FUNCTION {{schema}}._parse_timestamptz(v text) RETURNS timestamptz
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE SET DateStyle = 'ISO, MDY' SET TimeZone = 'UTC' AS $$
BEGIN RETURN v::timestamptz; END $$;

CREATE OR REPLACE FUNCTION {{schema}}._to_date(v text) RETURNS date
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
BEGIN
  IF v ~ '^\d{4}-\d{2}-\d{2}$' THEN RETURN v::date; END IF;
  RETURN {{schema}}._parse_date(v);
END $$;

CREATE OR REPLACE FUNCTION {{schema}}._to_timestamptz(v text) RETURNS timestamptz
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
BEGIN
  IF v ~ '^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}(:?\d{2})?)$' THEN
    RETURN v::timestamptz;
  END IF;
  RETURN {{schema}}._parse_timestamptz(v);
END $$;

-- Postgres also reads "today" and friends, whose meaning changes from day to day. They are
-- refused on write, and a field that already holds one cannot be indexed.
CREATE OR REPLACE FUNCTION {{schema}}._is_relative_date(v text) RETURNS boolean
LANGUAGE sql IMMUTABLE AS $$ SELECT v ~* '\m(now|today|tomorrow|yesterday)\M' $$;

-- Whether a string is a value of the type. 'uuid' is accepted next to the field types.
CREATE OR REPLACE FUNCTION {{schema}}._castable(v text, ftype text) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  CASE ftype
    WHEN 'number'   THEN PERFORM v::numeric;
    WHEN 'boolean'  THEN PERFORM v::boolean;
    WHEN 'date'     THEN PERFORM {{schema}}._to_date(v);
    WHEN 'datetime' THEN PERFORM {{schema}}._to_timestamptz(v);
    WHEN 'uuid'     THEN PERFORM v::uuid;
    ELSE NULL;
  END CASE;
  RETURN true;
EXCEPTION WHEN data_exception THEN  -- the whole class 22
  RETURN false;
END $$;

-- As in 002, with the date types going through the helpers above. Field indexes are built
-- on exactly these expressions (see indexExpr in index.go); change them together.
CREATE OR REPLACE FUNCTION {{schema}}._fexpr(fname text, ftype text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE ftype
    WHEN 'number'        THEN format('(r.data->>%L)::numeric', fname)
    WHEN 'boolean'       THEN format('(r.data->>%L)::boolean', fname)
    WHEN 'date'          THEN format('{{schema}}._to_date(r.data->>%L)', fname)
    WHEN 'datetime'      THEN format('{{schema}}._to_timestamptz(r.data->>%L)', fname)
    WHEN 'json'          THEN format('r.data->%L', fname)
    WHEN 'relation_many' THEN format('r.data->%L', fname)
    ELSE                      format('r.data->>%L', fname)
  END
$$;

CREATE OR REPLACE FUNCTION {{schema}}._cast(expr text, ftype text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE ftype
    WHEN 'number'   THEN format('(%s)::numeric', expr)
    WHEN 'boolean'  THEN format('(%s)::boolean', expr)
    WHEN 'date'     THEN format('{{schema}}._to_date(%s)', expr)
    WHEN 'datetime' THEN format('{{schema}}._to_timestamptz(%s)', expr)
    ELSE expr
  END
$$;

CREATE OR REPLACE FUNCTION {{schema}}._validate_doc(doc jsonb, fields jsonb) RETURNS void
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE k text; v jsonb; ftype text; jt text; ok boolean;
BEGIN
  IF jsonb_typeof(doc) <> 'object' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'document must be an object';
  END IF;
  FOR k, v IN SELECT * FROM jsonb_each(doc) LOOP
    ftype := {{schema}}._field_type(fields, k);
    jt := jsonb_typeof(v);
    IF jt = 'null' THEN CONTINUE; END IF;
    IF (ftype = 'text'          AND jt <> 'string')
    OR (ftype = 'number'        AND jt <> 'number')
    OR (ftype = 'boolean'       AND jt <> 'boolean')
    OR (ftype IN ('date','datetime','relation') AND jt <> 'string')
    OR (ftype = 'relation_many' AND jt <> 'array') THEN
      RAISE EXCEPTION USING ERRCODE = 'MD003',
        MESSAGE = format('field %s expects %s, got %s', k, ftype, jt);
    END IF;
    ok := CASE
      WHEN ftype IN ('date','datetime') THEN
        NOT {{schema}}._is_relative_date(v#>>'{}') AND {{schema}}._castable(v#>>'{}', ftype)
      WHEN ftype = 'relation' THEN {{schema}}._castable(v#>>'{}', 'uuid')
      WHEN ftype = 'relation_many' THEN
        (SELECT coalesce(bool_and({{schema}}._castable(e, 'uuid')), true) FROM jsonb_array_elements_text(v) e)
      ELSE true END;
    IF NOT ok THEN
      RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('field %s: invalid %s value', k, ftype);
    END IF;
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- Quotas: databases.settings.max_records and .max_bytes
-- ---------------------------------------------------------------------------

-- A limit from the settings, or NULL when absent or not a positive bigint.
CREATE OR REPLACE FUNCTION {{schema}}._quota(settings jsonb, key text) RETURNS bigint
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE n numeric;
BEGIN
  IF jsonb_typeof(settings->key) IS DISTINCT FROM 'number' THEN RETURN NULL; END IF;
  n := (settings->>key)::numeric;
  IF n <> trunc(n) OR n < 1 OR n > 9223372036854775807 THEN RETURN NULL; END IF;
  RETURN n::bigint;
END $$;

CREATE OR REPLACE FUNCTION {{schema}}._check_settings() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE k text;
BEGIN
  IF jsonb_typeof(NEW.settings) <> 'object' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'settings must be an object';
  END IF;
  FOREACH k IN ARRAY ARRAY['max_records', 'max_bytes'] LOOP
    IF NEW.settings ? k AND {{schema}}._quota(NEW.settings, k) IS NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('settings.%s must be a positive integer', k);
    END IF;
  END LOOP;
  RETURN NEW;
END $$;

CREATE OR REPLACE TRIGGER check_settings BEFORE INSERT OR UPDATE OF settings ON {{schema}}.databases
  FOR EACH ROW EXECUTE FUNCTION {{schema}}._check_settings();

-- Live totals, counted exactly as snapshot_usage() counts them: pg_column_size of the
-- stored data column, so after compression, without row headers or indexes.
CREATE OR REPLACE FUNCTION {{schema}}._measure(dbid uuid, OUT records bigint, OUT bytes bigint)
LANGUAGE sql STABLE AS $$
  SELECT count(*), coalesce(sum(pg_column_size(r.data)), 0)::bigint
    FROM {{schema}}.records r JOIN {{schema}}.collections c ON c.id = r.collection_id
   WHERE c.database_id = dbid
$$;

CREATE OR REPLACE FUNCTION {{schema}}.database_stats(dbid uuid) RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY INVOKER AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM {{schema}}.databases WHERE id = dbid) THEN
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'database not found';
  END IF;
  RETURN (SELECT to_jsonb(m) FROM {{schema}}._measure(dbid) m);
END $$;

-- Writers to a limited database queue on its row before touching any record. Taking the
-- lock first (rather than in the trigger below) keeps the lock order the same as
-- DeleteDatabase's: database, then its children.
CREATE OR REPLACE FUNCTION {{schema}}._lock_quota(dbid uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM {{schema}}.databases d WHERE d.id = dbid AND d.settings ?| ARRAY['max_records', 'max_bytes']) THEN
    PERFORM 1 FROM {{schema}}.databases d WHERE d.id = dbid FOR UPDATE;
  END IF;
END $$;

-- The check itself is a statement trigger so that insert_records, update_record, field
-- renames and direct table writes (PostgREST) all pass through one place. Only growth is
-- refused: a database over a lowered limit can still be read, trimmed and deleted from.
CREATE OR REPLACE FUNCTION {{schema}}._enforce_quota() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
  dbid uuid; conf jsonb; max_r bigint; max_b bigint;
  old_n bigint; old_b bigint; new_n bigint; new_b bigint; total record;
BEGIN
  FOR dbid IN
    SELECT d.id FROM {{schema}}.databases d
     WHERE d.settings ?| ARRAY['max_records', 'max_bytes']
       AND d.id IN (SELECT c.database_id FROM {{schema}}.collections c WHERE c.id IN (SELECT n.collection_id FROM new_rows n))
     ORDER BY d.id
  LOOP
    SELECT d.settings INTO conf FROM {{schema}}.databases d WHERE d.id = dbid FOR UPDATE;
    max_r := {{schema}}._quota(conf, 'max_records');
    max_b := {{schema}}._quota(conf, 'max_bytes');
    IF max_r IS NULL AND max_b IS NULL THEN CONTINUE; END IF;
    -- Holding the lock is not enough under a snapshot older than the lock: the previous
    -- holder's rows would be invisible and the total too low.
    IF current_setting('transaction_isolation') NOT IN ('read committed', 'read uncommitted') THEN
      RAISE EXCEPTION USING ERRCODE = 'feature_not_supported',
        MESSAGE = 'writes to a database with a quota require READ COMMITTED isolation';
    END IF;

    IF TG_OP = 'UPDATE' THEN
      SELECT count(*), coalesce(sum(pg_column_size(o.data)), 0) INTO old_n, old_b
        FROM old_rows o WHERE o.collection_id IN (SELECT c.id FROM {{schema}}.collections c WHERE c.database_id = dbid);
      -- new_rows holds the values before compression; the table has what is really stored.
      SELECT count(*), coalesce(sum(pg_column_size(r.data)), 0) INTO new_n, new_b
        FROM new_rows n JOIN {{schema}}.records r ON r.id = n.id
       WHERE n.collection_id IN (SELECT c.id FROM {{schema}}.collections c WHERE c.database_id = dbid);
      IF new_n <= old_n THEN max_r := NULL; END IF;
      IF new_b <= old_b THEN max_b := NULL; END IF;
      IF max_r IS NULL AND max_b IS NULL THEN CONTINUE; END IF;
    END IF;

    total := {{schema}}._measure(dbid);
    IF total.records > max_r THEN
      RAISE EXCEPTION USING ERRCODE = 'MD005', MESSAGE = format('database is limited to max_records %s', max_r);
    END IF;
    IF total.bytes > max_b THEN
      RAISE EXCEPTION USING ERRCODE = 'MD005', MESSAGE = format('database is limited to max_bytes %s', max_b);
    END IF;
  END LOOP;
  RETURN NULL;
END $$;

CREATE OR REPLACE TRIGGER quota_insert AFTER INSERT ON {{schema}}.records
  REFERENCING NEW TABLE AS new_rows
  FOR EACH STATEMENT EXECUTE FUNCTION {{schema}}._enforce_quota();
CREATE OR REPLACE TRIGGER quota_update AFTER UPDATE ON {{schema}}.records
  REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
  FOR EACH STATEMENT EXECUTE FUNCTION {{schema}}._enforce_quota();

-- ---------------------------------------------------------------------------
-- Relation targets: fields.options.collection
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION {{schema}}._has_target(options jsonb) RETURNS boolean
LANGUAGE sql IMMUTABLE AS $$ SELECT coalesce(jsonb_typeof(options->'collection') <> 'null', false) $$;

-- The declared target, or NULL when it is not a uuid (v0.1 stored anything).
CREATE OR REPLACE FUNCTION {{schema}}._target(options jsonb) RETURNS uuid
LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN jsonb_typeof(options->'collection') = 'string' AND {{schema}}._castable(options->>'collection', 'uuid')
              THEN (options->>'collection')::uuid END
$$;

CREATE OR REPLACE FUNCTION {{schema}}._check_relation_field() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE dbid uuid;
BEGIN
  IF NEW.type NOT IN ('relation', 'relation_many') OR jsonb_typeof(NEW.options) = 'null' THEN RETURN NEW; END IF;
  IF jsonb_typeof(NEW.options) <> 'object' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'relation options must be an object';
  END IF;
  IF NOT {{schema}}._has_target(NEW.options) THEN RETURN NEW; END IF;
  IF {{schema}}._target(NEW.options) IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'options.collection must be a collection uuid';
  END IF;
  SELECT c.database_id INTO dbid FROM {{schema}}.collections c
   WHERE c.id = NEW.collection_id AND c.tenant_id = NEW.tenant_id;
  IF NOT FOUND THEN RETURN NEW; END IF;  -- the foreign key reports this one
  -- tenant_id is compared explicitly because the admin role is not subject to RLS.
  IF NOT EXISTS (SELECT 1 FROM {{schema}}.collections c
                  WHERE c.id = {{schema}}._target(NEW.options) AND c.database_id = dbid AND c.tenant_id = NEW.tenant_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'options.collection: no such collection in this database';
  END IF;
  RETURN NEW;
END $$;

CREATE OR REPLACE TRIGGER check_relation BEFORE INSERT OR UPDATE ON {{schema}}.fields
  FOR EACH ROW EXECUTE FUNCTION {{schema}}._check_relation_field();

-- Every id a document puts in a relation with a declared target must be a record of that
-- collection, visible to the caller. A record elsewhere is reported like a missing one, so
-- the error does not reveal that it exists. Expects documents that passed _validate_doc.
CREATE OR REPLACE FUNCTION {{schema}}._check_relations(docs jsonb, fields jsonb) RETURNS void
LANGUAGE plpgsql STABLE AS $$
DECLARE fname text; f jsonb; refs uuid[]; missing uuid;
BEGIN
  FOR fname, f IN SELECT * FROM jsonb_each(fields) LOOP
    IF f->>'type' NOT IN ('relation', 'relation_many') OR NOT {{schema}}._has_target(f->'options') THEN CONTINUE; END IF;
    SELECT array_agg(DISTINCT e.id::uuid) INTO refs
      FROM jsonb_array_elements(docs) d,
           jsonb_array_elements_text(CASE jsonb_typeof(d->fname)
             WHEN 'array'  THEN d->fname
             WHEN 'string' THEN jsonb_build_array(d->fname)
             ELSE '[]'::jsonb END) AS e(id)
     WHERE e.id IS NOT NULL;
    IF refs IS NULL THEN CONTINUE; END IF;
    IF {{schema}}._target(f->'options') IS NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('field %s: options.collection is not a collection uuid', fname);
    END IF;
    SELECT u.id INTO missing FROM unnest(refs) AS u(id)
     WHERE NOT EXISTS (SELECT 1 FROM {{schema}}.records x
                        WHERE x.id = u.id AND x.collection_id = {{schema}}._target(f->'options'))
     LIMIT 1;
    IF FOUND THEN
      RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = format('field %s: no record %s in the target collection', fname, missing);
    END IF;
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- Field indexes
-- ---------------------------------------------------------------------------

-- What Tenant.CreateIndex was asked for. Only the admin role writes here: DropIndex acts on
-- these rows with DDL rights, so a tenant must not be able to forge one. The physical index
-- name is derived from the row in Go and never stored.
CREATE TABLE IF NOT EXISTS {{schema}}.field_indexes (
  field_id       uuid        PRIMARY KEY REFERENCES {{schema}}.fields(id) ON DELETE CASCADE,
  collection_id  uuid        NOT NULL,
  tenant_id      text        NOT NULL,
  field_name     text        NOT NULL,
  field_type     text        NOT NULL,
  ready          boolean     NOT NULL DEFAULT false,  -- false while building or dropping
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS field_indexes_collection_idx ON {{schema}}.field_indexes (collection_id);
CREATE INDEX IF NOT EXISTS field_indexes_tenant_idx     ON {{schema}}.field_indexes (tenant_id);
ALTER TABLE {{schema}}.field_indexes ENABLE ROW LEVEL SECURITY;
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_policies
                 WHERE schemaname = '{{schema}}' AND tablename = 'field_indexes' AND policyname = 'tenant_isolation') THEN
    CREATE POLICY tenant_isolation ON {{schema}}.field_indexes
      USING (tenant_id = {{schema}}.current_tenant())
      WITH CHECK (tenant_id = {{schema}}.current_tenant());
  END IF;
END $$;

-- An index cast to the old type would refuse values of the new one, so the index goes
-- first. The Go API recognises CONSTRAINT, drops the index and retries. AFTER, so that a
-- change which fails for any other reason fails before costing the index.
CREATE OR REPLACE FUNCTION {{schema}}._guard_indexed_field() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM {{schema}}.field_indexes i WHERE i.field_id = OLD.id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', CONSTRAINT = 'field_indexes',
      MESSAGE = format('field %s is indexed; drop its index first', OLD.name);
  END IF;
  RETURN NULL;
END $$;

CREATE OR REPLACE TRIGGER guard_indexed AFTER UPDATE ON {{schema}}.fields
  FOR EACH ROW
  WHEN (OLD.name IS DISTINCT FROM NEW.name OR OLD.type IS DISTINCT FROM NEW.type OR OLD.collection_id IS DISTINCT FROM NEW.collection_id)
  EXECUTE FUNCTION {{schema}}._guard_indexed_field();

-- The conditions of a filter that an index can answer and that every match must satisfy:
-- comparisons on indexed fields at the top level or under $and. Returns an array of filters.
CREATE OR REPLACE FUNCTION {{schema}}._indexable(f jsonb, indexed jsonb) RETURNS jsonb
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE k text; v jsonb; op text; ov jsonb; item jsonb; conds jsonb := '[]'::jsonb;
BEGIN
  IF jsonb_typeof(f) IS DISTINCT FROM 'object' THEN RETURN conds; END IF;
  FOR k, v IN SELECT * FROM jsonb_each(f) LOOP
    IF k = '$and' AND jsonb_typeof(v) = 'array' THEN
      FOR item IN SELECT * FROM jsonb_array_elements(v) LOOP
        conds := conds || {{schema}}._indexable(item, indexed);
      END LOOP;
    ELSIF indexed ? k THEN
      IF jsonb_typeof(v) <> 'object' THEN v := jsonb_build_object('$eq', v); END IF;
      FOR op, ov IN SELECT * FROM jsonb_each(v) LOOP
        IF (op IN ('$eq', '$gt', '$gte', '$lt', '$lte') AND jsonb_typeof(ov) IN ('string', 'number', 'boolean'))
        OR (op = '$in' AND jsonb_typeof(ov) = 'array') THEN
          conds := conds || jsonb_build_array(jsonb_build_object(k, jsonb_build_object(op, ov)));
        END IF;
      END LOOP;
    END IF;
  END LOOP;
  RETURN conds;
END $$;

-- Ids that satisfy the indexable part of a filter, or NULL when no index applies or too
-- many rows match for the detour to pay off.
--
-- This is the only SECURITY DEFINER function, and it exists because of RLS: Postgres will
-- not evaluate a condition that is not leakproof (->> and the casts are not) before the
-- policy, so for a tenant role such a condition can never be an index condition. Here the
-- owner reads without the policy and applies the same rule itself. It is safe to call with
-- any argument: the tenant comes from current_tenant() and is matched in every query, the
-- filter is compiled by _filter_sql like any other, and only ids of the tenant's own rows
-- come back. query() re-applies the whole filter to them under RLS.
--
-- random_page_cost: Postgres does not use the statistics of a partial index, guesses that
-- a range matches a third of the rows and then likes reading the whole collection better.
-- Free page reads leave rows visited as the only cost, and the LIMIT bounds how many
-- pages a wrong guess can read.
CREATE OR REPLACE FUNCTION {{schema}}._index_candidates(cid uuid, filter jsonb) RETURNS uuid[]
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp SET random_page_cost = 0 AS $$
DECLARE tenant text := {{schema}}.current_tenant(); indexed jsonb; conds jsonb; fsql jsonb; ids uuid[]; cap constant int := 5000;
BEGIN
  IF tenant IS NULL THEN RETURN NULL; END IF;
  SELECT jsonb_object_agg(i.field_name, jsonb_build_object('type', i.field_type)) INTO indexed
    FROM {{schema}}.field_indexes i WHERE i.collection_id = cid AND i.tenant_id = tenant AND i.ready;
  IF indexed IS NULL THEN RETURN NULL; END IF;
  conds := {{schema}}._indexable(filter, indexed);
  IF conds = '[]'::jsonb THEN RETURN NULL; END IF;
  fsql := {{schema}}._filter_sql(jsonb_build_object('$and', conds), indexed, '[]'::jsonb);
  EXECUTE format('SELECT coalesce(array_agg(q.id), ''{}'') FROM (
                    SELECT r.id FROM {{schema}}.records r
                     WHERE r.collection_id = %L AND r.tenant_id = %L AND (%s) LIMIT %s) q',
                 cid, tenant, fsql->>'sql', cap + 1)
    INTO ids USING fsql->'params';
  IF cardinality(ids) > cap THEN RETURN NULL; END IF;
  RETURN ids;
END $$;

-- ---------------------------------------------------------------------------
-- Usage counters
-- ---------------------------------------------------------------------------

-- Go callers set multidb.defer_usage: the numbers are handed back in a transaction-local
-- setting and Store adds them up in memory. Everyone else is recorded here and now.
CREATE OR REPLACE FUNCTION {{schema}}._bump_usage(dbid uuid, tenant text, reads int, writes int, rows_out int) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('multidb.defer_usage', true) = 'on' THEN
    PERFORM set_config('multidb.usage_delta', jsonb_build_object('database_id', dbid, 'day', current_date,
      'reads', reads, 'writes', writes, 'rows_out', rows_out)::text, true);
    RETURN;
  END IF;
  INSERT INTO {{schema}}.usage_daily AS u (database_id, tenant_id, day, reads, writes, rows_out)
  VALUES (dbid, tenant, current_date, _bump_usage.reads, _bump_usage.writes, _bump_usage.rows_out)
  ON CONFLICT ON CONSTRAINT usage_daily_pkey DO UPDATE
    SET reads = u.reads + EXCLUDED.reads, writes = u.writes + EXCLUDED.writes, rows_out = u.rows_out + EXCLUDED.rows_out;
END $$;

-- Store accumulated deltas, as the tenant they belong to. A database deleted since then
-- takes its usage with it. The databases are locked before usage_daily, the order writers
-- to a limited database use, so the two cannot deadlock.
CREATE OR REPLACE FUNCTION {{schema}}._flush_usage(deltas jsonb) RETURNS void
LANGUAGE plpgsql SECURITY INVOKER AS $$
BEGIN
  PERFORM 1 FROM {{schema}}.databases d
    WHERE d.id IN (SELECT (e->>'database_id')::uuid FROM jsonb_array_elements(deltas) e)
    ORDER BY d.id FOR KEY SHARE;
  INSERT INTO {{schema}}.usage_daily AS u (database_id, tenant_id, day, reads, writes, rows_out)
  SELECT d.id, d.tenant_id, (e->>'day')::date,
         sum((e->>'reads')::bigint), sum((e->>'writes')::bigint), sum((e->>'rows_out')::bigint)
    FROM jsonb_array_elements(deltas) e JOIN {{schema}}.databases d ON d.id = (e->>'database_id')::uuid
   GROUP BY 1, 2, 3 ORDER BY 1, 3
  ON CONFLICT (database_id, day) DO UPDATE
    SET reads = u.reads + EXCLUDED.reads, writes = u.writes + EXCLUDED.writes, rows_out = u.rows_out + EXCLUDED.rows_out;
END $$;

-- ---------------------------------------------------------------------------
-- query(spec)
-- ---------------------------------------------------------------------------
-- As in 002, plus: a direction per sort column, cursors that carry their sort, expand
-- confined to the declared target, and field indexes for the filter.
CREATE OR REPLACE FUNCTION {{schema}}.query(spec jsonb) RETURNS jsonb
LANGUAGE plpgsql SECURITY INVOKER AS $$
DECLARE
  cid uuid; meta record; fields jsonb;
  params jsonb := '[]'::jsonb; fsql jsonb; where_sql text; ids uuid[];
  max_limit int := coalesce(nullif(current_setting('multidb.max_limit', true), ''), '1000')::int;
  max_groups int := coalesce(nullif(current_setting('multidb.max_groups', true), ''), '10000')::int;
  stmt_timeout text := nullif(current_setting('multidb.statement_timeout', true), '');
  lim int; sort_items jsonb; s jsonb; dir text; ftype text; n_sort int; i int; j int; idx int;
  -- One entry per ORDER BY column; the last is always the row id.
  sort_exprs text[] := '{}'; sort_types text[] := '{}'; sort_dirs text[] := '{}'; sort_sig jsonb := '[]'::jsonb;
  order_sql text; vexpr text; cur jsonb; cursor_vals jsonb; cursor_sql text := ''; ks_parts text[] := '{}'; eqs text := '';
  expand_items jsonb; e text; ename text; eopts jsonb; target_sql text; expand_sql text := '';
  group_items jsonb; agg_items jsonb; g text; aname text; aspec jsonb; afn text; afield text;
  group_exprs text[] := '{}'; sel_pairs text[] := '{}'; group_count bigint;
  sql text; rows jsonb; n int; next_cursor jsonb; t0 timestamptz := clock_timestamp();
BEGIN
  IF coalesce((spec->>'v')::int, 0) <> 1 THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'unsupported spec version';
  END IF;
  BEGIN
    cid := (spec->>'collection')::uuid;
  EXCEPTION WHEN invalid_text_representation THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'collection must be a uuid';
  END;
  IF cid IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'collection is required';
  END IF;
  meta := {{schema}}._fields_for(cid);
  fields := meta.fields;

  -- The Go side sets statement_timeout itself; this is for callers that have no Go side.
  IF stmt_timeout IS NOT NULL THEN
    EXECUTE format('SET LOCAL statement_timeout = %L', stmt_timeout);
  END IF;

  -- WHERE
  fsql := {{schema}}._filter_sql(spec->'filter', fields, params);
  params := fsql->'params';
  where_sql := format('r.collection_id = %L AND (%s)', cid, fsql->>'sql');

  -- LIMIT
  lim := coalesce((spec->>'limit')::int, 50);
  IF lim < 1 OR lim > max_limit THEN
    RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('limit must be between 1 and %s', max_limit);
  END IF;

  -- Narrow to the rows a field index found, when one applies. Only ever an extra
  -- condition: the full filter above still decides.
  ids := {{schema}}._index_candidates(cid, spec->'filter');
  IF ids IS NOT NULL THEN
    where_sql := where_sql || ' AND r.id = ANY ($2)';
  END IF;

  -- ===== Aggregate mode =====
  group_items := spec->'groupBy';
  agg_items := spec->'aggregate';
  IF group_items IS NOT NULL OR agg_items IS NOT NULL THEN
    IF group_items IS NOT NULL THEN
      FOR g IN SELECT * FROM jsonb_array_elements_text(group_items) LOOP
        ftype := {{schema}}._field_type(fields, g);
        group_exprs := group_exprs || {{schema}}._fexpr(g, ftype);
        sel_pairs := sel_pairs || format('%s AS %I', {{schema}}._fexpr(g, ftype), g);
      END LOOP;
    END IF;
    FOR aname, aspec IN SELECT * FROM jsonb_each(coalesce(agg_items, '{}'::jsonb)) LOOP
      IF jsonb_typeof(aspec) <> 'object' OR (SELECT count(*) FROM jsonb_object_keys(aspec)) <> 1 THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('aggregate %s must be {fn: field}', aname);
      END IF;
      SELECT key, value #>> '{}' INTO afn, afield FROM jsonb_each(aspec) LIMIT 1;
      IF afn = 'count' AND afield = '*' THEN
        sel_pairs := sel_pairs || format('count(*) AS %I', aname);
        CONTINUE;
      END IF;
      ftype := {{schema}}._field_type(fields, afield);
      IF afn IN ('sum','avg') AND ftype <> 'number' THEN
        RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('%s requires a number field', afn);
      END IF;
      sel_pairs := sel_pairs || CASE afn
        WHEN 'sum' THEN format('sum(%s) AS %I', {{schema}}._fexpr(afield, ftype), aname)
        WHEN 'avg' THEN format('avg(%s) AS %I', {{schema}}._fexpr(afield, ftype), aname)
        WHEN 'min' THEN format('min(%s) AS %I', {{schema}}._fexpr(afield, ftype), aname)
        WHEN 'max' THEN format('max(%s) AS %I', {{schema}}._fexpr(afield, ftype), aname)
        WHEN 'count' THEN format('count(%s) AS %I', {{schema}}._fexpr(afield, ftype), aname)
        WHEN 'countDistinct' THEN format('count(DISTINCT %s) AS %I', {{schema}}._fexpr(afield, ftype), aname)
        ELSE NULL END;
      IF sel_pairs[array_length(sel_pairs, 1)] IS NULL THEN
        RAISE EXCEPTION USING ERRCODE = 'MD002', MESSAGE = format('unknown aggregate %s', afn);
      END IF;
    END LOOP;

    -- Cardinality guard before the real aggregate.
    IF array_length(group_exprs, 1) > 0 THEN
      EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM {{schema}}.records r WHERE %s GROUP BY %s LIMIT %s) g',
                     where_sql, array_to_string(group_exprs, ', '), max_groups + 1)
        INTO group_count USING params, ids;
      IF group_count > max_groups THEN
        RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('groupBy exceeds %s groups', max_groups);
      END IF;
    END IF;

    sql := format('SELECT coalesce(jsonb_agg(to_jsonb(g)), ''[]''::jsonb) FROM (SELECT %s FROM {{schema}}.records r WHERE %s %s LIMIT %s) g',
                  array_to_string(sel_pairs, ', '), where_sql,
                  CASE WHEN array_length(group_exprs, 1) > 0 THEN 'GROUP BY ' || array_to_string(group_exprs, ', ') ELSE '' END,
                  lim);
    EXECUTE sql INTO rows USING params, ids;
    n := jsonb_array_length(rows);
    PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 1, 0, n);
    RETURN jsonb_build_object('rows', rows, 'cursor', NULL,
      'stats', jsonb_build_object('ms', round(extract(epoch FROM clock_timestamp() - t0) * 1000)));
  END IF;

  -- ===== Row mode =====
  -- ORDER BY: up to three columns, each with its own direction, then the row id.
  sort_items := coalesce(nullif(spec->'sort', 'null'::jsonb), '[]'::jsonb);
  IF jsonb_typeof(sort_items) <> 'array' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'sort must be an array';
  END IF;
  IF jsonb_array_length(sort_items) > 3 THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'at most 3 sort fields';
  END IF;
  FOR s IN SELECT * FROM jsonb_array_elements(sort_items) LOOP
    IF s->>'field' IS NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'sort entries must be {"field": name, "dir": "asc" or "desc"}';
    END IF;
    ftype := {{schema}}._field_type(fields, s->>'field');
    IF ftype IN ('json', 'relation_many') THEN
      RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('cannot sort by %s field %s', ftype, s->>'field');
    END IF;
    dir := lower(coalesce(s->>'dir', 'asc'));
    IF dir NOT IN ('asc','desc') THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'sort dir must be asc or desc';
    END IF;
    sort_exprs := sort_exprs || {{schema}}._fexpr(s->>'field', ftype);
    sort_types := sort_types || ftype;
    sort_dirs := sort_dirs || dir;
    sort_sig := sort_sig || jsonb_build_array(jsonb_build_array(s->>'field', dir));
  END LOOP;
  IF sort_sig = '[]'::jsonb THEN
    sort_exprs := ARRAY['r.created_at'];
    sort_types := ARRAY['datetime'];
    sort_dirs := ARRAY['asc'];
    sort_sig := '[["created_at","asc"]]'::jsonb;
  END IF;
  -- The id follows the last column. With a single direction that is v0.1's order, and
  -- with a single column it is the order of that field's index, scanned either way.
  n_sort := array_length(sort_exprs, 1) + 1;
  sort_exprs := sort_exprs || 'r.id'::text;
  sort_types := sort_types || 'uuid'::text;
  sort_dirs := sort_dirs || sort_dirs[n_sort - 1];
  SELECT string_agg(o.expr || CASE o.dir WHEN 'asc' THEN ' ASC NULLS LAST' ELSE ' DESC NULLS FIRST' END, ', ' ORDER BY o.pos)
    INTO order_sql FROM unnest(sort_exprs, sort_dirs) WITH ORDINALITY AS o(expr, dir, pos);

  -- Keyset cursor: {"s": the sort it belongs to, "k": the last row's sort values and id}.
  -- v0.1 cursors were just the array "k" and could only belong to a one-direction sort.
  IF spec->>'cursor' IS NOT NULL THEN
    BEGIN
      cur := convert_from(decode(spec->>'cursor', 'base64'), 'UTF8')::jsonb;
    EXCEPTION WHEN OTHERS THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'invalid cursor';
    END;
    IF jsonb_typeof(cur) = 'object' THEN
      IF cur->'s' IS DISTINCT FROM sort_sig THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'cursor does not match sort';
      END IF;
      cursor_vals := cur->'k';
    ELSIF sort_dirs[1] = ALL (sort_dirs) THEN
      cursor_vals := cur;
    END IF;
    IF jsonb_typeof(cursor_vals) IS DISTINCT FROM 'array' THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'cursor does not match sort';
    END IF;
    IF jsonb_array_length(cursor_vals) <> n_sort THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'cursor does not match sort';
    END IF;

    -- "After the cursor row", written out column by column: a row comparison cannot mix
    -- directions, and yields NULL (dropping the row) as soon as one value is NULL.
    idx := jsonb_array_length(params);
    FOR i IN 1..n_sort LOOP
      IF jsonb_typeof(cursor_vals->(i - 1)) IN ('object', 'array')
      OR (cursor_vals->>(i - 1) IS NULL AND sort_exprs[i] IN ('r.id', 'r.created_at'))
      OR NOT {{schema}}._castable(cursor_vals->>(i - 1), sort_types[i]) THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'cursor does not match sort';
      END IF;
      vexpr := format('($1->%s->>%s)', idx, i - 1);
      vexpr := CASE sort_types[i] WHEN 'uuid' THEN vexpr || '::uuid' ELSE {{schema}}._cast(vexpr, sort_types[i]) END;
      ks_parts := ks_parts || format(
        CASE sort_dirs[i]
          WHEN 'asc' THEN '(%3$s((%1$s) > (%2$s) OR ((%1$s) IS NULL AND (%2$s) IS NOT NULL)))'
          ELSE            '(%3$s((%1$s) < (%2$s) OR ((%1$s) IS NOT NULL AND (%2$s) IS NULL)))' END,
        sort_exprs[i], vexpr, eqs);
      eqs := eqs || format('(%s) IS NOT DISTINCT FROM (%s) AND ', sort_exprs[i], vexpr);
    END LOOP;
    cursor_sql := ' AND (' || array_to_string(ks_parts, ' OR ') || ')';
    params := params || jsonb_build_array(cursor_vals);
  END IF;

  -- expand: one level of relations, nested in place under the field name. A declared target
  -- confines the lookup; one that is not a uuid compares with NULL and finds nothing.
  expand_items := coalesce(spec->'expand', '[]'::jsonb);
  FOR e IN SELECT * FROM jsonb_array_elements_text(expand_items) LOOP
    ename := split_part(e, '.', 1);  -- nested paths are accepted but only the first hop is expanded in v1
    ftype := {{schema}}._field_type(fields, ename);
    eopts := fields->ename->'options';
    target_sql := CASE WHEN {{schema}}._has_target(eopts)
      THEN format(' AND x.collection_id = %L::uuid', {{schema}}._target(eopts)) ELSE '' END;
    IF ftype = 'relation' THEN
      expand_sql := expand_sql || format(' || jsonb_build_object(%1$L, (SELECT x.data || jsonb_build_object(''id'', x.id) FROM {{schema}}.records x WHERE x.id = (r.data->>%1$L)::uuid%2$s))', ename, target_sql);
    ELSIF ftype = 'relation_many' THEN
      expand_sql := expand_sql || format(' || jsonb_build_object(%1$L, (SELECT coalesce(jsonb_agg(x.data || jsonb_build_object(''id'', x.id)), ''[]''::jsonb) FROM {{schema}}.records x WHERE x.id IN (SELECT v::uuid FROM jsonb_array_elements_text(coalesce(r.data->%1$L, ''[]''::jsonb)) AS t(v))%2$s))', ename, target_sql);
    ELSE
      RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('%s is not a relation field', ename);
    END IF;
  END LOOP;

  -- One row more than asked for tells whether there is a next page.
  sql := format(
    'SELECT coalesce(jsonb_agg(row ORDER BY ord) FILTER (WHERE ord <= %1$s), ''[]''::jsonb), count(*),
            (array_agg(keyset) FILTER (WHERE ord = %1$s))[1] FROM (
       SELECT r.data %2$s || jsonb_build_object(''id'', r.id, ''created_at'', r.created_at, ''updated_at'', r.updated_at) AS row,
              row_number() OVER (ORDER BY %3$s) AS ord,
              jsonb_build_array(%4$s) AS keyset
       FROM {{schema}}.records r
       WHERE %5$s %6$s
       ORDER BY %3$s
       LIMIT %1$s + 1) q',
    lim, expand_sql, order_sql, array_to_string(sort_exprs, ', '), where_sql, cursor_sql);
  EXECUTE sql INTO rows, n, cursor_vals USING params, ids;

  IF n > lim THEN
    n := lim;
    next_cursor := to_jsonb(translate(encode(convert_to(
      jsonb_build_object('s', sort_sig, 'k', cursor_vals)::text, 'UTF8'), 'base64'), E'\n', ''));
  END IF;

  PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 1, 0, n);
  RETURN jsonb_build_object('rows', rows, 'cursor', next_cursor,
    'stats', jsonb_build_object('ms', round(extract(epoch FROM clock_timestamp() - t0) * 1000)));
END $$;

-- ---------------------------------------------------------------------------
-- Mutations
-- ---------------------------------------------------------------------------

-- One INSERT for the whole batch, so the quota is checked once.
CREATE OR REPLACE FUNCTION {{schema}}.insert_records(cid uuid, docs jsonb) RETURNS jsonb
LANGUAGE plpgsql SECURITY INVOKER AS $$
DECLARE meta record; d jsonb; ids uuid[];
BEGIN
  meta := {{schema}}._fields_for(cid);
  IF jsonb_typeof(docs) <> 'array' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'docs must be an array';
  END IF;
  FOR d IN SELECT * FROM jsonb_array_elements(docs) LOOP
    PERFORM {{schema}}._validate_doc(d, meta.fields);
  END LOOP;
  PERFORM {{schema}}._check_relations(docs, meta.fields);
  PERFORM {{schema}}._lock_quota(meta.database_id);
  WITH input AS MATERIALIZED (
    SELECT gen_random_uuid() AS id, t.doc, t.pos FROM jsonb_array_elements(docs) WITH ORDINALITY AS t(doc, pos)
  ), ins AS (
    INSERT INTO {{schema}}.records (id, collection_id, tenant_id, data)
    SELECT i.id, cid, meta.tenant_id, {{schema}}._strip_top_nulls(i.doc) FROM input i ORDER BY i.pos
  )
  SELECT coalesce(array_agg(i.id ORDER BY i.pos), '{}') INTO ids FROM input i;
  PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 0, cardinality(ids), 0);
  RETURN to_jsonb(ids);
END $$;

-- A null value in `patch` removes that key. Only relations named in the patch are checked.
CREATE OR REPLACE FUNCTION {{schema}}.update_record(cid uuid, rid uuid, patch jsonb) RETURNS void
LANGUAGE plpgsql SECURITY INVOKER AS $$
DECLARE meta record; nulls text[];
BEGIN
  meta := {{schema}}._fields_for(cid);
  PERFORM {{schema}}._validate_doc(patch, meta.fields);
  PERFORM {{schema}}._check_relations(jsonb_build_array(patch), meta.fields);
  PERFORM {{schema}}._lock_quota(meta.database_id);
  SELECT coalesce(array_agg(key), '{}') INTO nulls FROM jsonb_each(patch) WHERE jsonb_typeof(value) = 'null';
  UPDATE {{schema}}.records r
     SET data = (r.data || {{schema}}._strip_top_nulls(patch)) - nulls, updated_at = now()
   WHERE r.id = rid AND r.collection_id = cid;
  IF NOT FOUND THEN
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'record not found';
  END IF;
  PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 0, 1, 0);
END $$;

-- ---------------------------------------------------------------------------
-- Grants. Functions are executable by PUBLIC as created; tables are not.
-- ---------------------------------------------------------------------------
DO $$
DECLARE r text;
BEGIN
  FOR r IN SELECT rolname FROM pg_roles WHERE rolname IN ('multidb_app', 'authenticated') LOOP
    -- Undo 001's blanket grant when the full script is applied again.
    EXECUTE format('REVOKE ALL ON {{schema}}.field_indexes FROM %I', r);
    EXECUTE format('GRANT SELECT ON {{schema}}.field_indexes TO %I', r);
    EXECUTE format('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA {{schema}} TO %I', r);
    EXECUTE format('REVOKE EXECUTE ON FUNCTION {{schema}}.snapshot_usage() FROM %I', r);
  END LOOP;
END $$;
