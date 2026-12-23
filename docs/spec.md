# Query spec v1

The spec is a JSON object. `Tenant.Query` marshals `QuerySpec` into it; Supabase callers
send it as the `spec` argument of `rpc('query')`. The SQL function validates every part
and raises a typed error (see [Errors](#errors)) on anything it does not accept.

```json
{
  "v": 1,
  "collection": "<uuid>",
  "filter": { … },
  "sort": [ { "field": "amount", "dir": "desc" } ],
  "limit": 50,
  "cursor": "<opaque>",
  "expand": [ "customer" ],
  "groupBy": [ "status" ],
  "aggregate": { "total": { "sum": "amount" } }
}
```

| Key | Required | Notes |
|---|---|---|
| `v` | yes | Must be `1`. |
| `collection` | yes | Collection id. Unknown or another tenant's collection is `not_found`. |
| `filter` | no | Condition object, see below. Empty means all rows. |
| `sort` | no | Up to 3 fields, each with its own direction. Default `created_at` ascending. |
| `limit` | no | 1..`max_limit` (default 50, max 1000). |
| `cursor` | no | From the previous response. Must be used with the same `filter` and `sort`. |
| `expand` | no | Relation fields to embed one level deep. |
| `groupBy`, `aggregate` | no | Switch to aggregate mode; see below. |

## Field types and values

Records are JSON objects whose keys are the collection's declared fields. Unknown keys are
rejected (`unknown_field`). Values are validated on write:

| Type | JSON value | Notes |
|---|---|---|
| `text` | string | |
| `number` | number | Compared and aggregated as `numeric`. |
| `boolean` | boolean | |
| `date` | string | `YYYY-MM-DD`. Other spellings Postgres reads are accepted, month before day. |
| `datetime` | string | Anything Postgres parses as `timestamptz`, prefer RFC 3339. Without an offset it is UTC. |
| `json` | any | Stored as is. Nested nulls are kept. |
| `relation` | string | A record id (uuid). Field option `{"collection": "<uuid>"}` names the target, see [Relations](#relations). |
| `relation_many` | array of strings | Record ids, same option. |

Dates mean the same whatever the session's `TimeZone` and `DateStyle` are. The relative
words Postgres knows (`now`, `today`, `tomorrow`, `yesterday`) are refused with
`type_mismatch`, because a stored value must not change its meaning overnight.

The names `id`, `created_at` and `updated_at` are reserved for record metadata, which the
query appends to every returned row. Field names match `^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`.

A **top-level null** in a document or patch removes that field. Nulls inside a `json`
value are data and survive.

## Relations

A `relation` or `relation_many` field may name its target: `{"collection": "<uuid>"}`.

| When | Check | Otherwise |
|---|---|---|
| A field is added or updated | `collection` is a uuid | `bad_spec` (`MD007`) |
| | It is a collection of the same database | `not_found` (`MD006`) |
| A record is inserted or updated | Every id is a record of the target collection, visible to the caller | `not_found` (`MD006`) |

- A record of another collection or tenant is reported like one that does not exist.
- A batch insert is refused as a whole. Its documents cannot refer to each other, since
  their ids are only assigned by that insert.
- An update checks only the relations in the patch, so a record with an old bad reference
  can still be edited.
- References are checked when they are written. Deleting a target record leaves the id
  behind, and it expands to `null`.
- Without the option any uuid is accepted, as in v0.1. Fields created under v0.1 whose
  option is not a uuid refuse new references with `bad_spec` until the field is updated.

## Filter

A filter is an object. Each key is either a field name or a combinator.

```json
{ "status": "open" }                              // shorthand for {"status": {"$eq": "open"}}
{ "amount": { "$gte": 100, "$lt": 500 } }          // several operators AND together
{ "$or": [ { "paid": true }, { "amount": { "$gt": 1000 } } ] }
{ "$not": { "status": "closed" } }
{ "$and": [ … ] }
```

| Operator | Applies to | Meaning |
|---|---|---|
| `$eq` | all | Equal. `{"f": null}` matches rows where the field is absent. |
| `$ne` | all | Not equal (`IS DISTINCT FROM`, so absent fields match). |
| `$gt` `$gte` `$lt` `$lte` | text, number, date, datetime | Ordered comparison in the field's type. |
| `$in` `$nin` | all scalar types | Value is an array. |
| `$exists` | all | `true`: the key is present (any value); `false`: absent. |
| `$contains` | text, json, relation_many | Text: substring. json/relation_many: jsonb containment (`@>`). |
| `$startsWith` | text | Prefix match. |
| `$and` `$or` | — | Array of filters. |
| `$not` | — | One filter. |

Values are bound as parameters; nothing from the spec is interpolated into SQL.

## Sort and pagination

- `sort` lists up to 3 fields, each with its own `dir` (`asc` default, or `desc`). The row
  id is always appended as a tiebreak in the direction of the last entry, so order is total.
- `json` and `relation_many` fields cannot be sorted on (`type_mismatch`).
- For each field, ascending puts rows without it last and descending puts them first
  (Postgres `NULLS LAST` / `NULLS FIRST`). Such rows are still paged through correctly.
- The response carries `cursor` when another page exists. Send it back unchanged with the
  same `filter` and `sort`. Cursors are keyset-based: new rows inserted before the cursor
  never shift later pages.
- A cursor remembers the fields and directions it was made for. Used with another sort, or
  altered, it is `bad_spec`. Cursors issued by v0.1 keep working for sorts in one direction.

## Expand

`expand: ["customer"]` replaces the relation's id with the target record (its data plus
`id`), or an array of records for `relation_many`. Only one level is expanded in v1;
`"customer.address"` expands `customer`. A target the tenant cannot see expands to `null`
(or is left out of a `relation_many` array). So does a record outside the field's declared
target collection.

## Aggregate mode

Present `groupBy` and/or `aggregate` and the query returns one row per group instead of
records. `filter` and `limit` still apply; `sort`, `cursor` and `expand` are ignored.

```json
{ "groupBy": ["status"], "aggregate": { "total": { "sum": "amount" }, "n": { "count": "*" } } }
→ { "rows": [ { "status": "open", "total": 200, "n": 2 }, { "status": "closed", "total": 300, "n": 1 } ] }
```

Functions: `count` (`"*"` or a field), `countDistinct`, `sum`, `avg`, `min`, `max`.
`sum` and `avg` require a `number` field. A query that would produce more than
`max_groups` groups (default 10000) is refused with `limit_exceeded`.

## Response

```json
{ "rows": [ … ], "cursor": "…" | null, "stats": { "ms": 3 } }
```

Each row is the record's data with `id`, `created_at` and `updated_at` appended.

## Mutations

`Tenant.Insert`, `Update`, `Delete` and `Get` wrap the SQL functions `insert_records(cid,
docs)`, `update_record(cid, rid, patch)` and `delete_records(cid, rids)`, which Supabase
callers use directly through `rpc()`. Insert validates every document before writing any.
Update merges the patch; a null value removes the key. Delete returns how many rows
existed.

## Quotas

Two keys of `databases.settings` limit a database. Both are optional positive integers up
to 2^63-1; anything else is `bad_spec`. Other keys are left to the caller.

| Key | Limits |
|---|---|
| `max_records` | Number of records in all the database's collections. |
| `max_bytes` | Sum of `pg_column_size(data)` over those records: the stored size of each document, after Postgres' compression, without row headers and indexes. |

These are the numbers `snapshot_usage()` records and `database_stats(dbid)` (Go:
`Tenant.DatabaseStats`) returns live as `{"records": n, "bytes": n}`.

- An insert or update that would end above a limit fails with `quota` (`MD005`) and changes
  nothing. A batch is counted as a whole.
- Only growth is refused. A database above a lowered limit can still be read, deleted from
  and updated in ways that do not add bytes.
- The check is a trigger on `records`, so direct table writes are covered too.
- Writers to a limited database take turns (a row lock on `databases`), which is what makes
  the limit exact under concurrency. Each one counts the database, about 12 ms per 100,000
  records. Databases without a limit pay neither cost.
- Writes to a limited database need `READ COMMITTED` isolation, the default. Others fail
  with SQLSTATE `0A000`, because an older snapshot would miss other writers' records.

Set limits with `Store.SetDatabaseSettings` (admin role) or `Tenant.UpdateDatabaseSettings`.
Both **replace the whole object**: a quota that is left out is removed.

## Field indexes

`Tenant.CreateIndex(ctx, collection, field)` builds an index on one field of one
collection; `DropIndex` and `ListIndexes` complete the set. Specs do not change: `query`
uses an index when it helps.

- Indexable types: `text`, `number`, `boolean`, `date`, `datetime` and `relation`. `json` and
  `relation_many` are `type_mismatch`.
- An index serves `$eq`, `$gt`, `$gte`, `$lt`, `$lte` and `$in` at the top level of the filter
  or under `$and`, as long as those conditions leave at most 5,000 records, and a sort on
  that field alone.
- It does not serve `$or`, `$not`, `$ne`, `$nin`, `$exists`, `$contains` or `$startsWith`.
- `CreateIndex` returns when the index is ready. It blocks neither readers nor writers, but
  waits for open transactions and takes time on a large table, so give it a generous
  deadline. If that expires, the index stays `ready: false` and is not used; call again.
- Renaming or retyping a field drops its index. Create it again if it is still wanted.
  Deleting a field, collection or database drops the indexes below it. Outside the Go API,
  renaming or retyping an indexed field is refused with `bad_spec`.
- An indexed text value can be about 2,700 bytes after compression. A longer one is
  `limit_exceeded`.
- One tenant can have 20 indexes (`WithMaxIndexes`), since all tenants share the table.
- `Store.PruneIndexes` removes indexes left by deletes that bypassed the Go API. Run it from
  the job that calls `Store.Snapshot`.

Indexes are built with DDL rights, so there is no SQL function for them and Supabase
clients cannot create them. See [`security.md`](security.md#field-indexes).

## Usage counters

Every call adds to `usage_daily`: reads, writes and rows returned per database per day.
SQL and PostgREST callers are recorded in their own transaction. The Go `Store` adds up in
memory and writes every 5 seconds (`WithUsageFlushInterval`), so concurrent queries do not
wait for one row.

- `Store.FlushUsage(ctx)` writes what is pending, `Store.Close()` does so on shutdown, and
  `Store.Usage` first flushes the database it reports on.
- A failed flush keeps its numbers for the next one. A process that is killed loses what it
  counted since the last flush.
- Where processes are frozen between requests (AWS Lambda), call `FlushUsage` before
  returning, or set the interval to 0 to record inside each call as v0.1 did.

## Errors

The SQL functions raise custom SQLSTATEs; the Go package maps them to sentinel errors
wrapped in `*multidb.Error` with the function's message. The HTTP column is the mapping
used by `examples/httpserver`.

| SQLSTATE | Name | Go | HTTP | Raised when |
|---|---|---|---|---|
| `MD001` | unknown_field | `ErrUnknownField` | 400 | A filter, sort, expand, aggregate or document names a field the collection lacks. |
| `MD002` | unknown_operator | `ErrUnknownOperator` | 400 | Unknown `$op` or aggregate function. |
| `MD003` | type_mismatch | `ErrTypeMismatch` | 400 | Value does not fit the field type; relative date; sort or index on json; sum/avg on non-number; expand on non-relation. |
| `MD004` | limit_exceeded | `ErrLimitExceeded` | 422 | `limit` out of range, too many groups or indexes, value too long for its index, or statement timeout. |
| `MD005` | quota | `ErrQuota` | 402 | An insert or update would exceed the database's `max_records` or `max_bytes`. |
| `MD006` | not_found | `ErrNotFound` | 404 | Collection, record, database or field not visible to the tenant; relation target or related record not found. |
| `MD007` | bad_spec | `ErrBadSpec` | 400 | Malformed spec: bad version, missing collection, bad cursor or one for another sort, invalid name, invalid quota, malformed relation target. |
| `23505` | unique_violation | `ErrConflict` | 409 | Duplicate database, collection or field name. |
| `42501` | insufficient_privilege | `ErrForbidden` | 403 | No tenant, or RLS refused the row. |

Any other error passes through unchanged.

## Limits and settings

| Setting | Go option | Postgres setting | Default |
|---|---|---|---|
| Rows per page | `WithMaxLimit` | `multidb.max_limit` | 1000 |
| Groups per aggregate | `WithMaxGroups` | `multidb.max_groups` | 10000 |
| Indexes per tenant | `WithMaxIndexes` | none, indexes are made from Go | 20 |
| Usage flush | `WithUsageFlushInterval` | none, SQL callers are recorded at once | 5s |
| Statement timeout | `WithStatementTimeout` | `statement_timeout`, or `multidb.statement_timeout` for RPC callers | 5s from Go; unset for RPC callers until configured |

The Go side applies its options per transaction. Supabase deployments set the Postgres
settings per role, for example `ALTER ROLE authenticated SET multidb.max_limit = '200'`.
