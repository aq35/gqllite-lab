package gqllite_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

// 適合性の確認（conformance/）: graphql-js（固定版）と同じスキーマ・データ・クエリで結果を比べる。
//
// このテストは conformance/cases.json のすべてのクエリを gqllite で実行し、標準の introspection の結果とともに
// GQLLITE_CONFORMANCE_OUT のファイルに書く。比較は conformance/compare.mjs が行う（CI の conformance ジョブ）。
// 環境変数が無ければ、実行できることだけを確かめる。

type cfV struct{}
type cfM struct{}
type cfW struct {
	X int64
	Y *string
}

type cfIn struct {
	A gqllite.Optional[*int]     `graphql:"a"`
	B gqllite.Optional[[]string] `graphql:"b"`
	C gqllite.Optional[*string]  `graphql:"c"`
}

var errBoom = errors.New("boom")

func conformanceEngine(t *testing.T, sdl string) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(sdl)
	if err != nil {
		t.Fatal(err)
	}
	const big = int64(1) << 40
	v := gqllite.BindSource[cfV](r, "V")
	v.Field("a", gqllite.Prop(func(cfV) []*int64 { return []*int64{ptr(int64(1)), nil} }))
	v.Field("b", gqllite.Prop(func(cfV) []int64 { return []int64{1, big} }))
	v.Field("c", gqllite.Prop(func(cfV) []*int64 { return []*int64{ptr(int64(1)), nil} }))
	v.Field("d", gqllite.Prop(func(cfV) []int64 { return []int64{big} }))
	v.Field("nested", gqllite.Prop(func(cfV) [][]int64 { return [][]int64{{1, 2}, {}, nil} }))
	v.Field("colors", gqllite.Prop(func(cfV) []string { return []string{"RED", "PURPLE"} }))
	v.Field("emptyList", gqllite.Prop(func(cfV) []int64 { return []int64{} }))
	v.Field("nullList", gqllite.Prop(func(cfV) []*int64 { return nil }))
	v.Field("ok", gqllite.Prop(func(cfV) *string { return ptr("ok") }))
	v.Field("fail", gqllite.Derive1E(gqllite.Self[cfV](), func(cfV) (*string, error) { return nil, errBoom }))
	v.Field("old", gqllite.Prop(func(cfV) *string { return ptr("old") }))
	v.Field("w", gqllite.Nested(gqllite.Prop(func(cfV) cfW { return cfW{X: 1} })))
	v.Field("ws", gqllite.NestedList(gqllite.Prop(func(cfV) []cfW { return []cfW{{X: 1, Y: ptr("a")}, {X: big, Y: ptr("b")}} })))

	s := gqllite.Arg[cfV, gqllite.Optional[*string]]("s")
	n := gqllite.Arg[cfV, gqllite.Optional[*int]]("n")
	l := gqllite.Arg[cfV, gqllite.Optional[[]int]]("l")
	e := gqllite.Arg[cfV, gqllite.Optional[*string]]("e")
	in := gqllite.Arg[cfV, gqllite.Optional[*cfIn]]("i")
	put := func(m map[string]any, k string, set bool, v any) {
		if set {
			m[k] = v
		}
	}
	first := gqllite.Derive3(s, n, l, func(s gqllite.Optional[*string], n gqllite.Optional[*int], l gqllite.Optional[[]int]) map[string]any {
		m := map[string]any{}
		put(m, "s", s.Set, s.Value)
		put(m, "n", n.Set, n.Value)
		put(m, "l", l.Set, l.Value)
		return m
	})
	v.Field("echo", gqllite.Derive3(first, e, in, func(m map[string]any, e gqllite.Optional[*string], i gqllite.Optional[*cfIn]) string {
		out := map[string]any{}
		for k, x := range m {
			out[k] = x
		}
		put(out, "e", e.Set, e.Value)
		if i.Set {
			if i.Value == nil {
				out["i"] = nil
			} else {
				im := map[string]any{}
				put(im, "a", i.Value.A.Set, i.Value.A.Value)
				put(im, "b", i.Value.B.Set, i.Value.B.Value)
				put(im, "c", i.Value.C.Set, i.Value.C.Value)
				out["i"] = im
			}
		}
		b, _ := json.Marshal(out) // キーは並べ替えて出力される（compare.mjs も同じ）
		return string(b)
	}))

	w := gqllite.BindSource[cfW](r, "W")
	w.Field("x", gqllite.Prop(func(w cfW) int64 { return w.X }))
	w.Field("y", gqllite.Prop(func(w cfW) *string { return w.Y }))

	m := gqllite.BindSource[cfM](r, "M")
	m.Field("ok", gqllite.Prop(func(cfM) string { return "ok" }))
	m.Field("fail", gqllite.Derive1E(gqllite.Self[cfM](), func(cfM) (string, error) { return "", errBoom }))

	r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (cfV, error) { return cfV{}, nil }))
	r.Query().Field("must", gqllite.RootValue(func(context.Context, *gqllite.Principal) (cfM, error) { return cfM{}, nil }))
	cfg := gqllite.DevelopmentConfig()
	eng, err := gqllite.New(r, nil, cfg, quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func TestConformanceExport(t *testing.T) {
	dir := filepath.Join("..", "conformance")
	sdl, err := os.ReadFile(filepath.Join(dir, "schema.graphqls"))
	if err != nil {
		t.Fatal(err)
	}
	introspection, err := os.ReadFile(filepath.Join(dir, "introspection.graphql"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name      string         `json:"name"`
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	eng := conformanceEngine(t, string(sdl))
	run := func(q string, vars map[string]any) json.RawMessage {
		// gqllite は入れ子のオブジェクト（Nested）にもテナントのスコープを求めるので、主体を渡す（graphql-js には無い概念）
		resp := eng.Execute(context.Background(), &gqllite.Principal{Subject: "u", TenantID: "t"}, gqllite.Request{Query: q, Variables: vars})
		b, err := resp.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	type result struct {
		Name   string          `json:"name"`
		Result json.RawMessage `json:"result"`
	}
	out := struct {
		Cases         []result        `json:"cases"`
		Introspection json.RawMessage `json:"introspection"`
	}{}
	for _, c := range cases {
		out.Cases = append(out.Cases, result{Name: c.Name, Result: run(c.Query, c.Variables)})
	}
	out.Introspection = run(string(introspection), nil)
	var check struct {
		Errors []any `json:"errors"`
	}
	_ = json.Unmarshal(out.Introspection, &check)
	if len(check.Errors) > 0 {
		t.Fatalf("introspection failed: %s", out.Introspection)
	}
	path := os.Getenv("GQLLITE_CONFORMANCE_OUT")
	if path == "" {
		return
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
