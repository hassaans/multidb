package multidb

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed sql/*.sql
var sqlFS embed.FS

var validSchema = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Store is a connection to one Postgres with one installed schema.
type Store struct {
	pool      *pgxpool.Pool // query role; subject to RLS
	admin     *pgxpool.Pool // DDL role; same as pool unless WithAdminDSN
	schema    string
	timeout   time.Duration
	maxLimit  int
	maxGroups int

	maxResponseBytes int
	maxExpandIDs     int
	maxIndexes       int
	maxTotalIndexes  int
	usage            usageBuffer

	// open is held for reading by every tenant call and for writing by Close, which
	// therefore waits for running calls and flushes their usage too.
	open   sync.RWMutex
	closed bool

	// Index builds can take as long as the oldest open transaction, so Close interrupts them
	// instead. work counts them and their clean-up; adding to it takes open.
	work      sync.WaitGroup
	closing   context.Context // ends when Close begins
	beginStop context.CancelFunc
	cleaning  context.Context // ends when Close gives up on the clean-up
	endClean  context.CancelFunc
}

// Option configures Open.
type Option func(*config)

type config struct {
	schema    string
	adminDSN  string
	timeout   time.Duration
	maxLimit  int
	maxGroups int
	maxConns  int32

	maxResponseBytes int
	maxExpandIDs     int
	maxIndexes       int
	maxTotalIndexes  int
	flushInterval    time.Duration
	onFlushError     func(error)
}

// WithSchema sets the Postgres schema everything lives in (default "multidb").
// Several independent installs can share one Postgres by using different schemas.
func WithSchema(name string) Option { return func(c *config) { c.schema = name } }

// WithAdminDSN uses a separate, more privileged connection for Ensure, Snapshot, Usage,
// SetDatabaseSettings and for building and dropping indexes.
// Index builds hold session locks, so give it a direct or session-mode connection rather
// than a transaction-mode pooler.
func WithAdminDSN(dsn string) Option { return func(c *config) { c.adminDSN = dsn } }

// WithStatementTimeout caps every query (default 5s).
func WithStatementTimeout(d time.Duration) Option { return func(c *config) { c.timeout = d } }

// WithMaxLimit caps rows per query (default 1000).
func WithMaxLimit(n int) Option { return func(c *config) { c.maxLimit = n } }

// WithMaxGroups caps groupBy cardinality (default 10000).
func WithMaxGroups(n int) Option { return func(c *config) { c.maxGroups = n } }

// WithMaxResponseBytes caps the answer of a query, as JSON, in bytes (default 4 MiB). Postgres
// stops building an answer as soon as it is larger and the call fails with ErrLimitExceeded.
func WithMaxResponseBytes(n int) Option { return func(c *config) { c.maxResponseBytes = n } }

// WithMaxExpandIDs caps how many related records one page can embed through expand (default
// 500). A record that several rows refer to counts for each of them.
func WithMaxExpandIDs(n int) Option { return func(c *config) { c.maxExpandIDs = n } }

// WithMaxConns sets the pool size (default 4; keep small behind a transaction-mode pooler).
func WithMaxConns(n int32) Option { return func(c *config) { c.maxConns = n } }

// WithMaxIndexes caps the field indexes one tenant can create (default 20). All tenants
// share one records table, and every index on it adds a little planning time for everyone.
func WithMaxIndexes(n int) Option { return func(c *config) { c.maxIndexes = n } }

// WithMaxTotalIndexes caps the field indexes of all tenants together (default 1000).
func WithMaxTotalIndexes(n int) Option { return func(c *config) { c.maxTotalIndexes = n } }

// WithUsageFlushInterval sets how often usage counters accumulated in memory are written
// to usage_daily (default 5s). Zero records usage inside each call's own transaction
// instead, as v0.1 did: slower under contention, but nothing is pending when a call
// returns, which suits processes that are frozen or killed between requests.
func WithUsageFlushInterval(d time.Duration) Option { return func(c *config) { c.flushInterval = d } }

// WithUsageFlushErrorHandler is told about usage that could not be written, by the flush in the
// background and by the one in Close. The numbers are kept for the next flush, except after
// the one in Close. It is called from the flushing goroutine and must not block or call Close.
func WithUsageFlushErrorHandler(fn func(error)) Option {
	return func(c *config) { c.onFlushError = fn }
}

// Open connects to Postgres. Use a transaction-mode pooler DSN (Supavisor :6543, PgBouncer)
// from Lambda; the pool is configured for the simple protocol so that works.
func Open(ctx context.Context, dsn string, opts ...Option) (*Store, error) {
	cfg := config{schema: "multidb", timeout: 5 * time.Second, maxLimit: 1000, maxGroups: 10000, maxConns: 4,
		maxResponseBytes: 4 << 20, maxExpandIDs: 500, maxIndexes: 20, maxTotalIndexes: 1000, flushInterval: 5 * time.Second}
	for _, o := range opts {
		o(&cfg)
	}
	if !validSchema.MatchString(cfg.schema) {
		return nil, fmt.Errorf("multidb: invalid schema name %q", cfg.schema)
	}

	pool, err := newPool(ctx, dsn, cfg.maxConns)
	if err != nil {
		return nil, err
	}
	admin := pool
	if cfg.adminDSN != "" && cfg.adminDSN != dsn {
		if admin, err = newPool(ctx, cfg.adminDSN, 2); err != nil {
			pool.Close()
			return nil, err
		}
	}
	s := &Store{pool: pool, admin: admin, schema: cfg.schema,
		timeout: cfg.timeout, maxLimit: cfg.maxLimit, maxGroups: cfg.maxGroups,
		maxResponseBytes: cfg.maxResponseBytes, maxExpandIDs: cfg.maxExpandIDs,
		maxIndexes: cfg.maxIndexes, maxTotalIndexes: cfg.maxTotalIndexes,
		usage: usageBuffer{interval: max(cfg.flushInterval, 0), onError: cfg.onFlushError}}
	s.closing, s.beginStop = context.WithCancel(context.Background())
	s.cleaning, s.endClean = context.WithCancel(context.Background())
	return s, nil
}

func newPool(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("multidb: parse dsn: %w", err)
	}
	pc.MaxConns = maxConns
	// Transaction-mode poolers reject named prepared statements.
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("multidb: connect: %w", err)
	}
	return pool, nil
}

var errClosed = errors.New("multidb: store is closed")

// Close waits for running calls, stores the usage they accumulated and releases both pools.
// It gives the final flush ten seconds and reports its error to WithUsageFlushErrorHandler.
// Index builds are not waited for: they fail, and what they leave behind is removed now if
// that takes no more than a moment, else by the next CreateIndex or PruneIndexes.
func (s *Store) Close() {
	s.open.Lock()
	closed := s.closed
	s.closed = true
	s.open.Unlock()
	if closed {
		return
	}
	s.beginStop()
	s.usage.stopFlusher()
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	if err := s.FlushUsage(ctx); err != nil {
		s.usage.report(err)
	}
	timer := time.AfterFunc(closeCleanupTimeout, s.endClean)
	s.work.Wait()
	timer.Stop()
	s.endClean()
	if s.admin != s.pool {
		s.admin.Close()
	}
	s.pool.Close()
}

// Schema returns the configured schema name.
func (s *Store) Schema() string { return s.schema }

// Version reports the installed schema version; 0 means not installed.
func (s *Store) Version(ctx context.Context) (int, error) {
	return s.version(ctx, s.admin)
}

func (s *Store) version(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (int, error) {
	var exists bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = $1 AND table_name = '_schema')`,
		s.schema).Scan(&exists)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	var v int
	err = q.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(max(version), 0) FROM %s._schema`, s.ident(s.schema))).Scan(&v)
	return v, err
}

// Ensure creates the schema on a fresh Postgres or upgrades an old one. It is idempotent
// and safe to call on every cold start: concurrent callers serialise on an advisory lock
// and the migration body only runs when the installed version is behind. A schema restored
// from a dump without privileges gets its grants back, as with EnsureGrants.
func (s *Store) Ensure(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	tx, err := s.admin.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey(s.schema)); err != nil {
		return err
	}
	current, err := s.version(ctx, tx)
	if err != nil {
		return err
	}
	target := migrations[len(migrations)-1].version
	if current >= target {
		lost, err := s.grantsLost(ctx, tx)
		if err != nil || !lost {
			return err
		}
		if err := s.applyGrants(ctx, tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		body := strings.ReplaceAll(m.sql, "{{schema}}", s.schema)
		if _, err := tx.Exec(ctx, body); err != nil {
			return fmt.Errorf("multidb: migration %03d: %w", m.version, err)
		}
		if _, err := tx.Exec(ctx,
			fmt.Sprintf(`INSERT INTO %s._schema (version) VALUES ($1)`, s.ident(s.schema)), m.version); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// EnsureGrants gives the query role and Supabase's `authenticated` the privileges a fresh
// install gives them, and takes the internal functions away from everyone else. Ensure does
// this by itself where all privileges are missing, as after `pg_restore --no-privileges`; call
// EnsureGrants when a role was created later or its privileges were changed. It undoes
// restrictions of your own, so apply those again afterwards.
func (s *Store) EnsureGrants(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey(s.schema)); err != nil {
			return err
		}
		current, err := s.version(ctx, tx)
		if err != nil {
			return err
		}
		if current < migrations[len(migrations)-1].version {
			return ErrNotInstalled
		}
		return s.applyGrants(ctx, tx)
	})
}

func (s *Store) applyGrants(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT %s(true)`, s.fn("_apply_grants"))); err != nil {
		return fmt.Errorf("multidb: grants: %w", err)
	}
	return nil
}

// grantsLost recognises a schema without the privileges the migrations gave it. They always
// leave an access list on snapshot_usage; a dump without privileges restores it with none.
// The other sign is a query role that cannot even reach the schema, as when it was created
// after the restore. Anything less is taken for a decision of the host.
func (s *Store) grantsLost(ctx context.Context, tx pgx.Tx) (lost bool, err error) {
	err = tx.QueryRow(ctx, `
		SELECT coalesce((SELECT p.proacl IS NULL FROM pg_proc p WHERE p.oid = to_regprocedure($1)), false)
		    OR EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'multidb_app' AND NOT has_schema_privilege(oid, $2, 'USAGE'))`,
		s.fn("snapshot_usage")+"()", s.schema).Scan(&lost)
	return lost, err
}

type migration struct {
	version int
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(sqlFS, "sql")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") || len(name) < 4 {
			continue
		}
		v, err := strconv.Atoi(name[:3])
		if err != nil {
			return nil, fmt.Errorf("multidb: migration file %q must start with a 3-digit version", name)
		}
		b, err := sqlFS.ReadFile("sql/" + name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	if len(out) == 0 {
		return nil, fmt.Errorf("multidb: no migrations embedded")
	}
	return out, nil
}

// lockKey derives a stable advisory-lock key from the schema name so that two installs
// in different schemas never block each other.
func lockKey(schema string) int64 {
	h := fnv.New64a()
	h.Write([]byte("multidb:" + schema))
	return int64(h.Sum64())
}

// ident double-quotes an identifier for use in SQL text.
func (s *Store) ident(name string) string {
	return pgx.Identifier{name}.Sanitize()
}

// fn returns a schema-qualified function or table name.
func (s *Store) fn(name string) string {
	return s.ident(s.schema) + "." + s.ident(name)
}

// Snapshot records bytes and record counts per database for today, a UTC day like all days.
// Run it nightly from a scheduled Lambda or pg_cron.
func (s *Store) Snapshot(ctx context.Context) (int, error) {
	var n int
	err := s.admin.QueryRow(ctx, fmt.Sprintf(`SELECT %s()`, s.fn("snapshot_usage"))).Scan(&n)
	return n, wrap(err)
}

// Usage is one database's metered activity over a day range.
type Usage struct {
	Reads, Writes, RowsOut int64 // summed over the range
	Bytes, Records         int64 // from the latest snapshot in the range
}

// DailyUsage is one database's metered activity on one UTC day.
type DailyUsage struct {
	Day                    time.Time // midnight UTC
	Reads, Writes, RowsOut int64
}

// usageRange turns the ends of a range into the UTC days they fall on.
func usageRange(from, to time.Time) (string, string) {
	return from.UTC().Format(time.DateOnly), to.UTC().Format(time.DateOnly)
}

// UsageDaily returns metered activity for a database per UTC day, from the day of from to the
// day of to, oldest first. Days without activity are left out. Like Usage it includes this
// Store's calls up to now.
func (s *Store) UsageDaily(ctx context.Context, databaseID string, from, to time.Time) ([]DailyUsage, error) {
	if err := s.flushDatabase(ctx, databaseID); err != nil {
		return nil, err
	}
	first, last := usageRange(from, to)
	rows, err := s.admin.Query(ctx, fmt.Sprintf(`
		SELECT day, reads, writes, rows_out FROM %s
		 WHERE database_id = $1 AND day BETWEEN $2::date AND $3::date ORDER BY day`, s.fn("usage_daily")),
		databaseID, first, last)
	if err != nil {
		return nil, wrap(err)
	}
	days, err := pgx.CollectRows(rows, pgx.RowToStructByPos[DailyUsage])
	return days, wrap(err)
}

// Usage returns metered activity for a database between from and to (inclusive UTC days). It
// includes this Store's calls up to now; other processes' calls appear once they flush.
func (s *Store) Usage(ctx context.Context, databaseID string, from, to time.Time) (Usage, error) {
	var u Usage
	if err := s.flushDatabase(ctx, databaseID); err != nil {
		return u, err
	}
	first, last := usageRange(from, to)
	err := s.admin.QueryRow(ctx, fmt.Sprintf(`
		SELECT coalesce(sum(reads),0), coalesce(sum(writes),0), coalesce(sum(rows_out),0)
		  FROM %s WHERE database_id = $1 AND day BETWEEN $2::date AND $3::date`, s.fn("usage_daily")),
		databaseID, first, last).Scan(&u.Reads, &u.Writes, &u.RowsOut)
	if err != nil {
		return u, wrap(err)
	}
	err = s.admin.QueryRow(ctx, fmt.Sprintf(`
		SELECT bytes, records FROM %s WHERE database_id = $1 AND day BETWEEN $2::date AND $3::date
		 ORDER BY day DESC LIMIT 1`, s.fn("usage_snapshot")),
		databaseID, first, last).Scan(&u.Bytes, &u.Records)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return u, wrap(err)
}

// SetDatabaseSettings replaces a database's settings on the admin connection. It is the
// host platform's side of quotas: see Tenant.UpdateDatabaseSettings for the format. The
// database must belong to tenantID, else ErrNotFound.
func (s *Store) SetDatabaseSettings(ctx context.Context, tenantID string, databaseID uuid.UUID, settings json.RawMessage) error {
	if strings.TrimSpace(tenantID) == "" {
		return errNoTenant
	}
	if err := checkSettings(settings); err != nil {
		return err
	}
	ct, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET settings = $3 WHERE id = $1 AND tenant_id = $2`, s.fn("databases")),
		databaseID, tenantID, string(settings))
	if err == nil && ct.RowsAffected() == 0 {
		return notFound("database")
	}
	return wrap(err)
}

// SQL returns the complete, idempotent installation script for one schema: every
// migration with the schema name substituted, plus the version bookkeeping that makes a
// later Ensure a no-op. Use it where Go cannot run the migrations itself, for example
// `multidb-sql > supabase/migrations/<timestamp>_multidb.sql` followed by `supabase db push`.
func SQL(schema string) (string, error) {
	if !validSchema.MatchString(schema) {
		return "", fmt.Errorf("multidb: invalid schema name %q", schema)
	}
	migrations, err := loadMigrations()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "-- multidb installation script for schema %s.\n", schema)
	b.WriteString("-- Generated by multidb-sql. Every statement is idempotent; applying it again is a no-op.\n")
	for _, m := range migrations {
		fmt.Fprintf(&b, "\n-- ===== migration %03d =====\n", m.version)
		body := strings.ReplaceAll(m.sql, "{{schema}}", schema)
		b.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "INSERT INTO %s._schema (version) SELECT %d WHERE NOT EXISTS (SELECT 1 FROM %s._schema WHERE version = %d);\n",
			schema, m.version, schema, m.version)
	}
	return b.String(), nil
}
