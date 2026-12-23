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
// give ctx a generous deadline. If ctx ends first, what was built is removed in the
// background; if that fails too, CreateIndex or PruneIndexes deals with it.
func (t *Tenant) CreateIndex(ctx context.Context, collectionID uuid.UUID, fieldName string) (Index, error) {
	f, _, err := t.lookupIndex(ctx, collectionID, fieldName)
	if err != nil {
		return Index{}, err
	}
	return t.s.createIndex(ctx, f)
}

// createIndex expects a field that was read through its tenant's own connection.
func (s *Store) createIndex(ctx context.Context, f indexedField) (Index, error) {
	expr, ok := s.indexExpr(f)
	if !ok {
		return Index{}, &Error{Kind: ErrTypeMismatch, Code: "MD003", Detail: ErrorDetail{Field: f.name},
			Message: fmt.Sprintf("cannot index %s field %s", f.typ, f.name)}
	}
	var created time.Time
	err := s.indexWork(ctx, func(ctx context.Context) error {
		return s.lockIndex(ctx, f.indexName(), true, func(conn *pgx.Conn) error {
			var admin bool
			if err := conn.QueryRow(ctx, `SELECT has_table_privilege($1, 'INSERT')`, s.fn("field_indexes")).Scan(&admin); err != nil {
				return err
			}
			if !admin {
				return ErrForbidden
			}
			if err := s.registerIndex(ctx, conn, f); err != nil {
				return err
			}
			err := s.buildIndex(ctx, conn, f, expr)
			if err == nil {
				err = conn.QueryRow(ctx, fmt.Sprintf(`UPDATE %s SET ready = true WHERE field_id = $1 RETURNING created_at`,
					s.fn("field_indexes")), f.id).Scan(&created)
				if errors.Is(err, pgx.ErrNoRows) {
					err = &Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "field", Field: f.name},
						Message: "field " + f.name + " was deleted while its index was being built"}
				}
			}
			if err != nil {
				s.abandonIndex(ctx, conn, f.indexName())
			}
			return err
		})
	})
	if err != nil {
		if err = wrap(err); errors.Is(err, ErrForbidden) {
			err = &Error{Kind: ErrForbidden, Code: "42501", Message: "building an index needs the schema owner; see WithAdminDSN"}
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
		return &Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "index", Field: f.name}, Message: "field " + f.name + " is not indexed"}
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
		return notFound("collection")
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
			return &Error{Kind: ErrUnknownField, Code: "MD001", Detail: ErrorDetail{Field: name}, Message: "unknown field " + name}
		}
		return err
	})
	return f, indexed, err
}

// indexWork runs fn, which works on indexes over the admin connection, so that Close can
// interrupt it: such work waits for other transactions, however long they take.
func (s *Store) indexWork(ctx context.Context, fn func(context.Context) error) error {
	s.open.RLock()
	if s.closed {
		s.open.RUnlock()
		return errClosed
	}
	s.work.Add(1)
	s.open.RUnlock()
	defer s.work.Done()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer context.AfterFunc(s.closing, func() { cancel(errClosed) })()
	err := fn(ctx)
	if err != nil && errors.Is(context.Cause(ctx), errClosed) {
		return errClosed
	}
	return err
}

var errIndexBusy = errors.New("multidb: index is being worked on")

// lockIndex runs fn on an admin connection while holding a session lock on one index name.
// If someone else holds it, lockIndex waits or returns errIndexBusy.
// It polls instead of blocking in Postgres: CREATE INDEX CONCURRENTLY waits for every open
// snapshot, and a blocked pg_advisory_lock call holds one, so the two would deadlock.
func (s *Store) lockIndex(ctx context.Context, name string, wait bool, fn func(*pgx.Conn) error) error {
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
		if !wait {
			return errIndexBusy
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
		// The field before the lock that all tenants share: someone may be changing it, and
		// only this caller should wait for that.
		ct, err := tx.Exec(ctx, fmt.Sprintf(`
			SELECT 1 FROM %s WHERE id = $1 AND tenant_id = $2 AND name = $3 AND type = $4 FOR SHARE`,
			s.fn("fields")), f.id, f.tenant, f.name, string(f.typ))
		if err != nil {
			return err
		}
		if ct.RowsAffected() == 0 {
			return &Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "field", Field: f.name},
				Message: "field " + f.name + " changed while its index was requested"}
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey(s.schema+" indexes")); err != nil {
			return err
		}
		var exists bool
		var own, all int
		if err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT coalesce(bool_or(field_id = $1), false), count(*) FILTER (WHERE tenant_id = $2), count(*) FROM %s`,
			s.fn("field_indexes")), f.id, f.tenant).Scan(&exists, &own, &all); err != nil {
			return err
		}
		if exists {
			return nil
		}
		for _, limit := range []struct {
			used, max int
			per       string
		}{{own, s.maxIndexes, "tenant"}, {all, s.maxTotalIndexes, "installation"}} {
			if limit.used >= limit.max {
				return &Error{Kind: ErrLimitExceeded, Code: "MD004", Detail: ErrorDetail{Resource: "indexes", Max: int64(limit.max), Used: int64(limit.used)},
					Message: fmt.Sprintf("at most %d indexes per %s", limit.max, limit.per)}
			}
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`
			INSERT INTO %s (field_id, collection_id, tenant_id, field_name, field_type) VALUES ($1, $2, $3, $4, $5)`,
			s.fn("field_indexes")), f.id, f.collection, f.tenant, f.name, string(f.typ))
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
	misfit := &Error{Kind: ErrTypeMismatch, Code: "MD003", Detail: ErrorDetail{Field: f.name}, Message: fmt.Sprintf("records hold values of %s that are not a fixed %s", f.name, f.typ)}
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

// abandonIndex removes what a failed build or an unfinished drop left. If the connection went
// down with ctx that happens in the background on another one. Until then the index is not
// ready, so queries ignore it.
func (s *Store) abandonIndex(ctx context.Context, conn *pgx.Conn, name string) {
	if ctx.Err() == nil && !conn.IsClosed() {
		ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
		_, _ = s.removeUnready(ctx, conn, name)
		return
	}
	s.work.Add(1) // within indexWork, so Close cannot have finished waiting
	go func() {
		defer s.work.Done()
		ctx, cancel := context.WithTimeout(s.cleaning, cleanupTimeout)
		defer cancel()
		_ = s.lockIndex(ctx, name, true, func(conn *pgx.Conn) error {
			_, err := s.removeUnready(ctx, conn, name)
			return err
		})
	}()
}

const (
	cleanupTimeout      = 10 * time.Second // for one abandoned index
	closeCleanupTimeout = 2 * time.Second  // for all of them, once Close waits
)

// removeUnready drops an index unless a field has it and it is ready. The caller holds the
// index lock, so nobody is still building it.
func (s *Store) removeUnready(ctx context.Context, conn *pgx.Conn, name string) (removed bool, err error) {
	registered, err := s.registry(ctx, conn)
	if err != nil {
		return false, err
	}
	f, ok := registered[name]
	switch {
	case ok && f.ready:
		return false, nil
	case ok:
		err = s.removeIndex(ctx, conn, f.indexedField)
	default:
		_, err = conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+s.fn(name))
	}
	return err == nil, err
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
	return wrap(s.indexWork(ctx, func(ctx context.Context) error {
		return s.lockIndex(ctx, f.indexName(), true, func(conn *pgx.Conn) error {
			err := s.removeIndex(ctx, conn, f)
			if err != nil {
				s.abandonIndex(ctx, conn, f.indexName())
			}
			return err
		})
	}))
}

// withoutIndex runs fn, a change to a field. When fn reports that the field is indexed, the
// index is dropped first and fn runs again: DROP INDEX CONCURRENTLY cannot be part of fn's
// transaction, and would wait for it forever. dropped is that index, also when fn then failed.
func (t *Tenant) withoutIndex(ctx context.Context, fn func(pgx.Tx) error) (dropped *indexedField, err error) {
	for attempt := 0; ; attempt++ {
		err := t.run(ctx, fn)
		var f indexedField
		if !errors.As(err, &f) {
			return dropped, err
		}
		if attempt == 3 {
			return dropped, &Error{Kind: ErrConflict, Code: "MD007", Detail: ErrorDetail{Field: f.name}, Message: f.Error() + " again as fast as its index is dropped"}
		}
		if err := t.s.dropIndex(ctx, f); err != nil {
			return dropped, err
		}
		dropped = &f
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

// PruneIndexes drops indexes whose field no longer exists or whose build was never finished,
// and reports how many. The Go API cleans up after itself; this is for what it cannot see:
// collections or databases deleted straight from the tables (PostgREST), or a process that
// died in between. Indexes being built or dropped right now are left alone. Run it from the
// same job as Snapshot.
func (s *Store) PruneIndexes(ctx context.Context) (int, error) {
	pruned := 0
	err := s.indexWork(ctx, func(ctx context.Context) error {
		names, err := s.unreadyIndexes(ctx)
		if err != nil {
			return err
		}
		for _, name := range names {
			err := s.lockIndex(ctx, name, false, func(conn *pgx.Conn) error {
				removed, err := s.removeUnready(ctx, conn, name)
				if removed {
					pruned++
				}
				return err
			})
			if err != nil && !errors.Is(err, errIndexBusy) {
				return err
			}
		}
		return nil
	})
	return pruned, wrap(err)
}

// unreadyIndexes names what PruneIndexes should look at under the lock.
func (s *Store) unreadyIndexes(ctx context.Context) ([]string, error) {
	rows, err := s.admin.Query(ctx, `
		SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		 WHERE i.indrelid = to_regclass($1) ORDER BY 1`, s.fn("records"))
	if err != nil {
		return nil, err
	}
	physical, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	registered, err := s.registry(ctx, s.admin)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range physical {
		if _, ok := registered[name]; !ok && indexNamePattern.MatchString(name) {
			names = append(names, name)
		}
	}
	for name, f := range registered {
		if !f.ready {
			names = append(names, name)
		}
	}
	return names, nil
}

type registeredIndex struct {
	indexedField
	ready bool
}

// registry returns the registered indexes by the name of the physical index.
func (s *Store) registry(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) (map[string]registeredIndex, error) {
	rows, err := q.Query(ctx, fmt.Sprintf(`SELECT field_id, tenant_id, collection_id, field_name, field_type, ready FROM %s`, s.fn("field_indexes")))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]registeredIndex{}
	for rows.Next() {
		var f registeredIndex
		if err := rows.Scan(&f.id, &f.tenant, &f.collection, &f.name, &f.typ, &f.ready); err != nil {
			return nil, err
		}
		out[f.indexName()] = f
	}
	return out, rows.Err()
}
