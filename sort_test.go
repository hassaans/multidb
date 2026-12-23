package multidb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// sortFixture is a collection where every sort column has ties and missing values.
func sortFixture(t *testing.T, tn *Tenant) (uuid.UUID, []map[string]any) {
	t.Helper()
	ctx := context.Background()
	db, err := tn.CreateDatabase(ctx, "sorting")
	if err != nil {
		t.Fatal(err)
	}
	col, err := tn.CreateCollection(ctx, db.ID, "rows")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []FieldSpec{
		{Name: "status", Type: TypeText}, {Name: "amount", Type: TypeNumber},
		{Name: "due", Type: TypeDate}, {Name: "at", Type: TypeDatetime}, {Name: "paid", Type: TypeBoolean},
	} {
		if _, err := tn.AddField(ctx, col.ID, f); err != nil {
			t.Fatal(err)
		}
	}
	var docs []json.RawMessage
	for _, status := range []any{"a", "b", nil} {
		for _, amount := range []any{1, 2.5, nil} {
			for _, due := range []any{"2024-01-01", "2024-02-01", nil} {
				b, _ := json.Marshal(map[string]any{"status": status, "amount": amount, "due": due,
					"at": "2024-01-01T00:00:00.123456Z", "paid": status == "a"})
				docs = append(docs, b, b) // exact ties: only the id tells them apart
			}
		}
	}
	if _, err := tn.Insert(ctx, col.ID, docs); err != nil {
		t.Fatal(err)
	}
	res, err := tn.Query(ctx, QuerySpec{Collection: col.ID.String(), Limit: 1000})
	if err != nil || len(res.Rows) != len(docs) {
		t.Fatalf("%d rows, %v", len(res.Rows), err)
	}
	rows := make([]map[string]any, len(res.Rows))
	for i, r := range res.Rows {
		rows[i] = decode(t, r)
	}
	return col.ID, rows
}

// expectOrder sorts rows the way the spec defines: nulls last ascending, first descending,
// and the id following the direction of the last sort entry.
func expectOrder(rows []map[string]any, by []Sort) []string {
	cmp := func(a, b any) int {
		switch {
		case a == nil && b == nil:
			return 0
		case a == nil:
			return 1
		case b == nil:
			return -1
		}
		if x, ok := a.(float64); ok {
			switch y := b.(float64); {
			case x < y:
				return -1
			case x > y:
				return 1
			}
			return 0
		}
		return strings.Compare(a.(string), b.(string))
	}
	by = append(append([]Sort{}, by...), Sort{Field: "id", Dir: by[len(by)-1].Dir})
	out := append([]map[string]any{}, rows...)
	sort.Slice(out, func(i, j int) bool {
		for _, s := range by {
			c := cmp(out[i][s.Field], out[j][s.Field])
			if s.Dir == "desc" {
				c = -c
			}
			if c != 0 {
				return c < 0
			}
		}
		return false
	})
	ids := make([]string, len(out))
	for i, r := range out {
		ids[i] = r["id"].(string)
	}
	return ids
}

func TestSortDirectionsPaginate(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	col, rows := sortFixture(t, tn)
	ctx := context.Background()

	var sorts [][]Sort
	dirs := []string{"asc", "desc"}
	for _, a := range dirs {
		sorts = append(sorts, []Sort{{"amount", a}}, []Sort{{"due", a}})
		for _, b := range dirs {
			sorts = append(sorts, []Sort{{"status", a}, {"amount", b}})
			for _, c := range dirs {
				sorts = append(sorts, []Sort{{"status", a}, {"amount", b}, {"due", c}})
			}
		}
	}
	for _, by := range sorts {
		name := ""
		for _, e := range by {
			name += e.Field + " " + e.Dir + " "
		}
		t.Run(strings.TrimSpace(name), func(t *testing.T) {
			want := expectOrder(rows, by)
			for _, limit := range []int{5, 1000} {
				var got []string
				spec := QuerySpec{Collection: col.String(), Sort: by, Limit: limit}
				for page := 0; ; page++ {
					if page > len(rows) {
						t.Fatal("pagination does not terminate")
					}
					res, err := tn.Query(ctx, spec)
					if err != nil {
						t.Fatal(err)
					}
					for _, r := range res.Rows {
						got = append(got, decode(t, r)["id"].(string))
					}
					if res.Cursor == nil {
						break
					}
					spec.Cursor = *res.Cursor
				}
				if strings.Join(got, "\n") != strings.Join(want, "\n") {
					t.Fatalf("limit %d: order differs (%d rows, want %d)", limit, len(got), len(want))
				}
			}
		})
	}
}

func TestCursorMustMatchSort(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	col, rows := sortFixture(t, tn)
	ctx := context.Background()
	query := func(by []Sort, cursor string) (QueryResult, error) {
		return tn.Query(ctx, QuerySpec{Collection: col.String(), Sort: by, Limit: 2, Cursor: cursor})
	}
	mixed := []Sort{{"status", "asc"}, {"amount", "desc"}}
	first, err := query(mixed, "")
	if err != nil || first.Cursor == nil {
		t.Fatal(first, err)
	}
	if _, err := query([]Sort{{Field: "status"}, {"amount", "DESC"}}, *first.Cursor); err != nil {
		t.Errorf("the same sort spelled differently: %v", err)
	}
	plain, err := query(nil, "")
	if err != nil || plain.Cursor == nil {
		t.Fatal(plain, err)
	}
	for name, by := range map[string][]Sort{
		"other directions": {{"status", "desc"}, {"amount", "asc"}},
		"one flipped":      {{"status", "asc"}, {"amount", "asc"}},
		"other order":      {{"amount", "desc"}, {"status", "asc"}},
		"other field":      {{"status", "asc"}, {"due", "desc"}},
		"fewer fields":     {{"status", "asc"}},
		"default sort":     nil,
	} {
		if _, err := query(by, *first.Cursor); !errors.Is(err, ErrBadSpec) {
			t.Errorf("%s: want ErrBadSpec, got %v", name, err)
		}
	}
	if _, err := query([]Sort{{"amount", "asc"}}, *plain.Cursor); !errors.Is(err, ErrBadSpec) {
		t.Errorf("default-sort cursor on a field sort: want ErrBadSpec, got %v", err)
	}

	id := rows[0]["id"].(string)
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	amount := []Sort{{"amount", "asc"}}
	for name, body := range map[string]string{
		"scalar":        `5`,
		"null":          `null`,
		"empty object":  `{}`,
		"empty array":   `[]`,
		"not json":      `nope`,
		"text number":   fmt.Sprintf(`["abc",%q]`, id),
		"nested value":  fmt.Sprintf(`[[1],%q]`, id),
		"bad id":        `[1,"nope"]`,
		"null id":       `[1,null]`,
		"object id":     `[1,{}]`,
		"too many":      fmt.Sprintf(`[1,2,%q]`, id),
		"keys no array": `{"s":[["amount","asc"]],"k":7}`,
		"keys missing":  `{"s":[["amount","asc"]]}`,
	} {
		if _, err := query(amount, enc(body)); !errors.Is(err, ErrBadSpec) {
			t.Errorf("%s: want ErrBadSpec, got %v", name, err)
		}
	}
	for name, bad := range map[string]string{
		"null created_at": fmt.Sprintf(`[null,%q]`, id),
		"bad created_at":  fmt.Sprintf(`["soon-ish",%q]`, id),
	} {
		if _, err := query(nil, enc(bad)); !errors.Is(err, ErrBadSpec) {
			t.Errorf("%s: want ErrBadSpec, got %v", name, err)
		}
	}
	if _, err := query(amount, base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})); !errors.Is(err, ErrBadSpec) {
		t.Errorf("not UTF-8: want ErrBadSpec, got %v", err)
	}

	// Cursors handed out by v0.1 are a bare array. They keep working across the upgrade
	// for the sorts v0.1 supported.
	for _, dir := range []string{"asc", "desc"} {
		by := []Sort{{"amount", dir}}
		want := expectOrder(rows, by)
		var last map[string]any
		for _, r := range rows {
			if r["id"] == want[1] {
				last = r
			}
		}
		body, _ := json.Marshal([]any{last["amount"], last["id"]})
		res, err := query(by, enc(string(body)))
		if err != nil || len(res.Rows) != 2 || decode(t, res.Rows[0])["id"] != want[2] {
			t.Errorf("v0.1 cursor, %s: %v %v", dir, res.Rows, err)
		}
	}
	if _, err := query(mixed, enc(fmt.Sprintf(`["a",1,%q]`, id))); !errors.Is(err, ErrBadSpec) {
		t.Errorf("a v0.1 cursor cannot belong to a mixed sort: want ErrBadSpec, got %v", err)
	}
}

func TestMalformedSort(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	for name, body := range map[string]string{
		"not an array":  `{"field":"amount"}`,
		"string":        `"amount"`,
		"entry string":  `["amount"]`,
		"no field":      `[{"dir":"asc"}]`,
		"null field":    `[{"field":null}]`,
		"bad direction": `[{"field":"amount","dir":"sideways"}]`,
		"late bad dir":  `[{"field":"status"},{"field":"amount","dir":"up"}]`,
	} {
		_, err := tn.QueryRaw(context.Background(), raw(fmt.Sprintf(`{"v":1,"collection":%q,"sort":%s}`, sd.Orders, body)))
		if !errors.Is(err, ErrBadSpec) {
			t.Errorf("%s: want ErrBadSpec, got %v", name, err)
		}
	}
	// An explicit null is the same as leaving sort out.
	if _, err := tn.QueryRaw(context.Background(), raw(fmt.Sprintf(`{"v":1,"collection":%q,"sort":null}`, sd.Orders))); err != nil {
		t.Errorf("null sort: %v", err)
	}
}

// The example in the documentation has always sorted by created_at.
func TestSortByMetadata(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	for i, id := range []int{1, 2, 0} { // created_at and updated_at disagree with each other and with the ids
		if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET created_at = timestamptz '2024-01-01 00:00:00.123456Z' + $2 * interval '1 day',
			updated_at = timestamptz '2024-02-01Z' - $2 * interval '1 day' WHERE id = $1`, s.fn("records")), sd.Order[id], i); err != nil {
			t.Fatal(err)
		}
	}
	amounts := func(sorts ...Sort) (out []any) {
		for _, r := range pageAll(t, tn, QuerySpec{Collection: sd.Orders.String(), Sort: sorts, Limit: 1}) {
			out = append(out, r["amount"])
		}
		return out
	}
	for _, tc := range []struct {
		sort []Sort
		want string
	}{
		{[]Sort{{Field: "created_at"}}, "[80 300 120]"},
		{[]Sort{{Field: "created_at", Dir: "desc"}}, "[120 300 80]"},
		{[]Sort{{Field: "updated_at"}}, "[120 300 80]"},
		{[]Sort{{Field: "status"}, {Field: "updated_at", Dir: "desc"}}, "[300 80 120]"},
	} {
		if got := fmt.Sprint(amounts(tc.sort...)); got != tc.want {
			t.Errorf("%v: want %s, got %s", tc.sort, tc.want, got)
		}
	}
}
