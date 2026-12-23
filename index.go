package multidb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Index is an expression index on one field of one collection.
type Index struct {
	CollectionID uuid.UUID `json:"collection_id"`
	Field        string    `json:"field"`
	Type         FieldType `json:"type"`
	Ready        bool      `json:"ready"` // false while it is being built or dropped
	CreatedAt    time.Time `json:"created_at"`
}

// indexedField is everything that identifies a field index.
type indexedField struct {
	id         uuid.UUID // of the field
	tenant     string
	collection uuid.UUID
	name       string
	typ        FieldType
}

// Error makes an indexedField the signal that a change to it must wait for its index.
func (f indexedField) Error() string { return "field " + f.name + " is indexed" }

var indexNamePattern = regexp.MustCompile(`^mdx_[0-9a-f]{40}$`)

// indexName is derived from the field alone, so it can never name anything else. The type
// is part of it because it is part of the indexed expression.
func (f indexedField) indexName() string {
	sum := sha256.Sum256([]byte(f.collection.String() + "\x00" + f.name + "\x00" + string(f.typ)))
	return "mdx_" + hex.EncodeToString(sum[:20])
}

// indexExpr is the expression query() compares and sorts by; see _fexpr in 003_v0_2.sql.
// ok is false for types that cannot be indexed.
func (s *Store) indexExpr(f indexedField) (expr string, ok bool) {
	// Field names cannot contain quotes, but nothing here depends on that.
	value := "data->>'" + strings.ReplaceAll(f.name, "'", "''") + "'"
	switch f.typ {
	case TypeText, TypeRelation:
		return "(" + value + ")", true
	case TypeNumber:
		return "((" + value + ")::numeric)", true
	case TypeBoolean:
		return "((" + value + ")::boolean)", true
	case TypeDate:
		return s.fn("_to_date") + "(" + value + ")", true
	case TypeDatetime:
		return s.fn("_to_timestamptz") + "(" + value + ")", true
	default:
		return "", false
	}
}

// CreateIndex builds an index that serves filters and sorts on one field, and returns once
// it is ready. Creating an index that exists returns it. json and relation_many fields
// cannot be indexed (ErrTypeMismatch).
//
// The index is built with CREATE INDEX CONCURRENTLY on the admin connection, from the
// declared field and not from caller-supplied SQL. It does not block reads or writes, but
// it waits for transactions that are already open and can take a while on a large table:
// give ctx a generous deadline. If ctx ends first the index is left not ready; calling
// CreateIndex again finishes the job.
func (t *Tenant) CreateIndex(ctx context.Context, collectionID uuid.UUID, fieldName string) (Index, error) {
	f, _, err := t.lookupIndex(ctx, collectionID, fieldName)
	if err != nil {
		return Index{}, err
	}
	expr, ok := t.s.indexExpr(f)
	if !ok {
		return Index{}, &Error{Kind: ErrTypeMismatch, Message: fmt.Sprintf("cannot index %s field %s", f.typ, f.name)}
	}
	var created time.Time
	err = t.s.lockIndex(ctx, f.indexName(), func(conn *pgx.Conn) error {
		if err := t.s.registerIndex(ctx, conn, f); err != nil {
			return err
		}
		if err := t.s.buildIndex(ctx, conn, f, expr); err != nil {
			t.s.abandonIndex(ctx, conn, f)
			return err
		}
		err := conn.QueryRow(ctx, fmt.Sprintf(`UPDATE %s SET ready = true WHERE field_id = $1 RETURNING created_at`,
			t.s.fn("field_indexes")), f.id).Scan(&created)
		if errors.Is(err, pgx.ErrNoRows) { // the field was deleted meanwhile
			t.s.abandonIndex(ctx, conn, f)
			return &Error{Kind: ErrNotFound, Message: "field was deleted while its index was being built"}
		}
		return err
	})
	if err != nil {
		if err = wrap(err); errors.Is(err, ErrForbidden) {
			err = &Error{Kind: ErrForbidden, Message: "building an index needs the schema owner; see WithAdminDSN"}
		}
		return Index{}, err
	}
	return Index{CollectionID: f.collection, Field: f.name, Type: f.typ, Ready: true, CreatedAt: created}, nil
}

// DropIndex removes the index on a field. Like CreateIndex it waits for open transactions.
func (t *Tenant) DropIndex(ctx context.Context, collectionID uuid.UUID, fieldName string) error {
	f, indexed, err := t.lookupIndex(ctx, collectionID, fieldName)
	if err != nil {
		return err
	}
	if !indexed {
		return &Error{Kind: ErrNotFound, Message: "field " + f.name + " is not indexed"}
	}
	return t.s.dropIndex(ctx, f)
}

// ListIndexes returns the collection's indexes by field name.
func (t *Tenant) ListIndexes(ctx context.Context, collectionID uuid.UUID) ([]Index, error) {
	var out []Index
	err := t.run(ctx, func(tx pgx.Tx) error {
		if err := t.collectionVisible(ctx, tx, collectionID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, fmt.Sprintf(`
			SELECT collection_id, field_name, field_type, ready, created_at FROM %s
			 WHERE collection_id = $1 ORDER BY field_name`, t.s.fn("field_indexes")), collectionID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Index])
		return err
	})
	return out, err
}

func (t *Tenant) collectionVisible(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var ok bool
	err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE id = $1)`, t.s.fn("collections")), id).Scan(&ok)
	if err == nil && !ok {
		return &Error{Kind: ErrNotFound, Message: "collection not found"}
	}
	return err
}

// lookupIndex resolves a field through the tenant's own connection. This is the ownership
// check for everything the admin connection does afterwards.
func (t *Tenant) lookupIndex(ctx context.Context, collectionID uuid.UUID, name string) (f indexedField, indexed bool, err error) {
	f = indexedField{tenant: t.id, collection: collectionID, name: name}
	err = t.run(ctx, func(tx pgx.Tx) error {
		if err := t.collectionVisible(ctx, tx, collectionID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT f.id, f.type, EXISTS (SELECT 1 FROM %s i WHERE i.field_id = f.id)
			  FROM %s f WHERE f.collection_id = $1 AND f.name = $2`, t.s.fn("field_indexes"), t.s.fn("fields")),
			collectionID, name).Scan(&f.id, &f.typ, &indexed)
		if errors.Is(err, pgx.ErrNoRows) {
			return &Error{Kind: ErrUnknownField, Message: "unknown field " + name}
		}
		return err
	})
	return f, indexed, err
}

// lockIndex runs fn on an admin connection while holding a session lock on one index name.
// It polls instead of blocking in Postgres: CREATE INDEX CONCURRENTLY waits for every open
// snapshot, and a blocked pg_advisory_lock call holds one, so the two would deadlock.
func (s *Store) lockIndex(ctx context.Context, name string, fn func(*pgx.Conn) error) error {
	key := lockKey(s.schema + "." + name)
	for {
		conn, err := s.admin.Acquire(ctx)
		if err != nil {
			return err
		}
		var locked bool
		err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked)
		if err == nil && locked {
			defer conn.Release()
			defer func() {
				// Whatever fn did to ctx, the connection must not return to the pool with
				// the lock or without its timeout; closing it settles both.
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
				defer cancel()
				_, err := conn.Exec(ctx, `RESET statement_timeout`)
				if err == nil {
					_, err = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key)
				}
				if err != nil {
					_ = conn.Conn().Close(ctx)
				}
			}()
			// Hosted Postgres gives even the owner a statement_timeout; ctx is the limit here.
			if _, err := conn.Exec(ctx, `SET statement_timeout = 0`); err != nil {
				return err
			}
			return fn(conn.Conn())
		}
		conn.Release()
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// registerIndex adds the row that announces the index. It re-reads the field under a lock:
// the tenant may have changed it since lookupIndex, and once the row is committed
// _guard_indexed_field keeps the field as it is.
func (s *Store) registerIndex(ctx context.Context, conn *pgx.Conn, f indexedField) error {
	return pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey(s.schema+" indexes of "+f.tenant)); err != nil {
			return err
		}
		var exists bool
		var others int
		if err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT coalesce(bool_or(field_id = $1), false), count(*) FILTER (WHERE field_id <> $1)
			  FROM %s WHERE tenant_id = $2`, s.fn("field_indexes")), f.id, f.tenant).Scan(&exists, &others); err != nil {
			return err
		}
		if exists {
			return nil
		}
		if others >= s.maxIndexes {
			return &Error{Kind: ErrLimitExceeded, Message: fmt.Sprintf("at most %d indexes per tenant", s.maxIndexes)}
		}
		ct, err := tx.Exec(ctx, fmt.Sprintf(`
			INSERT INTO %s (field_id, collection_id, tenant_id, field_name, field_type)
			SELECT id, collection_id, tenant_id, name, type FROM %s
			 WHERE id = $1 AND tenant_id = $2 AND name = $3 AND type = $4 FOR SHARE`,
			s.fn("field_indexes"), s.fn("fields")), f.id, f.tenant, f.name, string(f.typ))
		if err == nil && ct.RowsAffected() == 0 {
			return &Error{Kind: ErrNotFound, Message: "field " + f.name + " changed while its index was requested"}
		}
		return err
	})
}

func (s *Store) buildIndex(ctx context.Context, conn *pgx.Conn, f indexedField, expr string) error {
	name := s.fn(f.indexName())
	var exists, valid bool
	err := conn.QueryRow(ctx, `
		SELECT count(*) > 0, coalesce(bool_and(indisvalid), false) FROM pg_index WHERE indexrelid = to_regclass($1)`, name).Scan(&exists, &valid)
	if err != nil || valid {
		return err
	}
	if exists { // what an interrupted build leaves behind
		if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+name); err != nil {
			return err
		}
	}
	misfit := &Error{Kind: ErrTypeMismatch, Message: fmt.Sprintf("records hold values of %s that are not a fixed %s", f.name, f.typ)}
	if f.typ == TypeDate || f.typ == TypeDatetime {
		var relative bool
		if err := conn.QueryRow(ctx, fmt.Sprintf(`
			SELECT EXISTS (SELECT 1 FROM %s WHERE collection_id = $1 AND %s(data->>$2))`,
			s.fn("records"), s.fn("_is_relative_date")), f.collection, f.name).Scan(&relative); err != nil {
			return err
		}
		if relative {
			return misfit
		}
	}
	// The id makes the index deliver query()'s complete order, ties included. An index is
	// created in its table's schema, so the name is not qualified here.
	_, err = conn.Exec(ctx, fmt.Sprintf(`CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s (%s, id) WHERE collection_id = '%s'`,
		s.ident(f.indexName()), s.fn("records"), expr, f.collection))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "22") { // data_exception: a cast failed
		return misfit
	}
	return err
}

// abandonIndex undoes a failed build as far as the connection still allows. What it cannot
// remove is not ready, so queries ignore it and CreateIndex or DropIndex can deal with it.
func (s *Store) abandonIndex(ctx context.Context, conn *pgx.Conn, f indexedField) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	_ = s.removeIndex(ctx, conn, f)
}

func (s *Store) removeIndex(ctx context.Context, conn *pgx.Conn, f indexedField) error {
	registry := s.fn("field_indexes")
	if _, err := conn.Exec(ctx, fmt.Sprintf(`UPDATE %s SET ready = false WHERE field_id = $1`, registry), f.id); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+s.fn(f.indexName())); err != nil {
		return err
	}
	// Last, so that a failed drop can be found and repeated.
	_, err := conn.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE field_id = $1`, registry), f.id)
	return err
}

func (s *Store) dropIndex(ctx context.Context, f indexedField) error {
	return wrap(s.lockIndex(ctx, f.indexName(), func(conn *pgx.Conn) error { return s.removeIndex(ctx, conn, f) }))
}

// withoutIndex runs fn, a change to a field. When fn reports that the field is indexed, the
// index is dropped first and fn runs again: DROP INDEX CONCURRENTLY cannot be part of fn's
// transaction, and would wait for it forever.
func (t *Tenant) withoutIndex(ctx context.Context, fn func(pgx.Tx) error) error {
	for attempt := 0; ; attempt++ {
		err := t.run(ctx, fn)
		var f indexedField
		if !errors.As(err, &f) {
			return err
		}
		if attempt == 3 {
			return &Error{Kind: ErrConflict, Message: f.Error() + " again as fast as its index is dropped"}
		}
		if err := t.s.dropIndex(ctx, f); err != nil {
			return err
		}
	}
}

// indexesUnder lists the indexes on a collection, or on a database's collections, before
// it is deleted. column is "collection_id" or "database_id".
func (t *Tenant) indexesUnder(ctx context.Context, tx pgx.Tx, column string, id uuid.UUID) ([]indexedField, error) {
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT i.field_id, i.collection_id, i.field_name, i.field_type FROM %s i
		  JOIN (SELECT id AS collection_id, database_id FROM %s) c USING (collection_id) WHERE %s = $1`,
		t.s.fn("field_indexes"), t.s.fn("collections"), column), id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (indexedField, error) {
		f := indexedField{tenant: t.id}
		return f, row.Scan(&f.id, &f.collection, &f.name, &f.typ)
	})
}

// PruneIndexes drops indexes whose field no longer exists and reports how many. The Go API
// cleans up after itself; this is for what it cannot see: fields, collections or databases
// deleted straight from the tables (PostgREST), or a process that died in between. Run it
// from the same job as Snapshot.
func (s *Store) PruneIndexes(ctx context.Context) (int, error) {
	// Indexes first, registry second: an index is only built after it is registered, so one
	// that is missing from the later list has really lost its field.
	rows, err := s.admin.Query(ctx, `
		SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		 WHERE i.indrelid = to_regclass($1) ORDER BY 1`, s.fn("records"))
	if err != nil {
		return 0, wrap(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, wrap(err)
	}
	pruned := 0
	for _, name := range names {
		if !indexNamePattern.MatchString(name) {
			continue
		}
		err := s.lockIndex(ctx, name, func(conn *pgx.Conn) error {
			if live, err := s.registered(ctx, conn, name); err != nil || live {
				return err
			}
			_, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+s.fn(name))
			if err == nil {
				pruned++
			}
			return err
		})
		if err != nil {
			return pruned, wrap(err)
		}
	}
	return pruned, nil
}

func (s *Store) registered(ctx context.Context, conn *pgx.Conn, name string) (bool, error) {
	rows, err := conn.Query(ctx, fmt.Sprintf(`SELECT collection_id, field_name, field_type FROM %s`, s.fn("field_indexes")))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var f indexedField
		if err := rows.Scan(&f.collection, &f.name, &f.typ); err != nil {
			return false, err
		}
		if f.indexName() == name {
			return true, nil
		}
	}
	return false, rows.Err()
}
