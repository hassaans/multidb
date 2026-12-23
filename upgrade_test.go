package multidb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/hassaans/multidb/internal/pgtest"
)

func latestVersion(t *testing.T) int {
	t.Helper()
	m, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	return m[len(m)-1].version
}

// v01Store returns a v0.2 Store on a schema that only has the two migrations v0.1 shipped.
func v01Store(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, appDSN(t), WithSchema(pgtest.NewSchema(t)), WithAdminDSN(pgtest.AdminDSN(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 2 {
			break
		}
		if _, err := s.admin.Exec(ctx, strings.ReplaceAll(m.sql, "{{schema}}", s.schema)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.admin.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (version) VALUES ($1)`, s.fn("_schema")), m.version); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestUpgradeFromV01(t *testing.T) {
	script := func(s *Store) error {
		out, err := SQL(s.schema)
		if err != nil {
			return err
		}
		_, err = s.admin.Exec(context.Background(), out)
		return err
	}
	for name, upgrade := range map[string]func(*Store) error{
		"Ensure":     func(s *Store) error { return s.Ensure(context.Background()) },
		"SQL script": script,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := v01Store(t)
			tn := s.Tenant("t1")
			sd := seed(t, tn)

			// During a rolling deploy the new binary meets the old functions, which record
			// usage themselves. It must not be counted twice.
			if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String()}); err != nil {
				t.Fatal(err)
			}
			if err := s.FlushUsage(ctx); err != nil {
				t.Fatal(err)
			}
			if u := stored(t, s, sd.Database); u.Reads != 1 || u.Writes != 5 {
				t.Fatalf("usage on a v0.1 schema: %+v", u)
			}
			page, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Sort: []Sort{{Field: "amount"}}, Limit: 1})
			if err != nil || page.Cursor == nil {
				t.Fatal(page, err)
			}
			if b, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(*page.Cursor, "\n", "")); len(b) == 0 || b[0] != '[' {
				t.Fatalf("not a v0.1 cursor: %s", b)
			}
			// Settings and options v0.1 accepted without looking at them.
			if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET settings = '{"max_records":"many","max_bytes":0}'`, s.fn("databases"))); err != nil {
				t.Fatal(err)
			}

			for i := 0; i < 2; i++ {
				if err := upgrade(s); err != nil {
					t.Fatalf("upgrade %d: %v", i+1, err)
				}
			}
			if v, err := s.Version(ctx); err != nil || v != latestVersion(t) {
				t.Fatalf("version %d %v", v, err)
			}
			if u := stored(t, s, sd.Database); u.Writes != 5 {
				t.Fatalf("usage changed by the upgrade: %+v", u)
			}
			if got, want := stats(t, tn, sd.Database), recount(t, s, sd.Database); got != want || got.Records != 5 {
				t.Fatalf("totals of the records v0.1 wrote: %+v, want %+v", got, want)
			}
			rest, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Sort: []Sort{{Field: "amount"}}, Cursor: *page.Cursor})
			if err != nil || len(rest.Rows) != 2 {
				t.Fatalf("cursor issued before the upgrade: %d rows, %v", len(rest.Rows), err)
			}
			if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"status":"after"}`)}); err != nil {
				t.Fatalf("settings that were never a quota must not become one: %v", err)
			}
			// And the new features work on the old data.
			setQuota(t, s, "t1", sd.Database, `{"max_records":6}`)
			if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{}`)}); !errors.Is(err, ErrQuota) {
				t.Fatalf("quota after upgrade: %v", err)
			}
			mustIndex(t, tn, sd.Orders, "amount")

			fresh := testStore(t)
			if a, b := catalog(t, fresh), catalog(t, s); !reflect.DeepEqual(a, b) {
				for k := range a {
					if a[k] != b[k] {
						t.Errorf("%s differs between a fresh and an upgraded install", k)
					}
				}
				t.Fatalf("fresh install has %d objects, upgraded %d", len(a), len(b))
			}
		})
	}
}

// catalog describes every function, column, trigger, policy, grant and static index.
func catalog(t *testing.T, s *Store) map[string]string {
	t.Helper()
	// Access lists are sorted: their own order is that of the GRANTs.
	const sorted = "(SELECT coalesce(string_agg(i::text, ',' ORDER BY i::text), '') FROM unnest("
	rows, err := s.admin.Query(context.Background(), strings.ReplaceAll(`
		SELECT 'function ' || p.oid::regprocedure, pg_get_functiondef(p.oid) || acl(p.proacl) i)
		  FROM pg_proc p WHERE p.pronamespace = $1::text::regnamespace
		UNION ALL
		SELECT 'column ' || a.attrelid::regclass || '.' || a.attname, format_type(a.atttypid, a.atttypmod) || a.attnotnull || acl(a.attacl) i)
		  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid WHERE c.relnamespace = $1::text::regnamespace AND c.relkind = 'r' AND a.attnum > 0
		UNION ALL
		SELECT 'table ' || c.oid::regclass, c.relrowsecurity || acl(c.relacl) i) FROM pg_class c WHERE c.relnamespace = $1::text::regnamespace AND c.relkind = 'r'
		UNION ALL
		SELECT 'trigger ' || t.tgrelid::regclass || '.' || t.tgname, pg_get_triggerdef(t.oid)
		  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE c.relnamespace = $1::text::regnamespace AND NOT t.tgisinternal
		UNION ALL
		SELECT 'policy ' || tablename || '.' || policyname, qual || with_check FROM pg_policies WHERE schemaname = $1::text
		UNION ALL
		SELECT 'index ' || indexname, indexdef FROM pg_indexes WHERE schemaname = $1::text AND indexname NOT LIKE 'mdx\_%'`, "acl(", sorted), s.schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[strings.ReplaceAll(k, s.schema, "SCHEMA")] = strings.ReplaceAll(v, s.schema, "SCHEMA")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
