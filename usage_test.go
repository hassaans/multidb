package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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

func TestUsageDaily(t *testing.T) {
	s := testStore(t, WithUsageFlushInterval(time.Hour))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	y, m, d := now.UTC().Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`INSERT INTO %s VALUES ($1, 't1', $2::date - 1, 1, 2, 3), ($1, 't1', $2::date - 9, 7, 7, 7)`, s.fn("usage_daily")),
		sd.Database, today.Format(time.DateOnly)); err != nil {
		t.Fatal(err)
	}
	want := []DailyUsage{{Day: today.AddDate(0, 0, -1), Reads: 1, Writes: 2, RowsOut: 3}, {Day: today, Reads: 1, Writes: 5, RowsOut: 3}}
	// The range is whole UTC days, whatever time and zone its ends are given in.
	for _, zone := range []*time.Location{time.UTC, time.FixedZone("east", 14*3600), time.FixedZone("west", -12*3600)} {
		got, err := s.UsageDaily(ctx, sd.Database.String(), now.AddDate(0, 0, -1).In(zone), now.In(zone))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: want %+v, got %+v %v", zone, want, got, err)
		}
		if u, err := s.Usage(ctx, sd.Database.String(), now.In(zone), now.In(zone)); err != nil || u.Reads != 1 || u.Writes != 5 {
			t.Errorf("%s: Usage for today alone: %+v %v", zone, u, err)
		}
	}
	if got, err := s.UsageDaily(ctx, sd.Customers.String(), now, now); err != nil || len(got) != 0 {
		t.Errorf("unknown database: %v %v", got, err)
	}
}

// A day is a UTC day, not whatever the connection's time zone makes of it.
func TestUsageDaysAreUTC(t *testing.T) {
	admin := testStore(t)
	sd := seed(t, admin.Tenant("t1"))
	ctx := context.Background()
	if err := admin.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	// At any moment at least one of these two is on another date than UTC.
	for _, zone := range []string{"Etc/GMT-14", "Etc/GMT%2B12"} {
		for _, interval := range []time.Duration{0, time.Hour} {
			s, err := Open(ctx, pgtest.AppDSN(t)+"&timezone="+zone, WithSchema(admin.schema), WithUsageFlushInterval(interval),
				WithAdminDSN(pgtest.AdminDSN(t)+"&timezone="+zone))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Tenant("t1").Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Snapshot(ctx); err != nil {
				t.Fatal(err)
			}
			s.Close()
		}
	}
	for _, table := range []string{"usage_daily", "usage_snapshot"} {
		var wrong int
		if err := admin.admin.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE day <> (now() AT TIME ZONE 'UTC')::date`, admin.fn(table))).Scan(&wrong); err != nil || wrong != 0 {
			t.Errorf("%s: %d rows on another day, %v", table, wrong, err)
		}
	}
}

func TestUsageFlushErrorsAreReported(t *testing.T) {
	admin := testStore(t)
	sd := seed(t, admin.Tenant("t1"))
	ctx := context.Background()
	var mu sync.Mutex
	var seen []error
	reported := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }
	s, err := Open(ctx, pgtest.AppDSN(t), WithSchema(admin.schema), WithUsageFlushInterval(10*time.Millisecond),
		WithUsageFlushErrorHandler(func(err error) { mu.Lock(); defer mu.Unlock(); seen = append(seen, err) }))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := admin.admin.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO usage_away`, admin.fn("usage_daily"))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tenant("t1").Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	// Retries come after 1, 3, 12, 60 intervals and not on every one.
	if n := reported(); n < 2 || n > 6 {
		t.Errorf("%d attempts in 70 intervals", n)
	}
	before := reported()
	s.Close()
	if n := reported(); n != before+1 {
		t.Errorf("the final flush was not reported: %d, then %d", before, n)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, err := range seen {
		if err == nil || errors.Is(err, context.Canceled) {
			t.Errorf("reported: %v", err)
		}
	}
}

// One tenant whose row is locked must not use up the time the others need at shutdown.
func TestUsageFinalFlushIsNotHeldUpByOneTenant(t *testing.T) {
	admin := testStore(t)
	ctx := context.Background()
	s, err := Open(ctx, pgtest.AppDSN(t), WithSchema(admin.schema), WithUsageFlushInterval(time.Hour), WithStatementTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	fixtures := make([]seeded, 6)
	for i := range fixtures {
		fixtures[i] = seed(t, s.Tenant(fmt.Sprintf("t%d", i)))
	}
	if err := s.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	for i, sd := range fixtures {
		if _, err := s.Tenant(fmt.Sprintf("t%d", i)).Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
			t.Fatal(err)
		}
	}
	blocker, err := admin.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE tenant_id = 't0' FOR UPDATE`, admin.fn("usage_daily"))); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s.Close()
	if took := time.Since(start); took > 9*time.Second {
		t.Errorf("Close took %v", took)
	}
	for i, sd := range fixtures[1:] {
		if u := stored(t, admin, sd.Database); u.Reads != 1 {
			t.Errorf("tenant %d lost its counts: %+v", i+1, u)
		}
	}
}

// Every attempt wakes a database that suspends when idle, so an outage must not mean one
// every few seconds.
func TestUsageFlushBackoff(t *testing.T) {
	for i, want := range []time.Duration{5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		if got := flushDelay(5*time.Second, i); got != want {
			t.Errorf("after %d failures: want %v, got %v", i, want, got)
		}
	}
	if got := flushDelay(time.Minute, 9); got != 30*time.Minute {
		t.Errorf("the cap holds for other intervals: %v", got)
	}
	if got := flushDelay(time.Hour, 3); got != time.Hour {
		t.Errorf("never more often than the interval asked for: %v", got)
	}
}

func TestUsageFlushBackoffEndsWithSuccess(t *testing.T) {
	admin := testStore(t)
	sd := seed(t, admin.Tenant("t1"))
	ctx := context.Background()
	if err := admin.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 100)
	s, err := Open(ctx, pgtest.AppDSN(t), WithSchema(admin.schema), WithUsageFlushInterval(50*time.Millisecond),
		WithUsageFlushErrorHandler(func(err error) { failed <- err }))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	query := func() {
		t.Helper()
		if _, err := s.Tenant("t1").Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
			t.Fatal(err)
		}
	}
	reads := stored(t, admin, sd.Database).Reads
	wait := func(want int64, within time.Duration) {
		t.Helper()
		for end := time.Now().Add(within); stored(t, admin, sd.Database).Reads != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not stored within %v", within)
			}
		}
	}
	rename := func(from, to string) {
		t.Helper()
		if _, err := admin.admin.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, admin.fn(from), admin.ident(to))); err != nil {
			t.Fatal(err)
		}
	}
	rename("usage_daily", "usage_away")
	query()
	for range 2 {
		if err := <-failed; err == nil {
			t.Fatal("a failed flush without an error")
		}
	}
	rename("usage_away", "usage_daily")
	wait(reads+1, 10*time.Second) // kept through the outage; the third attempt comes after 12 intervals
	query()
	wait(reads+2, 2*time.Second) // had the back-off gone on, this would take 60 intervals, 3 s
}
