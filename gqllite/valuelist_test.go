package gqllite_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
)

// 値のリスト（GraphQL 仕様 6.4.3 CompleteValue）: 4 種の null 許容性・入れ子・要素のエラーと path・伝播。

type lists struct{}

func ptr[T any](v T) *T { return &v }

func listEngine(t *testing.T) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(`
type Query { v: V }
enum Color { RED GREEN }
type V {
  a: [Int]
  b: [Int!]
  c: [Int]!
  d: [Int!]!
  nilList: [Int]
  nilListNonNull: [Int]!
  empty: [Int!]!
  nested: [[Int!]]
  colors: [Color!]
  floats: [Float]
  ok: String
}`)
	if err != nil {
		t.Fatal(err)
	}
	o := gqllite.BindSource[lists](r, "V")
	o.Field("a", gqllite.Prop(func(lists) []*int64 { return []*int64{ptr(int64(1)), nil} }))
	o.Field("b", gqllite.Prop(func(lists) []int64 { return []int64{1, 1 << 40} }))
	o.Field("c", gqllite.Prop(func(lists) []*int64 { return []*int64{ptr(int64(1)), nil} }))
	o.Field("d", gqllite.Prop(func(lists) []int64 { return []int64{1 << 40} }))
	o.Field("nilList", gqllite.Prop(func(lists) []int64 { return nil }))
	o.Field("nilListNonNull", gqllite.Prop(func(lists) []*int64 { return nil }))
	o.Field("empty", gqllite.Prop(func(lists) []int64 { return []int64{} }))
	o.Field("nested", gqllite.Prop(func(lists) [][]int64 { return [][]int64{{1, 2}, {}, nil} }))
	o.Field("colors", gqllite.Prop(func(lists) []string { return []string{"RED", "PURPLE"} }))
	o.Field("floats", gqllite.Prop(func(lists) []float64 { return []float64{1.5, math.NaN()} }))
	o.Field("ok", gqllite.Prop(func(lists) string { return "ok" }))
	r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (lists, error) { return lists{}, nil }))
	eng, err := gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func TestValueListCompletion(t *testing.T) {
	eng := listEngine(t)
	cases := []struct {
		query string
		data  string   // 期待する data（JSON）
		paths []string // 期待するエラーの path
	}{
		{`{ v { a } }`, `{"v":{"a":[1,null]}}`, nil},
		// [Int!] の要素が失敗 → リストが null（リスト自体は Nullable なので兄弟は残る）
		{`{ v { b ok } }`, `{"v":{"b":null,"ok":"ok"}}`, []string{"v.b.1"}},
		{`{ v { c } }`, `{"v":{"c":[1,null]}}`, nil},
		// [Int!]! の要素が失敗 → リストが null → Non-Null なので親 v が null
		{`{ v { d ok } }`, `{"v":null}`, []string{"v.d.0"}},
		{`{ v { nilList empty } }`, `{"v":{"nilList":null,"empty":[]}}`, nil},
		{`{ v { nilListNonNull } }`, `{"v":null}`, []string{"v.nilListNonNull"}},
		{`{ v { nested } }`, `{"v":{"nested":[[1,2],[],null]}}`, nil},
		{`{ v { colors } }`, `{"v":{"colors":null}}`, []string{"v.colors.1"}},
		{`{ v { floats } }`, `{"v":{"floats":[1.5,null]}}`, []string{"v.floats.1"}},
		// エイリアスは path に残る
		{`{ x: v { y: b } }`, `{"x":{"y":null}}`, []string{"x.y.1"}},
	}
	for _, c := range cases {
		r := gqltest.Do(t, eng, nil, c.query, nil)
		var got, want any
		raw, _ := json.Marshal(r.Data)
		_ = json.Unmarshal(raw, &got)
		_ = json.Unmarshal([]byte(c.data), &want)
		if gb, _ := json.Marshal(got); string(gb) != mustCompact(c.data) {
			t.Errorf("%s: data = %s, want %s", c.query, gb, c.data)
		}
		var paths []string
		for _, e := range r.Errors {
			paths = append(paths, e.PathString())
		}
		if strings.Join(paths, ",") != strings.Join(c.paths, ",") {
			t.Errorf("%s: error paths = %v, want %v (%s)", c.query, paths, c.paths, r.Raw)
		}
		_ = want
	}
}

func mustCompact(s string) string {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		panic(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestValueListValidation(t *testing.T) {
	r, err := gqllite.NewRegistry(`type Query { v: V } type V { a: [Int!]! b: Int c: [String] }`)
	if err != nil {
		t.Fatal(err)
	}
	o := gqllite.BindSource[lists](r, "V")
	o.Field("a", gqllite.Prop(func(lists) []*int64 { return nil })) // 要素が nil になりうるのに [Int!]
	o.Field("b", gqllite.Prop(func(lists) []int64 { return nil }))  // リストでない
	o.Field("c", gqllite.Prop(func(lists) string { return "" }))    // slice でない
	r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (lists, error) { return lists{}, nil }))
	_, err = gqllite.New(r, nil, gqllite.DefaultConfig(), quiet())
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"V.a: list element: *int64 may be nil", "V.b: Go type []int64 is a slice but Int is not a list", "V.c: Go type string cannot be returned as a list"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestValueListLimit(t *testing.T) {
	cfg := gqllite.DevelopmentConfig()
	cfg.MaxValueListLength = 1
	r, _ := gqllite.NewRegistry(`type Query { v: V } type V { a: [Int] }`)
	gqllite.BindSource[lists](r, "V").Field("a", gqllite.Prop(func(lists) []int64 { return []int64{1, 2} }))
	r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (lists, error) { return lists{}, nil }))
	eng, err := gqllite.New(r, nil, cfg, quiet())
	if err != nil {
		t.Fatal(err)
	}
	res := gqltest.Do(t, eng, nil, `{ v { a } }`, nil)
	if len(res.Errors) != 1 || res.Errors[0].Code() != gqllite.CodeResponseTooLarge {
		t.Errorf("%s", res.Raw)
	}
}

// 実行中のエラーが Non-Null をたどってルートまで伝播したら data は null（キーは残る）。
// 検証エラー・入力エラーでは data そのものを返さない（仕様 7.1.2）。エラーは伝播しても 1 件だけ。
func TestDataNullVersusOmitted(t *testing.T) {
	r, err := gqllite.NewRegistry(`type Query { must: W! } type W { x: [Int!]! }`)
	if err != nil {
		t.Fatal(err)
	}
	o := gqllite.BindSource[lists](r, "W")
	o.Field("x", gqllite.Prop(func(lists) []int64 { return []int64{1, 1 << 40} }))
	r.Query().Field("must", gqllite.RootValue(func(context.Context, *gqllite.Principal) (lists, error) { return lists{}, nil }))
	eng, err := gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	resp := eng.Execute(context.Background(), nil, gqllite.Request{Query: `{ must { x } }`})
	raw, _ := resp.MarshalJSON()
	if !strings.HasPrefix(string(raw), `{"data":null,"errors":[`) || len(resp.Errors) != 1 {
		t.Fatalf("got %s", raw)
	}
	if p := fmt.Sprint(resp.Errors[0].Path...); p != "mustx1" {
		t.Fatalf("path = %v", resp.Errors[0].Path)
	}
	resp = eng.Execute(context.Background(), nil, gqllite.Request{Query: `{ must { y } }`})
	raw, _ = resp.MarshalJSON()
	if strings.Contains(string(raw), `"data"`) {
		t.Fatalf("validation error must omit data: %s", raw)
	}
}
