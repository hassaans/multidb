package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestQueryFilterSortPaginate(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)

	if n := count(t, tn, QuerySpec{
		Collection: sd.Orders.String(),
		Filter:     And(Eq("status", "open"), Op("amount", "$gte", 100)),
	}); n != 1 {
		t.Fatalf("want 1 row, got %d", n)
	}

	// Page through all three, one at a time, sorted by amount desc.
	rows := pageAll(t, tn, QuerySpec{
		Collection: sd.Orders.String(),
		Sort:       []Sort{{Field: "amount", Dir: "desc"}},
		Limit:      1,
	})
	var seen []float64
	for _, r := range rows {
		seen = append(seen, r["amount"].(float64))
	}
	if len(seen) != 3 || seen[0] != 300 || seen[1] != 120 || seen[2] != 80 {
		t.Fatalf("pagination order wrong: %v", seen)
	}

	// Default sort is created_at asc with a stable id tiebreak; every row carries metadata.
	all := pageAll(t, tn, QuerySpec{Collection: sd.Orders.String(), Limit: 2})
	if len(all) != 3 {
		t.Fatalf("want 3 rows over two pages, got %d", len(all))
	}
	for _, k := range []string{"id", "created_at", "updated_at"} {
		if _, ok := all[0][k]; !ok {
			t.Errorf("row is missing %q: %v", k, all[0])
		}
	}
}

func TestQueryOperators(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	c := sd.Orders.String()

	cases := []struct {
		name   string
		filter Filter
		want   int
	}{
		{"eq shorthand", Eq("status", "closed"), 1},
		{"$ne", Op("amount", "$ne", 80), 2},
		{"$gt", Op("amount", "$gt", 100), 2},
		{"$lte", Op("amount", "$lte", 120), 2},
		{"$in", Op("status", "$in", []string{"closed", "archived"}), 1},
		{"$nin", Op("status", "$nin", []string{"closed"}), 2},
		{"$exists true", Op("paid", "$exists", true), 3},
		{"$exists false", Op("paid", "$exists", false), 0},
		{"$contains text", Op("status", "$contains", "pen"), 2},
		{"$contains json", Op("tags", "$contains", []string{"b"}), 1},
		{"$startsWith", Op("status", "$startsWith", "cl"), 1},
		{"$or", Or(Eq("status", "closed"), Op("amount", "$lt", 100)), 2},
		{"$not", Filter{"$not": Eq("status", "open")}, 1},
		{"boolean eq", Eq("paid", true), 2},
		{"relation eq", Eq("customer", sd.Customer[0].String()), 2},
		{"eq null matches no stored value", Eq("paid", nil), 0},
		{"empty filter", Filter{}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if n := count(t, tn, QuerySpec{Collection: c, Filter: tc.filter}); n != tc.want {
				t.Fatalf("want %d rows, got %d", tc.want, n)
			}
		})
	}
}

func TestExpandAndAggregate(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()

	res, err := tn.Query(ctx, QuerySpec{
		Collection: sd.Orders.String(),
		Expand:     []string{"customer"},
		Sort:       []Sort{{Field: "amount"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := decode(t, res.Rows[0])
	cust, _ := first["customer"].(map[string]any)
	if cust["name"] != "Bob" || cust["id"] != sd.Customer[1].String() {
		t.Fatalf("expand failed: %s", res.Rows[0])
	}

	agg, err := tn.Query(ctx, QuerySpec{
		Collection: sd.Orders.String(),
		GroupBy:    []string{"status"},
		Aggregate:  map[string]Aggregate{"total": {Sum: "amount"}, "n": {Count: "*"}, "biggest": {Max: "amount"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(agg.Rows) != 2 {
		t.Fatalf("want 2 groups, got %d: %s", len(agg.Rows), agg.Rows)
	}
	totals := map[string]float64{}
	for _, r := range agg.Rows {
		g := decode(t, r)
		totals[g["status"].(string)] = g["total"].(float64)
		if g["status"] == "open" && (g["n"].(float64) != 2 || g["biggest"].(float64) != 120) {
			t.Errorf("open group wrong: %v", g)
		}
	}
	if totals["open"] != 200 || totals["closed"] != 300 {
		t.Fatalf("sums wrong: %v", totals)
	}

	// Aggregate without groupBy collapses to one row.
	one, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Aggregate: map[string]Aggregate{"n": {Count: "*"}}})
	if err != nil || len(one.Rows) != 1 || decode(t, one.Rows[0])["n"].(float64) != 3 {
		t.Fatalf("ungrouped aggregate: %v %s", err, one.Rows)
	}
}

// Aggregates are named by the caller and fields by the tenant: no name may collide with one
// that the generated SQL uses itself.
func TestAggregateNamesDoNotCollide(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	names := []string{"g", "r", "q", "c", "n", "k1", "id", "data", "item", "refs", "key", "_md_grp_row", "records", "to_jsonb", "params", "a b\"'%s"}
	for _, name := range names {
		res, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Aggregate: map[string]Aggregate{name: {Sum: "amount"}}})
		if err != nil || len(res.Rows) != 1 {
			t.Errorf("aggregate %q: %s %v", name, res.Rows, err)
			continue
		}
		var row map[string]float64
		if err := json.Unmarshal(res.Rows[0], &row); err != nil || len(row) != 1 || row[name] != 500 {
			t.Errorf("aggregate %q: %s", name, res.Rows[0])
		}
	}
	for _, name := range names[:len(names)-1] {
		if name == "id" { // reserved
			continue
		}
		if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: name, Type: TypeNumber}); err != nil {
			t.Fatal(err)
		}
		if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(fmt.Sprintf(`{%q:68}`, name))}); err != nil {
			t.Fatal(err)
		}
		spec := QuerySpec{Collection: sd.Orders.String(), Filter: Eq(name, 68), GroupBy: []string{name}}
		for _, want := range []string{fmt.Sprintf(`{%q: 68}`, name), fmt.Sprintf(`{%q: 68, "total": 1}`, name)} {
			res, err := tn.Query(ctx, spec)
			if err != nil || len(res.Rows) != 1 || !reflect.DeepEqual(decode(t, res.Rows[0]), decode(t, raw(want))) {
				t.Errorf("groupBy %q: %s %v, want %s", name, res.Rows, err, want)
			}
			spec.Aggregate = map[string]Aggregate{"total": {Count: "*"}}
		}
		res, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Filter: Eq(name, 68), Sort: []Sort{{Field: name}}})
		if err != nil || len(res.Rows) != 1 || decode(t, res.Rows[0])[name] != 68.0 {
			t.Errorf("rows sorted by %q: %s %v", name, res.Rows, err)
		}
	}
}

// Every row of a page matches the filter, also while records are changing under it.
func TestPageIsConsistentUnderWrites(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			doc := raw(fmt.Sprintf(`{"status":%q}`, []string{"open", "closed"}[i%2]))
			if err := tn.Update(ctx, sd.Orders, sd.Order[i/2%3], doc); err != nil {
				if ctx.Err() != nil {
					err = nil
				}
				done <- err
				return
			}
		}
	}()
	for i := 0; i < 300; i++ {
		spec := QuerySpec{Collection: sd.Orders.String(), Filter: Eq("status", "open")}
		if i%2 == 0 {
			spec.Expand = []string{"customer"}
		}
		res, err := tn.Query(context.Background(), spec)
		if err != nil {
			t.Error(err)
			break
		}
		for _, r := range res.Rows {
			if decode(t, r)["status"] != "open" {
				t.Errorf("query %d returned a record that does not match: %s", i, r)
			}
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestValidationErrors(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	c := sd.Orders.String()

	cases := []struct {
		name string
		spec QuerySpec
		want error
	}{
		{"unknown field", QuerySpec{Collection: c, Filter: Eq("nope", 1)}, ErrUnknownField},
		{"unknown operator", QuerySpec{Collection: c, Filter: Op("amount", "$regex", "x")}, ErrUnknownOperator},
		{"unknown top-level operator", QuerySpec{Collection: c, Filter: Filter{"$nor": []any{}}}, ErrUnknownOperator},
		{"limit too large", QuerySpec{Collection: c, Limit: 999999}, ErrLimitExceeded},
		{"too many sort fields", QuerySpec{Collection: c, Sort: []Sort{{Field: "status"}, {Field: "amount"}, {Field: "paid"}, {Field: "tags"}}}, ErrBadSpec},
		{"bad sort direction", QuerySpec{Collection: c, Sort: []Sort{{Field: "status"}, {Field: "amount", Dir: "down"}}}, ErrBadSpec},
		{"bad cursor", QuerySpec{Collection: c, Cursor: "!!not base64!!"}, ErrBadSpec},
		{"expand non-relation", QuerySpec{Collection: c, Expand: []string{"amount"}}, ErrTypeMismatch},
		{"sum of text", QuerySpec{Collection: c, Aggregate: map[string]Aggregate{"x": {Sum: "status"}}}, ErrTypeMismatch},
		{"unsupported version", QuerySpec{V: 2, Collection: c}, ErrBadSpec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tn.Query(ctx, tc.spec)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			var e *Error
			if !errors.As(err, &e) || e.Message == "" {
				t.Fatalf("want *Error with a message, got %#v", err)
			}
		})
	}

	_, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"amount":"not a number"}`)})
	if !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("insert: want ErrTypeMismatch, got %v", err)
	}
	_, err = tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"customer":"not-a-uuid"}`)})
	if !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("insert bad relation: want ErrTypeMismatch, got %v", err)
	}
	_, err = tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"mystery":1}`)})
	if !errors.Is(err, ErrUnknownField) {
		t.Fatalf("insert unknown field: want ErrUnknownField, got %v", err)
	}
	_, err = tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`[1,2]`)})
	if !errors.Is(err, ErrBadSpec) {
		t.Fatalf("insert non-object: want ErrBadSpec, got %v", err)
	}
}

// A malformed or missing collection id is a bad spec, not a raw Postgres cast error.
func TestQueryBadCollectionID(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	ctx := context.Background()

	_, err := tn.Query(ctx, QuerySpec{Collection: "not-a-uuid"})
	if !errors.Is(err, ErrBadSpec) {
		t.Errorf("malformed collection: want ErrBadSpec, got %v", err)
	}
	_, err = tn.Query(ctx, QuerySpec{})
	if !errors.Is(err, ErrBadSpec) {
		t.Errorf("missing collection: want ErrBadSpec, got %v", err)
	}
}

// Rows whose sort field is absent must still be reachable through the cursor.
// Postgres orders nulls last for asc and first for desc; the keyset predicate
// has to follow the same rule instead of dropping them.
func TestPaginateNullSortValues(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"status":"draft"}`)}); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{"asc", "desc"} {
		t.Run(dir, func(t *testing.T) {
			rows := pageAll(t, tn, QuerySpec{
				Collection: sd.Orders.String(),
				Sort:       []Sort{{Field: "amount", Dir: dir}},
				Limit:      1,
			})
			ids := map[any]bool{}
			var amounts []any
			for _, r := range rows {
				ids[r["id"]] = true
				amounts = append(amounts, r["amount"])
			}
			if len(rows) != 4 || len(ids) != 4 {
				t.Fatalf("want 4 distinct rows across pages, got %d rows (%d distinct): %v", len(rows), len(ids), amounts)
			}
			want := []any{80.0, 120.0, 300.0, nil}
			if dir == "desc" {
				want = []any{nil, 300.0, 120.0, 80.0}
			}
			for i := range want {
				if amounts[i] != want[i] {
					t.Fatalf("order wrong: want %v, got %v", want, amounts)
				}
			}
		})
	}
}

func TestMaxLimitOption(t *testing.T) {
	s := testStore(t, WithMaxLimit(2))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()

	if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Limit: 3}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("limit 3 with max 2: want ErrLimitExceeded, got %v", err)
	}
	res, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Limit: 2})
	if err != nil || len(res.Rows) != 2 || res.Cursor == nil {
		t.Fatalf("limit 2: want 2 rows and a cursor, got %d rows, cursor %v, err %v", len(res.Rows), res.Cursor, err)
	}
}

// The planner overrates what expand costs so much that Postgres would compile every page to
// machine code first, which takes a hundred times longer than reading it.
func TestPagesAreNotCompiled(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	docs := make([]json.RawMessage, 2000)
	for i := range docs {
		docs[i] = raw(fmt.Sprintf(`{"status":"open","customer":%q}`, sd.Customer[0]))
	}
	if _, err := tn.Insert(ctx, sd.Orders, docs); err != nil {
		t.Fatal(err)
	}
	if _, err := s.admin.Exec(ctx, `ANALYZE `+s.fn("records")); err != nil {
		t.Fatal(err)
	}
	for what, spec := range map[string]QuerySpec{
		"page":     {Collection: sd.Orders.String(), Filter: Eq("status", "open"), Limit: 50},
		"expanded": {Collection: sd.Orders.String(), Expand: []string{"customer"}, Limit: 50},
	} {
		if plan := plans(t, s, "t1", spec); strings.Contains(plan, "JIT:") {
			t.Errorf("%s: compiled:\n%s", what, plan)
		}
	}
}

// Clients can rely on "truncated" being there, for rows as for groups.
func TestResultAlwaysSaysTruncated(t *testing.T) {
	body, err := json.Marshal(QueryResult{})
	if err != nil || !strings.Contains(string(body), `"truncated":false`) {
		t.Errorf("%s %v", body, err)
	}
}
