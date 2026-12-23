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
| `sort` | no | Up to 3 entries, each with its own direction: fields, `created_at` or `updated_at`. Default `created_at` ascending. |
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
| `datetime` | string | Anything Postgres parses as `timestamptz`, prefer RFC 3339. Without an offset it is UTC. Zone abbreviations mean what Postgres' `Default` set says, whatever the server is set to. |
| `json` | any | Stored as is. Nested nulls are kept. |
| `relation` | string | A record id (uuid). Field option `{"collection": "<uuid>"}` names the target, see [Relations](#relations). |
| `relation_many` | array of strings | Record ids, same option. `null` or anything else that is not an id is refused. |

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

Everything is checked before the query runs:

- A value that does not fit the field is `type_mismatch`. A number or boolean may also be sent
  as a string (`"12"`).
- So is an operator the field's type does not support, such as `$gt` or `$in` on `json`.
- `$and` and `$or` need at least one filter and `$exists` a boolean, else `bad_spec`. The empty
  filter `{}` matches every row, also inside a combinator.
- Filters nest at most 32 levels deep, else `bad_spec`.

## Sort and pagination

- `sort` lists up to 3 fields, each with its own `dir` (`asc` default, or `desc`). The row
  id is always appended as a tiebreak in the direction of the last entry, so order is total.
- The record's own `created_at` and `updated_at` can be sorted by like a `datetime` field.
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
target collection. The records in an array keep the order in which the ids are stored; an id
that occurs twice is returned once.

A page can embed 500 records in total (`WithMaxExpandIDs`). They are counted before any is
read, and a record that several rows refer to counts for each of them. More are
`limit_exceeded` with the resource `expand_targets`: ask for fewer rows.

## Aggregate mode

Present `groupBy` and/or `aggregate` and the query returns one row per group instead of
records. `filter` and `limit` still apply; `sort`, `cursor` and `expand` are ignored.

```json
{ "groupBy": ["status"], "aggregate": { "total": { "sum": "amount" }, "n": { "count": "*" } } }
→ { "rows": [ { "status": "open", "total": 200, "n": 2 }, { "status": "closed", "total": 300, "n": 1 } ], "truncated": false, … }
```

`truncated` is `true` when there are more groups than `limit`; the rest is left out, and there
is no cursor to fetch it. Which groups are left out is not defined. `multidb.QueryResult` has the key
in row mode too, always `false`.

Functions: `count` (`"*"` or a field), `countDistinct`, `sum`, `avg`, `min`, `max`.
`sum` and `avg` require a `number` field; `min` and `max` do not apply to `boolean`, `json` and
`relation_many`. Names of aggregates have at most 63 bytes. A query that would produce more than
`max_groups` groups (default 10000) is refused with `limit_exceeded`.

## Response

```json
{ "rows": [ … ], "cursor": "…" | null, "stats": { "ms": 3 } }
```

Each row is the record's data with `id`, `created_at` and `updated_at` appended.

A response has at most 4 MiB (`WithMaxResponseBytes`), measured as JSON text with expanded
records included. A larger one is `limit_exceeded` with the resource `response_bytes`. The
query stops at the row that crosses the limit, so it does not build the whole answer first.

## Mutations

`Tenant.Insert`, `Update`, `Delete` and `Get` wrap the SQL functions `insert_records(cid,
docs)`, `update_record(cid, rid, patch)` and `delete_records(cid, rids)`, which Supabase
callers use directly through `rpc()`. Insert validates every document before writing any.
Update merges the patch; a null value removes the key. Delete returns how many rows
existed.

A write and a change to its collection's fields (`UpdateField`, `DeleteField`) wait for each
other, so a document is never stored under a name that was just renamed or deleted.

## Quotas

Three keys of `databases.settings` limit a database. All are optional positive integers up
to 2^63-1; anything else is `bad_spec`. Other keys are left to the caller.

| Key | Limits | Otherwise |
|---|---|---|
| `max_records` | Number of records in all the database's collections. | `quota` (`MD005`) |
| `max_bytes` | Sum of `octet_length(data::text)` over those records: the length of each document as JSON in UTF-8, spaces as Postgres prints them, without `id` and timestamps. | `quota` (`MD005`) |
| `max_record_bytes` | The same length for each single record, after an update has been merged. | `limit_exceeded` (`MD004`) |

Bytes are counted before Postgres' compression, so a document costs the same whatever it
contains. The totals are the numbers `snapshot_usage()` records and `database_stats(dbid)`
(Go: `Tenant.DatabaseStats`) returns live as `{"records": n, "bytes": n}`.

- A write that would end above a limit fails and changes nothing. A batch is counted as a
  whole.
- Only growth is refused. A database above a lowered limit can still be read, deleted from
  and updated in ways that do not add bytes.
- The checks are triggers on `records`, so direct table writes are covered too. For the same
  reason a collection cannot be moved to another database.
- Postgres keeps the totals in `_database_totals`, one row per database that only the triggers
  write. Checking a limit and reading the totals take the same time however large the
  database is.
- Writers to one database take turns on that row, from their insert or update to their commit.
  This makes the limits exact under concurrency. It applies to every database, limited or
  not, so keep transactions of your own that write records short.

Set limits with `Store.SetDatabaseSettings` (admin role) or `Tenant.UpdateDatabaseSettings`.
Both **replace the whole object**: a limit that is left out is removed.
`Tenant.CreateDatabaseWithSettings` creates a database that is limited from the start.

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
  deadline. If that expires, what was built is not used and is removed in the background.
- `UpdateField` rebuilds the index of a field it renames or retypes before it returns, and
  needs the time `CreateIndex` does. Between the change and the end of the rebuild queries work
  without it. If the rebuild fails, the field has been changed but has no index, and the error is
  `ErrIndexRebuild` (`errors.Is`) as well as its cause. The cause is `ErrTypeMismatch` after a
  retype to `json` or `relation_many`, or to a type the stored values do not fit. Check for
  `ErrIndexRebuild` first: the call did what it was asked to.
- Deleting a field, collection or database drops the indexes below it. Outside the Go API,
  renaming, retyping or deleting an indexed field is refused with `bad_spec`. Deleting its
  collection or database is not.
- An indexed text value can be about 2,700 bytes after compression. A longer one is
  `limit_exceeded`.
- One tenant can have 20 indexes (`WithMaxIndexes`) and all tenants together 1000
  (`WithMaxTotalIndexes`), since they share the table.
- `Store.PruneIndexes` removes indexes left by deletes that bypassed the Go API and by builds
  whose process died. It leaves running builds alone. Run it from the job that calls
  `Store.Snapshot`.
- `Store.Close` interrupts builds instead of waiting for them.

Indexes are built with DDL rights, so there is no SQL function for them and Supabase
clients cannot create them. See [`security.md`](security.md#field-indexes).

## Usage counters

Every call adds to `usage_daily`: reads, writes and rows returned per database per day. All
days are UTC days, whatever the time zone of the server or the session.
SQL and PostgREST callers are recorded in their own transaction. The Go `Store` adds up in
memory and writes every 5 seconds (`WithUsageFlushInterval`), so concurrent queries do not
wait for one row.

- `Store.FlushUsage(ctx)` writes what is pending, `Store.Close()` does so on shutdown, and
  `Store.Usage` and `Store.UsageDaily` first flush the database they report on.
- `Store.Usage` returns the sum over a range of days, `Store.UsageDaily` one entry per day that
  had activity.
- A failed flush keeps its numbers for the next one and is reported to
  `WithUsageFlushErrorHandler`. While nothing at all can be written, the background flush backs
  off so that a database that suspends when idle can do so: it tries again after 15 s, 1 min,
  5 min and then every 30 min (3, 12, 60 and 360 intervals, 30 min at most), and every 5 s
  again after a success. A process that is
  killed, or whose last flush in `Close` fails, loses what it had not written.
- Where processes are frozen between requests (AWS Lambda), call `FlushUsage` before
  returning, or set the interval to 0 to record inside each call as v0.1 did.

## Errors

The SQL functions raise custom SQLSTATEs; the Go package maps them to sentinel errors
wrapped in `*multidb.Error` with the function's message. The message is for people and may
change; [fields](#error-fields) are for programs. The HTTP column is the mapping
used by `examples/httpserver`.

| SQLSTATE | Name | Go | HTTP | Raised when |
|---|---|---|---|---|
| `MD001` | unknown_field | `ErrUnknownField` | 400 | A filter, sort, expand, aggregate or document names a field the collection lacks. |
| `MD002` | unknown_operator | `ErrUnknownOperator` | 400 | Unknown `$op` or aggregate function. |
| `MD003` | type_mismatch | `ErrTypeMismatch` | 400 | Value does not fit the field type; relative date; sort or index on json; operator or aggregate the type does not support; expand on non-relation. Also a class `22` error of Postgres, with a generic message, as Postgres' own quotes the value. |
| `MD004` | limit_exceeded | `ErrLimitExceeded` | 422 | One call or record is too large: see the resources below. Also `57014` (statement timeout) and `54000` (value too long for its index). |
| `MD005` | quota | `ErrQuota` | 402 | An insert or update would exceed the database's `max_records` or `max_bytes`. |
| `MD006` | not_found | `ErrNotFound` | 404 | Collection, record, database or field not visible to the tenant; relation target or related record not found. |
| `MD007` | bad_spec | `ErrBadSpec` | 400 | Malformed or too deeply nested spec or document, invalid JSON, bad cursor or one for another sort, invalid name, invalid quota, malformed relation target, change to an indexed field outside the Go API. |
| `23505` | unique_violation | `ErrConflict` | 409 | Duplicate database, collection or field name. |
| `42501` | insufficient_privilege | `ErrForbidden` | 403 | No tenant, or RLS refused the row. |

Any other error passes through unchanged.

### Error fields

SQL callers find a JSON object in the error's `DETAIL` (`error.details` in supabase-js), Go
callers the same values in `multidb.Error.Detail`, next to `Error.Code`, the SQLSTATE:

```json
{ "resource": "bytes", "max": 5242880, "used": 5242011 }
```

| `resource` | With | `max` | `used` |
|---|---|---|---|
| `records`, `bytes` | `quota` | `max_records`, `max_bytes` | In use before the call |
| `indexes` | `limit_exceeded` | Indexes per tenant or in total | In use before the call |
| `record_bytes` | `limit_exceeded` | `max_record_bytes` | Size of the refused record |
| `rows` | `limit_exceeded` | Highest `limit` | The `limit` asked for |
| `groups` | `limit_exceeded` | Highest number of groups | More than `max`; not the full number |
| `expand_targets` | `limit_exceeded` | Highest number of embedded records | Number on this page |
| `response_bytes` | `limit_exceeded` | Largest answer | More than `max`; not the full size |
| `statement_timeout`, `indexed_value` | `limit_exceeded`, only from Go | — | — |
| `database`, `collection`, `field`, `record`, `relation_target`, `index` | `not_found` | — | — |

`field` names the field concerned, for example with `unknown_field` and `type_mismatch`. What
does not apply is left out (Go: zero).

`Code` is the SQLSTATE Postgres raised, so a statement timeout has `57014`, a value too long for
its index `54000` and a missing parent `23503`, not `MD004` or `MD006`. Match errors by their Go
sentinel, or list these codes too. `23503` has no resource: it does not say which parent is gone.

## Limits and settings

| Setting | Go option | Postgres setting | Default |
|---|---|---|---|
| Rows per page | `WithMaxLimit` | `multidb.max_limit` | 1000 |
| Groups per aggregate | `WithMaxGroups` | `multidb.max_groups` | 10000 |
| Bytes per response | `WithMaxResponseBytes` | `multidb.max_response_bytes` | 4194304 (4 MiB) |
| Embedded records per page | `WithMaxExpandIDs` | `multidb.max_expand_ids` | 500 |
| Indexes per tenant | `WithMaxIndexes` | none, indexes are made from Go | 20 |
| Indexes in total | `WithMaxTotalIndexes` | none, as above | 1000 |
| Usage flush | `WithUsageFlushInterval` | none, SQL callers are recorded at once | 5s |
| Statement timeout | `WithStatementTimeout` | `statement_timeout` | 5s from Go; the role's own for RPC callers |

The Go side applies its options per transaction. Supabase deployments set the Postgres
settings on the role PostgREST logs in with, for example
`ALTER ROLE authenticator SET multidb.max_limit = '200'`.

`multidb.statement_timeout` from v0.1 does not limit the query that reads it: Postgres starts
the clock when a statement arrives, before the function runs. Set the role's
`statement_timeout` instead, as [`supabase.md`](supabase.md#limits-for-rpc-callers) shows.
