package multidb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/google/uuid"
)

func target(id string) json.RawMessage { return raw(fmt.Sprintf(`{"collection":%q}`, id)) }

func TestRelationFieldTarget(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()

	otherDB, err := tn.CreateDatabase(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := tn.CreateCollection(ctx, otherDB.ID, "sibling")
	if err != nil {
		t.Fatal(err)
	}
	foreign := seed(t, s.Tenant("t2"))

	cases := []struct {
		name string
		opts json.RawMessage
		want error
	}{
		{"malformed uuid", target("not-a-uuid"), ErrBadSpec},
		{"empty", target(""), ErrBadSpec},
		{"number", raw(`{"collection":5}`), ErrBadSpec},
		{"options not an object", raw(`["collection"]`), ErrBadSpec},
		{"missing collection", target(uuid.NewString()), ErrNotFound},
		{"other database, same tenant", target(sibling.ID.String()), ErrNotFound},
		{"other tenant", target(foreign.Customers.String()), ErrNotFound},
		{"same database", target(sd.Customers.String()), nil},
		{"itself", target(sd.Orders.String()), nil},
		{"undeclared", nil, nil},
		{"null options", raw(`null`), nil},
		{"null collection", raw(`{"collection":null}`), nil},
	}
	for i, tc := range cases {
		for _, typ := range []FieldType{TypeRelation, TypeRelationMany} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, typ), func(t *testing.T) {
				spec := FieldSpec{Name: fmt.Sprintf("f%d_%s", i, typ), Type: typ, Options: tc.opts}
				if _, err := tn.AddField(ctx, sd.Orders, spec); !errors.Is(err, tc.want) {
					t.Fatalf("add: want %v, got %v", tc.want, err)
				}
				if tc.want == nil {
					return
				}
				f := fieldByName(t, tn, sd.Orders, "customer")
				if err := tn.UpdateField(ctx, f.ID, FieldSpec{Name: "customer", Type: typ, Options: tc.opts}); !errors.Is(err, tc.want) {
					t.Fatalf("update: want %v, got %v", tc.want, err)
				}
			})
		}
	}
	// Only relations give options.collection a meaning.
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "plain", Type: TypeText, Options: target("whatever")}); err != nil {
		t.Errorf("text field with an unrelated option: %v", err)
	}
}

func TestRelationWritesCheckTarget(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	foreign := seed(t, s.Tenant("t2"))
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "watchers", Type: TypeRelationMany, Options: target(sd.Customers.String())}); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "anything", Type: TypeRelation}); err != nil {
		t.Fatal(err)
	}
	good, wrong := sd.Customer[0].String(), sd.Order[1].String()
	cases := []struct {
		name string
		doc  string
		want error
	}{
		{"right target", fmt.Sprintf(`{"customer":%q}`, good), nil},
		{"missing record", fmt.Sprintf(`{"customer":%q}`, uuid.NewString()), ErrNotFound},
		{"record of another collection", fmt.Sprintf(`{"customer":%q}`, wrong), ErrNotFound},
		{"record of another tenant", fmt.Sprintf(`{"customer":%q}`, foreign.Customer[0]), ErrNotFound},
		{"many right", fmt.Sprintf(`{"watchers":[%q,%q,%q]}`, good, sd.Customer[1], good), nil},
		{"many with one wrong", fmt.Sprintf(`{"watchers":[%q,%q]}`, good, wrong), ErrNotFound},
		{"many with one missing", fmt.Sprintf(`{"watchers":[%q,%q]}`, good, uuid.NewString()), ErrNotFound},
		{"many empty", `{"watchers":[]}`, nil},
		{"null clears", `{"customer":null,"watchers":null}`, nil},
		{"undeclared target is not checked", fmt.Sprintf(`{"anything":%q}`, uuid.NewString()), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := count(t, tn, QuerySpec{Collection: sd.Orders.String()})
			_, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"status":"first of the batch"}`), raw(tc.doc)})
			if !errors.Is(err, tc.want) {
				t.Fatalf("insert: want %v, got %v", tc.want, err)
			}
			if after := count(t, tn, QuerySpec{Collection: sd.Orders.String()}); tc.want != nil && after != before {
				t.Fatalf("refused batch wrote %d rows", after-before)
			}
			if err := tn.Update(ctx, sd.Orders, sd.Order[2], raw(tc.doc)); !errors.Is(err, tc.want) {
				t.Fatalf("update: want %v, got %v", tc.want, err)
			}
		})
	}

	// References are checked when written, not held afterwards: deleting the target leaves
	// a dangling id, and unrelated patches to that record still work.
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(fmt.Sprintf(`{"customer":%q}`, good))); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.Delete(ctx, sd.Customers, sd.Customer[:1]); err != nil {
		t.Fatal(err)
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"status":"late"}`)); err != nil {
		t.Errorf("unrelated patch on a record with a dangling reference: %v", err)
	}
}

// Rows written before v0.2, or straight into the table, may point anywhere. Expand must
// not follow them out of the declared collection.
func TestExpandStaysInTargetCollection(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "watchers", Type: TypeRelationMany, Options: target(sd.Customers.String())}); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "anything", Type: TypeRelation}); err != nil {
		t.Fatal(err)
	}
	stray := sd.Order[1]
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET data = data || $2::jsonb WHERE id = $1`, s.fn("records")), sd.Order[0],
		fmt.Sprintf(`{"customer":%q,"watchers":[%q,%q],"anything":%q}`, stray, stray, sd.Customer[1], stray)); err != nil {
		t.Fatal(err)
	}
	expand := func() map[string]any {
		t.Helper()
		res, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Filter: Eq("amount", 120), Expand: []string{"customer", "watchers", "anything"}})
		if err != nil || len(res.Rows) != 1 {
			t.Fatalf("%d rows, %v", len(res.Rows), err)
		}
		return decode(t, res.Rows[0])
	}
	row := expand()
	if row["customer"] != nil {
		t.Errorf("expanded a record of the wrong collection: %v", row["customer"])
	}
	if w, _ := row["watchers"].([]any); len(w) != 1 || w[0].(map[string]any)["id"] != sd.Customer[1].String() {
		t.Errorf("watchers: want only Bob, got %v", row["watchers"])
	}
	if a, _ := row["anything"].(map[string]any); a["id"] != stray.String() {
		t.Errorf("a relation without a declared target expands as in v0.1: %v", row["anything"])
	}

	// v0.1 stored any options. A target that is not a uuid matches nothing and blocks writes.
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s DISABLE TRIGGER USER`, s.fn("fields"))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET options = '{"collection":"customers"}' WHERE name = 'customer'`, s.fn("fields"))); err != nil {
		t.Fatal(err)
	}
	if row := expand(); row["customer"] != nil {
		t.Errorf("malformed target must expand to nothing: %v", row["customer"])
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(fmt.Sprintf(`{"customer":%q}`, sd.Customer[1]))); !errors.Is(err, ErrBadSpec) {
		t.Errorf("write through a malformed target: want ErrBadSpec, got %v", err)
	}
	if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"status":"fine"}`)); err != nil {
		t.Errorf("write that does not touch the relation: %v", err)
	}
}

func TestRelationManyRejectsNullElements(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	if _, err := tn.AddField(ctx, sd.Orders, FieldSpec{Name: "many", Type: TypeRelationMany}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{`[null]`, fmt.Sprintf(`[%q,null]`, sd.Customer[0]), `[5]`, `[["x"]]`} {
		if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(`{"many":` + v + `}`)}); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("insert %s: want ErrTypeMismatch, got %v", v, err)
		}
		if err := tn.Update(ctx, sd.Orders, sd.Order[0], raw(`{"many":`+v+`}`)); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("update %s: want ErrTypeMismatch, got %v", v, err)
		}
	}
	// v0.1 let them in. Reading such a record still works.
	if _, err := s.admin.Exec(ctx, fmt.Sprintf(`UPDATE %s SET data = data || $2::jsonb WHERE id = $1`, s.fn("records")),
		sd.Order[0], fmt.Sprintf(`{"many":[null,"junk",%q]}`, sd.Customer[1])); err != nil {
		t.Fatal(err)
	}
	res, err := tn.Query(ctx, QuerySpec{Collection: sd.Orders.String(), Filter: Eq("amount", 120), Expand: []string{"many"}})
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("expanding old junk: %v", err)
	}
	if many := decode(t, res.Rows[0])["many"].([]any); len(many) != 1 || many[0].(map[string]any)["name"] != "Bob" {
		t.Errorf("expanded: %v", many)
	}
}

func TestExpandKeepsTheStoredOrder(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	ctx := context.Background()
	hub, targets := fanout(t, tn, 0, 40, 1)
	rand.Shuffle(len(targets), func(i, j int) { targets[i], targets[j] = targets[j], targets[i] })
	list, _ := json.Marshal(append(targets, targets[0])) // a repeated id is expanded once, as in v0.1
	if _, err := tn.Insert(ctx, hub, []json.RawMessage{raw(`{"many":` + string(list) + `}`)}); err != nil {
		t.Fatal(err)
	}
	res, err := tn.Query(ctx, QuerySpec{Collection: hub.String(), Expand: []string{"many"}})
	if err != nil {
		t.Fatal(err)
	}
	many := decode(t, res.Rows[0])["many"].([]any)
	if len(many) != len(targets) {
		t.Fatalf("%d targets", len(many))
	}
	for i, m := range many {
		if m.(map[string]any)["id"] != targets[i].String() {
			t.Fatalf("position %d is out of order", i)
		}
	}
}

// A rename that says nothing about options must not switch the target check off.
func TestUpdateFieldKeepsOptions(t *testing.T) {
	s := testStore(t)
	tn := s.Tenant("t1")
	sd := seed(t, tn)
	ctx := context.Background()
	f := fieldByName(t, tn, sd.Orders, "customer")
	if err := tn.UpdateField(ctx, f.ID, FieldSpec{Name: "client", Type: TypeRelation}); err != nil {
		t.Fatal(err)
	}
	if got := fieldByName(t, tn, sd.Orders, "client"); string(got.Options) != string(f.Options) {
		t.Fatalf("options %s became %s", f.Options, got.Options)
	}
	if _, err := tn.Insert(ctx, sd.Orders, []json.RawMessage{raw(fmt.Sprintf(`{"client":%q}`, sd.Order[0]))}); !errors.Is(err, ErrNotFound) {
		t.Errorf("target no longer enforced: %v", err)
	}
	// The target may be gone by now; that is no reason to refuse a rename.
	if err := tn.DeleteCollection(ctx, sd.Customers); err != nil {
		t.Fatal(err)
	}
	if err := tn.UpdateField(ctx, f.ID, FieldSpec{Name: "buyer", Type: TypeRelation}); err != nil {
		t.Errorf("rename with a dangling target: %v", err)
	}
	if err := tn.UpdateField(ctx, f.ID, FieldSpec{Name: "buyer", Type: TypeRelation, Options: raw(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if got := fieldByName(t, tn, sd.Orders, "buyer"); string(got.Options) != `{}` {
		t.Errorf("explicit options replace the old ones: %s", got.Options)
	}
}
