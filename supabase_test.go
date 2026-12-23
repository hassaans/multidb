package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hassaans/multidb/internal/pgtest"
)

// On Supabase, PostgREST runs rpc('query') as the `authenticated` role with the JWT
// in request.jwt.claims, and current_tenant() falls back to auth.uid(). This test
// stubs that environment on plain Postgres.
func TestSupabaseAuthenticatedRole(t *testing.T) {
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, pgtest.AdminDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT pg_advisory_xact_lock(hashtext('multidb_test_roles'))`,
		`CREATE SCHEMA IF NOT EXISTS auth`,
		// Same shape as Supabase's definition: an empty or absent sub is NULL, not an error.
		`CREATE OR REPLACE FUNCTION auth.uid() RETURNS uuid LANGUAGE sql STABLE AS $$
		   SELECT nullif(coalesce(
		     current_setting('request.jwt.claim.sub', true),
		     nullif(current_setting('request.jwt.claims', true), '')::jsonb ->> 'sub'), '')::uuid $$`,
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
		   CREATE ROLE authenticated NOLOGIN; END IF; END $$`,
		`GRANT USAGE ON SCHEMA auth TO authenticated`,
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'multidb_pgrst') THEN
		   CREATE ROLE multidb_pgrst LOGIN PASSWORD 'multidb_pgrst'; END IF; END $$`,
		`GRANT authenticated TO multidb_pgrst`,
	} {
		if _, err := admin.Exec(ctx, "BEGIN; "+q+"; COMMIT"); err != nil {
			admin.Close(ctx)
			t.Fatalf("%s: %v", q, err)
		}
	}
	admin.Close(ctx)
	t.Cleanup(func() {
		admin, err := pgx.Connect(ctx, pgtest.AdminDSN(t))
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close(ctx)
		if _, err := admin.Exec(ctx, `DROP SCHEMA IF EXISTS auth CASCADE`); err != nil {
			t.Fatal(err)
		}
	})

	// Ensure runs after the role exists, so the migration grants to `authenticated`.
	s := testStore(t)
	userID := uuid.NewString()
	sd := seed(t, s.Tenant(userID))
	spec := fmt.Sprintf(`{"v":1,"collection":%q}`, sd.Orders)

	conn, err := pgx.Connect(ctx, roleDSN(t, "multidb_pgrst", "multidb_pgrst"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	// rpc mimics PostgREST: SET ROLE, claims in a transaction-local setting, one function call.
	rpc := func(sub, call string, args ...any) (json.RawMessage, error) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		claims := map[string]string{"role": "authenticated"}
		if sub != "" {
			claims["sub"] = sub
		}
		body, _ := json.Marshal(claims)
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE authenticated`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('request.jwt.claims', $1, true)`, string(body)); err != nil {
			t.Fatal(err)
		}
		var out json.RawMessage
		if err := tx.QueryRow(ctx, call, args...).Scan(&out); err != nil {
			return nil, wrap(err)
		}
		return out, tx.Commit(ctx)
	}

	out, err := rpc(userID, fmt.Sprintf(`SELECT %s($1::jsonb)`, s.fn("query")), spec)
	if err != nil {
		t.Fatal(err)
	}
	var res QueryResult
	if err := json.Unmarshal(out, &res); err != nil || len(res.Rows) != 3 {
		t.Fatalf("authenticated user should see their 3 orders: %d %v %s", len(res.Rows), err, out)
	}

	out, err = rpc(userID, fmt.Sprintf(`SELECT %s($1, $2::jsonb)`, s.fn("insert_records")), sd.Orders, `[{"status":"rpc","amount":1}]`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	if err := json.Unmarshal(out, &ids); err != nil || len(ids) != 1 {
		t.Fatalf("insert via rpc: %v %s", err, out)
	}
	if n := count(t, s.Tenant(userID), QuerySpec{Collection: sd.Orders.String()}); n != 4 {
		t.Fatalf("Go side should see the row inserted over rpc: %d", n)
	}

	// RPC callers have no Store to accumulate for them: usage is recorded as they go. The
	// Go side's own five writes and one read are still in memory.
	if u := stored(t, s, sd.Database); u.Reads != 1 || u.RowsOut != 3 || u.Writes != 1 {
		t.Fatalf("usage recorded by rpc: %+v", u)
	}

	// The v0.2 checks live in SQL, so they hold here too.
	insert := fmt.Sprintf(`SELECT %s($1, $2::jsonb)`, s.fn("insert_records"))
	if _, err := rpc(userID, insert, sd.Orders, fmt.Sprintf(`[{"customer":%q}]`, sd.Order[0])); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relation to the wrong collection over rpc: want ErrNotFound, got %v", err)
	}
	setQuota(t, s, userID, sd.Database, `{"max_records":6}`)
	if _, err := rpc(userID, insert, sd.Orders, `[{"status":"over"}]`); !errors.Is(err, ErrQuota) {
		t.Fatalf("quota over rpc: want ErrQuota, got %v", err)
	}
	out, err = rpc(userID, fmt.Sprintf(`SELECT %s($1)`, s.fn("database_stats")), sd.Database)
	var st DatabaseStats
	if err != nil || json.Unmarshal(out, &st) != nil || st != stats(t, s.Tenant(userID), sd.Database) || st.Records != 6 {
		t.Fatalf("database_stats over rpc: %s %v", out, err)
	}
	mustIndex(t, s.Tenant(userID), sd.Orders, "status")
	out, err = rpc(userID, fmt.Sprintf(`SELECT %s($1::jsonb)`, s.fn("query")), fmt.Sprintf(`{"v":1,"collection":%q,"filter":{"status":"open"}}`, sd.Orders))
	if err != nil || json.Unmarshal(out, &res) != nil || len(res.Rows) != 2 {
		t.Fatalf("indexed query over rpc: %s %v", out, err)
	}

	// PostgREST exposes the tables. A user can create and rename databases, but the quotas
	// in settings are the host's, also after the full script has been applied again.
	databases := s.fn("databases")
	script, err := SQL(s.schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"installed", "script applied again"} {
		if _, err := rpc(userID, fmt.Sprintf(`UPDATE %s SET settings = $2::jsonb WHERE id = $1 RETURNING settings`, databases), sd.Database, `{"max_records":999}`); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: raising the quota: want ErrForbidden, got %v", when, err)
		}
		if _, err := rpc(userID, fmt.Sprintf(`INSERT INTO %s (tenant_id, name, settings) VALUES ($1, 'free', '{}') RETURNING settings`, databases), userID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: choosing settings at creation: want ErrForbidden, got %v", when, err)
		}
		if _, err := rpc(userID, fmt.Sprintf(`INSERT INTO %s (tenant_id, name) VALUES ($1, $2) RETURNING to_jsonb(name)`, databases), userID, when); err != nil {
			t.Fatalf("%s: creating a database: %v", when, err)
		}
		if _, err := rpc(userID, fmt.Sprintf(`UPDATE %s SET name = $2 WHERE id = $1 RETURNING to_jsonb(name)`, databases), sd.Database, "shop, "+when); err != nil {
			t.Fatalf("%s: renaming a database: %v", when, err)
		}
		if _, err := rpc(userID, insert, sd.Orders, `[{"status":"over"}]`); !errors.Is(err, ErrQuota) {
			t.Fatalf("%s: quota: want ErrQuota, got %v", when, err)
		}
		if _, err := rpc(userID, fmt.Sprintf(`SELECT to_jsonb(%s())`, s.fn("snapshot_usage"))); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: snapshot_usage: want ErrForbidden, got %v", when, err)
		}
		if _, err := s.admin.Exec(ctx, script); err != nil {
			t.Fatal(err)
		}
	}
	// A host that granted less than the default keeps working, and keeps it.
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`REVOKE INSERT, UPDATE ON %s, %s FROM authenticated`, databases, s.fn("collections"))); err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rpc(userID, fmt.Sprintf(`INSERT INTO %s (tenant_id, name) VALUES ($1, 'x') RETURNING to_jsonb(name)`, databases), userID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked INSERT: want ErrForbidden, got %v", err)
	}
	if _, err := rpc(userID, fmt.Sprintf(`SELECT to_jsonb(%s($1, $2, '{"status":"x"}')::text)`, s.fn("update_record")), sd.Orders, ids[0]); err != nil {
		t.Fatalf("writing without UPDATE on the parents: %v", err)
	}

	// Another user: the collection does not exist as far as RLS is concerned.
	if _, err := rpc(uuid.NewString(), fmt.Sprintf(`SELECT %s($1::jsonb)`, s.fn("query")), spec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user: want ErrNotFound, got %v", err)
	}
	// No JWT at all: nothing is visible and nothing can be created.
	if _, err := rpc("", fmt.Sprintf(`SELECT %s($1::jsonb)`, s.fn("query")), spec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("anonymous: want ErrNotFound, got %v", err)
	}
}
