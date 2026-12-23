package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hassaans/multidb/internal/pgtest"
)

// physical lists the expression indexes that exist in Postgres, and whether each is valid.
func physical(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	rows, err := s.admin.Query(context.Background(), `
		SELECT c.relname, i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname LIKE 'mdx\_%'`, s.schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		var valid bool
		if err := rows.Scan(&name, &valid); err != nil {
			t.Fatal(err)
		}
		out[name] = valid
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantPhysical(t *testing.T, s *Store, n int, when string) {
	t.Helper()
	got := physical(t, s)
	if len(got) != n {
		t.Fatalf("%s: want %d physical indexes, got %v", when, n, got)
	}
	for name, valid := range got {
		if !valid {
			t.Fatalf("%s: index %s is invalid", when, name)
		}
	}
}

// plans runs a query as the tenant's role and returns the plan of every statement inside
// the SQL function, which auto_explain sends as notices.
func plans(t *testing.T, s *Store, tenant string, spec QuerySpec) string {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(pgtest.AdminDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { out.WriteString(n.Message + "\n") }
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	spec.V = 1
	body, _ := json.Marshal(spec)
	for _, q := range []string{
		`LOAD 'auto_explain'`, `SET auto_explain.log_min_duration = 0`, `SET auto_explain.log_nested_statements = on`,
		`SET auto_explain.log_level = notice`, `SET ROLE ` + pgtest.AppRole,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := conn.Exec(ctx, `SELECT set_config('app.tenant_id', $1, false)`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`SELECT %s($1::jsonb)`, s.fn("query")), string(body)); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func mustIndex(t *testing.T, tn *Tenant, collection uuid.UUID, field string) {
	t.Helper()
	ix, err := tn.CreateIndex(context.Background(), collection, field)
	if err != nil {
		t.Fatalf("index %s: %v", field, err)
	}
	if !ix.Ready || ix.Field != field || ix.CollectionID != collection {
		t.Fatalf("index %s: %+v", field, ix)
	}
}

func TestIndexLifecycle(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	for _, f := range []FieldSpec{{Name: "due", Type: TypeDate}, {Name: "at", Type: TypeDatetime}, {Name: "many", Type: TypeRelationMany}} {
		if _, err := tn.AddField(ctx, sd.Orders, f); err != nil {
			t.Fatal(err)
		}
	}
	indexable := []string{"amount", "at", "customer", "due", "paid", "status"}
	for _, name := range indexable {
		mustIndex(t, tn, sd.Orders, name)
		mustIndex(t, tn, sd.Orders, name) // idempotent
	}
	wantPhysical(t, s, len(indexable), "after creating")
	list, err := tn.ListIndexes(ctx, sd.Orders)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ix := range list {
		names = append(names, ix.Field)
	}
	if !reflect.DeepEqual(names, indexable) {
		t.Fatalf("list: %v", names)
	}

	other := s.Tenant("t2")
	for _, tc := range []struct {
		what string
		err  func() error
		want error
	}{
		{"json", func() error { _, err := tn.CreateIndex(ctx, sd.Orders, "tags"); return err }, ErrTypeMismatch},
		{"relation_many", func() error { _, err := tn.CreateIndex(ctx, sd.Orders, "many"); return err }, ErrTypeMismatch},
		{"unknown field", func() error { _, err := tn.CreateIndex(ctx, sd.Orders, "nope"); return err }, ErrUnknownField},
		{"SQL in the field name", func() error {
			_, err := tn.CreateIndex(ctx, sd.Orders, "x'); DROP TABLE records; --")
			return err
		}, ErrUnknownField},
		{"unknown collection", func() error { _, err := tn.CreateIndex(ctx, uuid.New(), "status"); return err }, ErrNotFound},
		{"other tenant creates", func() error { _, err := other.CreateIndex(ctx, sd.Orders, "status"); return err }, ErrNotFound},
		{"other tenant drops", func() error { return other.DropIndex(ctx, sd.Orders, "status") }, ErrNotFound},
		{"other tenant lists", func() error { _, err := other.ListIndexes(ctx, sd.Orders); return err }, ErrNotFound},
		{"drop unknown field", func() error { return tn.DropIndex(ctx, sd.Orders, "nope") }, ErrUnknownField},
		{"drop without an index", func() error { return tn.DropIndex(ctx, sd.Orders, "tags") }, ErrNotFound},
		{"no tenant", func() error { _, err := s.Tenant("").CreateIndex(ctx, sd.Orders, "status"); return err }, ErrForbidden},
	} {
		if err := tc.err(); !errors.Is(err, tc.want) {
			t.Errorf("%s: want %v, got %v", tc.what, tc.want, err)
		}
	}
	wantPhysical(t, s, len(indexable), "after refused calls")

	for _, name := range indexable {
		if err := tn.DropIndex(ctx, sd.Orders, name); err != nil {
			t.Fatal(err)
		}
	}
	wantPhysical(t, s, 0, "after dropping")
	if list, err := tn.ListIndexes(ctx, sd.Orders); err != nil || len(list) != 0 {
		t.Fatalf("list after dropping: %v %v", list, err)
	}
}

// bulk loads a collection big enough for the planner to prefer an index.
func bulk(t *testing.T, s *Store, tn *Tenant) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	db, err := tn.CreateDatabase(ctx, "bulk")
	if err != nil {
		t.Fatal(err)
	}
	col, err := tn.CreateCollection(ctx, db.ID, "events")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []FieldSpec{
		{Name: "email", Type: TypeText}, {Name: "amount", Type: TypeNumber}, {Name: "paid", Type: TypeBoolean},
		{Name: "due", Type: TypeDate}, {Name: "at", Type: TypeDatetime},
	} {
		if _, err := tn.AddField(ctx, col.ID, f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s (collection_id, tenant_id, data)
		SELECT $1, $2, jsonb_strip_nulls(jsonb_build_object(
		         'email', 'user' || g || '@example.com', 'amount', CASE WHEN g %% 10 > 0 THEN g END, 'paid', g %% 4000 = 0,
		         'due', to_char(date '2020-01-01' + g / 10, 'YYYY-MM-DD'),
		         'at', to_char(timestamp '2020-01-01' + g * interval '1 hour', 'YYYY-MM-DD"T"HH24:MI:SS') || CASE WHEN g %% 2 = 0 THEN 'Z' ELSE '' END))
		  FROM generate_series(1, 12000) g`, s.fn("records")), col.ID, tn.ID()); err != nil {
		t.Fatal(err)
	}
	return col.ID
}

// Targets are fetched by id. The planner takes each list of ids for a long one, and used to
// read all of the tenant's records for every row of the page instead.
func TestExpandFetchesTargetsByID(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	col := bulk(t, s, tn)
	ctx := context.Background()
	for _, f := range []FieldSpec{{Name: "one", Type: TypeRelation}, {Name: "many", Type: TypeRelationMany}} {
		if _, err := tn.AddField(ctx, col, f); err != nil {
			t.Fatal(err)
		}
	}
	res, err := tn.Query(ctx, QuerySpec{Collection: col.String(), Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	id := decode(t, res.Rows[0])["id"]
	if _, err := tn.Insert(ctx, col, []json.RawMessage{raw(fmt.Sprintf(`{"email":"hub","one":%q,"many":[%q]}`, id, id))}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.admin.Exec(ctx, "ANALYZE "+s.fn("records")); err != nil {
		t.Fatal(err)
	}
	plan := plans(t, s, "t1", QuerySpec{Collection: col.String(), Sort: []Sort{{Field: "created_at", Dir: "desc"}}, Limit: 1, Expand: []string{"one", "many"}})
	if n := strings.Count(plan, "using records_pkey"); n < 2 { // measuring and embedding
		t.Errorf("targets are fetched by id in %d statements", n)
	}
	for _, scan := range []string{"Seq Scan on records", "using records_tenant_idx", "Bitmap Heap Scan on records"} {
		if strings.Contains(plan, scan) {
			t.Errorf("expand reads more than its targets: %s", scan)
		}
	}
}

// Row Level Security keeps Postgres from using these indexes for a tenant's filter
// directly, so this pins that both filters and sorts really reach them, and that an
// index never changes an answer.
func TestIndexSpeedsQueriesWithoutChangingThem(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	col := bulk(t, s, tn)
	bulk(t, s, s.Tenant("t2")) // a neighbour with the same shape
	ctx := context.Background()

	run := func(spec QuerySpec) []string {
		t.Helper()
		spec.Collection = col.String()
		res, err := tn.Query(ctx, spec)
		if err != nil {
			t.Fatalf("%+v: %v", spec, err)
		}
		out := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			out[i] = string(r)
		}
		return out
	}
	type probe struct {
		name string
		spec QuerySpec
		rows int
		scan bool // must use the index
	}
	fields := map[string][]probe{
		"email": {
			{"eq", QuerySpec{Filter: Eq("email", "user77@example.com")}, 1, true},
			{"$in", QuerySpec{Filter: Op("email", "$in", []string{"user1@example.com", "user2@example.com", "nobody"})}, 2, true},
			{"inside $and with another field", QuerySpec{Filter: And(Eq("email", "user4000@example.com"), Eq("paid", true))}, 1, true},
			{"$or keeps the unindexed branch", QuerySpec{Filter: Or(Eq("email", "user77@example.com"), Eq("amount", 78))}, 2, false},
			{"$not", QuerySpec{Filter: And(Filter{"$not": Eq("email", "user77@example.com")}, Op("amount", "$lte", 79), Op("amount", "$gt", 75))}, 3, false},
		},
		"amount": {
			{"range", QuerySpec{Filter: Op("amount", "$gte", 11990)}, 10 - 1, true},
			{"bounded", QuerySpec{Filter: Filter{"amount": map[string]any{"$gt": 100, "$lt": 105}}}, 4, true},
			{"more matches than the lookup cap", QuerySpec{Filter: Op("amount", "$gte", 1), Sort: []Sort{{Field: "email"}}, Limit: 1000}, 1000, false},
			{"null", QuerySpec{Filter: Eq("amount", nil), Limit: 1000}, 1000, false},
			{"top n descending", QuerySpec{Sort: []Sort{{Field: "amount", Dir: "desc"}}, Limit: 3}, 3, true},
			{"top n ascending", QuerySpec{Sort: []Sort{{Field: "amount"}}, Limit: 3}, 3, true},
			{"aggregate", QuerySpec{Filter: Op("amount", "$lt", 10), Aggregate: map[string]Aggregate{"n": {Count: "*"}, "s": {Sum: "amount"}}}, 1, true},
		},
		"paid": {{"eq", QuerySpec{Filter: Eq("paid", true)}, 3, true}},
		"due": {
			{"eq", QuerySpec{Filter: Eq("due", "2020-01-05")}, 10, true},
			{"range", QuerySpec{Filter: Op("due", "$lt", "2020-01-03")}, 19, true},
		},
		"at": {
			{"eq", QuerySpec{Filter: Eq("at", "2020-01-01T03:00:00+02:00")}, 1, true},
			{"eq without an offset", QuerySpec{Filter: Eq("at", "2020-01-01 04:00:00")}, 1, true},
			{"range", QuerySpec{Filter: Op("at", "$lt", "2020-01-02T00:00:00Z")}, 23, true},
		},
	}
	for field, probes := range fields {
		t.Run(field, func(t *testing.T) {
			before := make([][]string, len(probes))
			for i, p := range probes {
				if before[i] = run(p.spec); len(before[i]) != p.rows {
					t.Fatalf("%s: want %d rows, got %d", p.name, p.rows, len(before[i]))
				}
			}
			mustIndex(t, tn, col, field)
			for i, p := range probes {
				if after := run(p.spec); !reflect.DeepEqual(before[i], after) {
					t.Errorf("%s: the index changed the answer: %d rows, then %d", p.name, len(before[i]), len(after))
				}
				if p.scan {
					spec := p.spec
					spec.Collection = col.String()
					if plan := plans(t, s, "t1", spec); !regexp.MustCompile(`Index Scan.* (using|on) mdx_`).MatchString(plan) {
						t.Errorf("%s: the index was not used:\n%s", p.name, plan)
					}
				}
			}
			if err := tn.DropIndex(ctx, col, field); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A date or datetime means the same instant whatever the session's TimeZone and DateStyle.
// The index stores that instant, so anything else would make answers depend on the reader.
func TestDatesIgnoreSessionSettings(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	far, err := Open(ctx, pgtest.AppDSN(t)+"&timezone=Asia/Karachi&datestyle=SQL,DMY", WithSchema(s.schema), WithAdminDSN(pgtest.AdminDSN(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(far.Close)
	tn := s.Tenant("t1")
	col := bulk(t, s, tn)
	for _, indexed := range []bool{false, true} {
		if indexed {
			mustIndex(t, tn, col, "at")
			mustIndex(t, tn, col, "due")
		}
		for _, f := range []Filter{
			Op("at", "$lt", "2020-01-02T00:00:00Z"), Op("at", "$lt", "2020-01-02"), Eq("due", "2020-01-05"), Eq("due", "01/05/2020"),
		} {
			spec := QuerySpec{Collection: col.String(), Filter: f, Limit: 100}
			if a, b := count(t, tn, spec), count(t, far.Tenant("t1"), spec); a != b || a == 0 {
				t.Errorf("indexed=%v %v: %d rows in the default session, %d in the other", indexed, f, a, b)
			}
		}
	}
	// Words that mean a different day tomorrow are not dates.
	for _, doc := range []string{`{"due":"today"}`, `{"due":"Tomorrow"}`, `{"at":"now"}`, `{"at":"yesterday 10:00"}`, `{"due":"13/13/2020"}`} {
		if _, err := tn.Insert(ctx, col, []json.RawMessage{raw(doc)}); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%s: want ErrTypeMismatch, got %v", doc, err)
		}
	}
	if _, err := tn.Insert(ctx, col, []json.RawMessage{raw(`{"due":"infinity","at":"2024-05-01 10:00 America/New_York"}`)}); err != nil {
		t.Errorf("other Postgres spellings still work: %v", err)
	}
}

func TestIndexFollowsSchemaChanges(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	update := func(name string, to FieldSpec) error {
		return tn.UpdateField(ctx, fieldByName(t, tn, sd.Orders, name).ID, to)
	}

	mustIndex(t, tn, sd.Orders, "status")
	if err := update("status", FieldSpec{Name: "status", Type: TypeText, Position: 9}); err != nil {
		t.Fatal(err)
	}
	wantPhysical(t, s, 1, "after moving a field")
	// A change that fails for its own reasons leaves the index alone.
	if err := update("status", FieldSpec{Name: "amount", Type: TypeText}); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename onto another field: %v", err)
	}
	if err := update("status", FieldSpec{Name: "status", Type: "blob"}); !errors.Is(err, ErrBadSpec) {
		t.Fatalf("retype to nonsense: %v", err)
	}
	wantPhysical(t, s, 1, "after failed changes")

	if err := update("status", FieldSpec{Name: "state", Type: TypeText}); err != nil {
		t.Fatal(err)
	}
	wantPhysical(t, s, 1, "after a rename")
	if list, err := tn.ListIndexes(ctx, sd.Orders); err != nil || len(list) != 1 || list[0].Field != "state" || !list[0].Ready {
		t.Fatalf("the index did not follow the rename: %+v %v", list, err)
	}
	if n := count(t, tn, QuerySpec{Collection: sd.Orders.String(), Filter: Eq("state", "open")}); n != 2 {
		t.Fatalf("records did not follow the rename: %d", n)
	}

	mustIndex(t, tn, sd.Orders, "amount")
	if err := update("amount", FieldSpec{Name: "amount", Type: TypeText}); err != nil {
		t.Fatal(err)
	}
	wantPhysical(t, s, 2, "after a retype to another type that can be indexed")
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"amount":"twelve"}`)}); err != nil {
		t.Fatalf("a leftover numeric index would refuse this: %v", err)
	}

	mustIndex(t, tn, sd.Orders, "paid")
	if err := tn.DeleteField(ctx, fieldByName(t, tn, sd.Orders, "paid").ID); err != nil {
		t.Fatal(err)
	}
	wantPhysical(t, s, 2, "after deleting the field")

	// Text that is not a number cannot be indexed as one. The retype stands, without an index.
	if err := update("amount", FieldSpec{Name: "amount", Type: TypeNumber}); !errors.Is(err, ErrIndexRebuild) || !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("retype to a type the values do not fit: want ErrIndexRebuild and ErrTypeMismatch, got %v", err)
	}
	if f := fieldByName(t, tn, sd.Orders, "amount"); f.Type != TypeNumber {
		t.Fatalf("the retype did not stand: %+v", f)
	}
	wantPhysical(t, s, 1, "after a retype the values do not fit")
	if err := update("customer", FieldSpec{Name: "customer", Type: TypeRelation}); err != nil {
		t.Fatal(err)
	}
	mustIndex(t, tn, sd.Orders, "customer")
	if err := update("customer", FieldSpec{Name: "customer", Type: TypeJSON}); !errors.Is(err, ErrIndexRebuild) || !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("retype to a type without indexes: want ErrIndexRebuild and ErrTypeMismatch, got %v", err)
	}
	wantPhysical(t, s, 1, "after a retype to json")

	mustIndex(t, tn, sd.Customers, "name")
	mustIndex(t, tn, sd.Customers, "country")
	if err := tn.DeleteCollection(ctx, sd.Orders); err != nil {
		t.Fatal(err)
	}
	wantPhysical(t, s, 2, "after deleting a collection")
	if err := tn.DeleteDatabase(ctx, sd.Database); err != nil {
		t.Fatal(err)
	}
	wantPhysical(t, s, 0, "after deleting the database")
}

func TestIndexBuildFailureLeavesNothing(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	var noise strings.Builder
	for noise.Len() < 12_000 {
		noise.WriteString(uuid.NewString())
	}
	long := raw(fmt.Sprintf(`{"status":%q}`, noise.String()))

	mustIndex(t, tn, sd.Orders, "status")
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{long}); !errors.Is(err, ErrLimitExceeded) {
		t.Errorf("value too long for the index: want ErrLimitExceeded, got %v", err)
	}
	if err := tn.DropIndex(ctx, sd.Orders, "status"); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{long}); err != nil {
		t.Fatalf("without the index: %v", err)
	}
	if _, err := tn.CreateIndex(ctx, sd.Orders, "status"); !errors.Is(err, ErrLimitExceeded) {
		t.Errorf("index over a value that is too long: want ErrLimitExceeded, got %v", err)
	}

	// Retyping keeps old values, which may not fit the new type.
	if err := tn.UpdateField(ctx, fieldByName(t, tn, sd.Orders, "status").ID, FieldSpec{Name: "status", Type: TypeNumber}); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.CreateIndex(ctx, sd.Orders, "status"); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("index over values of another type: want ErrTypeMismatch, got %v", err)
	}
	// v0.1 accepted "today"; an index would freeze it at the day it was built.
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "due", Type: TypeDate}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET data = data || '{"due":"today"}' WHERE id = $1`, s.fn("records")), sd.Order[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.CreateIndex(ctx, sd.Orders, "due"); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("index over a relative date: want ErrTypeMismatch, got %v", err)
	}
	wantPhysical(t, s, 0, "after failed builds")
	if list, err := tn.ListIndexes(ctx, sd.Orders); err != nil || len(list) != 0 {
		t.Errorf("failed builds stay listed: %v %v", list, err)
	}
}

func TestIndexConcurrentCreateAndWrites(t *testing.T) {
	s := testStore(t, WithMaxConns(8))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if ix, err := tn.CreateIndex(ctx, sd.Orders, "amount"); err != nil || !ix.Ready {
				t.Errorf("create: %+v %v", ix, err)
			}
		}()
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(fmt.Sprintf(`{"amount":%d}`, i*10+j))}); err != nil {
					t.Errorf("insert: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	wantPhysical(t, s, 1, "after racing creates")
}

func TestIndexLimitPerTenant(t *testing.T) {
	s := testStore(t, WithMaxIndexes(2))
	ctx := context.Background()
	sd := seed(t, s.Tenant("t1"))
	mustIndex(t, s.Tenant("t1"), sd.Orders, "status")
	mustIndex(t, s.Tenant("t1"), sd.Customers, "name")
	if _, err := s.Tenant("t1").CreateIndex(ctx, sd.Orders, "amount"); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("third index: want ErrLimitExceeded, got %v", err)
	}
	mustIndex(t, s.Tenant("t1"), sd.Orders, "status") // one it already has
	other := seed(t, s.Tenant("t2"))
	mustIndex(t, s.Tenant("t2"), other.Orders, "status")
}

func TestIndexLimitPerStore(t *testing.T) {
	s := testStore(t, WithMaxTotalIndexes(2))
	ctx := context.Background()
	a, b := seed(t, s.Tenant("t1")), seed(t, s.Tenant("t2"))
	mustIndex(t, s.Tenant("t1"), a.Orders, "status")
	mustIndex(t, s.Tenant("t2"), b.Orders, "status")
	_, err := s.Tenant("t2").CreateIndex(ctx, b.Orders, "amount")
	if e := detail(t, err, ErrLimitExceeded, "indexes"); e.Detail.Max != 2 || e.Detail.Used != 2 {
		t.Errorf("limits: %+v", e)
	}
	// Racing tenants cannot overshoot together.
	if err := s.Tenant("t2").DropIndex(ctx, b.Orders, "status"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for tenant, sd := range map[string]seeded{"t1": a, "t2": b} {
		for _, field := range []string{"amount", "paid"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.Tenant(tenant).CreateIndex(ctx, sd.Orders, field); err != nil && !errors.Is(err, ErrLimitExceeded) {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	wantPhysical(t, s, 2, "after racing for the last slot")
}

// A rename that fails half way, after the index had to go, puts the index back.
func TestIndexSurvivesRefusedRename(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	mustIndex(t, tn, sd.Orders, "status")
	setQuota(t, s, "t1", sd.Database, `{"max_bytes":1}`)
	err := tn.UpdateField(context.Background(), fieldByName(t, tn, sd.Orders, "status").ID, FieldSpec{Name: "a_much_longer_name", Type: TypeText})
	if !errors.Is(err, ErrQuota) {
		t.Fatalf("growing rename: %v", err)
	}
	wantPhysical(t, s, 1, "after the refused rename")
	if list, err := tn.ListIndexes(context.Background(), sd.Orders); err != nil || len(list) != 1 || list[0].Field != "status" || !list[0].Ready {
		t.Errorf("registry: %+v %v", list, err)
	}
}

// A caller can tell "the field was changed, its index is gone" from "nothing was changed"
// without reading the message.
func TestIndexRebuildFailureIsTyped(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	mustIndex(t, tn, sd.Orders, "status")
	mustIndex(t, tn, sd.Orders, "amount")

	// Another process with a lower cap: the slot the drop frees does not bring it below one.
	low, err := Open(ctx, pgtest.AppDSN(t), WithSchema(s.schema), WithAdminDSN(pgtest.AdminDSN(t)), WithMaxIndexes(1))
	if err != nil {
		t.Fatal(err)
	}
	defer low.Close()
	id := fieldByName(t, tn, sd.Orders, "status").ID
	err = low.Tenant("t1").UpdateField(ctx, id, FieldSpec{Name: "state", Type: TypeText})
	if !errors.Is(err, ErrIndexRebuild) {
		t.Fatalf("want ErrIndexRebuild, got %v", err)
	}
	if e := detail(t, err, ErrLimitExceeded, "indexes"); e.Detail.Max != 1 { // the cause is still there
		t.Errorf("cause: %+v", e)
	}
	if n := count(t, tn, QuerySpec{Collection: sd.Orders.String(), Filter: Eq("state", "open")}); n != 2 {
		t.Errorf("the rename did not stand: %d rows", n)
	}
	wantPhysical(t, s, 1, "after the failed rebuild")
	if ix, err := tn.CreateIndex(ctx, sd.Orders, "state"); err != nil || !ix.Ready {
		t.Errorf("building it again: %+v %v", ix, err)
	}

	// A refused change is not a failed rebuild, and neither is one without an index to rebuild.
	if err := tn.UpdateField(ctx, id, FieldSpec{Name: "amount", Type: TypeText}); !errors.Is(err, ErrConflict) || errors.Is(err, ErrIndexRebuild) {
		t.Errorf("refused change: %v", err)
	}
	if err := low.Tenant("t1").UpdateField(ctx, fieldByName(t, tn, sd.Orders, "paid").ID, FieldSpec{Name: "settled", Type: TypeJSON}); err != nil {
		t.Errorf("a field without an index: %v", err)
	}
}

// Deleting an indexed field straight from the table would leave an index that refuses the
// values of a later field with the same name.
func TestIndexedFieldCannotBeDeletedDirectly(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	mustIndex(t, tn, sd.Orders, "amount")
	del := func() error {
		return asTenant(t, "t1", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE collection_id = $1 AND name = 'amount'`, s.fn("fields")), sd.Orders)
			return wrap(err)
		})
	}
	if err := del(); !errors.Is(err, ErrBadSpec) {
		t.Fatalf("indexed field: want ErrBadSpec, got %v", err)
	}
	if err := tn.DropIndex(ctx, sd.Orders, "amount"); err != nil {
		t.Fatal(err)
	}
	if err := del(); err != nil {
		t.Fatalf("without the index: %v", err)
	}
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "amount", Type: TypeText}); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"amount":"twelve"}`)}); err != nil {
		t.Errorf("a new field of another type: %v", err)
	}
}

// Callers that bypass the Go API can delete a collection without dropping its indexes.
func TestPruneIndexes(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	mustIndex(t, tn, sd.Orders, "status")
	mustIndex(t, tn, sd.Orders, "amount")
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`CREATE INDEX mdx_mine ON %s (id)`, s.fn("records"))); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneIndexes(ctx); err != nil || n != 0 {
		t.Fatalf("nothing to prune: %d %v", n, err)
	}
	mustIndex(t, tn, sd.Customers, "name")
	if err := asTenant(t, "t1", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, s.fn("collections")), sd.Orders)
		return err
	}); err != nil {
		t.Fatalf("deleting a parent is allowed: %v", err)
	}
	if n, err := s.PruneIndexes(ctx); err != nil || n != 2 {
		t.Fatalf("two orphans: %d %v", n, err)
	}
	if got := physical(t, s); len(got) != 2 {
		t.Fatalf("want the live index and the host's own, got %v", got)
	}

	// A build whose process died leaves a row that is not ready, with or without an index.
	mustIndex(t, tn, sd.Customers, "country")
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET ready = false WHERE field_name = 'country'`, s.fn("field_indexes"))); err != nil {
		t.Fatal(err)
	}
	busy := indexedField{collection: sd.Customers, name: "country", typ: TypeText}.indexName()
	if err := s.lockIndex(ctx, busy, true, func(*pgx.Conn) error {
		if n, err := s.PruneIndexes(ctx); err != nil || n != 0 {
			t.Errorf("a build in progress is not stale: %d %v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneIndexes(ctx); err != nil || n != 1 {
		t.Fatalf("one stale build: %d %v", n, err)
	}
	if list, err := tn.ListIndexes(ctx, sd.Customers); err != nil || len(list) != 1 || list[0].Field != "name" {
		t.Fatalf("registry after pruning: %+v %v", list, err)
	}
}

// The registry and the lookup helper are reachable by the query role. Neither may let a
// tenant past its own rows, or aim the admin connection at anything.
func TestIndexInternalsAreTenantSafe(t *testing.T) {
	s := testStore(t)
	sd := seed(t, s.Tenant("t1"))
	mustIndex(t, s.Tenant("t1"), sd.Orders, "status")
	ctx := context.Background()
	lookup := fmt.Sprintf(`SELECT %s($1, '{"status":"open"}'::jsonb)::text[]`, s.fn("_index_candidates"))

	as := func(tenant string, fn func(pgx.Tx) error) error {
		conn, err := pgx.Connect(ctx, pgtest.AppDSN(t))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
			t.Fatal(err)
		}
		return fn(tx)
	}
	for tenant, want := range map[string]int{"t1": 2, "t2": 0, "": 0} {
		var ids []string
		if err := as(tenant, func(tx pgx.Tx) error { return tx.QueryRow(ctx, lookup, sd.Orders).Scan(&ids) }); err != nil || len(ids) != want {
			t.Errorf("lookup as %q: want %d ids, got %v %v", tenant, want, ids, err)
		}
	}
	for what, q := range map[string]string{
		"insert": fmt.Sprintf(`INSERT INTO %s SELECT * FROM %s`, s.fn("field_indexes"), s.fn("field_indexes")),
		"update": fmt.Sprintf(`UPDATE %s SET ready = false`, s.fn("field_indexes")),
		"delete": fmt.Sprintf(`DELETE FROM %s`, s.fn("field_indexes")),
	} {
		if err := as("t1", func(tx pgx.Tx) error { _, err := tx.Exec(ctx, q); return wrap(err) }); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s on the registry: want ErrForbidden, got %v", what, err)
		}
	}
	// Changing an indexed field behind the Go API would strand an index of the wrong type.
	err := as("t1", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET type = 'number' WHERE name = 'status'`, s.fn("fields")))
		return wrap(err)
	})
	if !errors.Is(err, ErrBadSpec) {
		t.Errorf("direct retype of an indexed field: want ErrBadSpec, got %v", err)
	}

	// Without an admin connection there is nobody to build the index.
	plain, err := Open(ctx, pgtest.AppDSN(t), WithSchema(s.schema))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if _, err := plain.Tenant("t1").CreateIndex(ctx, sd.Orders, "amount"); !errors.Is(err, ErrForbidden) {
		t.Errorf("no admin DSN: want ErrForbidden, got %v", err)
	}
	wantPhysical(t, s, 1, "at the end")
}

// A build that is cut off must not wedge the field or leave half an index that every write
// has to maintain: the index is not used and removed as soon as that is possible.
func TestIndexInterruptedBuild(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()

	// CREATE INDEX CONCURRENTLY waits for this transaction because it wrote to records.
	blocker, err := s.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, fmt.Sprintf(`UPDATE %s SET updated_at = now()`, s.fn("records"))); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if ix, err := tn.CreateIndex(short, sd.Orders, "amount"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the deadline, got %+v %v", ix, err)
	}
	if n := count(t, tn, QuerySpec{Collection: sd.Orders.String(), Filter: Eq("amount", 120)}); n != 1 {
		t.Fatalf("query next to an unfinished index: %d", n)
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		list, err := tn.ListIndexes(ctx, sd.Orders)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 0 && len(physical(t, s)) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the interrupted build was not cleaned up: %+v %v", list, physical(t, s))
		}
	}
	mustIndex(t, tn, sd.Orders, "amount")
	wantPhysical(t, s, 1, "after the second attempt")
}

// Close must not wait for an index build, which can take as long as the oldest transaction.
func TestCloseInterruptsIndexBuild(t *testing.T) {
	admin := testStore(t)
	sd := seed(t, admin.Tenant("t1"))
	ctx := context.Background()
	s, err := Open(ctx, pgtest.AppDSN(t), WithSchema(admin.schema), WithAdminDSN(pgtest.AdminDSN(t)))
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := admin.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, fmt.Sprintf(`UPDATE %s SET updated_at = now()`, admin.fn("records"))); err != nil {
		t.Fatal(err)
	}
	built := make(chan error, 1)
	go func() {
		_, err := s.Tenant("t1").CreateIndex(ctx, sd.Orders, "amount")
		built <- err
	}()
	for len(physical(t, admin)) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(9 * time.Second):
		t.Fatal("Close hangs on the build")
	}
	if err := <-built; !errors.Is(err, errClosed) {
		t.Errorf("the build: want errClosed, got %v", err)
	}
	if _, err := s.Tenant("t1").CreateIndex(ctx, sd.Orders, "amount"); !errors.Is(err, errClosed) {
		t.Errorf("after Close: want errClosed, got %v", err)
	}
}

// Abbreviations such as IST name different offsets in different server configurations.
func TestTimeZoneAbbreviationsArePinned(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	tn := s.Tenant("t1")
	db, err := tn.CreateDatabase(ctx, "d")
	if err != nil {
		t.Fatal(err)
	}
	col, err := tn.CreateCollection(ctx, db.ID, "c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tn.AddField(ctx, col.ID, FieldSpec{Name: "at", Type: TypeDatetime}); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Insert(ctx, col.ID, []json.RawMessage{raw(`{"at":"2024-01-01 10:00 IST"}`), raw(`{"at":"2024-01-01T08:00:00Z"}`)}); err != nil {
		t.Fatal(err)
	}
	india, err := Open(ctx, pgtest.AppDSN(t)+"&timezone_abbreviations=India", WithSchema(s.schema))
	if err != nil {
		t.Fatal(err)
	}
	defer india.Close()
	spec := QuerySpec{Collection: col.ID.String(), Filter: Eq("at", "2024-01-01T08:00:00Z")}
	if a, b := count(t, tn, spec), count(t, india.Tenant("t1"), spec); a != 2 || b != 2 {
		t.Errorf("%d rows in the default session, %d where IST is Indian time; want 2 and 2", a, b)
	}
}
