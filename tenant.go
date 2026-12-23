package multidb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Tenant is a handle whose every call runs inside a transaction with
// app.tenant_id set, so RLS scopes everything to that tenant.
type Tenant struct {
	s  *Store
	id string
}

// Tenant returns a handle for one tenant. The id is opaque to the package:
// a user id, or a "(product, user)" pair encoded as one string.
func (s *Store) Tenant(id string) *Tenant { return &Tenant{s: s, id: id} }

// ID returns the tenant id.
func (t *Tenant) ID() string { return t.id }

var errNoTenant = &Error{Kind: ErrForbidden, Message: "empty tenant id"}

// run executes fn in a transaction scoped to this tenant.
func (t *Tenant) run(ctx context.Context, fn func(pgx.Tx) error) error {
	t.s.open.RLock()
	defer t.s.open.RUnlock()
	if t.s.closed {
		return errClosed
	}
	return t.transact(ctx, fn)
}

// transact is run without the check for a closed Store, for the flush Close itself does.
func (t *Tenant) transact(ctx context.Context, fn func(pgx.Tx) error) error {
	if strings.TrimSpace(t.id) == "" {
		return errNoTenant
	}
	// READ COMMITTED whatever the server's default: writers take turns on rows such as a
	// database's totals, and with an older snapshot the second one would fail instead.
	tx, err := t.s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	deferUsage := "off"
	if t.s.usage.interval > 0 {
		deferUsage = "on"
	}
	// One round trip for every transaction-local setting. set_config(..., true) dies
	// with the transaction, so nothing leaks across pooled connections.
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true),
	                                 set_config('statement_timeout', $2, true),
	                                 set_config('multidb.max_limit', $3, true),
	                                 set_config('multidb.max_groups', $4, true),
	                                 set_config('multidb.defer_usage', $5, true),
	                                 set_config('multidb.max_response_bytes', $6, true),
	                                 set_config('multidb.max_expand_ids', $7, true)`,
		t.id, fmt.Sprintf("%dms", t.s.timeout.Milliseconds()), fmt.Sprint(t.s.maxLimit), fmt.Sprint(t.s.maxGroups), deferUsage,
		fmt.Sprint(t.s.maxResponseBytes), fmt.Sprint(t.s.maxExpandIDs)); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return wrap(err)
	}
	return tx.Commit(ctx)
}

// call runs one metered SQL function, given as "name(args)" optionally followed by a cast,
// scans its result into dest and accumulates the usage it reports.
func (t *Tenant) call(ctx context.Context, function string, dest any, args ...any) error {
	t.s.open.RLock()
	defer t.s.open.RUnlock()
	if t.s.closed {
		return errClosed
	}
	var delta string
	err := t.transact(ctx, func(tx pgx.Tx) error {
		// MATERIALIZED makes the function run before the setting it leaves behind is read.
		return tx.QueryRow(ctx, fmt.Sprintf(`
			WITH q AS MATERIALIZED (SELECT %s.%s AS result)
			SELECT result, coalesce(current_setting('multidb.usage_delta', true), '') FROM q`, t.s.ident(t.s.schema), function),
			args...).Scan(dest, &delta)
	})
	if err != nil {
		return err
	}
	return t.s.addUsage(t.id, delta)
}

// ---------------------------------------------------------------------------
// Databases
// ---------------------------------------------------------------------------

type Database struct {
	ID        uuid.UUID       `json:"id"`
	Name      string          `json:"name"`
	Settings  json.RawMessage `json:"settings"`
	CreatedAt time.Time       `json:"created_at"`
}

func (t *Tenant) CreateDatabase(ctx context.Context, name string) (Database, error) {
	return t.CreateDatabaseWithSettings(ctx, name, json.RawMessage(`{}`))
}

// CreateDatabaseWithSettings creates a database that has its quotas from the first moment on.
// The settings are those of UpdateDatabaseSettings.
func (t *Tenant) CreateDatabaseWithSettings(ctx context.Context, name string, settings json.RawMessage) (Database, error) {
	var d Database
	if err := checkSettings(settings); err != nil {
		return d, err
	}
	err := t.run(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO %s (tenant_id, name, settings) VALUES ($1, $2, $3)
			RETURNING id, name, settings, created_at`, t.s.fn("databases")),
			t.id, name, string(settings)).Scan(&d.ID, &d.Name, &d.Settings, &d.CreatedAt)
	})
	return d, err
}

func (t *Tenant) ListDatabases(ctx context.Context) ([]Database, error) {
	var out []Database
	err := t.run(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, fmt.Sprintf(`
			SELECT id, name, settings, created_at FROM %s ORDER BY created_at`, t.s.fn("databases")))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d Database
			if err := rows.Scan(&d.ID, &d.Name, &d.Settings, &d.CreatedAt); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// checkSettings catches what is not even an object; the limits are checked in SQL, where
// direct table writes pass too.
func checkSettings(settings json.RawMessage) error {
	if !json.Valid(settings) || !bytes.HasPrefix(bytes.TrimSpace(settings), []byte("{")) {
		return badSpec("settings must be a JSON object")
	}
	return nil
}

// UpdateDatabaseSettings replaces a database's settings, a JSON object. Three keys are limits,
// positive integers enforced on every insert and update: "max_records" and "max_bytes" for the
// database (ErrQuota) and "max_record_bytes" for each record (ErrLimitExceeded). Other keys
// are stored for the caller. Leaving a limit out removes it, so do not expose this method to
// tenants whose limits you set with Store.SetDatabaseSettings.
func (t *Tenant) UpdateDatabaseSettings(ctx context.Context, databaseID uuid.UUID, settings json.RawMessage) error {
	if err := checkSettings(settings); err != nil {
		return err
	}
	return t.run(ctx, func(tx pgx.Tx) error {
		ct, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET settings = $2 WHERE id = $1`, t.s.fn("databases")), databaseID, string(settings))
		if err == nil && ct.RowsAffected() == 0 {
			return notFound("database")
		}
		return err
	})
}

// DatabaseStats is what a database holds right now, in the units of its quotas.
type DatabaseStats struct {
	Records int64 `json:"records"`
	Bytes   int64 `json:"bytes"` // length of the documents as JSON, as in Usage.Bytes
}

// DatabaseStats returns a database's records and bytes. They are kept as running totals, so
// this reads one row however large the database is.
func (t *Tenant) DatabaseStats(ctx context.Context, databaseID uuid.UUID) (DatabaseStats, error) {
	var body []byte
	var st DatabaseStats
	err := t.run(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, fmt.Sprintf(`SELECT %s($1)`, t.s.fn("database_stats")), databaseID).Scan(&body)
	})
	if err == nil {
		err = json.Unmarshal(body, &st)
	}
	return st, err
}

func (t *Tenant) DeleteDatabase(ctx context.Context, id uuid.UUID) error {
	return t.deleteParent(ctx, "database", id)
}

// deleteParent deletes a database or collection, and then the indexes on its fields.
func (t *Tenant) deleteParent(ctx context.Context, kind string, id uuid.UUID) error {
	var indexes []indexedField
	err := t.run(ctx, func(tx pgx.Tx) error {
		var err error
		if indexes, err = t.indexesUnder(ctx, tx, kind+"_id", id); err != nil {
			return err
		}
		// Queue up behind the writers there are; without this, new ones would keep passing.
		column := map[string]string{"collection": "id", "database": "database_id"}[kind]
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT %s(id, true) FROM %s WHERE %s = $1 ORDER BY id`,
			t.s.fn("_lock_collection"), t.s.fn("collections"), column), id); err != nil {
			return err
		}
		ct, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, t.s.fn(kind+"s")), id)
		if err == nil && ct.RowsAffected() == 0 {
			return notFound(kind)
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, f := range indexes {
		// The delete is done and the index is empty; if this fails PruneIndexes finds it.
		_ = t.s.dropIndex(ctx, f)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Collections
// ---------------------------------------------------------------------------

type Collection struct {
	ID         uuid.UUID `json:"id"`
	DatabaseID uuid.UUID `json:"database_id"`
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"created_at"`
}

func (t *Tenant) CreateCollection(ctx context.Context, databaseID uuid.UUID, name string) (Collection, error) {
	var c Collection
	err := t.run(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO %s (database_id, tenant_id, name) VALUES ($1, $2, $3)
			RETURNING id, database_id, name, created_at`, t.s.fn("collections")),
			databaseID, t.id, name).Scan(&c.ID, &c.DatabaseID, &c.Name, &c.CreatedAt)
	})
	return c, err
}

func (t *Tenant) ListCollections(ctx context.Context, databaseID uuid.UUID) ([]Collection, error) {
	var out []Collection
	err := t.run(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, fmt.Sprintf(`
			SELECT id, database_id, name, created_at FROM %s WHERE database_id = $1 ORDER BY created_at`,
			t.s.fn("collections")), databaseID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c Collection
			if err := rows.Scan(&c.ID, &c.DatabaseID, &c.Name, &c.CreatedAt); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

func (t *Tenant) RenameCollection(ctx context.Context, id uuid.UUID, name string) error {
	return t.run(ctx, func(tx pgx.Tx) error {
		ct, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET name = $2 WHERE id = $1`, t.s.fn("collections")), id, name)
		if err != nil {
			return err
		}
		if ct.RowsAffected() == 0 {
			return notFound("collection")
		}
		return nil
	})
}

func (t *Tenant) DeleteCollection(ctx context.Context, id uuid.UUID) error {
	return t.deleteParent(ctx, "collection", id)
}

// ---------------------------------------------------------------------------
// Fields
// ---------------------------------------------------------------------------

// FieldType is one of the schemaless column types a user can declare.
type FieldType string

const (
	TypeText         FieldType = "text"
	TypeNumber       FieldType = "number"
	TypeBoolean      FieldType = "boolean"
	TypeDate         FieldType = "date"
	TypeDatetime     FieldType = "datetime"
	TypeJSON         FieldType = "json"
	TypeRelation     FieldType = "relation"      // one target record id
	TypeRelationMany FieldType = "relation_many" // array of target record ids
)

// FieldSpec describes a field to add or update.
type FieldSpec struct {
	Name     string          `json:"name"`
	Type     FieldType       `json:"type"`
	Options  json.RawMessage `json:"options,omitempty"` // e.g. {"collection": "<uuid>"} for relations
	Position int             `json:"position"`
}

type Field struct {
	ID           uuid.UUID `json:"id"`
	CollectionID uuid.UUID `json:"collection_id"`
	FieldSpec
}

func (t *Tenant) AddField(ctx context.Context, collectionID uuid.UUID, f FieldSpec) (Field, error) {
	if f.Options == nil {
		f.Options = json.RawMessage(`{}`)
	}
	var out Field
	err := t.run(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO %s (collection_id, tenant_id, name, type, options, position)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id, collection_id, name, type, options, position`, t.s.fn("fields")),
			collectionID, t.id, f.Name, string(f.Type), string(f.Options), f.Position,
		).Scan(&out.ID, &out.CollectionID, &out.Name, &out.Type, &out.Options, &out.Position)
	})
	return out, err
}

// UpdateField renames, retypes or repositions a field. Nil Options keep the ones it has.
//
// A rename moves the values along. A retype does not rewrite existing records: values that no
// longer fit stay as they are, make a comparison with them fail with ErrTypeMismatch, and fail
// validation when they are written again.
//
// The field's index is rebuilt under the new name or type before UpdateField returns, so give
// ctx the time CreateIndex needs. After a retype to a type that cannot be indexed, or that the
// stored values do not fit, the field has no index. If the rebuild fails for another reason
// the error says so, and the field itself has been updated. If ctx ends before the change, the
// field is as it was but may have lost its index.
func (t *Tenant) UpdateField(ctx context.Context, id uuid.UUID, f FieldSpec) error {
	var options *string
	if f.Options != nil {
		s := string(f.Options)
		options = &s
	}
	var collection uuid.UUID
	dropped, err := t.withoutIndex(ctx, func(tx pgx.Tx) error {
		old, err := t.lockField(ctx, tx, id)
		if err != nil {
			return err
		}
		collection = old.collection
		if _, err := tx.Exec(ctx, fmt.Sprintf(`
			UPDATE %s SET name = $2, type = $3, options = coalesce($4::jsonb, options), position = $5 WHERE id = $1`, t.s.fn("fields")),
			id, f.Name, string(f.Type), options, f.Position); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.ConstraintName == "field_indexes" { // _guard_indexed_field
				return old
			}
			return err
		}
		if old.name != f.Name {
			// Move the key in existing records so data follows the rename.
			_, err = tx.Exec(ctx, fmt.Sprintf(`
				UPDATE %s SET data = (data - $2) || jsonb_build_object($3::text, data->$2)
				 WHERE collection_id = $1 AND data ? $2`, t.s.fn("records")),
				old.collection, old.name, f.Name)
		}
		return err
	})
	if dropped == nil {
		return err
	}
	if err != nil {
		// The index had to go before the change was refused. Put it back, if that still works.
		_, _ = t.s.createIndex(ctx, *dropped)
		return err
	}
	_, err = t.s.createIndex(ctx, indexedField{id: id, tenant: t.id, collection: collection, name: f.Name, typ: f.Type})
	if err == nil || errors.Is(err, ErrTypeMismatch) || errors.Is(err, ErrNotFound) { // not found: changed again since
		return nil
	}
	return fmt.Errorf("multidb: the field was updated, but its index could not be rebuilt: %w", err)
}

// lockField reads a field for a change. It locks the collection first, exclusively: whoever
// writes records holds it from before they read the fields, so no write that was checked
// against the old fields can land after the change.
func (t *Tenant) lockField(ctx context.Context, tx pgx.Tx, id uuid.UUID) (indexedField, error) {
	f := indexedField{id: id, tenant: t.id}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT %s(collection_id, true) FROM %s WHERE id = $1`,
		t.s.fn("_lock_collection"), t.s.fn("fields")), id); err != nil {
		return f, err
	}
	// FOR UPDATE keeps CreateIndex from registering an index while the change is under way.
	err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT name, type, collection_id FROM %s WHERE id = $1 FOR UPDATE`, t.s.fn("fields")), id).
		Scan(&f.name, &f.typ, &f.collection)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, notFound("field")
	}
	return f, err
}

// DeleteField removes the field, its index and its key from every record in the collection.
func (t *Tenant) DeleteField(ctx context.Context, id uuid.UUID) error {
	_, err := t.withoutIndex(ctx, func(tx pgx.Tx) error {
		f, err := t.lockField(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, t.s.fn("fields")), id); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.ConstraintName == "field_indexes" { // _guard_deleted_field
				return f
			}
			return err
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`
			UPDATE %s SET data = data - $2 WHERE collection_id = $1 AND data ? $2`, t.s.fn("records")),
			f.collection, f.name)
		return err
	})
	return err
}

func (t *Tenant) ListFields(ctx context.Context, collectionID uuid.UUID) ([]Field, error) {
	var out []Field
	err := t.run(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, fmt.Sprintf(`
			SELECT id, collection_id, name, type, options, position FROM %s
			 WHERE collection_id = $1 ORDER BY position, name`, t.s.fn("fields")), collectionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f Field
			if err := rows.Scan(&f.ID, &f.CollectionID, &f.Name, &f.Type, &f.Options, &f.Position); err != nil {
				return err
			}
			out = append(out, f)
		}
		return rows.Err()
	})
	return out, err
}

// ---------------------------------------------------------------------------
// Records
// ---------------------------------------------------------------------------

// Insert validates each document against the collection's fields and inserts it.
func (t *Tenant) Insert(ctx context.Context, collectionID uuid.UUID, docs []json.RawMessage) ([]uuid.UUID, error) {
	body, err := json.Marshal(docs)
	if err != nil {
		return nil, badSpec("documents must be valid JSON")
	}
	var ids []uuid.UUID
	err = t.call(ctx, `insert_records($1, $2)`, &ids, collectionID, string(body))
	return ids, err
}

// Update merges patch into the record; a null value removes that key.
func (t *Tenant) Update(ctx context.Context, collectionID, id uuid.UUID, patch json.RawMessage) error {
	if !json.Valid(patch) {
		return badSpec("the patch must be valid JSON")
	}
	var void string
	return t.call(ctx, `update_record($1, $2, $3)::text`, &void, collectionID, id, string(patch))
}

// Delete removes the given records and reports how many existed.
func (t *Tenant) Delete(ctx context.Context, collectionID uuid.UUID, ids []uuid.UUID) (int64, error) {
	// Without prepared statements pgx cannot infer uuid[] for []uuid.UUID, so the ids
	// travel as text[] and Postgres casts.
	strs := make([]string, len(ids))
	for i, id := range ids {
		strs[i] = id.String()
	}
	var n int64
	err := t.call(ctx, `delete_records($1, $2::uuid[])`, &n, collectionID, strs)
	return n, err
}

// Get returns one record with id/created_at/updated_at merged into its data.
func (t *Tenant) Get(ctx context.Context, collectionID, id uuid.UUID) (json.RawMessage, error) {
	var doc json.RawMessage
	err := t.run(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT data || jsonb_build_object('id', id, 'created_at', created_at, 'updated_at', updated_at)
			  FROM %s WHERE collection_id = $1 AND id = $2`, t.s.fn("records")),
			collectionID, id).Scan(&doc)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("record")
		}
		return err
	})
	return doc, err
}

// Query runs a versioned spec through the query() SQL function.
func (t *Tenant) Query(ctx context.Context, spec QuerySpec) (QueryResult, error) {
	if spec.V == 0 {
		spec.V = 1
	}
	body, err := json.Marshal(spec)
	if err != nil {
		return QueryResult{}, err
	}
	return t.QueryRaw(ctx, body)
}

// QueryRaw runs an already-encoded spec, as received from the CLI, after the
// SQL function has validated it. Use this from the Lambda to avoid a decode/encode round trip.
func (t *Tenant) QueryRaw(ctx context.Context, spec json.RawMessage) (QueryResult, error) {
	if !json.Valid(spec) {
		return QueryResult{}, badSpec("the spec must be valid JSON")
	}
	var raw json.RawMessage
	if err := t.call(ctx, `query($1)`, &raw, string(spec)); err != nil {
		return QueryResult{}, err
	}
	var res QueryResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return QueryResult{}, fmt.Errorf("multidb: decode result: %w", err)
	}
	return res, nil
}
