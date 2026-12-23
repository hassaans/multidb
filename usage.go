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

// flushTimeout bounds a background flush and the final one in Close.
const flushTimeout = 10 * time.Second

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

	mu      sync.Mutex
	pending map[usageKey]usageDelta
	stop    chan struct{} // non-nil once the background flusher runs
	stopped chan struct{}

	flushing sync.Mutex // one flush at a time: when FlushUsage returns, nothing is in transit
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
	tick := time.NewTicker(s.usage.interval)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
			_ = s.FlushUsage(ctx) // what could not be stored stays pending for the next tick
			cancel()
		}
	}
}

// stopFlusher ends the background flusher and waits for a flush it may be running.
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
func (s *Store) FlushUsage(ctx context.Context) error { return s.flushUsage(ctx, "") }

func (s *Store) flushUsage(ctx context.Context, database string) error {
	s.usage.flushing.Lock()
	defer s.usage.flushing.Unlock()
	var errs []error
	// One transaction per tenant, through the query role and RLS like any other write, so
	// flushing needs no admin connection.
	for tenant, deltas := range s.usage.take(database) {
		body, err := json.Marshal(deltas)
		if err == nil {
			err = s.Tenant(tenant).transact(ctx, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, fmt.Sprintf(`SELECT %s($1)`, s.fn("_flush_usage")), string(body))
				return err
			})
		}
		if err != nil {
			s.usage.putBack(tenant, deltas)
			errs = append(errs, fmt.Errorf("multidb: flush usage: %w", err))
		}
	}
	return errors.Join(errs...)
}

// flushDatabase stores what is pending for one database before Usage reads it back.
func (s *Store) flushDatabase(ctx context.Context, databaseID string) error {
	id, err := uuid.Parse(databaseID)
	if err != nil {
		return nil // not an id anything can be pending for; the query reports it
	}
	return s.flushUsage(ctx, id.String())
}
