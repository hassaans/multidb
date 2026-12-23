package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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

// tenantRoles are the roles that run untrusted requests.
var tenantRoles = []string{"authenticated", pgtest.AppRole}

// createAuthenticated makes sure Supabase's role exists. Roles belong to the server and other
// test binaries may be creating it too.
func createAuthenticated(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, pgtest.AdminDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `
		BEGIN;
		SELECT pg_advisory_xact_lock(hashtext('multidb_test_roles'));
		DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
		  CREATE ROLE authenticated NOLOGIN; END IF; END $$;
		COMMIT`); err != nil {
		t.Fatal(err)
	}
}

// asRole runs one statement as PostgREST does: as the role, for one tenant, and nothing else.
func asRole(s *Store, role, tenant, sql string, args ...any) error {
	ctx := context.Background()
	return pgx.BeginFunc(ctx, s.admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('role', $1, true), set_config('app.tenant_id', $2, true)`, role, tenant); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// PostgREST lets a signed-in user call every function they may execute, with arguments of
// their choice. One that runs an argument as SQL gives them set_config('app.tenant_id'), and
// with it every tenant's records. This is the complete list of what they may call: a new
// function belongs here only if it is safe with any argument.
func TestTenantRolesCanOnlyCallSafeFunctions(t *testing.T) {
	createAuthenticated(t)
	s := testStore(t)
	ctx := context.Background()
	want := strings.Fields(`
		_bump_usage(uuid,text,integer,integer,integer)
		_cast(text,text)
		_castable(text,text)
		_check_operand(text,text,jsonb)
		_check_record_size()
		_check_relation_field()
		_check_relations(jsonb,jsonb)
		_check_settings()
		_detail(text,bigint,bigint,text)
		_fexpr(text,text)
		_field_type(jsonb,text)
		_fields_for(uuid)
		_filter_sql(jsonb,jsonb,jsonb)
		_filter_sql(jsonb,jsonb,jsonb,integer)
		_flush_usage(jsonb)
		_guard_deleted_field()
		_guard_indexed_field()
		_has_target(jsonb)
		_index_candidates(uuid,jsonb)
		_indexable(jsonb,jsonb)
		_is_relative_date(text)
		_lock_collection(uuid,boolean)
		_parse_date(text)
		_parse_timestamptz(text)
		_pexpr(integer,text)
		_pin_collection()
		_quota(jsonb,text)
		_refs(jsonb,boolean)
		_spec_int(jsonb,text)
		_spec_names(jsonb,text)
		_strip_top_nulls(jsonb)
		_target(jsonb)
		_to_date(text)
		_to_timestamptz(text)
		_to_uuid(text)
		_too_large(bigint,bigint)
		_validate_doc(jsonb,jsonb)
		current_tenant()
		database_stats(uuid)
		delete_records(uuid,uuid[])
		insert_records(uuid,jsonb)
		query(jsonb)
		update_record(uuid,uuid,jsonb)`)
	// Those that build SQL. query and _index_candidates compile it from a checked spec,
	// current_tenant runs a constant.
	dynamic := []string{"_index_candidates(uuid,jsonb)", "current_tenant()", "query(jsonb)"}

	list := func(role, where string) []string {
		t.Helper()
		rows, err := s.admin.Query(ctx, `
			SELECT p.proname || '(' || coalesce((SELECT string_agg(format_type(a.typ, NULL), ',' ORDER BY a.pos) FROM unnest(p.proargtypes) WITH ORDINALITY AS a(typ, pos)), '') || ')'
			  FROM pg_proc p WHERE p.pronamespace = $1::text::regnamespace AND has_function_privilege($2, p.oid, 'EXECUTE') AND `+where, s.schema, role)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(out)
		return out
	}
	slices.Sort(want)
	for _, role := range tenantRoles {
		if got := list(role, "true"); !slices.Equal(got, want) {
			for _, f := range got {
				if !slices.Contains(want, f) {
					t.Errorf("%s may call %s, which is not on the list of safe functions", role, f)
				}
			}
			for _, f := range want {
				if !slices.Contains(got, f) {
					t.Errorf("%s may not call %s", role, f)
				}
			}
		}
		// EXECUTE as a statement, or OPEN ... FOR EXECUTE; not the name of the privilege.
		if got := list(role, `p.prosrc ~* '\mexecute\M(?!'')'`); !slices.Equal(got, dynamic) {
			t.Errorf("%s may call these functions that build SQL: %v, want %v", role, got, dynamic)
		}
	}
}

// The same from the outside: SQL handed to every function in every argument that can carry
// it never runs. The probe draws from a sequence, which no rollback undoes.
func TestNoFunctionRunsItsArguments(t *testing.T) {
	createAuthenticated(t)
	s := testStore(t)
	ctx := context.Background()
	sd := seed(t, s.Tenant("t1"))
	mustIndex(t, s.Tenant("t1"), sd.Orders, "status")
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`CREATE SEQUENCE %[1]s; GRANT USAGE ON %[1]s TO PUBLIC`, s.fn("probe"))); err != nil {
		t.Fatal(err)
	}
	drawn := func() (called bool) {
		t.Helper()
		if err := s.admin.QueryRow(ctx, fmt.Sprintf(`SELECT is_called FROM %s`, s.fn("probe"))).Scan(&called); err != nil {
			t.Fatal(err)
		}
		return called
	}
	draw := fmt.Sprintf(`nextval('%s')`, s.fn("probe"))

	rows, err := s.admin.Query(ctx, `
		SELECT p.oid::regprocedure::text, p.proname, ARRAY(SELECT format_type(a.typ, NULL) FROM unnest(p.proargtypes) WITH ORDINALITY AS a(typ, pos) ORDER BY a.pos)
		  FROM pg_proc p WHERE p.pronamespace = $1::text::regnamespace AND p.prorettype <> 'trigger'::regtype AND p.pronargs > 0`, s.schema)
	if err != nil {
		t.Fatal(err)
	}
	type function struct {
		Signature, Name string
		Args            []string
	}
	functions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[function])
	if err != nil || len(functions) < 30 {
		t.Fatal(len(functions), err)
	}
	for _, probe := range []string{
		"SELECT to_jsonb(" + draw + ")",
		"SELECT gen_random_uuid() AS id, to_jsonb(" + draw + ") AS key",
		draw, "(" + draw + ")", "1; SELECT " + draw, "' || " + draw + " || '", "x') = '' OR " + draw + " > 0 --",
	} {
		quoted, _ := json.Marshal(probe)
		for _, doc := range []string{
			string(quoted), fmt.Sprintf(`[%s]`, quoted), fmt.Sprintf(`{"status":%s}`, quoted), fmt.Sprintf(`{%s:%s}`, quoted, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"filter":{"status":%s}}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"filter":{%s:1}}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"sort":[{"field":%s}]}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"sort":[{"field":"status","dir":%s}]}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"expand":[%s]}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"groupBy":[%s]}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"aggregate":{%s:{"max":"status"}}}`, sd.Orders, quoted),
			fmt.Sprintf(`{"v":1,"collection":%q,"aggregate":{"m":{%s:"status"}}}`, sd.Orders, quoted),
		} {
			for _, f := range functions {
				args := make([]string, len(f.Args))
				hasDoc := false
				for i, typ := range f.Args {
					var v string
					switch typ {
					case "text":
						v = probe
					case "jsonb":
						v, hasDoc = doc, true
					case "uuid":
						v = sd.Orders.String()
					case "uuid[]":
						v = "{}"
					case "boolean":
						v = "true"
					case "integer", "bigint":
						v = "10"
					default:
						t.Fatalf("%s: no probe for an argument of type %s", f.Signature, typ)
					}
					args[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'::" + typ
				}
				if !hasDoc && doc != string(quoted) {
					continue // the documents make no difference to it
				}
				for _, role := range tenantRoles {
					// Most calls are refused, which is fine.
					_ = asRole(s, role, "t1", fmt.Sprintf(`SELECT %s(%s)`, s.fn(f.Name), strings.Join(args, ", ")))
				}
				if drawn() {
					t.Fatalf("%s ran its argument as SQL: %s, %s", f.Signature, probe, doc)
				}
			}
		}
	}
	// The probe itself works for these roles, or all of this proves nothing.
	for _, role := range tenantRoles {
		if err := asRole(s, role, "t1", "SELECT "+draw); err != nil || !drawn() {
			t.Fatalf("the probe does not work as %s: %v", role, err)
		}
	}
}

// Drafts of v0.2 had two helpers that ran SQL they were given. This is what a signed-in user
// could do with them, and a database that ran a draft loses them with the final script.
func TestDraftHelpersAreGone(t *testing.T) {
	createAuthenticated(t)
	s := testStore(t)
	ctx := context.Background()
	victim := seed(t, s.Tenant("victim"))
	steal := fmt.Sprintf(`DELETE FROM %s WHERE id = %%s RETURNING to_jsonb(id)`, s.fn("records"))
	attacks := map[string]string{
		"_collect": fmt.Sprintf(`SELECT %s($q$SELECT to_jsonb(set_config('app.tenant_id', 'victim', true))$q$, '[]', '{}', 10, 100000)`, s.fn("_collect")),
		"_page":    fmt.Sprintf(`SELECT %s($q$SELECT gen_random_uuid() AS id, to_jsonb(set_config('app.tenant_id', 'victim', true)) AS key$q$, '[]', '{}', 10, '[]', 10, 100000)`, s.fn("_page")),
	}
	gone := func(when string) {
		t.Helper()
		var n int
		if err := s.admin.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE pronamespace = $1::text::regnamespace AND proname IN ('_collect', '_page')`, s.schema).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s: %d of _collect and _page exist", when, n)
		}
		for name, attack := range attacks {
			for _, role := range tenantRoles {
				err := pgx.BeginFunc(ctx, s.admin, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `SELECT set_config('role', $1, true), set_config('app.tenant_id', 'attacker', true)`, role); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, attack); err != nil {
						return err
					}
					ct, err := tx.Exec(ctx, fmt.Sprintf(steal, "$1"), victim.Order[0])
					if err == nil && ct.RowsAffected() > 0 {
						t.Errorf("%s: %s deleted another tenant's record through %s", when, role, name)
					}
					return errors.Join(err, errors.New("roll back"))
				})
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "42883" { // undefined_function
					t.Errorf("%s: %s calling %s: want undefined_function, got %v", when, role, name, err)
				}
			}
		}
	}
	gone("installed")

	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION %s(q text, params jsonb, ids uuid[], lim int, max_bytes bigint, OUT items jsonb, OUT n int, OUT more boolean, OUT bytes bigint)
		LANGUAGE plpgsql STABLE AS $$ BEGIN EXECUTE q INTO items; END $$;
		CREATE FUNCTION %s(q text, params jsonb, candidates uuid[], lim int, expand jsonb, max_ids bigint, max_bytes bigint, OUT items jsonb, OUT n int, OUT bytes bigint, OUT next_key jsonb)
		LANGUAGE plpgsql STABLE AS $$ BEGIN EXECUTE q; END $$`, s.fn("_collect"), s.fn("_page"))); err != nil {
		if t.Failed() {
			t.Fatalf("they are still installed: %v", err)
		}
		t.Fatal(err)
	}
	script, err := SQL(s.schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.admin.Exec(ctx, script); err != nil {
		t.Fatal(err)
	}
	gone("script applied to a draft")
}
