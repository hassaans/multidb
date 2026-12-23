package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hassaans/multidb/internal/pgtest"
)

// asTenant runs fn like a caller without a Go side: the query role, a tenant, nothing else.
func asTenant(t *testing.T, tenant string, fn func(pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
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
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// detail asserts the machine-readable part of an error and returns it.
func detail(t *testing.T, err, kind error, resource string) *Error {
	t.Helper()
	var e *Error
	if !errors.Is(err, kind) || !errors.As(err, &e) {
		t.Fatalf("want %v (%s), got %v", kind, resource, err)
	}
	if e.Detail.Resource != resource || e.Code == "" {
		t.Fatalf("want resource %q, got %+v", resource, e)
	}
	return e
}

// fanout is a collection "hubs" whose records each point at refs records of "targets".
func fanout(t *testing.T, tn *Tenant, hubs, refs, targetBytes int) (hub uuid.UUID, targets []uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	db, err := tn.CreateDatabase(ctx, "fanout")
	if err != nil {
		t.Fatal(err)
	}
	tc, err := tn.CreateCollection(ctx, db.ID, "targets")
	if err != nil {
		t.Fatal(err)
	}
	hc, err := tn.CreateCollection(ctx, db.ID, "hubs")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		c uuid.UUID
		f FieldSpec
	}{
		{tc.ID, FieldSpec{Name: "n", Type: TypeNumber}}, {tc.ID, FieldSpec{Name: "body", Type: TypeText}},
		{hc.ID, FieldSpec{Name: "n", Type: TypeNumber}},
		{hc.ID, FieldSpec{Name: "one", Type: TypeRelation, Options: target(tc.ID.String())}},
		{hc.ID, FieldSpec{Name: "many", Type: TypeRelationMany, Options: target(tc.ID.String())}},
	} {
		if _, err := tn.AddField(ctx, f.c, f.f); err != nil {
			t.Fatal(err)
		}
	}
	docs := make([]json.RawMessage, refs)
	for i := range docs {
		docs[i] = raw(fmt.Sprintf(`{"n":%d,"body":%q}`, i, strings.Repeat("b", targetBytes)))
	}
	if targets, err = tn.Insert(ctx, tc.ID, docs); err != nil {
		t.Fatal(err)
	}
	many, _ := json.Marshal(targets)
	docs = make([]json.RawMessage, hubs)
	for i := range docs {
		docs[i] = raw(fmt.Sprintf(`{"n":%d,"one":%q,"many":%s}`, i, targets[0], many))
	}
	if _, err := tn.Insert(ctx, hc.ID, docs); err != nil {
		t.Fatal(err)
	}
	return hc.ID, targets
}

// A small database can describe an enormous answer: every row may expand the same targets.
func TestExpandIsCapped(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	ctx := context.Background()
	hub, _ := fanout(t, tn, 6, 100, 10)
	spec := QuerySpec{Collection: hub.String(), Expand: []string{"many"}}

	_, err := tn.Query(ctx, spec) // 600 references, the default cap is 500
	if e := detail(t, err, ErrLimitExceeded, "expand_targets"); e.Detail.Max != 500 || e.Detail.Used <= 500 {
		t.Errorf("limits: %+v", e)
	}
	spec.Limit = 5
	res, err := tn.Query(ctx, spec) // exactly 500: the row that only announces the next page is free
	if err != nil || len(res.Rows) != 5 || res.Cursor == nil {
		t.Fatalf("500 references: %d rows, %v", len(res.Rows), err)
	}
	// Naming a relation twice, or through a path, neither repeats the work nor counts twice.
	spec.Expand = []string{"many", "many", "many.x", "many"}
	if res, err = tn.Query(ctx, spec); err != nil {
		t.Fatalf("duplicate expand entries: %v", err)
	}
	if got := decode(t, res.Rows[0])["many"].([]any); len(got) != 100 {
		t.Fatalf("expanded %d targets", len(got))
	}
	spec.Expand = []string{"many", "one"}
	_, err = tn.Query(ctx, spec) // both fields count
	_ = detail(t, err, ErrLimitExceeded, "expand_targets")

	small, err := Open(ctx, pgtest.AppDSN(t), WithSchema(s.schema), WithMaxExpandIDs(10))
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	_, err = small.Tenant("t1").Query(ctx, QuerySpec{Collection: hub.String(), Expand: []string{"many"}, Limit: 1})
	if e := detail(t, err, ErrLimitExceeded, "expand_targets"); e.Detail.Max != 10 || e.Detail.Used != 100 {
		t.Errorf("WithMaxExpandIDs: %+v", e)
	}
}

func TestResponseBytesAreCapped(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	ctx := context.Background()
	hub, targets := fanout(t, tn, 50, 10, 60_000)

	// 50 rows with 10 targets of 60 kB each would be 30 MB. The default cap is 4 MiB.
	_, err := tn.Query(ctx, QuerySpec{Collection: hub.String(), Expand: []string{"many"}})
	e := detail(t, err, ErrLimitExceeded, "response_bytes")
	if e.Detail.Max != 4<<20 {
		t.Errorf("default cap: %+v", e)
	}
	// It stops at the row that crosses the line instead of adding up the other 25 MB.
	if e.Detail.Used <= e.Detail.Max || e.Detail.Used > e.Detail.Max+700_000 {
		t.Errorf("the page was measured past the cap: %+v", e)
	}
	if res, err := tn.Query(ctx, QuerySpec{Collection: hub.String(), Expand: []string{"many"}, Limit: 5}); err != nil || len(res.Rows) != 5 {
		t.Fatalf("a page below the cap: %v", err)
	}

	// The cap is on the whole answer as sent, so both sides of the line are checked in SQL.
	size := func(limit int, spec string) (n int, err error) {
		err = asTenant(t, "t1", func(tx pgx.Tx) error {
			if limit > 0 {
				if _, err := tx.Exec(ctx, `SELECT set_config('multidb.max_response_bytes', $1, true)`, fmt.Sprint(limit)); err != nil {
					t.Fatal(err)
				}
			}
			return tx.QueryRow(ctx, fmt.Sprintf(`SELECT octet_length(%s($1::jsonb)::text)`, s.fn("query")), spec).Scan(&n)
		})
		return n, wrap(err)
	}
	targetsID := collectionOf(t, s, targets[0])
	for name, spec := range map[string]string{
		"rows":       fmt.Sprintf(`{"v":1,"collection":%q}`, targetsID),
		"expand":     fmt.Sprintf(`{"v":1,"collection":%q,"expand":["many","one"],"limit":3}`, hub),
		"aggregates": fmt.Sprintf(`{"v":1,"collection":%q,"groupBy":["body","n"],"aggregate":{"m":{"max":"body"}}}`, targetsID),
	} {
		full, err := size(0, spec)
		if err != nil || full < 100_000 {
			t.Fatalf("%s: %d bytes, %v", name, full, err)
		}
		const slack = 8 // "ms" may have more digits the next time
		if _, err := size(full+slack, spec); err != nil {
			t.Errorf("%s: %d bytes refused at a cap of %d: %v", name, full, full+slack, err)
		}
		_, err = size(full-slack, spec)
		if e := detail(t, err, ErrLimitExceeded, "response_bytes"); e.Detail.Max != int64(full-slack) || e.Detail.Used <= e.Detail.Max {
			t.Errorf("%s: %+v", name, e)
		}
	}

	small, err := Open(ctx, pgtest.AppDSN(t), WithSchema(s.schema), WithMaxResponseBytes(1000))
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	_, err = small.Tenant("t1").Query(ctx, QuerySpec{Collection: targetsID.String(), Limit: 1})
	if e := detail(t, err, ErrLimitExceeded, "response_bytes"); e.Detail.Max != 1000 {
		t.Errorf("WithMaxResponseBytes: %+v", e)
	}
}

func collectionOf(t *testing.T, s *Store, record uuid.UUID) (id uuid.UUID) {
	t.Helper()
	if err := s.admin.QueryRow(context.Background(), fmt.Sprintf(`SELECT collection_id FROM %s WHERE id = $1`, s.fn("records")), record).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAggregateSaysWhenItIsCut(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	for limit, want := range map[int]bool{1: true, 2: false, 3: false} { // there are two statuses
		res, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), GroupBy: []string{"status"}, Limit: limit})
		if err != nil || res.Truncated != want || len(res.Rows) != min(limit, 2) {
			t.Errorf("limit %d: truncated=%v with %d rows, %v", limit, res.Truncated, len(res.Rows), err)
		}
	}
}

// Whatever a client sends, the answer is one of the documented errors: RPC callers have no
// Go side to translate a raw one, and in Go a raw one becomes an HTTP 500.
func TestBadInputIsATypedError(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	for _, f := range []FieldSpec{{Name: "due", Type: TypeDate}, {Name: "at", Type: TypeDatetime}, {Name: "many", Type: TypeRelationMany}} {
		if _, err := tn.AddField(ctx, sd.Orders, f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(fmt.Sprintf(`{"due":"2024-01-01","at":"2024-01-01T00:00:00Z","many":[%q],"tags":{"a":1}}`, sd.Order[0]))}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, pgtest.AppDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	// run queries like an RPC caller does and insists on an MD0xx code.
	run := func(rest string) error {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', 't1', true)`); err != nil {
			t.Fatal(err)
		}
		spec := fmt.Sprintf(`{"v":1,"collection":%q%s}`, sd.Orders, rest)
		_, err = tx.Exec(ctx, fmt.Sprintf(`SELECT %s($1::jsonb)`, s.fn("query")), spec)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && !strings.HasPrefix(pgErr.Code, "MD") {
			t.Errorf("%s: raw error %s %s", rest, pgErr.Code, pgErr.Message)
		}
		return wrap(err)
	}
	nested := func(n int) string {
		return `,"filter":` + strings.Repeat(`{"$not":`, n-1) + `{"status":"open"}` + strings.Repeat(`}`, n-1)
	}
	for _, tc := range []struct {
		rest string
		want error
	}{
		// Values that are not of the field's type.
		{`,"filter":{"amount":"abc"}`, ErrTypeMismatch},
		{`,"filter":{"amount":{"$gt":"abc"}}`, ErrTypeMismatch},
		{`,"filter":{"amount":{"$in":[1,"x"]}}`, ErrTypeMismatch},
		{`,"filter":{"amount":[1]}`, ErrTypeMismatch},
		{`,"filter":{"paid":"maybe"}`, ErrTypeMismatch},
		{`,"filter":{"due":"2024-13-45"}`, ErrTypeMismatch},
		{`,"filter":{"due":"soon"}`, ErrTypeMismatch},
		{`,"filter":{"at":{"$lt":"99999999-01-01"}}`, ErrTypeMismatch},
		{`,"filter":{"$or":[{"$not":{"amount":"abc"}}]}`, ErrTypeMismatch},
		// Operators the type does not have.
		{`,"filter":{"tags":{"$in":["a"]}}`, ErrTypeMismatch},
		{`,"filter":{"many":{"$nin":["a"]}}`, ErrTypeMismatch},
		{`,"filter":{"paid":{"$gt":true}}`, ErrTypeMismatch},
		{`,"filter":{"tags":{"$lt":1}}`, ErrTypeMismatch},
		{`,"filter":{"amount":{"$startsWith":"1"}}`, ErrTypeMismatch},
		{`,"filter":{"amount":{"$contains":"1"}}`, ErrTypeMismatch},
		{`,"filter":{"status":{"$contains":["a"]}}`, ErrTypeMismatch},
		{`,"aggregate":{"m":{"min":"paid"}}`, ErrTypeMismatch},
		{`,"aggregate":{"m":{"max":"tags"}}`, ErrTypeMismatch},
		{`,"aggregate":{"m":{"max":"many"}}`, ErrTypeMismatch},
		// Shapes.
		{`,"filter":{"$and":[]}`, ErrBadSpec},
		{`,"filter":{"$or":[]}`, ErrBadSpec},
		{`,"filter":{"$or":[{"$and":[]}]}`, ErrBadSpec},
		{`,"filter":{"$or":[1]}`, ErrBadSpec},
		{`,"filter":{"$not":[]}`, ErrBadSpec},
		{`,"filter":{"amount":{}}`, ErrBadSpec},
		{`,"filter":{"amount":{"$exists":"yes"}}`, ErrBadSpec},
		{`,"filter":{"amount":{"$exists":null}}`, ErrBadSpec},
		{`,"filter":{"amount":{"$in":5}}`, ErrBadSpec},
		{`,"filter":[]`, ErrBadSpec},
		{nested(33), ErrBadSpec},
		{nested(2000), ErrBadSpec},
		{`,"expand":"customer"`, ErrBadSpec},
		{`,"expand":{"a":1}`, ErrBadSpec},
		{`,"expand":[1]`, ErrBadSpec},
		{`,"expand":[null]`, ErrBadSpec},
		{`,"groupBy":"status"`, ErrBadSpec},
		{`,"groupBy":[["status"]]`, ErrBadSpec},
		{`,"groupBy":[],"aggregate":{}`, ErrBadSpec},
		{`,"aggregate":[]`, ErrBadSpec},
		{`,"aggregate":{"m":"sum"}`, ErrBadSpec},
		{`,"aggregate":{"m":{}}`, ErrBadSpec},
		{`,"aggregate":{"m":{"sum":null}}`, ErrBadSpec},
		{`,"aggregate":{"m":{"sum":["amount"]}}`, ErrBadSpec},
		{`,"aggregate":{"":{"count":"*"}}`, ErrBadSpec},
		{`,"aggregate":{"` + strings.Repeat("x", 64) + `":{"count":"*"}}`, ErrBadSpec},
		{`,"limit":1.5`, ErrBadSpec},
		{`,"limit":"ten"`, ErrBadSpec},
		{`,"limit":[10]`, ErrBadSpec},
		{`,"limit":true`, ErrBadSpec},
		{`,"v":"one"`, ErrBadSpec},
		{`,"v":99999999999999`, ErrBadSpec},
		{`,"v":{}`, ErrBadSpec},
		{`,"sort":["amount"]`, ErrBadSpec},
		{`,"cursor":5`, ErrBadSpec},
		{`,"limit":99999999999999`, ErrLimitExceeded},
		{`,"limit":-1`, ErrLimitExceeded},
	} {
		if err := run(tc.rest); !errors.Is(err, tc.want) {
			t.Errorf("%.80s: want %v, got %v", tc.rest, tc.want, err)
		}
	}
	for _, good := range []string{
		`,"filter":{}`, `,"filter":{"$and":[{}]}`, nested(32), `,"filter":{"amount":"120"}`, `,"filter":{"amount":{"$in":[]}}`,
		`,"filter":{"amount":{"$ne":null}}`, `,"filter":{"many":{"$eq":["x"]}}`, `,"filter":{"tags":{"$contains":{"a":1}}}`,
		`,"limit":10.0`, `,"limit":"10"`, `,"limit":null`, `,"sort":null,"expand":null,"groupBy":null,"aggregate":null`,
		`,"aggregate":{"m":{"countDistinct":"tags"},"n":{"min":"customer"}}`, `,"groupBy":["status","status"]`,
	} {
		if err := run(good); err != nil {
			t.Errorf("%.80s: %v", good, err)
		}
	}

	// Every operator on every type with every kind of value: some fail, none with a raw code.
	values := []string{`null`, `true`, `0`, `-1.5e400`, `""`, `"x"`, `"2024-01-01"`, `"infinity"`, `"NaN"`, `[]`, `["x",null,1]`, `{}`, `{"a":[]}`,
		fmt.Sprintf("%q", sd.Order[0])}
	for _, field := range []string{"status", "amount", "paid", "due", "at", "tags", "customer", "many"} {
		for _, v := range values {
			_ = run(fmt.Sprintf(`,"filter":{%q:%s}`, field, v))
			for _, op := range Operators {
				_ = run(fmt.Sprintf(`,"filter":{%q:{%q:%s}}`, field, op, v))
			}
		}
		for _, fn := range []string{"sum", "avg", "min", "max", "count", "countDistinct"} {
			_ = run(fmt.Sprintf(`,"aggregate":{"m":{%q:%q}},"groupBy":[%q]`, fn, field, field))
		}
		_ = run(fmt.Sprintf(`,"sort":[{"field":%q}],"expand":[%q]`, field, field))
	}

	// Records keep values of a former type; reading them as the new one is a mismatch too.
	if err := tn.UpdateField(ctx, fieldByName(t, tn, sd.Orders, "status").ID, FieldSpec{Name: "status", Type: TypeNumber}); err != nil {
		t.Fatal(err)
	}
	if err := run(`,"filter":{"status":{"$gt":5}}`); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("stored values of another type: %v", err)
	}
	// And what is not even JSON.
	if _, err := tn.QueryRaw(ctx, raw(`{"v":1,`)); !errors.Is(err, ErrBadSpec) {
		t.Errorf("broken spec: %v", err)
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"a"`)); !errors.Is(err, ErrBadSpec) {
		t.Errorf("broken patch: %v", err)
	}
	if _, err := tn.QueryRaw(ctx, raw(fmt.Sprintf(`{"v":1,"collection":%q,"filter":%s1%s}`, sd.Orders, strings.Repeat(`{"$not":`, 60_000), strings.Repeat(`}`, 60_000)))); !errors.Is(err, ErrBadSpec) {
		t.Errorf("nested past Postgres' own limit: %v", err)
	}
	if _, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Filter: Eq("customer", "a\x00b")}); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("NUL in a value: %v", err)
	}
}

// What Postgres says about a bad value quotes the value. It must not travel in our errors.
func TestPostgresDataErrorsAreNotEchoed(t *testing.T) {
	for _, code := range []string{"22P02", "22007", "22008", "22003", "22023", "22P05"} {
		err := wrap(&pgconn.PgError{Code: code, Message: `invalid input syntax for type numeric: "s3cret"`, Detail: `s3cret`})
		var e *Error
		if !errors.Is(err, ErrTypeMismatch) || !errors.As(err, &e) || e.Code != code || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", code, err)
		}
	}
}

// Callers read fields, not messages.
func TestErrorsAreMachineReadable(t *testing.T) {
	s := testStore(t, WithMaxLimit(100), WithMaxGroups(1), WithMaxIndexes(1))
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	c := sd.Orders.String()
	query := func(q QuerySpec) error { _, err := tn.Query(ctx, q); return err }
	insert := func(doc string) error { _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(doc)}); return err }
	mustIndex(t, tn, sd.Orders, "status")

	setQuota(t, s, "t1", sd.Database, `{"max_records":5}`)
	records := insert(`{}`)
	used := stats(t, tn, sd.Database).Bytes
	setQuota(t, s, "t1", sd.Database, fmt.Sprintf(`{"max_bytes":%d}`, used+1))
	bytes := insert(`{"status":"more"}`)
	setQuota(t, s, "t1", sd.Database, `{"max_record_bytes":10}`)
	record := insert(`{"a":1}`)
	if !errors.Is(record, ErrUnknownField) {
		t.Fatalf("unknown fields are reported before sizes: %v", record)
	}
	record = insert(`{"status":"0123456789"}`)
	setQuota(t, s, "t1", sd.Database, `{}`)

	_, index := tn.CreateIndex(ctx, sd.Orders, "amount")
	_, noCollection := tn.Insert(ctx, uuid.New(), []json.RawMessage{raw(`{}`)})
	_, noRecord := tn.Get(ctx, sd.Orders, uuid.New())
	_, noDatabase := tn.DatabaseStats(ctx, uuid.New())
	for _, tc := range []struct {
		what string
		err  error
		want Error
	}{
		{"records", records, Error{Kind: ErrQuota, Code: "MD005", Detail: ErrorDetail{Resource: "records", Max: 5, Used: 5}}},
		{"bytes", bytes, Error{Kind: ErrQuota, Code: "MD005", Detail: ErrorDetail{Resource: "bytes", Max: used + 1, Used: used}}},
		{"record_bytes", record, Error{Kind: ErrLimitExceeded, Code: "MD004", Detail: ErrorDetail{Resource: "record_bytes", Max: 10, Used: int64(len(`{"status": "0123456789"}`))}}},
		{"rows", query(QuerySpec{Collection: c, Limit: 101}), Error{Kind: ErrLimitExceeded, Code: "MD004", Detail: ErrorDetail{Resource: "rows", Max: 100, Used: 101}}},
		{"groups", query(QuerySpec{Collection: c, GroupBy: []string{"status"}}), Error{Kind: ErrLimitExceeded, Code: "MD004", Detail: ErrorDetail{Resource: "groups", Max: 1, Used: 2}}},
		{"indexes", index, Error{Kind: ErrLimitExceeded, Code: "MD004", Detail: ErrorDetail{Resource: "indexes", Max: 1, Used: 1}}},
		{"collection", noCollection, Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "collection"}}},
		{"record", noRecord, Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "record"}}},
		{"record, update", tn.Update(ctx, sd.Orders, uuid.New(), raw(`{}`)), Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "record"}}},
		{"database", noDatabase, Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "database"}}},
		{"field", tn.DeleteField(ctx, uuid.New()), Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "field"}}},
		{"index", tn.DropIndex(ctx, sd.Orders, "amount"), Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "index", Field: "amount"}}},
		{"relation", insert(fmt.Sprintf(`{"customer":%q}`, sd.Order[0])), Error{Kind: ErrNotFound, Code: "MD006", Detail: ErrorDetail{Resource: "relation_target", Field: "customer"}}},
		{"type", insert(`{"amount":"x"}`), Error{Kind: ErrTypeMismatch, Code: "MD003", Detail: ErrorDetail{Field: "amount"}}},
		{"unknown", insert(`{"nope":"x"}`), Error{Kind: ErrUnknownField, Code: "MD001", Detail: ErrorDetail{Field: "nope"}}},
	} {
		var e *Error
		if !errors.As(tc.err, &e) {
			t.Errorf("%s: not an *Error: %v", tc.what, tc.err)
			continue
		}
		got := *e
		got.Message = ""
		if got != tc.want || e.Message == "" {
			t.Errorf("%s:\nwant %+v\ngot  %+v (%s)", tc.what, tc.want, got, e.Message)
		}
	}

	// A parent that is missing or was deleted at the same moment: which one is not said.
	_, orphan := tn.CreateCollection(ctx, uuid.New(), "c")
	var e *Error
	if !errors.As(orphan, &e) || !errors.Is(orphan, ErrNotFound) || e.Code != "23503" || e.Detail != (ErrorDetail{}) {
		t.Errorf("missing parent: %+v", orphan)
	}
	if err := wrap(&pgconn.PgError{Code: "57014"}); detail(t, err, ErrLimitExceeded, "statement_timeout").Code != "57014" {
		t.Errorf("timeout: %v", err)
	}
	if err := wrap(&pgconn.PgError{Code: "54000", Message: "index row size 4000 exceeds btree version 4 maximum 2704"}); detail(t, err, ErrLimitExceeded, "indexed_value").Code != "54000" {
		t.Errorf("indexed value: %v", err)
	}
}
