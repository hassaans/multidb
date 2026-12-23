package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hassaans/multidb/internal/pgtest"
)

func setQuota(t *testing.T, s *Store, tenant string, db uuid.UUID, settings string) {
	t.Helper()
	if err := s.SetDatabaseSettings(context.Background(), tenant, db, raw(settings)); err != nil {
		t.Fatalf("set %s: %v", settings, err)
	}
}

func stats(t *testing.T, tn *Tenant, db uuid.UUID) DatabaseStats {
	t.Helper()
	st, err := tn.DatabaseStats(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestQuotaMaxRecords(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn) // 5 records in the database
	ctx := context.Background()
	one := []json.RawMessage{raw(`{"status":"new"}`)}

	setQuota(t, s, "t1", sd.Database, `{"max_records": 6}`)
	// A batch that would cross the limit is refused as a whole.
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{one[0], one[0]}); !errors.Is(err, ErrQuota) {
		t.Fatalf("batch over the limit: want ErrQuota, got %v", err)
	}
	if got := stats(t, tn, sd.Database).Records; got != 5 {
		t.Fatalf("refused batch must write nothing: %d records", got)
	}
	ids, err := tn.Insert(ctx, sd.Orders, one)
	if err != nil {
		t.Fatalf("reaching the limit exactly is allowed: %v", err)
	}
	// The limit is per database, not per collection.
	_, err = tn.Insert(ctx, sd.Customers, []json.RawMessage{raw(`{"name":"Zed"}`)})
	if !errors.Is(err, ErrQuota) {
		t.Fatalf("other collection, same database: want ErrQuota, got %v", err)
	}
	var e *Error
	if !errors.As(err, &e) || !strings.Contains(e.Message, "max_records") {
		t.Fatalf("message should name the limit: %v", err)
	}
	// Updates do not add records; deletes free room.
	if err := tn.Update(ctx, sd.Orders, ids[0], raw(`{"status":"a much longer status than before"}`)); err != nil {
		t.Fatalf("update at the record limit: %v", err)
	}
	if _, err := tn.Delete(ctx, sd.Orders, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Insert(ctx, sd.Orders, one); err != nil {
		t.Fatalf("insert after delete: %v", err)
	}
	// Another database of the same tenant has its own budget.
	other, err := tn.CreateDatabase(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	col, err := tn.CreateCollection(ctx, other.ID, "c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Insert(ctx, col.ID, []json.RawMessage{raw(`{}`)}); err != nil {
		t.Fatalf("unlimited database: %v", err)
	}
	// Dropping the limit lifts it.
	setQuota(t, s, "t1", sd.Database, `{}`)
	if _, err := tn.Insert(ctx, sd.Orders, append(one, one...)); err != nil {
		t.Fatalf("after clearing the quota: %v", err)
	}
}

func TestQuotaMaxBytes(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()

	used := stats(t, tn, sd.Database).Bytes
	setQuota(t, s, "t1", sd.Database, fmt.Sprintf(`{"max_bytes": %d}`, used))
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"status":"x"}`)}); !errors.Is(err, ErrQuota) {
		t.Fatalf("insert past max_bytes: want ErrQuota, got %v", err)
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"status":"`+strings.Repeat("y", 200)+`"}`)); !errors.Is(err, ErrQuota) {
		t.Fatalf("growing update: want ErrQuota, got %v", err)
	}
	if doc := getDoc(t, tn, sd.Orders, sd.Order[0]); doc["status"] != "open" {
		t.Fatalf("refused update must change nothing: %v", doc)
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"status":"shut"}`)); err != nil {
		t.Fatalf("same-size update at the limit: %v", err)
	}
	// Lowering the limit below current usage keeps the data and still lets it shrink.
	setQuota(t, s, "t1", sd.Database, `{"max_bytes": 1}`)
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"status":null}`)); err != nil {
		t.Fatalf("shrinking update while over quota: %v", err)
	}
	// Renaming a field rewrites records, so it obeys the same rule; deleting one shrinks them.
	f := fieldByName(t, tn, sd.Orders, "paid")
	if err := tn.UpdateField(ctx, f.ID, FieldSpec{Name: "paid_with_a_much_longer_name", Type: TypeBoolean}); !errors.Is(err, ErrQuota) {
		t.Fatalf("growing rename: want ErrQuota, got %v", err)
	}
	fieldByName(t, tn, sd.Orders, "paid") // still there: the rename rolled back
	if err := tn.DeleteField(ctx, f.ID); err != nil {
		t.Fatalf("delete field while over quota: %v", err)
	}
}

func fieldByName(t *testing.T, tn *Tenant, collection uuid.UUID, name string) Field {
	t.Helper()
	fields, err := tn.ListFields(context.Background(), collection)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fields {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("no field %q", name)
	return Field{}
}

// Quotas, live stats and the nightly snapshot must agree on what a byte is, including for
// documents large enough to be compressed or moved out of line.
func TestDatabaseStatsMatchSnapshot(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	var noise strings.Builder
	for noise.Len() < 40_000 {
		noise.WriteString(uuid.NewString())
	}
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{
		raw(`{"status":"` + strings.Repeat("compressible ", 4000) + `"}`),
		raw(`{"status":"` + noise.String() + `"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	u, err := s.Usage(ctx, sd.Database.String(), time.Now().Add(-24*time.Hour), time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	st := stats(t, tn, sd.Database)
	if st.Records != 7 || st.Records != u.Records || st.Bytes != u.Bytes {
		t.Fatalf("live stats %+v, snapshot %+v", st, u)
	}
	// Exactly the stored size fits; one byte less does not.
	probe := []json.RawMessage{raw(`{"status":"` + strings.Repeat("compressible ", 4000) + `"}`)}
	ids, err := tn.Insert(ctx, sd.Orders, probe)
	if err != nil {
		t.Fatal(err)
	}
	full := stats(t, tn, sd.Database).Bytes
	if _, err := tn.Delete(ctx, sd.Orders, ids); err != nil {
		t.Fatal(err)
	}
	setQuota(t, s, "t1", sd.Database, fmt.Sprintf(`{"max_bytes": %d}`, full-1))
	if _, err := tn.Insert(ctx, sd.Orders, probe); !errors.Is(err, ErrQuota) {
		t.Fatalf("one byte short: want ErrQuota, got %v", err)
	}
	setQuota(t, s, "t1", sd.Database, fmt.Sprintf(`{"max_bytes": %d}`, full))
	if _, err := tn.Insert(ctx, sd.Orders, probe); err != nil {
		t.Fatalf("exact fit: %v", err)
	}

	if _, err := tn.DatabaseStats(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("stats of a missing database: want ErrNotFound, got %v", err)
	}
	if _, err := s.Tenant("t2").DatabaseStats(ctx, sd.Database); !errors.Is(err, ErrNotFound) {
		t.Errorf("stats of another tenant's database: want ErrNotFound, got %v", err)
	}
	empty, err := tn.CreateDatabase(ctx, "empty")
	if err != nil {
		t.Fatal(err)
	}
	if got := stats(t, tn, empty.ID); got != (DatabaseStats{}) {
		t.Errorf("empty database: %+v", got)
	}
}

// The check and the write are one critical section: racing writers cannot overshoot.
func TestQuotaConcurrentWriters(t *testing.T) {
	s := testStore(t, WithMaxConns(12))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()

	race := func(op func(i int) error) (ok, refused int64) {
		var wg sync.WaitGroup
		var okN, quotaN atomic.Int64
		for w := 0; w < 12; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 5; i++ {
					switch err := op(w*5 + i); {
					case err == nil:
						okN.Add(1)
					case errors.Is(err, ErrQuota):
						quotaN.Add(1)
					default:
						t.Errorf("unexpected error: %v", err)
					}
				}
			}(w)
		}
		wg.Wait()
		return okN.Load(), quotaN.Load()
	}

	setQuota(t, s, "t1", sd.Database, `{"max_records": 15}`)
	ok, refused := race(func(int) error {
		_, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"amount":1}`)})
		return err
	})
	if ok != 10 || refused != 50 || stats(t, tn, sd.Database).Records != 15 {
		t.Fatalf("max_records: %d accepted, %d refused, %+v", ok, refused, stats(t, tn, sd.Database))
	}

	limit := stats(t, tn, sd.Database).Bytes + 500
	setQuota(t, s, "t1", sd.Database, fmt.Sprintf(`{"max_bytes": %d}`, limit))
	ok, refused = race(func(i int) error {
		if i%2 == 0 {
			return tn.Update(ctx, sd.Orders, sd.Order[i%3], raw(fmt.Sprintf(`{"status":%q}`, strings.Repeat("z", 50+i*5))))
		}
		_, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"status":"abcdefghijklmnopqrstuvwxyz"}`)})
		return err
	})
	if got := stats(t, tn, sd.Database).Bytes; got > limit || ok == 0 || refused == 0 {
		t.Fatalf("max_bytes %d: ended at %d with %d accepted, %d refused", limit, got, ok, refused)
	}
}

func TestDatabaseSettingsValidation(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	setters := map[string]func(uuid.UUID, json.RawMessage) error{
		"tenant": func(id uuid.UUID, v json.RawMessage) error { return tn.UpdateDatabaseSettings(ctx, id, v) },
		"store":  func(id uuid.UUID, v json.RawMessage) error { return s.SetDatabaseSettings(ctx, "t1", id, v) },
	}
	for who, set := range setters {
		t.Run(who, func(t *testing.T) {
			for _, bad := range []string{
				``, `null`, `[]`, `"x"`, `5`, `{`, `{} {}`,
				`{"max_records":0}`, `{"max_records":-1}`, `{"max_records":1.5}`, `{"max_records":"10"}`,
				`{"max_records":null}`, `{"max_records":true}`, `{"max_records":9223372036854775808}`,
				`{"max_bytes":0}`, `{"max_bytes":-5}`, `{"max_bytes":{}}`, `{"max_records":5,"max_bytes":0}`,
			} {
				if err := set(sd.Database, raw(bad)); !errors.Is(err, ErrBadSpec) {
					t.Errorf("%s: want ErrBadSpec, got %v", bad, err)
				}
			}
			if err := set(sd.Database, nil); !errors.Is(err, ErrBadSpec) {
				t.Errorf("nil settings: want ErrBadSpec, got %v", err)
			}
			if err := set(uuid.New(), raw(`{}`)); !errors.Is(err, ErrNotFound) {
				t.Errorf("missing database: want ErrNotFound, got %v", err)
			}
			// Host keys are kept as they are; the whole object is replaced.
			for _, good := range []string{`{"theme":"dark","max_records":9223372036854775807}`, `{"max_bytes":1e6}`} {
				if err := set(sd.Database, raw(good)); err != nil {
					t.Errorf("%s: %v", good, err)
				}
			}
			dbs, err := tn.ListDatabases(ctx)
			if err != nil || len(dbs) != 1 {
				t.Fatal(dbs, err)
			}
			if got := decode(t, dbs[0].Settings); len(got) != 1 || got["max_bytes"] != 1e6 {
				t.Errorf("stored settings: %s", dbs[0].Settings)
			}
		})
	}
	if err := s.Tenant("t2").UpdateDatabaseSettings(ctx, sd.Database, raw(`{}`)); !errors.Is(err, ErrNotFound) {
		t.Errorf("other tenant: want ErrNotFound, got %v", err)
	}
	if err := s.SetDatabaseSettings(ctx, "t2", sd.Database, raw(`{}`)); !errors.Is(err, ErrNotFound) {
		t.Errorf("admin helper with the wrong tenant: want ErrNotFound, got %v", err)
	}
	if err := s.SetDatabaseSettings(ctx, " ", sd.Database, raw(`{}`)); !errors.Is(err, ErrForbidden) {
		t.Errorf("admin helper without a tenant: want ErrForbidden, got %v", err)
	}
}

// PostgREST and direct SQL callers can write the records table without the functions.
// The quota holds there too, and is refused outright where it could not be exact.
func TestQuotaOnDirectTableWrites(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	other, err := tn.CreateDatabase(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	spill, err := tn.CreateCollection(ctx, other.ID, "spill")
	if err != nil {
		t.Fatal(err)
	}
	setQuota(t, s, "t1", sd.Database, `{"max_records": 5}`)
	setQuota(t, s, "t1", other.ID, `{"max_records": 1}`)

	conn, err := pgx.Connect(ctx, pgtest.AppDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	exec := func(iso pgx.TxIsoLevel, sql string, args ...any) error {
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: iso})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', 't1', true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return wrap(err)
		}
		return tx.Commit(ctx)
	}
	insert := fmt.Sprintf(`INSERT INTO %s (collection_id, tenant_id, data) VALUES ($1, 't1', '{}')`, s.fn("records"))
	if err := exec(pgx.ReadCommitted, insert, sd.Orders); !errors.Is(err, ErrQuota) {
		t.Errorf("direct insert: want ErrQuota, got %v", err)
	}
	move := fmt.Sprintf(`UPDATE %s SET collection_id = $1 WHERE collection_id = $2`, s.fn("records"))
	if err := exec(pgx.ReadCommitted, move, spill.ID, sd.Orders); !errors.Is(err, ErrQuota) {
		t.Errorf("moving 3 records into a database limited to 1: want ErrQuota, got %v", err)
	}
	// An older snapshot cannot see what a concurrent writer committed, so it cannot be exact.
	setQuota(t, s, "t1", sd.Database, `{"max_records": 100}`)
	if err := exec(pgx.RepeatableRead, insert, sd.Orders); err == nil || !strings.Contains(err.Error(), "READ COMMITTED") {
		t.Errorf("repeatable read write to a limited database should be refused, got %v", err)
	}
	setQuota(t, s, "t1", sd.Database, `{}`)
	if err := exec(pgx.RepeatableRead, insert, sd.Orders); err != nil {
		t.Errorf("repeatable read without a quota is unaffected: %v", err)
	}
}

func TestInsertEmptyBatch(t *testing.T) {
	s := testStore(t)
	sd := seed(t, s.Tenant("t1"))
	ids, err := s.Tenant("t1").Insert(context.Background(), sd.Orders, []json.RawMessage{})
	if err != nil || len(ids) != 0 {
		t.Fatalf("empty batch: %v %v", ids, err)
	}
}

// Renaming and deleting a field rewrite every record. Writers to a limited database lock
// the database before a record; those rewrites have to do the same or the two deadlock.
func TestQuotaFieldChangesDoNotDeadlockWriters(t *testing.T) {
	s := testStore(t, WithMaxConns(8))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	setQuota(t, s, "t1", sd.Database, `{"max_records": 1000, "max_bytes": 10000000}`)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := tn.Update(ctx, sd.Orders, sd.Order[i%3], raw(fmt.Sprintf(`{"amount":%d}`, i))); err != nil {
					t.Errorf("update: %v", err)
					return
				}
			}
		}(w)
	}
	f := fieldByName(t, tn, sd.Orders, "status")
	for i := 0; i < 60; i++ {
		if err := tn.UpdateField(ctx, f.ID, FieldSpec{Name: fmt.Sprintf("status_%d", i), Type: TypeText}); err != nil {
			t.Errorf("rename: %v", err)
			break
		}
	}
	if err := tn.DeleteField(ctx, f.ID); err != nil {
		t.Errorf("delete: %v", err)
	}
	close(stop)
	wg.Wait()
}
