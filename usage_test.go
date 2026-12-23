package multidb

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hassaans/multidb/internal/pgtest"
)

// stored reads usage_daily itself, without the flush Store.Usage does first.
func stored(t *testing.T, s *Store, db uuid.UUID) Usage {
	t.Helper()
	var u Usage
	if err := s.admin.QueryRow(context.Background(), fmt.Sprintf(`
		SELECT coalesce(sum(reads),0)::bigint, coalesce(sum(writes),0)::bigint, coalesce(sum(rows_out),0)::bigint
		  FROM %s WHERE database_id = $1`, s.fn("usage_daily")), db).Scan(&u.Reads, &u.Writes, &u.RowsOut); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestUsageIsDeferredAndFlushed(t *testing.T) {
	s := testStore(t, WithUsageFlushInterval(time.Hour))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
		t.Fatal(err)
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"status":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Delete(ctx, sd.Orders, sd.Order[:2]); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Aggregate: map[string]Aggregate{"n": {Count: "*"}}}); err != nil {
		t.Fatal(err)
	}
	// Failed calls count for nothing, as in v0.1.
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"nope":1}`)}); err == nil {
		t.Fatal("unknown field accepted")
	}
	if u := stored(t, s, sd.Database); u != (Usage{}) {
		t.Fatalf("usage_daily written on the query path: %+v", u)
	}
	want := Usage{Reads: 2, Writes: 5 + 1 + 2, RowsOut: 3 + 1}
	// Usage reports this Store's own activity without waiting for a flush.
	if u, err := s.Usage(ctx, sd.Database.String(), time.Now().Add(-24*time.Hour), time.Now().Add(24*time.Hour)); err != nil || u != want {
		t.Fatalf("Usage: want %+v, got %+v %v", want, u, err)
	}
	for i := 0; i < 2; i++ { // a second flush adds nothing
		if err := s.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		if u := stored(t, s, sd.Database); u != want {
			t.Fatalf("after flush %d: want %+v, got %+v", i+1, want, u)
		}
	}
}

func TestUsageFlushesInBackground(t *testing.T) {
	s := testStore(t, WithUsageFlushInterval(20*time.Millisecond))
	sd := seed(t, s.Tenant("t1"))
	for deadline := time.Now().Add(5 * time.Second); stored(t, s, sd.Database).Writes != 5; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never flushed: %+v", stored(t, s, sd.Database))
		}
	}
}

func TestUsageSynchronousOption(t *testing.T) {
	s := testStore(t, WithUsageFlushInterval(0))
	sd := seed(t, s.Tenant("t1"))
	if u := stored(t, s, sd.Database); u.Writes != 5 {
		t.Fatalf("interval 0 records inside the transaction: %+v", u)
	}
	if err := s.FlushUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if u := stored(t, s, sd.Database); u.Writes != 5 {
		t.Fatalf("counted twice: %+v", u)
	}
}

// Every successful call is counted exactly once, with flushes, quota-locked writers and
// Close all racing the traffic.
func TestUsageConcurrentNoLostCounts(t *testing.T) {
	admin := testStore(t)
	ctx := context.Background()
	const tenants, workers, rounds = 3, 4, 15
	fixtures := make([]seeded, tenants)
	for i := range fixtures {
		fixtures[i] = seed(t, admin.Tenant(fmt.Sprintf("t%d", i)))
		setQuota(t, admin, fmt.Sprintf("t%d", i), fixtures[i].Database, `{"max_records": 1000000}`)
	}
	if err := admin.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}

	// No admin DSN: flushing must work with the query role alone, under RLS.
	s, err := Open(ctx, pgtest.AppDSN(t), WithSchema(admin.schema), WithMaxConns(8), WithUsageFlushInterval(5*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i, sd := range fixtures {
		tn := s.Tenant(fmt.Sprintf("t%d", i))
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for r := 0; r < rounds; r++ {
					ids, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"amount":-1}`), raw(`{"amount":-2}`)})
					if err != nil {
						t.Errorf("insert: %v", err)
						return
					}
					if err := tn.Update(ctx, sd.Orders, ids[0], raw(`{"amount":-3}`)); err != nil {
						t.Errorf("update: %v", err)
					}
					if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Customers.String()}); err != nil {
						t.Errorf("query: %v", err)
					}
					if r%5 == 0 {
						if err := s.FlushUsage(ctx); err != nil {
							t.Errorf("flush: %v", err)
						}
					}
				}
			}()
		}
	}
	wg.Wait()
	s.Close()
	s.Close() // closing twice is harmless
	const calls = workers * rounds
	for i, sd := range fixtures {
		want := Usage{Reads: calls, Writes: 5 + 3*calls, RowsOut: 2 * calls}
		if u := stored(t, admin, sd.Database); u != want {
			t.Errorf("tenant %d: want %+v, got %+v", i, want, u)
		}
	}
}

// Close waits for calls already running, so their usage is flushed too.
func TestUsageCloseWithTrafficInFlight(t *testing.T) {
	admin := testStore(t)
	sd := seed(t, admin.Tenant("t1"))
	ctx := context.Background()
	if err := admin.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, pgtest.AppDSN(t), WithSchema(admin.schema), WithMaxConns(4))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ok int64
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if _, err := s.Tenant("t1").Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
					return // the store is closed
				}
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	s.Close()
	wg.Wait()
	if u := stored(t, admin, sd.Database); u.Reads != ok || ok == 0 {
		t.Fatalf("%d queries succeeded, %d counted", ok, u.Reads)
	}
}

func TestUsageFlushFailureKeepsCounts(t *testing.T) {
	s := testStore(t, WithUsageFlushInterval(time.Hour))
	ctx := context.Background()
	gone := seed(t, s.Tenant("t1"))
	kept := seed(t, s.Tenant("t2"))
	rename := func(from, to string) {
		t.Helper()
		if _, err := s.admin.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, s.fn(from), s.ident(to))); err != nil {
			t.Fatal(err)
		}
	}
	rename("usage_daily", "usage_away")
	if err := s.FlushUsage(ctx); err == nil {
		t.Fatal("flush without its table should report an error")
	}
	rename("usage_away", "usage_daily")
	// Usage of a database deleted in the meantime goes with it and does not block the rest.
	if err := s.Tenant("t1").DeleteDatabase(ctx, gone.Database); err != nil {
		t.Fatal(err)
	}
	if err := s.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if u := stored(t, s, kept.Database); u.Writes != 5 {
		t.Fatalf("counts lost by the failed flush: %+v", u)
	}
}
