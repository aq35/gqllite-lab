package gqllite_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// 小さなスキーマで、エンジン単体の振る舞い（Batch の契約違反・panic・DeriveRow・起動時検証）を確かめる。

type item struct {
	ID     int64   `db:"id"`
	Tenant string  `db:"tenant_id"`
	Name   string  `db:"name"`
	Price  int     `db:"price"`
	Note   *string `db:"note"`
	NoTag  string
}

var (
	itemID     = gqllite.Col(func(i *item) *int64 { return &i.ID })
	itemTenant = gqllite.Col(func(i *item) *string { return &i.Tenant })
	itemName   = gqllite.Col(func(i *item) *string { return &i.Name })
	itemPrice  = gqllite.Col(func(i *item) *int { return &i.Price })
	itemNote   = gqllite.Col(func(i *item) **string { return &i.Note })
)

const itemSDL = `
type Query {
  item(id: ID!): Item
  items(first: Int, after: String): ItemConnection!
}
type Item {
  id: ID!
  name: String!
  label: String
  tax: Int
  boom: String
  sneaky: String
}
type ItemConnection { nodes: [Item!]! pageInfo: PageInfo! }
type PageInfo { hasNextPage: Boolean! endCursor: String }
`

func itemRows() map[string][]map[string]any {
	return map[string][]map[string]any{"items": {
		{"id": int64(1), "tenant_id": "t1", "name": "apple", "price": int64(100), "note": "fresh"},
		{"id": int64(2), "tenant_id": "t1", "name": "pear", "price": int64(250), "note": nil},
		{"id": int64(3), "tenant_id": "t2", "name": "other", "price": int64(1), "note": nil},
	}}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func itemEngine(t *testing.T, leak func(req gqllite.BatchRequest[string]) map[string]string) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(itemSDL)
	if err != nil {
		t.Fatal(err)
	}
	items := gqllite.NewTable(r, "items", itemID, itemTenant)
	label := gqllite.Batch("labels", itemName,
		func(_ context.Context, req gqllite.BatchRequest[string]) (gqllite.BatchResult[string, string], error) {
			return gqllite.BatchResult[string, string]{Values: leak(req)}, nil
		})
	tax := gqllite.DeriveRow([]gqllite.Input[item]{itemPrice}, func(row gqllite.Row[item]) (*int, error) {
		p, err := gqllite.Get(row, itemPrice)
		if err != nil {
			return nil, err
		}
		v := p / 10
		return &v, nil
	})
	sneaky := gqllite.DeriveRow([]gqllite.Input[item]{itemPrice}, func(row gqllite.Row[item]) (*string, error) {
		return gqllite.Get(row, itemNote) // 宣言していない入力
	})
	boom := gqllite.Derive1(itemName, func(string) *string { panic("boom") })

	o := gqllite.Bind(r, "Item", items)
	o.Field("id", itemID)
	o.Field("name", itemName)
	o.Field("label", label)
	o.Field("tax", tax)
	o.Field("boom", boom)
	o.Field("sneaky", sneaky)
	r.Query().Field("item", gqllite.Lookup(items, itemID, "id"))
	r.Query().Field("items", gqllite.List(items, gqllite.OrderBy(itemID.Asc())))

	eng, err := gqllite.New(r, sqlrepo.NewMemory(itemRows()), gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

var p1 = &gqllite.Principal{Subject: "u", TenantID: "t1"}

func TestBatchUnrequestedKeysAreDropped(t *testing.T) {
	eng := itemEngine(t, func(req gqllite.BatchRequest[string]) map[string]string {
		out := map[string]string{"other": "LEAKED"} // 別テナントの行のキー
		for _, k := range req.Keys {
			out[k] = strings.ToUpper(k)
		}
		return out
	})
	rec := gqltest.Record(eng)
	r := gqltest.Do(t, eng, p1, `{ items { nodes { name label } } }`, nil)
	if len(r.Errors) > 0 || strings.Contains(string(r.Raw), "LEAKED") {
		t.Fatalf("unexpected: %s", r.Raw)
	}
	if got := r.At("items", "nodes", 1, "label"); got != "PEAR" {
		t.Errorf("label = %v", got)
	}
	b := rec.Batches()
	if len(b) != 1 || len(b[0].Keys) != 2 || len(b[0].Returned) != 3 {
		t.Errorf("batch events = %+v", b)
	}
}

func TestDeriveRowAndPanics(t *testing.T) {
	eng := itemEngine(t, func(gqllite.BatchRequest[string]) map[string]string { return nil })
	r := gqltest.Do(t, eng, p1, `{ item(id: 2) { tax label boom sneaky } }`, nil)
	if got := r.At("item", "tax"); got != float64(25) {
		t.Errorf("tax = %v", got)
	}
	if got := r.At("item", "label"); got != nil {
		t.Errorf("label = %v (no result should be null)", got)
	}
	got := map[string]string{}
	for _, e := range r.Errors {
		got[e.PathString()] = e.Code()
	}
	want := map[string]string{"item.boom": "INTERNAL_SERVER_ERROR", "item.sneaky": "UNDECLARED_INPUT"}
	if len(got) != len(want) || got["item.boom"] != want["item.boom"] || got["item.sneaky"] != want["item.sneaky"] {
		t.Errorf("errors = %v, want %v", got, want)
	}
}

func TestLookupIntKeyFromVariable(t *testing.T) {
	eng := itemEngine(t, func(gqllite.BatchRequest[string]) map[string]string { return nil })
	r := gqltest.Do(t, eng, p1, `query($id: ID!) { item(id: $id) { name } }`, map[string]any{"id": "1"})
	if r.At("item", "name") != "apple" {
		t.Errorf("got %s", r.Raw)
	}
	r = gqltest.Do(t, eng, p1, `{ item(id: 3) { name } }`, nil) // 別テナント
	if r.At("item") != nil || len(r.Errors) > 0 {
		t.Errorf("got %s", r.Raw)
	}
}

// ==== 起動時の検証 ====

func TestRegistryValidation(t *testing.T) {
	type bad struct {
		ID     int64  `db:"id"`
		Tenant string `db:"tenant_id"`
		Name   string `db:"name"`
		NoTag  string
		Count  int    `db:"count"`
		Status string `db:"status"`
	}
	badID := gqllite.Col(func(b *bad) *int64 { return &b.ID })
	badTenant := gqllite.Col(func(b *bad) *string { return &b.Tenant })
	sdl := `
type Query { bad(id: ID!): Bad! unbound: Int }
type Bad {
  id: ID!
  name: Int
  noTag: String
  count: String!
  maybe: String!
  secret: String!
  missing: String
}
type Stray { x: Int }
`
	r, err := gqllite.NewRegistry(sdl)
	if err != nil {
		t.Fatal(err)
	}
	tbl := gqllite.NewTable(r, "bad", badID, badTenant)
	o := gqllite.Bind(r, "Bad", tbl)
	o.Field("id", badID)
	o.Field("name", gqllite.Col(func(b *bad) *string { return &b.Name }))
	o.Field("noTag", gqllite.Col(func(b *bad) *string { return &b.NoTag }))
	o.Field("count", gqllite.Col(func(b *bad) *int { return &b.Count }))
	o.Field("maybe", gqllite.Batch("m", badID, func(context.Context, gqllite.BatchRequest[int64]) (gqllite.BatchResult[int64, string], error) {
		return gqllite.BatchResult[int64, string]{}, nil
	}))
	o.Field("secret", gqllite.Col(func(b *bad) *string { return &b.Status }), gqllite.RequireRole("ADMIN"))
	o.Field("notInSchema", badID)
	r.Query().Field("bad", gqllite.Lookup(tbl, badID, "id"))

	_, err = gqllite.New(r, sqlrepo.NewMemory(nil), gqllite.DefaultConfig(), quiet())
	if err == nil {
		t.Fatal("expected validation errors")
	}
	msg := err.Error()
	for _, want := range []string{
		"Bad.name: Go type string cannot be returned as Int",
		"NoTag has no db tag",
		"Bad.count: Go type int cannot be returned as String",
		"Bad.maybe: gqllite.Maybe[string] may have no result",
		"Bad.secret: RequireRole is only allowed on nullable fields",
		"Bad.missing has no binding",
		"Bad.notInSchema is bound but not in the schema",
		"Query.unbound has no binding",
		"Query.bad: Lookup must return a nullable Bad",
		"object type Stray has no Bind",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}
}

func TestNoMutations(t *testing.T) {
	r, err := gqllite.NewRegistry(`type Query { x: Int } type Mutation { y: Int }`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = gqllite.New(r, sqlrepo.NewMemory(nil), gqllite.DefaultConfig(), quiet())
	if err == nil || !strings.Contains(err.Error(), "Mutation/Subscription are not supported") {
		t.Errorf("err = %v", err)
	}
}

func TestColSelectorMustReturnAField(t *testing.T) {
	var outside int64
	c := gqllite.Col(func(*item) *int64 { return &outside })
	r, _ := gqllite.NewRegistry(`type Query { x: Int }`)
	gqllite.NewTable(r, "items", c, itemTenant)
	_, err := gqllite.New(r, sqlrepo.NewMemory(nil), gqllite.DefaultConfig(), quiet())
	if err == nil || !strings.Contains(err.Error(), "does not return the address of a struct field") {
		t.Errorf("err = %v", err)
	}
}

type fakeInspector map[string]map[string]sqlrepo.ColumnInfo

func (f fakeInspector) TableColumns(_ context.Context, table string) (map[string]sqlrepo.ColumnInfo, error) {
	return f[table], nil
}

func TestVerifyDatabase(t *testing.T) {
	eng := itemEngine(t, func(gqllite.BatchRequest[string]) map[string]string { return nil })
	ok := fakeInspector{"items": {
		"id": {Name: "id"}, "tenant_id": {Name: "tenant_id"}, "name": {Name: "name"},
		"price": {Name: "price"}, "note": {Name: "note", Nullable: true},
	}}
	if w, err := eng.VerifyDatabase(context.Background(), ok); err != nil || len(w) != 0 {
		t.Errorf("clean: %v %v", w, err)
	}
	// note は宣言された入力ではない（sneaky が Get で読もうとするだけ）ので、取得もせず照合もしない
	bad := fakeInspector{"items": {
		"id": {Name: "id"}, "tenant_id": {Name: "tenant_id"}, "name": {Name: "name", Nullable: true},
	}}
	w, err := eng.VerifyDatabase(context.Background(), bad)
	if err == nil || !strings.Contains(err.Error(), "column items.price does not exist") || strings.Contains(err.Error(), "note") {
		t.Errorf("err = %v", err)
	}
	if len(w) != 1 || !strings.Contains(w[0], "items.name is nullable") {
		t.Errorf("warnings = %v", w)
	}
	if _, err := eng.VerifyDatabase(context.Background(), fakeInspector{}); err == nil || !strings.Contains(err.Error(), "table items does not exist") {
		t.Errorf("missing table: %v", err)
	}
}

func TestArgValidation(t *testing.T) {
	r, _ := gqllite.NewRegistry(`
type Query { item(id: ID!): Item }
type Item { id: ID! a(x: Int!): Int! b(x: Int): Int c(x: Int!, unused: Int): Int d: Int }
`)
	items := gqllite.NewTable(r, "items", itemID, itemTenant)
	o := gqllite.Bind(r, "Item", items)
	o.Field("id", itemID)
	o.Field("a", gqllite.Derive1(gqllite.Arg[item, string]("x"), func(s string) int { return len(s) }))
	o.Field("b", gqllite.Derive1(gqllite.Arg[item, int]("x"), func(n int) *int { return &n }))
	o.Field("c", gqllite.Derive1(gqllite.Arg[item, int]("x"), func(n int) *int { return &n }))
	o.Field("d", gqllite.Derive1(gqllite.Arg[item, int]("x"), func(n int) *int { return &n }))
	r.Query().Field("item", gqllite.Lookup(items, itemID, "id"))
	_, err := gqllite.New(r, sqlrepo.NewMemory(nil), gqllite.DefaultConfig(), quiet())
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"Item.a: argument x: Go type string cannot receive Int",
		"Item.b: argument x: the argument is nullable, so use a pointer type instead of int",
		"Item.c: argument unused is not used by the binding",
		`Item.d: Arg("x") is not an argument of this field`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestDeriveStructValidation(t *testing.T) {
	type ok struct {
		Name  string
		Price int
	}
	type swapped struct {
		Price string
		Name  int
	}
	type renamed struct {
		Title string
		Price int
	}
	type short struct{ Name string }
	r, _ := gqllite.NewRegistry(`type Query { item(id: ID!): Item } type Item { id: ID! a: String! b: String! c: String! d: String! }`)
	items := gqllite.NewTable(r, "items", itemID, itemTenant)
	o := gqllite.Bind(r, "Item", items)
	o.Field("id", itemID)
	o.Field("a", gqllite.DeriveStruct(func(in ok) (string, error) { return in.Name, nil }, itemName, itemPrice))
	o.Field("b", gqllite.DeriveStruct(func(in swapped) (string, error) { return "", nil }, itemName, itemPrice))
	o.Field("c", gqllite.DeriveStruct(func(in renamed) (string, error) { return "", nil }, itemName, itemPrice))
	o.Field("d", gqllite.DeriveStruct(func(in short) (string, error) { return "", nil }, itemName, itemPrice))
	r.Query().Field("item", gqllite.Lookup(items, itemID, "id"))
	_, err := gqllite.New(r, sqlrepo.NewMemory(nil), gqllite.DefaultConfig(), quiet())
	if err == nil {
		t.Fatal("expected errors")
	}
	msg := err.Error()
	if strings.Contains(msg, "gqllite_test.ok") {
		t.Errorf("valid struct rejected: %v", msg)
	}
	for _, want := range []string{"swapped.Price receives column item.Name", "renamed.Title receives column item.Name", "short has 1 fields but 2 inputs"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}
}

func TestConfigDebugGuard(t *testing.T) {
	c := gqllite.DefaultConfig()
	c.DebugEnabled = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "DebugEnabled") {
		t.Errorf("debug + masking must be rejected: %v", err)
	}
	c.DebugRole = "DEBUGGER"
	if err := c.Validate(); err != nil {
		t.Errorf("debug restricted to a role: %v", err)
	}
	if err := gqllite.DevelopmentConfig().Validate(); err != nil {
		t.Error(err)
	}
}

func TestFilterValidation(t *testing.T) {
	sdl := `
type Query {
  items(first: Int, after: String, name: Int, names: [String], q: String, price: Int, orderBy: ItemOrder, sortBy: String, unknown: Int): ItemConnection!
}
enum ItemOrder { NAME PRICE }
type Item { id: ID! }
type ItemConnection { nodes: [Item!]! pageInfo: PageInfo! }
type PageInfo { hasNextPage: Boolean! endCursor: String }
`
	type other struct {
		ID int64 `db:"id"`
	}
	r, err := gqllite.NewRegistry(sdl)
	if err != nil {
		t.Fatal(err)
	}
	items := gqllite.NewTable(r, "items", itemID, itemTenant)
	gqllite.Bind(r, "Item", items).Field("id", itemID)
	r.Query().Field("items", gqllite.List(items,
		gqllite.Filter("name", gqllite.Eq(itemName)),                                              // Int の引数に string の列
		gqllite.Filter("names", gqllite.In(itemName)),                                             // [String]（要素が Nullable）
		gqllite.Filter("q", gqllite.Contains(itemName)),                                           // OK
		gqllite.Filter("price", gqllite.Gte(gqllite.Col(func(o *other) *int64 { return &o.ID }))), // 別のテーブルの列
		gqllite.Filter("missing", gqllite.Eq(itemPrice)),                                          // スキーマに無い引数
		gqllite.SortBy("orderBy", map[string][]gqllite.Order{"NAME": {itemName.Asc()}}),           // PRICE が無い
		gqllite.SortBy("sortBy", nil),                                                             // 後勝ち。String は列挙型ではない
	))
	_, err = gqllite.New(r, sqlrepo.NewMemory(nil), gqllite.DefaultConfig(), quiet())
	if err == nil {
		t.Fatal("expected validation errors")
	}
	msg := err.Error()
	for _, want := range []string{
		`Filter("name") on item.Name: Go type string cannot receive Int`,
		"In(item.Name) needs a list argument of non-null values",
		"Filter column other.ID does not belong to table items",
		`Filter("missing") is not an argument of this field`,
		`SortBy("sortBy") needs an enum argument`,
		"argument orderBy is not bound",
		"argument unknown is not bound",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, `"q"`) {
		t.Errorf("Contains on a string column must be accepted:\n%s", msg)
	}
}
