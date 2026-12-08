package gqllite

import (
	"slices"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2"
)

func buildPlan(t *testing.T, cat *Catalog, cfg Config, query string, vars map[string]any, p *Principal) (*QueryPlan, *Error) {
	t.Helper()
	doc, errs := gqlparser.LoadQuery(cat.Schema, query)
	if len(errs) > 0 {
		t.Fatalf("invalid test query: %v", errs)
	}
	return BuildPlan(cat, cfg, doc.Operations[0], vars, p)
}

func field(sp *SelectionPlan, key string) *FieldPlan {
	for _, f := range sp.Fields {
		if f.ResponseKey == key {
			return f
		}
	}
	return nil
}

func TestPlanColumnsAreUnionOfRequirements(t *testing.T) {
	cat := testCatalog(t)
	plan, err := buildPlan(t, cat, DefaultConfig(), `{
		carrier(id: "1") {
			name
			statusLabel
			mountedDrone { name }
			drones(first: 5) { nodes { name } edges { node { battery } } totalCount }
			... on Carrier { name speedKmh }
		}
	}`, nil, &Principal{TenantID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	carrier := field(plan.Root, "carrier")
	// 主キー, 要求列, @requires の列（speed_kmh は重複排除）, belongsTo の FK, @lookup の列
	want := []string{"id", "name", "status", "speed_kmh", "mounted_drone_id"}
	if !slices.Equal(carrier.Child.Columns, want) {
		t.Errorf("carrier columns = %v, want %v", carrier.Child.Columns, want)
	}

	drones := field(carrier.Child, "drones")
	// 主キー, パーティション列, ソート列, nodes と edges.node の和集合
	for _, c := range []string{"id", "carrier_id", "created_at", "name", "battery"} {
		if !slices.Contains(drones.Conn.Columns, c) {
			t.Errorf("drones columns %v missing %q", drones.Conn.Columns, c)
		}
	}
	if !drones.Conn.NeedCount {
		t.Error("totalCount selected but NeedCount is false")
	}
	if drones.Page.First != 5 {
		t.Errorf("first = %d", drones.Page.First)
	}
	wantOrder := "created_at DESC,id DESC"
	var got []string
	for _, o := range drones.Page.OrderBy {
		got = append(got, o.String())
	}
	if strings.Join(got, ",") != wantOrder {
		t.Errorf("orderBy = %v, want primary key appended: %s", got, wantOrder)
	}

	mounted := field(carrier.Child, "mountedDrone")
	if !slices.Equal(mounted.Child.Columns, []string{"id", "name"}) {
		t.Errorf("mountedDrone columns = %v", mounted.Child.Columns)
	}
}

func TestPlanSkipInclude(t *testing.T) {
	cat := testCatalog(t)
	plan, err := buildPlan(t, cat, DefaultConfig(), `query($s: Boolean!) {
		carrier(id: "1") { name speedKmh @skip(if: $s) status @include(if: $s) }
	}`, map[string]any{"s": true}, &Principal{TenantID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	cols := field(plan.Root, "carrier").Child.Columns
	if slices.Contains(cols, "speed_kmh") || !slices.Contains(cols, "status") {
		t.Errorf("columns = %v (speed_kmh should be skipped, status included)", cols)
	}
}

func TestPlanLimits(t *testing.T) {
	cat := testCatalog(t)
	cfg := DefaultConfig()
	cfg.MaxDepth = 3
	cfg.MaxAliases = 2
	p := &Principal{TenantID: "t1"}

	cases := []struct {
		name, query, code string
	}{
		{"depth", `{ drone(id: "1") { carrier { mountedDrone { name } } } }`, CodeQueryTooDeep},
		{"aliases", `{ a: drone(id: "1") { id } b: drone(id: "2") { id } c: drone(id: "3") { id } }`, CodeTooManyAliases},
		{"page size", `{ carriers(first: 51) { totalCount } }`, CodeBadUserInput},
		{"negative first", `{ carriers(first: -1) { totalCount } }`, CodeBadUserInput},
		{"bad cursor", `{ carriers(after: "xyz") { totalCount } }`, CodeBadUserInput},
		{"introspection off", `{ __schema { queryType { name } } }`, CodeIntrospectionOff},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildPlan(t, cat, cfg, tc.query, nil, p)
			if err == nil || err.Code() != tc.code {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
		})
	}

	// Config の上限が @paginate(maxFirst) より小さければ、そちらが効く
	cfg = DefaultConfig()
	cfg.MaxPageSize, cfg.DefaultPageSize = 5, 5
	if _, err := buildPlan(t, cat, cfg, `{ carriers(first: 6) { totalCount } }`, nil, p); err == nil {
		t.Fatal("first above Config.MaxPageSize must be rejected")
	}
	plan, err := buildPlan(t, cat, cfg, `{ carriers { totalCount } }`, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	if got := field(plan.Root, "carriers").Page.First; got != 5 {
		t.Errorf("default first = %d, want clamped to 5", got)
	}
}

func TestPlanAuthDeniedColumnIsNotSelected(t *testing.T) {
	cat := testCatalog(t)
	q := `{ carrier(id: "1") { name internalSecretCode } }`

	plan, err := buildPlan(t, cat, DefaultConfig(), q, nil, &Principal{Subject: "u", TenantID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	c := field(plan.Root, "carrier").Child
	if slices.Contains(c.Columns, "internal_secret_code") {
		t.Errorf("denied column selected: %v", c.Columns)
	}
	if f := field(c, "internalSecretCode"); f.Role != roleDenied || f.Denied.Code() != CodeForbidden {
		t.Errorf("role = %v denied = %v", f.Role, f.Denied)
	}

	plan, err = buildPlan(t, cat, DefaultConfig(), q, nil, &Principal{Subject: "u", TenantID: "t1", Roles: []string{"ADMIN"}})
	if err != nil {
		t.Fatal(err)
	}
	if c := field(plan.Root, "carrier").Child; !slices.Contains(c.Columns, "internal_secret_code") {
		t.Errorf("admin should select internal_secret_code: %v", c.Columns)
	}
}

func TestCatalogRejectsInvalidSchemas(t *testing.T) {
	base := `
directive @table(name: String!, primaryKey: String = "id", tenantColumn: String = "tenant_id") on OBJECT
directive @requires(columns: [String!]!) on FIELD_DEFINITION
directive @auth(role: String!) on FIELD_DEFINITION
directive @lookup(column: String = "id") on FIELD_DEFINITION
type Query { thing(id: ID!): Thing @lookup }
`
	cases := map[string]string{
		"auth on non-null":  base + `type Thing @table(name: "things") { id: ID! secret: String! @auth(role: "ADMIN") }`,
		"missing resolver":  base + `type Thing @table(name: "things") { id: ID! label: String! @requires(columns: ["a"]) }`,
		"object w/o loader": base + `type Thing @table(name: "things") { id: ID! other: Thing }`,
		"bad identifier":    base + `type Thing @table(name: "things; DROP TABLE x") { id: ID! }`,
		"mutation":          base + `type Thing @table(name: "things") { id: ID! } type Mutation { x: Int }`,
	}
	for name, sdl := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadCatalog(sdl, nil); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestRequiredRowRejectsUndeclaredColumns(t *testing.T) {
	row := newRequiredRow("Carrier.statusLabel", []string{"status"}, Row{"status": "ACTIVE", "internal_secret_code": "x"})
	if s, err := row.String("status"); err != nil || s != "ACTIVE" {
		t.Fatalf("String(status) = %q, %v", s, err)
	}
	if _, err := row.Value("internal_secret_code"); err == nil {
		t.Fatal("reading a column not declared in @requires must fail")
	}
}
