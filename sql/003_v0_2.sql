-- 003_v0_2.sql — quotas, response limits, relation targets, per-column sort, field indexes,
-- deferred usage. Applied by Ensure on top of 001+002, or as the tail of the full script.
-- Idempotent: everything is CREATE OR REPLACE / IF NOT EXISTS, and no function of 001/002
-- changes its signature, so re-running 002 and then this file always ends in the same state.
--
-- Errors: MD001..MD007 as listed in 002. DETAIL is a JSON object for programs, with whatever
-- applies of {"resource", "max", "used", "field"}; see docs/spec.md. Messages are for people.
--
-- Locks are always taken in this order, which is what keeps callers from deadlocking:
--   advisory lock of the collection → databases → collections → fields → records
--   → _database_totals → usage_daily

CREATE OR REPLACE FUNCTION {{schema}}._detail(resource text, max bigint DEFAULT NULL, used bigint DEFAULT NULL, field text DEFAULT NULL) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT jsonb_strip_nulls(jsonb_build_object('resource', resource, 'max', max, 'used', used, 'field', field))::text
$$;

CREATE OR REPLACE FUNCTION {{schema}}._field_type(fields jsonb, fname text) RETURNS text
LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  IF (fields ? fname) IS NOT TRUE THEN
    RAISE EXCEPTION USING ERRCODE = 'MD001', MESSAGE = format('unknown field %s', fname), DETAIL = {{schema}}._detail(NULL, field => fname);
  END IF;
  RETURN fields->fname->>'type';
END $$;

CREATE OR REPLACE FUNCTION {{schema}}._fields_for(cid uuid, OUT fields jsonb, OUT database_id uuid, OUT tenant_id text)
LANGUAGE plpgsql STABLE AS $$
BEGIN
  SELECT c.database_id, c.tenant_id INTO database_id, tenant_id
    FROM {{schema}}.collections c WHERE c.id = cid;
  IF NOT FOUND THEN
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'collection not found', DETAIL = {{schema}}._detail('collection');
  END IF;
  SELECT coalesce(jsonb_object_agg(f.name, jsonb_build_object('type', f.type, 'options', f.options)), '{}'::jsonb)
    INTO fields FROM {{schema}}.fields f WHERE f.collection_id = cid;
END $$;

-- ---------------------------------------------------------------------------
-- Typed values
-- ---------------------------------------------------------------------------

-- text → date/timestamptz casts depend on the session's DateStyle, TimeZone and
-- timezone_abbreviations, so Postgres refuses them in an index, and rightly: two sessions
-- could disagree about a stored value. These helpers pin all three (UTC, month before day).
-- The unambiguous ISO spellings skip the SET, which costs more than the cast itself.
CREATE OR REPLACE FUNCTION {{schema}}._parse_date(v text) RETURNS date
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE SET DateStyle = 'ISO, MDY' SET TimeZone = 'UTC' SET timezone_abbreviations = 'Default' AS $$
BEGIN RETURN v::date; END $$;

CREATE OR REPLACE FUNCTION {{schema}}._parse_timestamptz(v text) RETURNS timestamptz
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE SET DateStyle = 'ISO, MDY' SET TimeZone = 'UTC' SET timezone_abbreviations = 'Default' AS $$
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
    -- Even "Z" is an abbreviation that a server can configure away.
    RETURN CASE WHEN right(v, 1) = 'Z' THEN rtrim(v, 'Z') || '+00' ELSE v END::timestamptz;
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

-- A uuid, or NULL for anything else: v0.1 stored whatever a relation was given.
CREATE OR REPLACE FUNCTION {{schema}}._to_uuid(v text) RETURNS uuid
LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN v ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' OR {{schema}}._castable(v, 'uuid') THEN v::uuid END
$$;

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
  IF jsonb_typeof(doc) IS DISTINCT FROM 'object' THEN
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
        MESSAGE = format('field %s expects %s, got %s', k, ftype, jt), DETAIL = {{schema}}._detail(NULL, field => k);
    END IF;
    ok := CASE
      WHEN ftype IN ('date','datetime') THEN
        NOT {{schema}}._is_relative_date(v#>>'{}') AND {{schema}}._castable(v#>>'{}', ftype)
      WHEN ftype = 'relation' THEN {{schema}}._castable(v#>>'{}', 'uuid')
      WHEN ftype = 'relation_many' THEN
        (SELECT coalesce(bool_and(jsonb_typeof(e) = 'string' AND {{schema}}._to_uuid(e #>> '{}') IS NOT NULL), true) FROM jsonb_array_elements(v) e)
      ELSE true END;
    IF NOT ok THEN
      RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('field %s: invalid %s value', k, ftype), DETAIL = {{schema}}._detail(NULL, field => k);
    END IF;
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- Quotas: databases.settings.max_records, .max_bytes and .max_record_bytes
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
  FOREACH k IN ARRAY ARRAY['max_records', 'max_bytes', 'max_record_bytes'] LOOP
    IF NEW.settings ? k AND {{schema}}._quota(NEW.settings, k) IS NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('settings.%s must be a positive integer', k);
    END IF;
  END LOOP;
  RETURN NEW;
END $$;

CREATE OR REPLACE TRIGGER check_settings BEFORE INSERT OR UPDATE OF settings ON {{schema}}.databases
  FOR EACH ROW EXECUTE FUNCTION {{schema}}._check_settings();

-- What each database holds. A byte is a byte of octet_length(data::text), the document as it
-- is sent: the stored size would depend on how well a value compresses. Triggers keep the
-- row exact inside the writing transaction, so nothing ever has to count the records.
-- Tenants can read their own row and write none. No row means an empty database.
CREATE TABLE IF NOT EXISTS {{schema}}._database_totals (
  database_id  uuid   PRIMARY KEY,
  tenant_id    text   NOT NULL,
  records      bigint NOT NULL,
  bytes        bigint NOT NULL,
  FOREIGN KEY (database_id, tenant_id) REFERENCES {{schema}}.databases(id, tenant_id) ON DELETE CASCADE
);
ALTER TABLE {{schema}}._database_totals ENABLE ROW LEVEL SECURITY;
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_policies
                 WHERE schemaname = '{{schema}}' AND tablename = '_database_totals' AND policyname = 'tenant_isolation') THEN
    CREATE POLICY tenant_isolation ON {{schema}}._database_totals
      USING (tenant_id = {{schema}}.current_tenant())
      WITH CHECK (tenant_id = {{schema}}.current_tenant());
  END IF;
END $$;

-- Keeps the totals and enforces max_records and max_bytes. A statement trigger, so that
-- insert_records, update_record, field renames and direct table writes (PostgREST) all pass
-- through one place and a batch counts as a whole. Writers to one database take turns on its
-- totals row, which makes the limit exact under concurrency. Only growth is refused: a
-- database over a lowered limit can still be read, trimmed and deleted from.
--
-- SECURITY DEFINER because the caller must not be able to write the totals. Nobody else may
-- execute it (see _apply_grants), or they could attach it to a table of their own.
CREATE OR REPLACE FUNCTION {{schema}}._count_records() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE cids uuid[]; ns bigint[]; bs bigint[]; d record; total record; lim bigint;
BEGIN
  IF TG_RELID <> '{{schema}}.records'::regclass THEN
    RAISE EXCEPTION USING ERRCODE = 'insufficient_privilege', MESSAGE = 'this trigger belongs to records';
  END IF;
  IF TG_OP = 'TRUNCATE' THEN
    UPDATE {{schema}}._database_totals SET records = 0, bytes = 0;
    RETURN NULL;
  ELSIF TG_OP = 'INSERT' THEN
    SELECT array_agg(x.cid), array_agg(x.n), array_agg(x.b) INTO cids, ns, bs FROM (
      SELECT r.collection_id AS cid, count(*) AS n, sum(octet_length(r.data::text)) AS b FROM new_rows r GROUP BY 1) x;
  ELSIF TG_OP = 'DELETE' THEN
    SELECT array_agg(x.cid), array_agg(-x.n), array_agg(-x.b) INTO cids, ns, bs FROM (
      SELECT r.collection_id AS cid, count(*) AS n, sum(octet_length(r.data::text)) AS b FROM old_rows r GROUP BY 1) x;
  ELSE
    SELECT array_agg(x.cid), array_agg(x.n), array_agg(x.b) INTO cids, ns, bs FROM (
      SELECT u.cid, sum(u.n) AS n, sum(u.b) AS b FROM (
        SELECT r.collection_id AS cid, 1 AS n, octet_length(r.data::text) AS b FROM new_rows r
        UNION ALL
        SELECT r.collection_id, -1, -octet_length(r.data::text) FROM old_rows r) u GROUP BY 1) x;
  END IF;

  -- A database that is being deleted is gone by now, and its totals with it.
  FOR d IN
    SELECT s.id AS database_id, s.tenant_id, s.settings, sum(x.n)::bigint AS n, sum(x.b)::bigint AS b
      FROM unnest(cids, ns, bs) AS x(cid, n, b)
      JOIN {{schema}}.collections c ON c.id = x.cid JOIN {{schema}}.databases s ON s.id = c.database_id
     GROUP BY s.id HAVING sum(x.n) <> 0 OR sum(x.b) <> 0 ORDER BY 1
  LOOP
    UPDATE {{schema}}._database_totals t SET records = t.records + d.n, bytes = t.bytes + d.b
     WHERE t.database_id = d.database_id RETURNING t.records, t.bytes INTO total;
    IF NOT FOUND THEN  -- the first records of a database
      INSERT INTO {{schema}}._database_totals AS t (database_id, tenant_id, records, bytes) VALUES (d.database_id, d.tenant_id, d.n, d.b)
      ON CONFLICT (database_id) DO UPDATE SET records = t.records + EXCLUDED.records, bytes = t.bytes + EXCLUDED.bytes
      RETURNING t.records, t.bytes INTO total;
    END IF;
    IF d.n <= 0 AND d.b <= 0 THEN CONTINUE; END IF;
    lim := {{schema}}._quota(d.settings, 'max_records');
    IF d.n > 0 AND total.records > lim THEN
      RAISE EXCEPTION USING ERRCODE = 'MD005', MESSAGE = format('database is limited to max_records %s', lim),
        DETAIL = {{schema}}._detail('records', lim, total.records - d.n);
    END IF;
    lim := {{schema}}._quota(d.settings, 'max_bytes');
    IF d.b > 0 AND total.bytes > lim THEN
      RAISE EXCEPTION USING ERRCODE = 'MD005', MESSAGE = format('database is limited to max_bytes %s', lim),
        DETAIL = {{schema}}._detail('bytes', lim, total.bytes - d.b);
    END IF;
  END LOOP;
  RETURN NULL;
END $$;

CREATE OR REPLACE TRIGGER count_insert AFTER INSERT ON {{schema}}.records
  REFERENCING NEW TABLE AS new_rows
  FOR EACH STATEMENT EXECUTE FUNCTION {{schema}}._count_records();
CREATE OR REPLACE TRIGGER count_update AFTER UPDATE ON {{schema}}.records
  REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
  FOR EACH STATEMENT EXECUTE FUNCTION {{schema}}._count_records();
CREATE OR REPLACE TRIGGER count_delete AFTER DELETE ON {{schema}}.records
  REFERENCING OLD TABLE AS old_rows
  FOR EACH STATEMENT EXECUTE FUNCTION {{schema}}._count_records();
CREATE OR REPLACE TRIGGER count_truncate AFTER TRUNCATE ON {{schema}}.records
  FOR EACH STATEMENT EXECUTE FUNCTION {{schema}}._count_records();

-- By the time a deleted collection cascades to its records, it can no longer tell which
-- database they were in. So they go first. SECURITY DEFINER because the cascade is, too.
CREATE OR REPLACE FUNCTION {{schema}}._delete_collection_records() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  IF TG_RELID <> '{{schema}}.collections'::regclass THEN
    RAISE EXCEPTION USING ERRCODE = 'insufficient_privilege', MESSAGE = 'this trigger belongs to collections';
  END IF;
  DELETE FROM {{schema}}.records r WHERE r.collection_id = OLD.id;
  RETURN OLD;
END $$;

CREATE OR REPLACE TRIGGER delete_records BEFORE DELETE ON {{schema}}.collections
  FOR EACH ROW EXECUTE FUNCTION {{schema}}._delete_collection_records();

-- Count what is there already. The lock keeps writers out between the count and its commit.
DO $$
BEGIN
  LOCK TABLE {{schema}}.records IN SHARE ROW EXCLUSIVE MODE;
  INSERT INTO {{schema}}._database_totals AS t (database_id, tenant_id, records, bytes)
  SELECT d.id, d.tenant_id, count(r.id), coalesce(sum(octet_length(r.data::text)), 0)
    FROM {{schema}}.databases d
    LEFT JOIN {{schema}}.collections c ON c.database_id = d.id
    LEFT JOIN {{schema}}.records r ON r.collection_id = c.id
   GROUP BY d.id, d.tenant_id
  ON CONFLICT (database_id) DO UPDATE SET records = EXCLUDED.records, bytes = EXCLUDED.bytes
    WHERE (t.records, t.bytes) IS DISTINCT FROM (EXCLUDED.records, EXCLUDED.bytes);
END $$;

-- The size of one record, after an update has been merged. Like the quotas this refuses only
-- growth, so that a record above a lowered limit can be trimmed and its fields deleted.
CREATE OR REPLACE FUNCTION {{schema}}._check_record_size() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE lim bigint; size bigint;
BEGIN
  SELECT {{schema}}._quota(d.settings, 'max_record_bytes') INTO lim
    FROM {{schema}}.collections c JOIN {{schema}}.databases d ON d.id = c.database_id WHERE c.id = NEW.collection_id;
  IF lim IS NULL THEN RETURN NEW; END IF;
  size := octet_length(NEW.data::text);
  IF size <= lim THEN RETURN NEW; END IF;
  IF TG_OP = 'UPDATE' THEN
    IF NEW.collection_id = OLD.collection_id AND size <= octet_length(OLD.data::text) THEN RETURN NEW; END IF;
  END IF;
  RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('a record is limited to max_record_bytes %s, this one has %s', lim, size),
    DETAIL = {{schema}}._detail('record_bytes', lim, size);
END $$;

CREATE OR REPLACE TRIGGER check_size BEFORE INSERT OR UPDATE OF data, collection_id ON {{schema}}.records
  FOR EACH ROW EXECUTE FUNCTION {{schema}}._check_record_size();

-- A collection that changed its database would take its records past both quotas.
CREATE OR REPLACE FUNCTION {{schema}}._pin_collection() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.tenant_id <> OLD.tenant_id THEN
    RAISE EXCEPTION USING ERRCODE = 'insufficient_privilege', MESSAGE = 'a collection cannot change its tenant';
  END IF;
  RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'a collection cannot move to another database or change its id';
END $$;

CREATE OR REPLACE TRIGGER pin_collection BEFORE UPDATE ON {{schema}}.collections
  FOR EACH ROW
  WHEN (OLD.id IS DISTINCT FROM NEW.id OR OLD.database_id IS DISTINCT FROM NEW.database_id OR OLD.tenant_id IS DISTINCT FROM NEW.tenant_id)
  EXECUTE FUNCTION {{schema}}._pin_collection();

CREATE OR REPLACE FUNCTION {{schema}}.database_stats(dbid uuid) RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY INVOKER AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM {{schema}}.databases WHERE id = dbid) THEN
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'database not found', DETAIL = {{schema}}._detail('database');
  END IF;
  RETURN coalesce((SELECT jsonb_build_object('records', t.records, 'bytes', t.bytes) FROM {{schema}}._database_totals t WHERE t.database_id = dbid),
                  '{"records": 0, "bytes": 0}');
END $$;

CREATE OR REPLACE FUNCTION {{schema}}.snapshot_usage() RETURNS int
LANGUAGE plpgsql AS $$
DECLARE n int;
BEGIN
  INSERT INTO {{schema}}.usage_snapshot (database_id, tenant_id, day, bytes, records)
  SELECT d.id, d.tenant_id, (now() AT TIME ZONE 'UTC')::date, coalesce(t.bytes, 0), coalesce(t.records, 0)
    FROM {{schema}}.databases d LEFT JOIN {{schema}}._database_totals t ON t.database_id = d.id
  ON CONFLICT (database_id, day) DO UPDATE SET bytes = EXCLUDED.bytes, records = EXCLUDED.records;
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n;
END $$;

-- Every function that writes records calls this before it reads the fields. It keeps the
-- fields as they are until the write has committed, because field changes lock the
-- collection exclusively, and takes the locks in the order given at the top.
--
-- The exclusive mode is FOR UPDATE: a KEY SHARE lock conflicts with nothing weaker. It
-- also makes AddField and direct inserts wait, whose foreign keys take KEY SHARE as well.
--
-- The advisory lock in front is what makes it fair. Shared row locks do not queue behind an
-- exclusive one that is waiting, so overlapping writers would keep a field change out for ever.
--
-- Locking rows takes the UPDATE privilege on some column. Where a host revoked it from a role
-- the advisory lock alone protects that role's writes.
CREATE OR REPLACE FUNCTION {{schema}}._lock_collection(cid uuid, exclusive boolean DEFAULT false) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE dbid uuid; gate bigint := hashtextextended('{{schema}}.' || cid::text, 0);
BEGIN
  SELECT c.database_id INTO dbid FROM {{schema}}.collections c WHERE c.id = cid;
  IF NOT FOUND THEN RETURN; END IF;  -- the caller reports it
  IF exclusive THEN PERFORM pg_advisory_xact_lock(gate); ELSE PERFORM pg_advisory_xact_lock_shared(gate); END IF;
  IF has_any_column_privilege('{{schema}}.databases', 'UPDATE') THEN
    PERFORM 1 FROM {{schema}}.databases d WHERE d.id = dbid FOR KEY SHARE;
  END IF;
  IF exclusive THEN
    PERFORM 1 FROM {{schema}}.collections c WHERE c.id = cid FOR UPDATE;
  ELSIF has_any_column_privilege('{{schema}}.collections', 'UPDATE') THEN
    PERFORM 1 FROM {{schema}}.collections c WHERE c.id = cid FOR KEY SHARE;
  END IF;
END $$;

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
  IF TG_OP = 'UPDATE' THEN
    -- Options that were kept are not judged again: their target may be gone, or be from v0.1.
    IF (NEW.type, NEW.options, NEW.collection_id) = (OLD.type, OLD.options, OLD.collection_id) THEN RETURN NEW; END IF;
  END IF;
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
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'options.collection: no such collection in this database',
      DETAIL = {{schema}}._detail('collection', field => NEW.name);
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
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('field %s: options.collection is not a collection uuid', fname),
        DETAIL = {{schema}}._detail(NULL, field => fname);
    END IF;
    SELECT u.id INTO missing FROM unnest(refs) AS u(id)
     WHERE NOT EXISTS (SELECT 1 FROM {{schema}}.records x
                        WHERE x.id = u.id AND x.collection_id = {{schema}}._target(f->'options'))
     LIMIT 1;
    IF FOUND THEN
      RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = format('field %s: no record %s in the target collection', fname, missing),
        DETAIL = {{schema}}._detail('relation_target', field => fname);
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
      MESSAGE = format('field %s is indexed; drop its index first', OLD.name), DETAIL = {{schema}}._detail('index', field => OLD.name);
  END IF;
  RETURN NULL;
END $$;

CREATE OR REPLACE TRIGGER guard_indexed AFTER UPDATE ON {{schema}}.fields
  FOR EACH ROW
  WHEN (OLD.name IS DISTINCT FROM NEW.name OR OLD.type IS DISTINCT FROM NEW.type OR OLD.collection_id IS DISTINCT FROM NEW.collection_id)
  EXECUTE FUNCTION {{schema}}._guard_indexed_field();

-- Nor can an indexed field be deleted: its index would outlive it and refuse the values of a
-- later field with the same name and another type. When the collection goes as well there is
-- no later field, and PruneIndexes or the Go API removes the empty index.
CREATE OR REPLACE FUNCTION {{schema}}._guard_deleted_field() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM {{schema}}.field_indexes i WHERE i.field_id = OLD.id)
     AND EXISTS (SELECT 1 FROM {{schema}}.collections c WHERE c.id = OLD.collection_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', CONSTRAINT = 'field_indexes',
      MESSAGE = format('field %s is indexed; drop its index first', OLD.name), DETAIL = {{schema}}._detail('index', field => OLD.name);
  END IF;
  RETURN OLD;
END $$;

CREATE OR REPLACE TRIGGER guard_deleted BEFORE DELETE ON {{schema}}.fields
  FOR EACH ROW EXECUTE FUNCTION {{schema}}._guard_deleted_field();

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
-- This is SECURITY DEFINER because of RLS: Postgres will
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
-- setting and Store adds them up in memory. Everyone else is recorded here and now. Days
-- are UTC days, whatever the session's time zone.
CREATE OR REPLACE FUNCTION {{schema}}._bump_usage(dbid uuid, tenant text, reads int, writes int, rows_out int) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('multidb.defer_usage', true) = 'on' THEN
    PERFORM set_config('multidb.usage_delta', jsonb_build_object('database_id', dbid, 'day', (now() AT TIME ZONE 'UTC')::date,
      'reads', reads, 'writes', writes, 'rows_out', rows_out)::text, true);
    RETURN;
  END IF;
  INSERT INTO {{schema}}.usage_daily AS u (database_id, tenant_id, day, reads, writes, rows_out)
  VALUES (dbid, tenant, (now() AT TIME ZONE 'UTC')::date, _bump_usage.reads, _bump_usage.writes, _bump_usage.rows_out)
  ON CONFLICT ON CONSTRAINT usage_daily_pkey DO UPDATE
    SET reads = u.reads + EXCLUDED.reads, writes = u.writes + EXCLUDED.writes, rows_out = u.rows_out + EXCLUDED.rows_out;
END $$;

-- Store accumulated deltas, as the tenant they belong to. A database deleted since then
-- takes its usage with it. The databases are locked before usage_daily, as everywhere.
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
-- Filters
-- ---------------------------------------------------------------------------

-- A value to compare a field with. Cast failures would otherwise surface as raw 22xxx errors
-- that quote the value. null is allowed: it compares as NULL.
CREATE OR REPLACE FUNCTION {{schema}}._check_operand(fname text, ftype text, v jsonb) RETURNS void
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE jt text := jsonb_typeof(v);
BEGIN
  IF jt = 'null' OR (jt = 'string' AND ftype IN ('text', 'relation')) OR jt = ftype THEN RETURN; END IF;
  IF jt IN ('object', 'array') OR NOT {{schema}}._castable(v #>> '{}', ftype) THEN
    RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('field %s cannot be compared with this %s: it is a %s', fname, jt, ftype),
      DETAIL = {{schema}}._detail(NULL, field => fname);
  END IF;
END $$;

-- As in 002, plus: every value and operator is checked against the field type before any SQL
-- runs, empty combinators are refused, and nesting is limited.
CREATE OR REPLACE FUNCTION {{schema}}._filter_sql(f jsonb, fields jsonb, params jsonb, depth int)
RETURNS jsonb LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  k text; v jsonb; op text; ov jsonb; ftype text; fx text; px text; idx int;
  parts text[] := '{}'; sub jsonb; item jsonb; subparts text[]; max_depth constant int := 32;
BEGIN
  IF f IS NULL OR f = '{}'::jsonb THEN
    RETURN jsonb_build_object('sql', 'TRUE', 'params', params);
  END IF;
  IF jsonb_typeof(f) <> 'object' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'filter must be an object';
  END IF;
  IF depth > max_depth THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('filter is nested more than %s levels deep', max_depth);
  END IF;

  FOR k, v IN SELECT * FROM jsonb_each(f) LOOP
    IF k IN ('$and', '$or') THEN
      IF jsonb_typeof(v) <> 'array' OR v = '[]'::jsonb THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('%s expects an array of at least one filter', k);
      END IF;
      subparts := '{}';
      FOR item IN SELECT * FROM jsonb_array_elements(v) LOOP
        sub := {{schema}}._filter_sql(item, fields, params, depth + 1);
        params := sub->'params';
        subparts := subparts || ('(' || (sub->>'sql') || ')');
      END LOOP;
      parts := parts || ('(' || array_to_string(subparts, CASE k WHEN '$and' THEN ' AND ' ELSE ' OR ' END) || ')');
      CONTINUE;
    ELSIF k = '$not' THEN
      sub := {{schema}}._filter_sql(v, fields, params, depth + 1);
      params := sub->'params';
      parts := parts || ('NOT (' || (sub->>'sql') || ')');
      CONTINUE;
    ELSIF left(k, 1) = '$' THEN
      RAISE EXCEPTION USING ERRCODE = 'MD002', MESSAGE = format('unknown operator %s', k);
    END IF;

    ftype := {{schema}}._field_type(fields, k);
    fx := {{schema}}._fexpr(k, ftype);

    -- Shorthand: {"field": value} means $eq.
    IF jsonb_typeof(v) <> 'object' THEN
      v := jsonb_build_object('$eq', v);
    ELSIF v = '{}'::jsonb THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('the condition on field %s is empty', k), DETAIL = {{schema}}._detail(NULL, field => k);
    END IF;

    FOR op, ov IN SELECT * FROM jsonb_each(v) LOOP
      IF NOT (CASE
        WHEN op IN ('$gt', '$gte', '$lt', '$lte') THEN ftype IN ('text', 'number', 'date', 'datetime')
        WHEN op IN ('$in', '$nin')                THEN ftype NOT IN ('json', 'relation_many')
        WHEN op = '$contains'                     THEN ftype IN ('text', 'json', 'relation_many')
        WHEN op = '$startsWith'                   THEN ftype = 'text'
        ELSE true END)
      THEN
        RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('%s does not apply to %s field %s', op, ftype, k), DETAIL = {{schema}}._detail(NULL, field => k);
      END IF;
      IF op IN ('$in', '$nin') THEN
        IF jsonb_typeof(ov) <> 'array' THEN
          RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('%s expects an array', op), DETAIL = {{schema}}._detail(NULL, field => k);
        END IF;
        FOR item IN SELECT * FROM jsonb_array_elements(ov) LOOP
          PERFORM {{schema}}._check_operand(k, ftype, item);
        END LOOP;
      ELSIF op = '$exists' THEN
        IF jsonb_typeof(ov) <> 'boolean' THEN
          RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = '$exists expects true or false', DETAIL = {{schema}}._detail(NULL, field => k);
        END IF;
      ELSIF ftype NOT IN ('json', 'relation_many') AND op IN ('$eq', '$ne', '$gt', '$gte', '$lt', '$lte', '$contains', '$startsWith') THEN
        PERFORM {{schema}}._check_operand(k, ftype, ov);
      END IF;

      idx := jsonb_array_length(params);
      px  := {{schema}}._pexpr(idx, ftype);
      CASE op
        WHEN '$eq' THEN
          IF jsonb_typeof(ov) = 'null' THEN
            parts := parts || format('(r.data->%L IS NULL OR jsonb_typeof(r.data->%L) = ''null'')', k, k);
            CONTINUE;
          END IF;
          parts := parts || format('%s = %s', fx, px);
        WHEN '$ne' THEN
          parts := parts || format('%s IS DISTINCT FROM %s', fx, px);
        WHEN '$gt'  THEN parts := parts || format('%s > %s',  fx, px);
        WHEN '$gte' THEN parts := parts || format('%s >= %s', fx, px);
        WHEN '$lt'  THEN parts := parts || format('%s < %s',  fx, px);
        WHEN '$lte' THEN parts := parts || format('%s <= %s', fx, px);
        WHEN '$in', '$nin' THEN
          parts := parts || format('%s %s (SELECT %s FROM jsonb_array_elements_text($1->%s) AS e(v))',
            fx, CASE op WHEN '$in' THEN 'IN' ELSE 'NOT IN' END, {{schema}}._cast('e.v', ftype), idx);
        WHEN '$exists' THEN
          parts := parts || format('%s(r.data ? %L)', CASE WHEN (ov)::boolean THEN '' ELSE 'NOT ' END, k);
          CONTINUE;  -- no parameter consumed
        WHEN '$contains' THEN
          IF ftype = 'relation_many' OR ftype = 'json' THEN
            parts := parts || format('(r.data->%L) @> ($1->%s)', k, idx);
          ELSE
            parts := parts || format('position(($1->>%s) IN (r.data->>%L)) > 0', idx, k);
          END IF;
        WHEN '$startsWith' THEN
          parts := parts || format('left(r.data->>%L, length($1->>%s)) = ($1->>%s)', k, idx, idx);
        ELSE
          RAISE EXCEPTION USING ERRCODE = 'MD002', MESSAGE = format('unknown operator %s', op);
      END CASE;
      params := params || jsonb_build_array(ov);
    END LOOP;
  END LOOP;

  RETURN jsonb_build_object('sql', array_to_string(parts, ' AND '), 'params', params);
END $$;

CREATE OR REPLACE FUNCTION {{schema}}._filter_sql(f jsonb, fields jsonb, params jsonb)
RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$ SELECT {{schema}}._filter_sql(f, fields, params, 1) $$;

-- ---------------------------------------------------------------------------
-- Building an answer without exceeding multidb.max_response_bytes
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION {{schema}}._too_large(max_bytes bigint, used bigint) RETURNS void
LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('the answer is larger than %s bytes; ask for fewer rows', max_bytes),
    DETAIL = {{schema}}._detail('response_bytes', max_bytes, used);
END $$;

-- Drafts of this file had two helpers that ran SQL passed to them. Everyone who can reach
-- query() can call what it calls, over PostgREST with any argument, so that gave each user all
-- tenants' records. No function here may take SQL: query() builds and runs its own.
DROP FUNCTION IF EXISTS {{schema}}._collect(text, jsonb, uuid[], int, bigint);
DROP FUNCTION IF EXISTS {{schema}}._page(text, jsonb, uuid[], int, jsonb, bigint, bigint);

-- The record ids in a relation (many = false) or relation_many value, each once, with the
-- position it first appears at. What is not an id is skipped.
CREATE OR REPLACE FUNCTION {{schema}}._refs(v jsonb, many boolean) RETURNS TABLE (id uuid, pos bigint)
LANGUAGE sql IMMUTABLE AS $$
  SELECT u.id, min(u.pos) FROM (
    SELECT {{schema}}._to_uuid(t.v) AS id, t.pos
      FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(v) = 'array' AND many THEN v
                                          WHEN jsonb_typeof(v) = 'string' AND NOT many THEN jsonb_build_array(v)
                                          ELSE '[]'::jsonb END) WITH ORDINALITY AS t(v, pos)) u
   WHERE u.id IS NOT NULL GROUP BY u.id
$$;

-- ---------------------------------------------------------------------------
-- query(spec)
-- ---------------------------------------------------------------------------

-- An optional integer of the spec as numeric, so that the caller can check its range.
-- Digits in a string are accepted, as in v0.1.
CREATE OR REPLACE FUNCTION {{schema}}._spec_int(spec jsonb, key text) RETURNS numeric
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE n numeric;
BEGIN
  IF spec->>key IS NULL THEN RETURN NULL; END IF;
  IF jsonb_typeof(spec->key) = 'number' OR (jsonb_typeof(spec->key) = 'string' AND spec->>key ~ '^\s*[+-]?\d{1,100}\s*$') THEN
    n := (spec->>key)::numeric;
    IF n = trunc(n) THEN RETURN n; END IF;
  END IF;
  RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('%s must be an integer', key);
END $$;

-- An optional array of field names of the spec, without duplicates.
CREATE OR REPLACE FUNCTION {{schema}}._spec_names(spec jsonb, key text) RETURNS text[]
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE names text[];
BEGIN
  IF spec->>key IS NULL THEN RETURN '{}'; END IF;
  IF jsonb_typeof(spec->key) = 'array' THEN
    IF NOT EXISTS (SELECT 1 FROM jsonb_array_elements(spec->key) e WHERE jsonb_typeof(e) <> 'string') THEN
      SELECT coalesce(array_agg(u.name ORDER BY u.pos), '{}') INTO names FROM (
        SELECT t.name, min(t.pos) AS pos FROM jsonb_array_elements_text(spec->key) WITH ORDINALITY AS t(name, pos) GROUP BY t.name) u;
      RETURN names;
    END IF;
  END IF;
  RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('%s must be an array of field names', key);
END $$;

-- As in 002, plus: a direction per sort column, sorting by created_at and updated_at, cursors
-- that carry their sort, expand confined to the declared target, field indexes for the
-- filter, limits on the size of the answer, and nothing but MD0xx for a bad spec.
--
-- Without JIT, because the planner overrates the cost of the subqueries for expand and would
-- compile every page.
CREATE OR REPLACE FUNCTION {{schema}}.query(spec jsonb) RETURNS jsonb
LANGUAGE plpgsql SECURITY INVOKER SET jit = off AS $$
DECLARE
  cid uuid; meta record; fields jsonb;
  params jsonb := '[]'::jsonb; fsql jsonb; where_sql text; ids uuid[];
  max_limit int := coalesce(nullif(current_setting('multidb.max_limit', true), ''), '1000')::int;
  max_groups int := coalesce(nullif(current_setting('multidb.max_groups', true), ''), '10000')::int;
  max_bytes bigint := coalesce(nullif(current_setting('multidb.max_response_bytes', true), ''), '4194304')::bigint;
  max_expand bigint := coalesce(nullif(current_setting('multidb.max_expand_ids', true), ''), '500')::bigint;
  stmt_timeout text := nullif(current_setting('multidb.statement_timeout', true), '');
  asked numeric; lim int; sort_items jsonb; s jsonb; dir text; ftype text; n_sort int; i int; idx int;
  -- One entry per ORDER BY column; the last is always the row id.
  sort_exprs text[] := '{}'; sort_types text[] := '{}'; sort_dirs text[] := '{}'; sort_sig jsonb := '[]'::jsonb;
  order_sql text; key_cols text; key_names text; vexpr text; cur jsonb; cursor_vals jsonb; cursor_sql text := ''; ks_parts text[] := '{}'; eqs text := '';
  e text; expand jsonb := '[]'::jsonb; expand_names text[] := '{}';
  group_items text[]; agg_items jsonb; g text; aname text; aspec jsonb; afn text; afield text;
  group_exprs text[] := '{}'; sel_pairs text[] := '{}'; group_count bigint;
  -- The page: its rows, how many there are, their length as a JSON array, and whether there are
  -- more. With expand also the ids each row refers to, by field, and how many those are.
  sql text; c refcursor; item jsonb; row_refs jsonb; row_key jsonb; last_key jsonb; piece bigint;
  items jsonb[] := '{}'; refs jsonb[] := '{}'; n int := 0; bytes bigint := 2; more boolean := false; n_refs bigint := 0;
  answer jsonb; used bigint; t0 timestamptz := clock_timestamp();
BEGIN
  IF jsonb_typeof(spec) IS DISTINCT FROM 'object' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'the spec must be an object';
  END IF;
  IF coalesce({{schema}}._spec_int(spec, 'v'), 0) <> 1 THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'unsupported spec version';
  END IF;
  IF spec->>'collection' IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'collection is required';
  END IF;
  cid := {{schema}}._to_uuid(spec->>'collection');
  IF cid IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'collection must be a uuid';
  END IF;
  meta := {{schema}}._fields_for(cid);
  fields := meta.fields;

  -- This cannot shorten the statement that is running: Postgres starts the clock before it
  -- calls us. It holds for later statements of the transaction; docs/supabase.md has the
  -- setting that protects RPC calls.
  IF stmt_timeout IS NOT NULL THEN
    EXECUTE format('SET LOCAL statement_timeout = %L', stmt_timeout);
  END IF;

  -- WHERE
  fsql := {{schema}}._filter_sql(nullif(spec->'filter', 'null'), fields, params);
  params := fsql->'params';
  where_sql := format('r.collection_id = %L AND (%s)', cid, fsql->>'sql');

  -- LIMIT
  asked := coalesce({{schema}}._spec_int(spec, 'limit'), 50);
  IF asked < 1 OR asked > max_limit THEN
    RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('limit must be between 1 and %s', max_limit),
      DETAIL = {{schema}}._detail('rows', max_limit, greatest(least(asked, 9223372036854775807), -9223372036854775808)::bigint);
  END IF;
  lim := asked;

  -- Narrow to the rows a field index found, when one applies. Only ever an extra condition:
  -- the full filter above still decides. A role that was not granted the lookup does without.
  IF has_function_privilege('{{schema}}._index_candidates(uuid, jsonb)', 'EXECUTE') THEN
    ids := {{schema}}._index_candidates(cid, spec->'filter');
  END IF;
  IF ids IS NOT NULL THEN
    where_sql := where_sql || ' AND r.id = ANY ($2)';
  END IF;

  group_items := {{schema}}._spec_names(spec, 'groupBy');
  agg_items := coalesce(nullif(spec->'aggregate', 'null'), '{}'::jsonb);
  IF jsonb_typeof(agg_items) <> 'object' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'aggregate must be an object';
  END IF;
  IF spec->>'groupBy' IS NOT NULL OR spec->>'aggregate' IS NOT NULL THEN
    -- ===== Aggregate mode =====
    FOREACH g IN ARRAY group_items LOOP
      ftype := {{schema}}._field_type(fields, g);
      group_exprs := group_exprs || {{schema}}._fexpr(g, ftype);
      sel_pairs := sel_pairs || format('%s AS %I', {{schema}}._fexpr(g, ftype), g);
    END LOOP;
    FOR aname, aspec IN SELECT * FROM jsonb_each(agg_items) LOOP
      IF octet_length(aname) NOT BETWEEN 1 AND 63 THEN  -- a longer one would come back cut off
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'aggregate names must have 1 to 63 bytes';
      END IF;
      afn := NULL;
      IF jsonb_typeof(aspec) = 'object' THEN
        IF (SELECT count(*) FROM jsonb_object_keys(aspec)) = 1 THEN
          SELECT a.key, a.value #>> '{}' INTO afn, afield FROM jsonb_each(aspec) a WHERE jsonb_typeof(a.value) = 'string';
        END IF;
      END IF;
      IF afn IS NULL THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = format('aggregate %s must be {fn: field}', aname);
      END IF;
      IF afn NOT IN ('sum', 'avg', 'min', 'max', 'count', 'countDistinct') THEN
        RAISE EXCEPTION USING ERRCODE = 'MD002', MESSAGE = format('unknown aggregate %s', afn);
      END IF;
      IF afn = 'count' AND afield = '*' THEN
        sel_pairs := sel_pairs || format('count(*) AS %I', aname);
        CONTINUE;
      END IF;
      ftype := {{schema}}._field_type(fields, afield);
      IF (afn IN ('sum', 'avg') AND ftype <> 'number') OR (afn IN ('min', 'max') AND ftype IN ('boolean', 'json', 'relation_many')) THEN
        RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('%s does not apply to %s field %s', afn, ftype, afield),
          DETAIL = {{schema}}._detail(NULL, field => afield);
      END IF;
      sel_pairs := sel_pairs || format(CASE afn WHEN 'countDistinct' THEN 'count(DISTINCT %2$s) AS %3$I' ELSE '%1$s(%2$s) AS %3$I' END,
                                       afn, {{schema}}._fexpr(afield, ftype), aname);
    END LOOP;
    IF sel_pairs = '{}' THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'groupBy and aggregate are both empty';
    END IF;

    -- Cardinality guard before the real aggregate.
    IF group_exprs <> '{}' THEN
      EXECUTE format('SELECT count(*) FROM (SELECT 1 FROM {{schema}}.records r WHERE %s GROUP BY %s LIMIT %s) g',
                     where_sql, array_to_string(group_exprs, ', '), max_groups + 1)
        INTO group_count USING params, ids;
      IF group_count > max_groups THEN
        RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('groupBy exceeds %s groups', max_groups),
          DETAIL = {{schema}}._detail('groups', max_groups, group_count);
      END IF;
    END IF;

    -- ".*" makes it the whole row even if a field or an aggregate has the alias for its name.
    sql := format('SELECT to_jsonb(_md_grp_row.*), NULL::jsonb, NULL::jsonb FROM (SELECT %s FROM {{schema}}.records r WHERE %s %s LIMIT %s) _md_grp_row',
                  array_to_string(sel_pairs, ', '), where_sql,
                  CASE WHEN group_exprs <> '{}' THEN 'GROUP BY ' || array_to_string(group_exprs, ', ') ELSE '' END, lim + 1);

  ELSE
    -- ===== Row mode =====
    -- ORDER BY: up to three columns, each with its own direction, then the row id.
    sort_items := coalesce(nullif(spec->'sort', 'null'::jsonb), '[]'::jsonb);
    IF jsonb_typeof(sort_items) <> 'array' THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'sort must be an array';
    END IF;
    IF jsonb_array_length(sort_items) > 3 THEN
      RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'at most 3 sort fields';
    END IF;
    IF sort_items = '[]'::jsonb THEN
      sort_items := '[{"field": "created_at"}]';
    END IF;
    FOR s IN SELECT * FROM jsonb_array_elements(sort_items) LOOP
      IF s->>'field' IS NULL THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'sort entries must be {"field": name, "dir": "asc" or "desc"}';
      END IF;
      IF s->>'field' IN ('created_at', 'updated_at') THEN
        ftype := 'datetime';
        sort_exprs := sort_exprs || ('r.' || (s->>'field'));
      ELSE
        ftype := {{schema}}._field_type(fields, s->>'field');
        IF ftype IN ('json', 'relation_many') THEN
          RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('cannot sort by %s field %s', ftype, s->>'field'),
            DETAIL = {{schema}}._detail(NULL, field => s->>'field');
        END IF;
        sort_exprs := sort_exprs || {{schema}}._fexpr(s->>'field', ftype);
      END IF;
      dir := lower(coalesce(s->>'dir', 'asc'));
      IF dir NOT IN ('asc','desc') THEN
        RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'sort dir must be asc or desc';
      END IF;
      sort_types := sort_types || ftype;
      sort_dirs := sort_dirs || dir;
      sort_sig := sort_sig || jsonb_build_array(jsonb_build_array(s->>'field', dir));
    END LOOP;
    -- The id follows the last column. With a single direction that is v0.1's order, and
    -- with a single column it is the order of that field's index, scanned either way.
    n_sort := array_length(sort_exprs, 1) + 1;
    sort_exprs := sort_exprs || 'r.id'::text;
    sort_types := sort_types || 'uuid'::text;
    sort_dirs := sort_dirs || sort_dirs[n_sort - 1];
    SELECT string_agg(o.expr || CASE o.dir WHEN 'asc' THEN ' ASC NULLS LAST' ELSE ' DESC NULLS FIRST' END, ', ' ORDER BY o.pos),
           string_agg(format('%s AS k%s', o.expr, o.pos), ', ' ORDER BY o.pos), string_agg('q.k' || o.pos, ', ' ORDER BY o.pos)
      INTO order_sql, key_cols, key_names FROM unnest(sort_exprs, sort_dirs) WITH ORDINALITY AS o(expr, dir, pos);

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
        OR (cursor_vals->>(i - 1) IS NULL AND sort_exprs[i] IN ('r.id', 'r.created_at', 'r.updated_at'))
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
    -- confines the lookup; one that is not a uuid finds nothing. "customer.address" is
    -- accepted, but only the first hop is expanded in v1.
    FOR e IN SELECT u.name FROM (SELECT split_part(x.name, '.', 1) AS name, min(x.pos) AS pos
               FROM unnest({{schema}}._spec_names(spec, 'expand')) WITH ORDINALITY AS x(name, pos) GROUP BY 1) u ORDER BY u.pos LOOP
      ftype := {{schema}}._field_type(fields, e);
      IF ftype NOT IN ('relation', 'relation_many') THEN
        RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = format('%s is not a relation field', e), DETAIL = {{schema}}._detail(NULL, field => e);
      END IF;
      expand_names := expand_names || e;
      expand := expand || jsonb_build_array(jsonb_build_object('name', e, 'many', ftype = 'relation_many',
        'any', NOT {{schema}}._has_target(fields->e->'options'), 'target', {{schema}}._target(fields->e->'options')));
    END LOOP;

    -- One row more than the page has tells whether there is a next one. The fields to expand are
    -- left out of the row; what they refer to comes separately.
    sql := format('SELECT q.data - $3 || jsonb_build_object(''id'', q.id, ''created_at'', q.created_at, ''updated_at'', q.updated_at), %s, jsonb_build_array(%s)
                     FROM (SELECT r.id, r.data, r.created_at, r.updated_at, %s FROM {{schema}}.records r WHERE %s %s ORDER BY %s LIMIT %s) q',
                  CASE WHEN expand = '[]'::jsonb THEN 'NULL::jsonb' ELSE '(SELECT jsonb_object_agg(x.f->>''name'',
                    (SELECT coalesce(jsonb_agg(t.id ORDER BY t.pos), ''[]'') FROM {{schema}}._refs(q.data->(x.f->>''name''), (x.f->>''many'')::boolean) t))
                    FROM jsonb_array_elements($4) AS x(f))' END,
                  key_names, key_cols, where_sql, cursor_sql, order_sql, lim + 1);
  END IF;

  -- Rows are produced one at a time and it stops at the one that exceeds max_bytes, so an
  -- answer that is too large costs no more than one that is not. A row, its place in the order
  -- and the filter it passed come from one statement, so they agree under concurrent writes.
  OPEN c FOR EXECUTE sql USING params, ids, expand_names, expand;
  LOOP
    FETCH c INTO item, row_refs, row_key;
    EXIT WHEN NOT FOUND;
    IF n = lim THEN more := true; EXIT; END IF;
    n := n + 1;
    bytes := bytes + octet_length(item::text) + CASE WHEN n > 1 THEN 2 ELSE 0 END;
    IF bytes > max_bytes THEN PERFORM {{schema}}._too_large(max_bytes, bytes); END IF;
    items := array_append(items, item);
    last_key := row_key;
    IF row_refs IS NOT NULL THEN
      n_refs := n_refs + (SELECT sum(jsonb_array_length(x.ids)) FROM jsonb_each(row_refs) AS x(name, ids));
      IF n_refs <= max_expand THEN refs := array_append(refs, row_refs); END IF;  -- otherwise only counted
    END IF;
  END LOOP;
  CLOSE c;

  -- A page can be thousands of times larger with its targets than without. So they are counted
  -- before one of them is read, then measured before one of them is copied.
  IF expand <> '[]'::jsonb THEN
    IF n_refs > max_expand THEN
      RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = format('expand would embed %s records on this page, the limit is %s; ask for fewer rows', n_refs, max_expand),
        DETAIL = {{schema}}._detail('expand_targets', max_expand, n_refs);
    END IF;

    -- Each target is fetched by its id, in a subquery of its own. As a join the planner may read
    -- all of the tenant's records instead, for it takes the lists of ids for long ones. And
    -- under RLS only a leakproof condition can use an index, which the cast to uuid is not:
    -- it is done one level out, and OFFSET 0 keeps it there.
    used := bytes;
    OPEN c FOR
      SELECT (SELECT octet_length(r.data::text) FROM {{schema}}.records r
               WHERE r.id = t.id AND (t.anywhere OR r.collection_id = t.target))
        FROM (SELECT i.id::uuid AS id, (x.f->>'any')::boolean AS anywhere, (x.f->>'target')::uuid AS target
                FROM unnest(refs) AS p(ids), jsonb_array_elements(expand) AS x(f), jsonb_array_elements_text(p.ids->(x.f->>'name')) AS i(id)
              OFFSET 0) t;
    LOOP
      FETCH c INTO piece;
      EXIT WHEN NOT FOUND;
      used := used + coalesce(piece, 0);  -- null: it does not exist, or is not in the declared collection
      IF used > max_bytes THEN PERFORM {{schema}}._too_large(max_bytes, used); END IF;
    END LOOP;
    CLOSE c;

    -- Counted again as they are embedded: this is the exact size, and a target may have grown.
    OPEN c FOR
      SELECT p.item || (SELECT jsonb_object_agg(x.f->>'name', CASE WHEN (x.f->>'many')::boolean THEN coalesce(l.targets, '[]') ELSE l.targets->0 END)
                          FROM jsonb_array_elements(expand) AS x(f) CROSS JOIN LATERAL (
                            SELECT jsonb_agg(d.doc ORDER BY d.pos) FILTER (WHERE d.doc IS NOT NULL) AS targets FROM (
                              SELECT t.pos, (SELECT r.data || jsonb_build_object('id', r.id) FROM {{schema}}.records r
                                              WHERE r.id = t.id AND (t.anywhere OR r.collection_id = t.target)) AS doc
                                FROM (SELECT i.id::uuid AS id, i.pos, (x.f->>'any')::boolean AS anywhere, (x.f->>'target')::uuid AS target
                                        FROM jsonb_array_elements_text(p.ids->(x.f->>'name')) WITH ORDINALITY AS i(id, pos)
                                      OFFSET 0) t
                              OFFSET 0) d) l)
        FROM (SELECT * FROM unnest(items, refs) WITH ORDINALITY AS u(item, ids, pos) ORDER BY u.pos) p;
    items := '{}'; bytes := 2;
    LOOP
      FETCH c INTO item;
      EXIT WHEN NOT FOUND;
      bytes := bytes + octet_length(item::text) + CASE WHEN bytes > 2 THEN 2 ELSE 0 END;
      IF bytes > max_bytes THEN PERFORM {{schema}}._too_large(max_bytes, bytes); END IF;
      items := array_append(items, item);
    END LOOP;
    CLOSE c;
  END IF;

  IF sort_exprs = '{}' THEN  -- aggregates have no order to continue from
    answer := jsonb_build_object('cursor', NULL, 'truncated', more);
  ELSE
    answer := jsonb_build_object('cursor', CASE WHEN more THEN translate(encode(convert_to(
      jsonb_build_object('s', sort_sig, 'k', last_key)::text, 'UTF8'), 'base64'), E'\n', '') END);
  END IF;
  answer := answer || jsonb_build_object('rows', '[]'::jsonb,
    'stats', jsonb_build_object('ms', round(extract(epoch FROM clock_timestamp() - t0) * 1000)));
  used := octet_length(answer::text) - 2 + bytes;
  IF used > max_bytes THEN PERFORM {{schema}}._too_large(max_bytes, used); END IF;
  PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 1, 0, n);
  RETURN answer || jsonb_build_object('rows', to_jsonb(items));

-- Values were checked above, so what still fails to cast is in the records: a retyped field
-- keeps its old values. Postgres' own message would quote them.
EXCEPTION
  WHEN data_exception THEN
    RAISE EXCEPTION USING ERRCODE = 'MD003', MESSAGE = 'a stored value does not fit the type of its field';
  WHEN statement_too_complex OR too_many_columns OR too_many_arguments THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'the spec is too complex';
  WHEN program_limit_exceeded THEN
    RAISE EXCEPTION USING ERRCODE = 'MD004', MESSAGE = 'the answer is larger than Postgres can build; ask for fewer rows',
      DETAIL = {{schema}}._detail('response_bytes', max_bytes);
END $$;

-- ---------------------------------------------------------------------------
-- Mutations
-- ---------------------------------------------------------------------------

-- One INSERT for the whole batch, so the quota is checked once.
CREATE OR REPLACE FUNCTION {{schema}}.insert_records(cid uuid, docs jsonb) RETURNS jsonb
LANGUAGE plpgsql SECURITY INVOKER AS $$
DECLARE meta record; d jsonb; ids uuid[];
BEGIN
  PERFORM {{schema}}._lock_collection(cid);
  meta := {{schema}}._fields_for(cid);
  IF jsonb_typeof(docs) IS DISTINCT FROM 'array' THEN
    RAISE EXCEPTION USING ERRCODE = 'MD007', MESSAGE = 'docs must be an array';
  END IF;
  FOR d IN SELECT * FROM jsonb_array_elements(docs) LOOP
    PERFORM {{schema}}._validate_doc(d, meta.fields);
  END LOOP;
  PERFORM {{schema}}._check_relations(docs, meta.fields);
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
  PERFORM {{schema}}._lock_collection(cid);
  meta := {{schema}}._fields_for(cid);
  PERFORM {{schema}}._validate_doc(patch, meta.fields);
  PERFORM {{schema}}._check_relations(jsonb_build_array(patch), meta.fields);
  SELECT coalesce(array_agg(key), '{}') INTO nulls FROM jsonb_each(patch) WHERE jsonb_typeof(value) = 'null';
  UPDATE {{schema}}.records r
     SET data = (r.data || {{schema}}._strip_top_nulls(patch)) - nulls, updated_at = now()
   WHERE r.id = rid AND r.collection_id = cid;
  IF NOT FOUND THEN
    RAISE EXCEPTION USING ERRCODE = 'MD006', MESSAGE = 'record not found', DETAIL = {{schema}}._detail('record');
  END IF;
  PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 0, 1, 0);
END $$;

CREATE OR REPLACE FUNCTION {{schema}}.delete_records(cid uuid, rids uuid[]) RETURNS bigint
LANGUAGE plpgsql SECURITY INVOKER AS $$
DECLARE meta record; n bigint;
BEGIN
  PERFORM {{schema}}._lock_collection(cid);
  meta := {{schema}}._fields_for(cid);
  DELETE FROM {{schema}}.records r WHERE r.collection_id = cid AND r.id = ANY(rids);
  GET DIAGNOSTICS n = ROW_COUNT;
  PERFORM {{schema}}._bump_usage(meta.database_id, meta.tenant_id, 0, n::int, 0);
  RETURN n;
END $$;

-- ---------------------------------------------------------------------------
-- Grants. Functions are executable by PUBLIC as created; tables are not.
-- ---------------------------------------------------------------------------

-- With everything = false, what this file adds to the grants of 001 and 002. With true, all of
-- them: that is Store.EnsureGrants, for a schema restored from a dump without privileges.
CREATE OR REPLACE FUNCTION {{schema}}._apply_grants(everything boolean) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE r text; f text;
  owner_only constant text[] := ARRAY['snapshot_usage()', '_apply_grants(boolean)', '_count_records()', '_delete_collection_records()'];
BEGIN
  IF everything AND NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'multidb_app') THEN
    BEGIN
      CREATE ROLE multidb_app NOLOGIN;
    EXCEPTION WHEN insufficient_privilege THEN
      RAISE NOTICE 'multidb: cannot create role multidb_app; create it manually';
    END;
  END IF;

  FOR r IN SELECT rolname FROM pg_roles WHERE rolname IN ('multidb_app', 'authenticated') ORDER BY 1 LOOP
    IF everything THEN
      EXECUTE format('GRANT USAGE ON SCHEMA {{schema}} TO %I', r);
      EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {{schema}} TO %I', r);
      EXECUTE format('REVOKE ALL ON {{schema}}._schema FROM %I', r);
    END IF;
    -- Read-only, also after 001's blanket grant when the full script is applied again.
    EXECUTE format('REVOKE ALL ON {{schema}}.field_indexes, {{schema}}._database_totals FROM %I', r);
    EXECUTE format('GRANT SELECT ON {{schema}}.field_indexes, {{schema}}._database_totals TO %I', r);
    EXECUTE format('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA {{schema}} TO %I', r);
  END LOOP;

  FOREACH f IN ARRAY owner_only LOOP
    EXECUTE format('REVOKE EXECUTE ON FUNCTION {{schema}}.%s FROM PUBLIC', f);
    FOR r IN SELECT rolname FROM pg_roles WHERE rolname IN ('multidb_app', 'authenticated') LOOP
      EXECUTE format('REVOKE EXECUTE ON FUNCTION {{schema}}.%s FROM %I', f, r);
    END LOOP;
  END LOOP;
  REVOKE EXECUTE ON FUNCTION {{schema}}._index_candidates(uuid, jsonb) FROM PUBLIC;

  -- To PostgREST `databases` is an ordinary table, and the quotas are in it. Its users may
  -- create and rename their databases, not write settings. Each privilege is narrowed only
  -- where it is still table-wide, so a host that granted less keeps that.
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
    IF has_table_privilege('authenticated', '{{schema}}.databases', 'INSERT') THEN
      REVOKE INSERT ON {{schema}}.databases FROM authenticated;
      GRANT INSERT (tenant_id, name) ON {{schema}}.databases TO authenticated;
    END IF;
    IF has_table_privilege('authenticated', '{{schema}}.databases', 'UPDATE') THEN
      REVOKE UPDATE ON {{schema}}.databases FROM authenticated;
      GRANT UPDATE (name) ON {{schema}}.databases TO authenticated;
    END IF;
  END IF;
END $$;

DO $$ BEGIN PERFORM {{schema}}._apply_grants(false); END $$;
