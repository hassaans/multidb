# multidb on Supabase

Supabase is a hosted Postgres with PostgREST in front of it, so multidb works there in two
ways at once: Go services talk to the database through the pooler, and browser or mobile
clients call the SQL functions directly with `supabase-js`. Both paths hit the same tables
and the same RLS policies.

## 1. Install the schema

Either let a Go service run `Store.Ensure` with the `postgres` role's DSN, or generate the
SQL and ship it as a migration:

```sh
go run github.com/hassaans/multidb/cmd/multidb-sql@latest -schema multidb \
  > supabase/migrations/$(date +%Y%m%d%H%M%S)_multidb.sql
supabase db push
```

The script is idempotent and records its version in `multidb._schema`, so a later `Ensure`
from Go is a no-op. To upgrade, generate it again with the new version and ship it as another
migration, or run the new `Ensure`; both upgrade an existing install in place. It creates the
`multidb_app` role (NOLOGIN) if it can, and grants the PostgREST `authenticated` role access to
the tables (under RLS) and functions.

## 2. Expose the schema to PostgREST

Dashboard → Project Settings → API → **Exposed schemas**: add `multidb`. Or in
`supabase/config.toml`:

```toml
[api]
schemas = ["public", "graphql_public", "multidb"]
```

## 3. Call it from the client

```ts
import { createClient } from '@supabase/supabase-js'
const supabase = createClient(SUPABASE_URL, SUPABASE_ANON_KEY)
const db = supabase.schema('multidb')

// Create a database and a collection: plain table inserts under RLS.
const { data: shop } = await db.from('databases').insert({ tenant_id: user.id, name: 'shop' }).select().single()
const { data: orders } = await db.from('collections')
  .insert({ database_id: shop.id, tenant_id: user.id, name: 'orders' }).select().single()
await db.from('fields').insert([
  { collection_id: orders.id, tenant_id: user.id, name: 'status', type: 'text' },
  { collection_id: orders.id, tenant_id: user.id, name: 'amount', type: 'number' },
])

// Records go through the functions so they are validated.
const { data: ids } = await db.rpc('insert_records', {
  cid: orders.id, docs: [{ status: 'open', amount: 120 }, { status: 'open', amount: 80 }],
})
const { data, error } = await db.rpc('query', {
  spec: { v: 1, collection: orders.id, filter: { amount: { $gte: 100 } }, sort: [{ field: 'amount', dir: 'desc' }], limit: 50 },
})
// data = { rows: [...], cursor: null, stats: { ms: 2 } }
await db.rpc('update_record', { cid: orders.id, rid: ids[0], patch: { status: 'paid' } })
await db.rpc('delete_records', { cid: orders.id, rids: ids })
```

`tenant_id` must equal `auth.uid()::text` on direct inserts; RLS rejects anything else.
The complete example lives in [`examples/supabase`](../examples/supabase).

## How tenants resolve

`current_tenant()` returns the transaction-local `app.tenant_id` when a Go service set
it, otherwise `auth.uid()::text`. Signed-in users are therefore tenants automatically.
Anonymous requests have no tenant and see nothing. Errors raised by the functions arrive
in `error.code` (`MD001`…`MD007`, see [`spec.md`](spec.md#errors)) and `error.message`.
`error.details` is a JSON string with the [fields for programs](spec.md#error-fields), such as
which limit was hit.

## Go services through the pooler

Use the transaction-mode pooler (Supavisor, port 6543) for serverless or many-instance
deployments. The pool is configured for the simple protocol (`QueryExecModeExec`) so it
works without named prepared statements, and the per-call settings are applied with
`set_config(..., true)` inside the transaction so nothing leaks between pooled sessions.

Create a login for the query role, then:

```sql
ALTER ROLE multidb_app LOGIN PASSWORD '…';
```

```go
s, err := multidb.Open(ctx,
    "postgres://multidb_app.<ref>:<pw>@aws-0-<region>.pooler.supabase.com:6543/postgres",
    multidb.WithAdminDSN("postgres://postgres.<ref>:<pw>@aws-0-<region>.pooler.supabase.com:5432/postgres"),
    multidb.WithMaxConns(2))
```

`Ensure` needs the admin DSN once (on deploy or first start). Never run tenant queries as
`postgres`: it owns the schema and bypasses RLS.

## Limits for RPC callers

The Go options do not apply to PostgREST callers. They get the defaults, or what you set:

```sql
-- How long a statement of a signed-in user may run.
ALTER ROLE authenticated SET statement_timeout = '5s';
NOTIFY pgrst, 'reload config';

-- Lower caps than the defaults. On the role PostgREST logs in with, not on authenticated.
ALTER ROLE authenticator SET multidb.max_limit = '200';
ALTER ROLE authenticator SET multidb.max_groups = '1000';
ALTER ROLE authenticator SET multidb.max_response_bytes = '1048576';
ALTER ROLE authenticator SET multidb.max_expand_ids = '200';
```

PostgREST switches to `authenticated` inside a connection of `authenticator`, and carries over
only settings Postgres itself knows. `multidb.*` settings on `authenticated`, which v0.1
suggested, are ignored. On `authenticator` they apply to its new connections, so restart the API
once, or end the old ones as `postgres`:
`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'authenticator'`.

Set `statement_timeout` itself, not the `multidb.statement_timeout` that v0.1 suggested. That one
is applied inside the function, when the clock of the running statement has already started, so
it never stops the query it was meant for.

## Usage metering

`usage_daily` counts reads, writes and rows returned per database per day as queries run.
`snapshot_usage()` records bytes and record counts; schedule it with `pg_cron`:

```sql
SELECT cron.schedule('multidb-snapshot', '5 0 * * *', $$SELECT multidb.snapshot_usage()$$);
```

Or call `Store.Snapshot` from a scheduled job. Read totals with `Store.Usage` or straight
from the two tables as `postgres`.

RPC calls are counted immediately. Go services write their counts every few seconds; see
[Usage counters](spec.md#usage-counters), in particular for Lambda.

## Quotas

Set limits as `postgres`, from the SQL editor or with `Store.SetDatabaseSettings`:

```sql
UPDATE multidb.databases SET settings = settings || '{"max_records": 10000, "max_bytes": 50000000, "max_record_bytes": 65536}'
 WHERE id = '…';
```

Exceeding one fails with `error.code` `MD005`, a record that is too large with `MD004`. Clients can show how full a database is:

```ts
const { data } = await db.rpc('database_stats', { dbid: shop.id })
// { records: 120, bytes: 18342 }
```

Signed-in users can create and rename their databases but not write `settings`, so the limits
stay in your hands. This is new in v0.2; a client that stored something of its own in
`settings` needs a table of yours for it, or `GRANT UPDATE (settings) ON multidb.databases TO
authenticated` if you set no limits.

A user can still create further databases, each without a limit. If that matters, also
revoke `INSERT` and create databases from your backend.

## Field indexes

Building an index takes DDL rights and cannot run inside a function, so it is done from Go:
`Tenant.CreateIndex` with the admin DSN set, on the direct or session-mode connection (port
5432), not the transaction-mode pooler. Once built, indexes also speed up `rpc('query')`.

Clients that delete collections or databases through PostgREST leave the index behind. Call
`Store.PruneIndexes` from a scheduled job. Renaming, retyping or deleting an indexed field
through PostgREST is refused (`MD007`) until its index is dropped.
