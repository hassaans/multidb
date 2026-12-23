# Security model

multidb puts many tenants' data in the same tables and relies on Postgres Row Level
Security to keep them apart. This page says exactly what that relies on, so you can check
your deployment against it.

## Tenancy

- Every tenant table (`databases`, `collections`, `fields`, `records`, `field_indexes`,
  `_database_totals`, `usage_daily`, `usage_snapshot`) has a `tenant_id text NOT NULL` column and one policy:
  `USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant())`.
- `current_tenant()` returns the transaction-local setting `app.tenant_id` if it is
  non-blank, else `auth.uid()::text` when a Supabase `auth` schema exists, else NULL.
  NULL makes every policy false: no rows visible, no rows writable.
- Child rows reference `(parent_id, tenant_id)` through composite foreign keys. Foreign
  keys are checked as the table owner and ignore RLS, so without the tenant in the key a
  tenant could hang rows off a parent it only knew the id of.
- All functions are `SECURITY INVOKER`, with [three exceptions](#security-definer-functions).
  The caller's role and tenant decide what they can touch. Record metadata is appended after
  document data so a field cannot shadow `id`, `created_at` or `updated_at` (those names are rejected anyway).

## What the Go layer trusts

`Store.Tenant(id)` trusts the caller. Resolving a request to a tenant id (verifying a
JWT, looking up an API key) is your service's job and happens before multidb is involved.
The Go side refuses an empty tenant id with `ErrForbidden` rather than passing it on.

## Roles

| Role | Used for | Must be |
|---|---|---|
| admin (`postgres` on Supabase) | `Ensure`, `EnsureGrants`, `Snapshot`, `Usage`, `UsageDaily`, `SetDatabaseSettings`, `PruneIndexes`, building and dropping field indexes | Schema owner. Bypasses RLS. Never used for tenant queries. |
| `multidb_app` | The Go query pool | A plain login role: not a superuser, not the owner, no `BYPASSRLS`. |
| `authenticated` (Supabase) | PostgREST callers | Granted table access under RLS and `EXECUTE` on the functions. |

Tenant roles cannot call `snapshot_usage()`, which covers all tenants, and can only read
`field_indexes` and `_database_totals`. `authenticated` cannot write `databases.settings`.

A dump taken or restored with `--no-privileges` loses all of this. `Ensure` notices and grants it
again. It leaves privileges you took away yourself as they are; `EnsureGrants` restores
everything to the state of a fresh install.

`Ensure` creates `multidb_app` as NOLOGIN when it has permission; you give it a password
and `LOGIN`. If the role cannot be created, create it yourself before running `Ensure`.

**Check your deployment:** as the query role, `SELECT rolsuper, rolbypassrls FROM pg_roles
WHERE rolname = current_user` must return `false, false`, and
`SELECT nspowner::regrole FROM pg_namespace WHERE nspname = 'multidb'` must not be that role.

## Query safety

- The spec is compiled to SQL in PL/pgSQL. Field names are looked up in the collection's
  field map before use and quoted with `format('%L'/'%I')`; values are bound as parameters
  through a single `jsonb` argument. Nothing from the spec is spliced into SQL as text.
- No function takes SQL as an argument. Tenant roles may execute the internal functions too, since
  `query()` runs as its caller, and PostgREST offers them all as `rpc()`: each has to be safe with
  any argument. `TestTenantRolesCanOnlyCallSafeFunctions` holds the complete list.
- `statement_timeout` is set per transaction by the Go side (`WithStatementTimeout`). For RPC
  callers set it on the role: `ALTER ROLE authenticated SET statement_timeout = '5s'`. A function
  cannot shorten the statement it runs in, so v0.1's `multidb.statement_timeout` does not
  protect you. A timed-out query surfaces as `ErrLimitExceeded`.
- Page size, groups, embedded records and the bytes of a response are capped (`max_limit`,
  `max_groups`, `max_expand_ids`, `max_response_bytes`), before the answer is built. A caller who
  can run arbitrary SQL can raise the caps, a PostgREST caller cannot.
- Filter values are checked against the field type first. Where Postgres still refuses a stored
  value, its message, which quotes the value, is replaced by a generic one.
- Cursors are base64 JSON of the sort and the last row's sort values. They carry nothing the
  caller has not seen, are checked against the spec's sort and bound as parameters. A forged
  one only moves the starting point within the tenant's own rows.

## Field indexes

`CreateIndex` and `DropIndex` run DDL on the admin connection on behalf of a tenant. What
keeps that safe:

- The collection and field are first looked up on the tenant's own connection under RLS.
  Another tenant's collection is `ErrNotFound` before the admin connection is touched.
- No SQL comes from the caller. The expression follows from the declared field type, the
  field name is the stored one (`^[a-zA-Z_][a-zA-Z0-9_]*$`) and is quoted, and the index is
  limited to one collection id.
- Index names are `mdx_` plus a hash of collection, field and type. They are computed, never
  read from a table, so nothing stored can point a `DROP INDEX` at something else.
- Tenant roles can only read `field_indexes`. Rows are written by the admin connection.
- The numbers per tenant and in total are capped (`WithMaxIndexes`, `WithMaxTotalIndexes`).
  Indexes cost disk and write time on a
  table all tenants share, so expose the call with that in mind.

## SECURITY DEFINER functions

Three internal functions run as the schema owner. All pin `search_path` to `pg_catalog`.

### _index_candidates

Under RLS, Postgres evaluates the policy before any condition that is not marked leakproof.
JSON access and casts are not, so for a tenant role such a condition can never use an index.
`_index_candidates(cid, filter)` therefore runs as the schema owner:

- The tenant comes from `current_tenant()`, not from an argument. Every query in it matches
  `tenant_id` explicitly, and without a tenant it returns NULL.
- The filter goes through the same compiler as every other filter; values are parameters.
- It returns ids of the tenant's own rows only, at most 5,000. `query()` then applies the
  whole filter again under RLS, so a mistake here could not return another tenant's record.

It needs an owner that bypasses the policies, which the owner of a table does unless you
set `FORCE ROW LEVEL SECURITY`. With that set, indexes stop helping filters; isolation is
not affected.

### _count_records and _delete_collection_records

The triggers that keep `_database_totals`, on which the quotas rest. They run as the owner so
that tenant roles need no write access to the totals, which would let them reset their own.

- They take no arguments. What they count or delete follows from the rows of the statement that
  fired them, which passed RLS, or from the collection being deleted.
- They refuse to run on any other table, and tenant roles have no `EXECUTE` on them, so nobody can
  attach them to a table of their own and feed them forged rows.

## Quotas

- Quotas live in `databases.settings`. `authenticated` cannot write that column, neither when
  creating a database nor later. `multidb_app` can, for `Tenant.UpdateDatabaseSettings`: if the
  limits are yours to set, use `Store.SetDatabaseSettings` and do not expose the tenant method.
- They count uncompressed bytes, so a document that compresses well does not get past them.
- A collection cannot be moved to another database, which would move records past its quota.
- They limit one database, not a tenant. Limit how many databases a tenant can create in
  your service if that matters.
- Writers to one database queue on the row with its totals, so a tenant can slow down its own
  database but not others.

## Known limitations

- Relations are checked when written, not kept: deleting a record leaves references to it,
  and a target deleted at the same moment as the write can slip through. A relation field
  without a `collection` option accepts any uuid and expands to any record of the tenant.
- Validation lives in the functions. A role with direct table access to `records`
  (`authenticated`, under RLS) can write documents that skip it, though not the quotas.
- Usage counters are for metering, not enforcement. A failed call is not counted, a killed Go
  process loses what it had not flushed, and a role that can run arbitrary SQL can turn
  counting off (`multidb.defer_usage`), just as it can choose `app.tenant_id`.
- On Supabase, `authenticated` has had write access to all tenant tables since v0.1, so a user
  can edit the `usage_daily` rows of their own databases. Do not bill from them without
  revoking that; the functions run as the caller, so revoking it also means RPC calls can no
  longer record usage.

## Reporting

See [`SECURITY.md`](../SECURITY.md) for how to report a vulnerability.
