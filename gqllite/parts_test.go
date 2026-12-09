package gqllite_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

// 部分取得（Part・SourceParts・Fields・Fetched）: 必要な部分だけが取得元に伝わり、共有・再利用で
// 部分の足りない結果を「取得済み」として使わない。取得していない部分はゼロ値で計算しない。

type pt struct {
	ID   string
	A    string // 部分 "a"
	B    int    // 部分 "b"（明示的なゼロ値がありうる）
	Next string
}

type partCalls struct {
	mu     sync.Mutex
	fields [][]string
	keys   [][]string
}

func (c *partCalls) add(f []string, k []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fields = append(c.fields, append([]string(nil), f...))
	c.keys = append(c.keys, k)
}

func (c *partCalls) String() string {
	var out []string
	for i, f := range c.fields {
		out = append(out, strings.Join(c.keys[i], ",")+"["+strings.Join(f, ",")+"]")
	}
	return strings.Join(out, " ")
}

// partsEngine の取得元は mode に従って振る舞う: "partial"（要求どおり）・"full"（全量、Fetched nil）・"short"（"b" を取らずに Fetched で正直に返す）。
func partsEngine(t *testing.T, mode string, calls *partCalls) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(`
type Query { x(id: ID!): T }
type T { id: ID! a: String! b: Int! ab: String! next: T }`)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]pt{"1": {ID: "1", A: "one", B: 0, Next: "2"}, "2": {ID: "2", A: "two", B: 2, Next: "1"}}
	src := gqllite.NewItemSource(r, "pts", func(_ context.Context, req gqllite.ItemRequest[string]) (gqllite.BatchResult[string, pt], error) {
		calls.add(req.Fields, req.Keys)
		res := gqllite.BatchResult[string, pt]{Values: map[string]pt{}}
		want := map[string]bool{}
		for _, f := range req.Fields {
			want[f] = true
		}
		for _, k := range req.Keys {
			v, ok := data[k]
			if !ok {
				continue
			}
			switch mode {
			case "partial":
				if !want["a"] {
					v.A = ""
				}
				if !want["b"] {
					v.B = 0
				}
			case "short":
				v.B = 0
			}
			res.Values[k] = v
		}
		switch mode {
		case "partial":
			res.Fetched = append([]string{}, req.Fields...)
		case "short":
			res.Fetched = []string{"a"}
		}
		return res, nil
	}, gqllite.SourceParts("a", "b"))
	o := gqllite.BindSource[pt](r, "T")
	id := gqllite.Prop(func(p pt) string { return p.ID })
	a := gqllite.Part("a", func(p pt) string { return p.A })
	b := gqllite.Part("b", func(p pt) int { return p.B })
	o.Field("id", id)
	o.Field("a", a)
	o.Field("b", b)
	// 2 つの部分から作る計算: 依存する部分の両方が要求される
	o.Field("ab", gqllite.Derive2(a, b, func(a string, b int) string { return a + ":" + string(rune('0'+b)) }))
	o.Field("next", gqllite.BelongsToFrom(gqllite.Prop(func(p pt) string { return p.Next }), src))
	r.Query().Field("x", gqllite.LookupFrom(src, "id"))
	eng, err := gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

var ptUser = &gqllite.Principal{Subject: "u", TenantID: "t"}

func TestPartsAreRequestedBySelection(t *testing.T) {
	cases := []struct {
		query, calls, data string
	}{
		{`{ x(id: "1") { id } }`, `1[]`, `{"x":{"id":"1"}}`},
		{`{ x(id: "1") { a } }`, `1[a]`, `{"x":{"a":"one"}}`},
		{`{ x(id: "1") { b } }`, `1[b]`, `{"x":{"b":0}}`}, // 明示的なゼロ値は取得済みの値
		{`{ x(id: "1") { ab } }`, `1[a,b]`, `{"x":{"ab":"one:0"}}`},
		// 同じ対象をエイリアスで別の部分を選ぶ → 1 回の呼び出しで和集合
		{`{ p: x(id: "1") { a } q: x(id: "1") { b } }`, `1[a,b]`, `{"p":{"a":"one"},"q":{"b":0}}`},
		// 次の階層: 同じキー 1 が 2 階層目に現れるが、1 階層目は a だけなので b を取りに行く（足りない結果を再利用しない）
		{`{ x(id: "1") { a next { next { b } } } }`, `1[a] 2[] 1[b]`, `{"x":{"a":"one","next":{"next":{"b":0}}}}`},
		// 1 階層目で取得済みの部分で足りるなら再利用する
		{`{ x(id: "1") { a b next { next { a } } } }`, `1[a,b] 2[]`, `{"x":{"a":"one","b":0,"next":{"next":{"a":"one"}}}}`},
	}
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			calls := &partCalls{}
			eng := partsEngine(t, "partial", calls)
			resp := eng.Execute(context.Background(), ptUser, gqllite.Request{Query: c.query})
			raw, _ := resp.MarshalJSON()
			if len(resp.Errors) > 0 || string(raw) != `{"data":`+c.data+`}` {
				t.Fatalf("got %s", raw)
			}
			if calls.String() != c.calls {
				t.Fatalf("calls = %s, want %s", calls, c.calls)
			}
		})
	}
}

// 全量取得しかできない取得元（Fields を無視し、Fetched を nil で返す）も使える。
func TestPartsFullFetchSource(t *testing.T) {
	calls := &partCalls{}
	eng := partsEngine(t, "full", calls)
	resp := eng.Execute(context.Background(), ptUser, gqllite.Request{Query: `{ x(id: "1") { a next { next { b ab } } } }`})
	raw, _ := resp.MarshalJSON()
	if len(resp.Errors) > 0 || !strings.Contains(string(raw), `"b":0,"ab":"one:0"`) {
		t.Fatalf("got %s", raw)
	}
	// 全部を取得した結果は、後の階層でより多くの部分が要るときにも再利用できる
	if calls.String() != `1[a] 2[]` {
		t.Fatalf("calls = %s", calls)
	}
}

// 取得元が要求された部分を返さなかったら、その部分を読むフィールドだけがエラーになる（ゼロ値で計算しない）。
func TestPartsNotFetchedAreErrors(t *testing.T) {
	calls := &partCalls{}
	eng := partsEngine(t, "short", calls)
	resp := eng.Execute(context.Background(), ptUser, gqllite.Request{Query: `{ x(id: "1") { a b ab } }`})
	raw, _ := resp.MarshalJSON()
	// b は Non-Null なので x が null になる（b を 0 として計算した値を返していない）
	if string(raw[:20]) != `{"data":{"x":null},"` || len(resp.Errors) == 0 {
		t.Fatalf("got %s", raw)
	}
	// Nullable にした別の問い合わせでは、a は返り、b だけがエラーになる
	resp2 := eng.Execute(context.Background(), ptUser, gqllite.Request{Query: `{ x(id: "1") { a } y: x(id: "2") { b } }`})
	raw2, _ := resp2.MarshalJSON()
	if !strings.Contains(string(raw2), `"x":{"a":"one"},"y":null`) || len(resp2.Errors) != 1 {
		t.Fatalf("got %s", raw2)
	}
	for _, e := range append(resp.Errors, resp2.Errors...) {
		if !strings.Contains(e.Message, `part "b" was not fetched`) {
			t.Fatalf("message: %s", e.Message)
		}
	}
}

func TestPartsStartupValidation(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []gqllite.SourceOption
		want string
	}{
		{"no SourceParts", nil, "declares no parts"},
		{"undeclared part", []gqllite.SourceOption{gqllite.SourceParts("x")}, `Part("a") is not declared`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := gqllite.NewRegistry(`type Query { x(id: ID!): T } type T { a: String! }`)
			if err != nil {
				t.Fatal(err)
			}
			src := gqllite.NewItemSource(r, "pts", func(context.Context, gqllite.ItemRequest[string]) (gqllite.BatchResult[string, pt], error) {
				return gqllite.BatchResult[string, pt]{}, nil
			}, c.opts...)
			gqllite.BindSource[pt](r, "T").Field("a", gqllite.Part("a", func(p pt) string { return p.A }))
			r.Query().Field("x", gqllite.LookupFrom(src, "id"))
			_, err = gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
