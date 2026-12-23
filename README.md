# multidb

[![CI](https://github.com/hassaans/multidb/actions/workflows/ci.yml/badge.svg)](https://github.com/hassaans/multidb/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/hassaans/multidb.svg)](https://pkg.go.dev/github.com/hassaans/multidb)

Run many NoSQL-style document databases on a single Postgres, including a hosted
Supabase project.

Each tenant creates **databases**, **collections**, typed **fields** and JSON **records**
through the API. Nothing a tenant does ever runs DDL: everything lives in a handful of
tables inside one schema, and Row Level Security keeps tenants apart. All query logic is
PL/pgSQL, so the same `query(spec)` function serves Go callers and Supabase's
PostgREST `rpc('query')`.

```
tenant ─┬─ database "shop"
        │    ├─ collection "customers"   fields: name text, country text
        │    └─ collection "orders"      fields: status text, amount number, customer relation→customers
        └─ database "blog" …
```

## Install

```
go get github.com/hassaans/multidb
```

Requires Postgres 14 or newer. CI runs the suite on Postgres 14, 15, 16 and 17, including a
simulation of Supabase's roles.

## Quick start

```go
ctx := context.Background()

// Query role: a non-superuser (multidb_app) so RLS applies. Admin role: owns the schema.
s, err := multidb.Open(ctx, os.Getenv("MULTIDB_DSN"),
    multidb.WithAdminDSN(os.Getenv("MULTIDB_ADMIN_DSN")))
if err != nil { log.Fatal(err) }
defer s.Close()
if err := s.Ensure(ctx); err != nil { log.Fatal(err) } // idempotent; safe on every start

t := s.Tenant(userID) // every call below runs under RLS for this tenant
shop, _ := t.CreateDatabase(ctx, "shop")
orders, _ := t.CreateCollection(ctx, shop.ID, "orders")
t.AddField(ctx, orders.ID, multidb.FieldSpec{Name: "status", Type: multidb.TypeText})
t.AddField(ctx, orders.ID, multidb.FieldSpec{Name: "amount", Type: multidb.TypeNumber})

ids, _ := t.Insert(ctx, orders.ID, []json.RawMessage{
    json.RawMessage(`{"status":"open","amount":120}`),
    json.RawMessage(`{"status":"open","amount":80}`),
})

res, _ := t.Query(ctx, multidb.QuerySpec{
    Collection: orders.ID.String(),
    Filter:     multidb.And(multidb.Eq("status", "open"), multidb.Op("amount", "$gte", 100)),
    Sort:       []multidb.Sort{{Field: "amount", Dir: "desc"}},
    Limit:      50,
})
for _, row := range res.Rows { fmt.Println(string(row)) }
// {"amount": 120, "status": "open", "id": "…", "created_at": "…", "updated_at": "…"}
```

## The query spec

One JSON document drives every read. The same document goes to `Tenant.Query` in Go and
to `rpc('query', { spec })` on Supabase.

```json
{
  "v": 1,
  "collection": "9b2c…",
  "filter":    { "status": "open", "amount": { "$gte": 100 }, "$or": [ { "paid": true }, { "tags": { "$contains": ["vip"] } } ] },
  "sort":      [ { "field": "amount", "dir": "desc" }, { "field": "status", "dir": "asc" } ],
  "limit":     50,
  "cursor":    "…opaque, from the previous page…",
  "expand":    [ "customer" ],
  "groupBy":   [ "status" ],
  "aggregate": { "total": { "sum": "amount" }, "n": { "count": "*" } }
}
```

Operators: `$eq $ne $gt $gte $lt $lte $in $nin $exists $contains $startsWith` on fields,
`$and $or $not` to combine. Field types: `text number boolean date datetime json relation
relation_many`. Sort by up to three fields, each in its own direction. Pagination is
keyset-based and stable under concurrent writes. Pages, embedded records and the size of a
response are capped. The full contract, including error codes, is in [`docs/spec.md`](docs/spec.md).

## Quotas, relations, indexes, usage

```go
// Limit a database. Inserts and updates beyond it fail with multidb.ErrQuota, and a
// *multidb.Error says which limit, how high it is and how much is used.
s.SetDatabaseSettings(ctx, userID, shop.ID, json.RawMessage(`{"max_records": 10000, "max_bytes": 50000000, "max_record_bytes": 65536}`))
stats, _ := t.DatabaseStats(ctx, shop.ID) // what it holds now: Records, Bytes

// A relation with a target only accepts records of that collection.
t.AddField(ctx, orders.ID, multidb.FieldSpec{Name: "customer", Type: multidb.TypeRelation,
    Options: json.RawMessage(`{"collection":"` + customers.ID.String() + `"}`)})

// Index a field; queries that filter or sort on it use the index on their own.
t.CreateIndex(ctx, orders.ID, "amount")

// Reads, writes and rows per day. Counted in memory and written every 5 seconds.
usage, _ := s.Usage(ctx, shop.ID.String(), from, to)       // the sum
perDay, _ := s.UsageDaily(ctx, shop.ID.String(), from, to) // one entry per UTC day
```

- `Close` writes the usage still in memory, so call it on shutdown. On AWS Lambda call
  `s.FlushUsage(ctx)` before returning, or open with `multidb.WithUsageFlushInterval(0)`.
- `multidb.WithUsageFlushErrorHandler(fn)` hears about usage that could not be written.
- Run `s.Snapshot(ctx)` and `s.PruneIndexes(ctx)` from a daily job.

## Upgrading from v0.1

`Ensure` with the new version (or the new `multidb-sql` script) upgrades in place; the Go API
only gained methods. Worth knowing:

- Run `Ensure` before the new code serves traffic: it needs the new functions. Services
  still on v0.1 keep working on the upgraded schema.
- The upgrade counts all records once and holds back writes while it does.
- A response is limited to 4 MiB and 500 embedded records. Raise `WithMaxResponseBytes` and
  `WithMaxExpandIDs` if you need more.
- Bytes in `Usage` and in new snapshots are the length of the documents as JSON, no longer
  their compressed size.
- Specs that used to fail with a raw Postgres error, or `$in` with values of another type, now
  fail with a typed one.
- On Supabase, `authenticated` can no longer write `databases.settings`.
- If your query role is not `multidb_app` or `authenticated`, run
  `GRANT SELECT ON multidb.field_indexes, multidb._database_totals TO <role>`.
- Relation fields that already name a `collection` are now enforced on write.
- Dates without an offset are read as UTC whatever the session says, and words like `today`
  are refused.
- Usage reaches `usage_daily` a few seconds late. `Usage` still includes it.

## Supabase

```
go run github.com/hassaans/multidb/cmd/multidb-sql@latest > supabase/migrations/$(date +%Y%m%d%H%M%S)_multidb.sql
supabase db push
```

Then add `multidb` to the exposed schemas in the API settings and call the functions
with `supabase-js`:

```ts
const { data, error } = await supabase.schema('multidb').rpc('query', {
  spec: { v: 1, collection, filter: { status: 'open' }, limit: 50 },
})
```

`current_tenant()` falls back to `auth.uid()`, so every signed-in user is a tenant with
no extra configuration. Details: [`docs/supabase.md`](docs/supabase.md) and
[`examples/supabase`](examples/supabase).

## Security model

- Tenant tables carry `tenant_id`; one RLS policy per table compares it with
  `current_tenant()`, which reads the transaction-local `app.tenant_id` setting (Go path)
  or `auth.uid()` (Supabase path). No tenant, no rows.
- The Go query pool must connect as a role that is neither a superuser nor the schema
  owner; both bypass RLS. `Ensure` creates `multidb_app` for that purpose.
- Child tables reference `(parent_id, tenant_id)`, so a tenant cannot attach rows to a
  parent it merely knows the id of.
- SQL functions are `SECURITY INVOKER`, except three internal ones: a lookup that lets filters use
  field indexes, and two triggers that keep the totals quotas are checked against.
- Tenants never supply SQL. Indexes are built by the admin role from the declared field.

Read [`docs/security.md`](docs/security.md) before deploying.

## HTTP example

[`examples/httpserver`](examples/httpserver) is a complete JSON API over the library with
a pluggable `Authenticator`. Run it with `MULTIDB_DSN`, `MULTIDB_ADMIN_DSN` and
`MULTIDB_TOKENS="token=tenant"`.

## Development

```
make test     # go test -race ./...; starts an embedded Postgres, or uses MULTIDB_TEST_DSN
make lint     # go vet + golangci-lint
```

Tests need a real Postgres because RLS is the point; there is no in-memory fake. Every
tenant call in the suite runs as the non-superuser `multidb_app` role.

## Status

Pre-1.0. The API may still change in minor versions.

## License

MIT, see [`LICENSE`](LICENSE).
