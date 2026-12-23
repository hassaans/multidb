package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	flushTimeout = 10 * time.Second // a background flush, and the final one in Close
	batchTimeout = 5 * time.Second  // one tenant's part of it
	flushWorkers = 4                // tenants flushed at once
)

const maxFlushBackoff = 30 * time.Minute

// flushDelay is the time to the next flush after this many flushes in a row that failed and
// stored nothing: 5s, 15s, 1m, 5m, 30m for the default interval. Every attempt wakes a
// database that suspends when idle.
func flushDelay(interval time.Duration, failures int) time.Duration {
	steps := [...]time.Duration{1, 3, 12, 60, 360}
	return min(interval*steps[min(failures, len(steps)-1)], max(interval, maxFlushBackoff))
}

// usageKey identifies one row of usage_daily, plus the tenant to write it as.
type usageKey struct{ tenant, database, day string }

// usageDelta is what the SQL functions report for one call, and what _flush_usage takes.
type usageDelta struct {
	Database string `json:"database_id"`
	Day      string `json:"day"` // the database's date when the call ran
	Reads    int64  `json:"reads"`
	Writes   int64  `json:"writes"`
	RowsOut  int64  `json:"rows_out"`
}

// usageBuffer accumulates usage between flushes, so that queries never wait for each
// other on a usage_daily row.
type usageBuffer struct {
	interval time.Duration // 0: the functions record usage themselves
	onError  func(error)   // may be nil

	mu      sync.Mutex
	pending map[usageKey]usageDelta
	stop    chan struct{} // non-nil once the background flusher runs
	stopped chan struct{}

	flushing sync.Mutex // one flush at a time: when FlushUsage returns, nothing is in transit
}

func (b *usageBuffer) report(err error) {
	if b.onError != nil {
		b.onError(err)
	}
}

func (b *usageBuffer) mergeLocked(k usageKey, d usageDelta) {
	if b.pending == nil {
		b.pending = map[usageKey]usageDelta{}
	}
	p := b.pending[k]
	d.Reads += p.Reads
	d.Writes += p.Writes
	d.RowsOut += p.RowsOut
	b.pending[k] = d
}

// take removes and returns the pending deltas by tenant; database "" means all of them.
func (b *usageBuffer) take(database string) map[string][]usageDelta {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string][]usageDelta{}
	for k, d := range b.pending {
		if database == "" || k.database == database {
			out[k.tenant] = append(out[k.tenant], d)
			delete(b.pending, k)
		}
	}
	return out
}

func (b *usageBuffer) putBack(tenant string, deltas []usageDelta) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range deltas {
		b.mergeLocked(usageKey{tenant, d.Database, d.Day}, d)
	}
}

// addUsage records the delta a committed call reported. It is empty when the functions
// recorded the usage themselves: with deferral off, or on a schema still at v0.1.
func (s *Store) addUsage(tenant, delta string) error {
	if delta == "" {
		return nil
	}
	var d usageDelta
	if err := json.Unmarshal([]byte(delta), &d); err != nil {
		return fmt.Errorf("multidb: decode usage: %w", err)
	}
	b := &s.usage
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mergeLocked(usageKey{tenant, d.Database, d.Day}, d)
	if b.stop == nil {
		b.stop, b.stopped = make(chan struct{}), make(chan struct{})
		go s.flushLoop(b.stop, b.stopped)
	}
	return nil
}

func (s *Store) flushLoop(stop <-chan struct{}, stopped chan<- struct{}) {
	defer close(stopped)
	failures := 0
	timer := time.NewTimer(s.usage.interval)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-timer.C:
			ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
			stored, err := s.flushUsage(ctx, "", stop) // what could not be stored stays pending
			cancel()
			if err != nil {
				s.usage.report(err)
			}
			if err != nil && stored == 0 {
				failures++
			} else {
				failures = 0
			}
			timer.Reset(flushDelay(s.usage.interval, failures))
		}
	}
}

// stopFlusher ends the background flusher and waits for the batches it is writing.
func (b *usageBuffer) stopFlusher() {
	b.mu.Lock()
	stop, stopped := b.stop, b.stopped
	b.mu.Unlock()
	if stop != nil {
		close(stop)
		<-stopped
	}
}

// FlushUsage writes the usage accumulated by this Store to usage_daily. It happens every
// few seconds in the background (WithUsageFlushInterval) and in Close; call it yourself
// where the process may be frozen or killed between requests, as on Lambda. Usage that
// cannot be stored is kept for the next flush and reported in the error.
func (s *Store) FlushUsage(ctx context.Context) error {
	_, err := s.flushUsage(ctx, "", nil)
	return err
}

// flushUsage writes what is pending for one database, or for all of them, and returns how
// many tenants it stored. When stop closes it starts no further ones.
func (s *Store) flushUsage(ctx context.Context, database string, stop <-chan struct{}) (stored int, err error) {
	s.usage.flushing.Lock()
	defer s.usage.flushing.Unlock()
	type batch struct {
		tenant string
		deltas []usageDelta
	}
	pending := s.usage.take(database)
	batches := make(chan batch, len(pending))
	for tenant, deltas := range pending {
		batches <- batch{tenant, deltas}
	}
	close(batches)

	// Several at once, so that a tenant whose row is locked does not hold up the others, but
	// no more than half of the pool, which queries need too.
	workers := min(flushWorkers, max(1, int(s.pool.Config().MaxConns)/2), len(pending))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range batches {
				select {
				case <-stop:
					s.usage.putBack(b.tenant, b.deltas)
					continue
				default:
				}
				err := s.storeUsage(ctx, b.tenant, b.deltas)
				if err != nil {
					s.usage.putBack(b.tenant, b.deltas)
				}
				mu.Lock()
				if err != nil {
					errs = append(errs, fmt.Errorf("multidb: flush usage: %w", err))
				} else {
					stored++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return stored, errors.Join(errs...)
}

// storeUsage writes one tenant's deltas in one transaction, through the query role and RLS
// like any other write, so flushing needs no admin connection.
func (s *Store) storeUsage(ctx context.Context, tenant string, deltas []usageDelta) error {
	body, err := json.Marshal(deltas)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, batchTimeout)
	defer cancel()
	return s.Tenant(tenant).transact(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`SELECT %s($1)`, s.fn("_flush_usage")), string(body))
		return err
	})
}

// flushDatabase stores what is pending for one database before Usage reads it back.
func (s *Store) flushDatabase(ctx context.Context, databaseID string) error {
	id, err := uuid.Parse(databaseID)
	if err != nil {
		return nil // not an id anything can be pending for; the query reports it
	}
	_, err = s.flushUsage(ctx, id.String(), nil)
	return err
}
