package gqllite_test

import (
	"context"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
)

// 取得元・認可・権限の起動時検証と実行時の振る舞い（ドローンのサンプルで扱わない境界）。

type thing struct {
	ID    string
	Owner string
}

const thingSDL = `
type Query {
  thing(id: ID!): Thing
  things(first: Int, after: String): ThingConnection!
}
type Thing { id: ID! secret: String }
type ThingConnection { nodes: [Thing!]! totalCount: Int! pageInfo: PageInfo! }
type PageInfo { hasNextPage: Boolean! endCursor: String }
`

var allThings = []thing{{"a", "u1"}, {"b", "u2"}, {"c", "u1"}}

func ownerPolicy() *gqllite.Policy {
	return gqllite.NewPolicy("thing.owner", func(_ context.Context, p *gqllite.Principal) (gqllite.Access, error) {
		var keys []any
		for _, t := range allThings {
			if t.Owner == p.Subject {
				keys = append(keys, t.ID)
			}
		}
		return gqllite.AllowKeys(keys...), nil
	})
}

// thingEngine は Access を守る（honest = true）か、守らない取得元で Engine を作る。
func thingEngine(t *testing.T, honest bool) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(thingSDL)
	if err != nil {
		t.Fatal(err)
	}
	pol := ownerPolicy()
	filter := func(acc gqllite.Access) []thing {
		var out []thing
		for _, x := range allThings {
			if !honest || acc.Allows(x.ID) {
				out = append(out, x)
			}
		}
		return out
	}
	items := gqllite.NewItemSource(r, "things.get", func(_ context.Context, req gqllite.ItemRequest[string]) (gqllite.BatchResult[string, thing], error) {
		res := gqllite.BatchResult[string, thing]{Values: map[string]thing{}}
		for _, x := range filter(req.Access) {
			res.Values[x.ID] = x
		}
		return res, nil
	}).Restrict(func(x thing) any { return x.ID }, pol)
	list := gqllite.NewListSource(r, "things.list", func(_ context.Context, req gqllite.PageRequest[gqllite.NoKey]) (map[gqllite.NoKey]gqllite.Page[thing], error) {
		xs := filter(req.Access)
		return map[gqllite.NoKey]gqllite.Page[thing]{{}: {Items: xs, Total: len(xs)}}, nil
	}, func(x thing) string { return x.ID }).Restrict(func(x thing) any { return x.ID }, pol)
	o := gqllite.BindSource[thing](r, "Thing")
	o.Field("id", gqllite.Prop(func(x thing) string { return x.ID }))
	o.Field("secret", gqllite.Prop(func(x thing) string { return "s-" + x.ID }), gqllite.RequirePermission("thing.secret"))
	r.Permissions(func(p *gqllite.Principal, perm string) bool { return p.Subject == "u1" })
	r.Query().Field("thing", gqllite.LookupFrom(items, "id"))
	r.Query().Field("things", gqllite.ListFrom(list))
	eng, err := gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

var (
	u1 = &gqllite.Principal{Subject: "u1", TenantID: "t1"}
	u2 = &gqllite.Principal{Subject: "u2", TenantID: "t1"}
)

func TestSourceAccess(t *testing.T) {
	eng := thingEngine(t, true)
	r := gqltest.Do(t, eng, u1, `{ things { totalCount nodes { id } } b: thing(id: "b") { id } }`, nil)
	if len(r.Errors) > 0 || !strings.Contains(string(r.Raw), `"totalCount":2,"nodes":[{"id":"a"},{"id":"c"}]`) || r.At("b") != nil {
		t.Fatalf("u1: %s", r.Raw)
	}
}

// 取得元が Access を守らなかったら: 単件は捨てて null、一覧は（ページと件数が合わなくなるので）その一覧ごとエラー。
func TestSourceAccessViolation(t *testing.T) {
	eng := thingEngine(t, false)
	r := gqltest.Do(t, eng, u1, `{ b: thing(id: "b") { id } }`, nil)
	if len(r.Errors) > 0 || r.At("b") != nil {
		t.Errorf("item outside access: %s", r.Raw)
	}
	r = gqltest.Do(t, eng, u1, `{ things { nodes { id } } }`, nil)
	if strings.Contains(string(r.Raw), `"b"`) || len(r.Errors) != 1 {
		t.Errorf("list outside access: %s", r.Raw)
	}
}

// 権限（RequirePermission）は計画で決まるので、計画のキャッシュのキーに入る（同じロールでも権限が違えば共有しない）。
func TestPermissionsAndPlanCache(t *testing.T) {
	eng := thingEngine(t, true)
	const q = `{ thing(id: "a") { id secret } }`
	r1 := eng.Execute(context.Background(), u1, gqllite.Request{Query: q})
	r2 := eng.Execute(context.Background(), u2, gqllite.Request{Query: q})
	if r2.Stats.PlanCached {
		t.Error("plan for different permissions was shared")
	}
	b1, _ := r1.MarshalJSON()
	if !strings.Contains(string(b1), `"secret":"s-a"`) {
		t.Errorf("u1: %s", b1)
	}
	if len(r2.Errors) != 0 { // u2 は a を見られない（null）。権限の拒否より先に行が無い
		t.Errorf("u2: %+v", r2.Errors)
	}
	r3 := gqltest.Do(t, eng, &gqllite.Principal{Subject: "u3", TenantID: "t1"}, `{ things { nodes { id } } }`, nil)
	if len(r3.Errors) > 0 || !strings.Contains(string(r3.Raw), `"nodes":[]`) {
		t.Errorf("no access: %s", r3.Raw)
	}
}

func TestSourceValidation(t *testing.T) {
	sdl := `
type Query {
  a(id: ID!): Thing!
  b(first: Int, after: String, q: String): ThingConnection!
  c: Other
}
type Thing { id: ID! secret: String! rel: [Thing!]! }
type Other { x: Int }
type ThingConnection { nodes: [Thing!]! pageInfo: PageInfo! }
type PageInfo { hasNextPage: Boolean! endCursor: String }
`
	r, err := gqllite.NewRegistry(sdl)
	if err != nil {
		t.Fatal(err)
	}
	items := gqllite.NewItemSource(r, "items", func(context.Context, gqllite.ItemRequest[string]) (gqllite.BatchResult[string, thing], error) {
		return gqllite.BatchResult[string, thing]{}, nil
	})
	list := gqllite.NewListSource(r, "list", func(context.Context, gqllite.PageRequest[gqllite.NoKey]) (map[gqllite.NoKey]gqllite.Page[thing], error) {
		return nil, nil
	}, func(thing) string { return "" })
	byOwner := gqllite.NewListSource(r, "byOwner", func(context.Context, gqllite.PageRequest[string]) (map[string]gqllite.Page[thing], error) {
		return nil, nil
	}, func(thing) string { return "" })
	gqllite.NewItemSource(r, "unused", func(context.Context, gqllite.ItemRequest[int64]) (gqllite.BatchResult[int64, thing], error) {
		return gqllite.BatchResult[int64, thing]{}, nil
	})
	type nobind struct{ X int }
	o := gqllite.BindSource[thing](r, "Thing")
	o.Field("id", gqllite.Prop(func(x thing) string { return x.ID }))
	o.Field("secret", gqllite.Prop(func(x thing) string { return x.ID }), gqllite.RequirePermission("p"))
	o.Field("rel", gqllite.HasManyFrom(gqllite.Prop(func(x thing) string { return x.Owner }), byOwner))
	gqllite.BindSource[nobind](r, "Other").Field("x", gqllite.Prop(func(n nobind) int { return n.X }))
	r.Query().Field("a", gqllite.LookupFrom(items, "id"))
	r.Query().Field("b", gqllite.ListFrom(list))
	r.Query().Field("c", gqllite.RootValue(func(context.Context, *gqllite.Principal) (thing, error) { return thing{}, nil }))

	_, err = gqllite.New(r, nil, gqllite.DefaultConfig(), quiet())
	if err == nil {
		t.Fatal("expected validation errors")
	}
	msg := err.Error()
	for _, want := range []string{
		"Query.a: LookupFrom must return a nullable Thing",
		"Query.b: argument q is not supported on a source list",
		"Query.c: RootValue must return Thing",
		"Thing.secret: RequirePermission is only allowed on nullable fields",
		`RequirePermission("p") needs Registry.Permissions`,
		"Thing.rel: HasManyFrom must return a Connection",
		"source unused is not used by any field",
		`BindSource("Other") is not reached`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in:\n%s", want, msg)
		}
	}
}
