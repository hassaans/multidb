package multidb

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hassaans/multidb/internal/pgtest"
)

// dropPrivileges leaves the schema as `pg_restore --no-privileges` does: every object has the
// default privileges, so tables are the owner's alone and functions are everyone's.
func dropPrivileges(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range []string{
		`UPDATE pg_namespace SET nspacl = NULL WHERE nspname = $1`,
		`UPDATE pg_attribute SET attacl = NULL WHERE attacl IS NOT NULL AND attrelid IN (SELECT oid FROM pg_class WHERE relnamespace = $1::text::regnamespace)`,
		`UPDATE pg_class SET relacl = NULL WHERE relnamespace = $1::text::regnamespace`,
		`UPDATE pg_proc SET proacl = NULL WHERE pronamespace = $1::text::regnamespace`,
	} {
		if _, err := s.admin.Exec(context.Background(), q, s.schema); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.pool.Reset() // open sessions may not notice a catalog that was edited by hand
}

func TestGrantsComeBackAfterRestore(t *testing.T) {
	ctx := context.Background()
	for name, repair := range map[string]func(*Store) error{
		"Ensure":       func(s *Store) error { return s.Ensure(ctx) },
		"EnsureGrants": func(s *Store) error { return s.EnsureGrants(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			tn := s.Tenant("t1")
			sd := seed(t, tn)
			before := catalog(t, s)
			dropPrivileges(t, s)
			if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err == nil {
				t.Fatal("the test did not take the privileges away")
			}
			for i := 0; i < 2; i++ {
				if err := repair(s); err != nil {
					t.Fatal(err)
				}
			}
			for k, v := range catalog(t, s) {
				if before[k] != v {
					t.Errorf("%s:\nbefore %s\nafter  %s", k, before[k], v)
				}
			}
			if n := count(t, tn, QuerySpec{Collection: sd.Orders.String()}); n != 3 {
				t.Errorf("query after the repair: %d", n)
			}
			if _, err := tn.CreateDatabase(ctx, "new"); err != nil {
				t.Error(err)
			}
		})
	}

	// Privileges a host took away on purpose are not a lost dump.
	s := testStore(t)
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`REVOKE DELETE ON %s FROM %s`, s.fn("databases"), pgtest.AppRole)); err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	tn := s.Tenant("t1")
	db, err := tn.CreateDatabase(ctx, "d")
	if err != nil {
		t.Fatal(err)
	}
	if err := tn.DeleteDatabase(ctx, db.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("Ensure gave back what the host revoked: %v", err)
	}

	empty, err := Open(ctx, pgtest.AdminDSN(t), WithSchema(pgtest.NewSchema(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if err := empty.EnsureGrants(ctx); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("nothing installed: want ErrNotInstalled, got %v", err)
	}
}

// What only the owner may run is closed to everybody else, not just to the two known roles.
func TestInternalFunctionsAreNotPublic(t *testing.T) {
	s := testStore(t)
	rows, err := s.admin.Query(context.Background(), `
		SELECT p.proname FROM pg_proc p, aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
		 WHERE p.pronamespace = $1::text::regnamespace AND a.grantee = 0 AND a.privilege_type = 'EXECUTE'
		   AND (p.prosecdef OR p.proname IN ('snapshot_usage', '_apply_grants'))`, s.schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		t.Errorf("%s is executable by PUBLIC", name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
