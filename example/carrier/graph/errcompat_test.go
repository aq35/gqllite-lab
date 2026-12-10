package graph_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/example/carrier/fixture"
	"github.com/aq35/gqllite-lab/gqllite"
)

// エラー結果の互換性（GraphQL 仕様 7.1.2 Errors, 6.4.4 Handling Execution Errors）を、
// フラグメント・@skip / @include・インターフェース・計画のキャッシュと組み合わせて確かめる。
// ETA サービスを止め、すべての estimatedArrival を失敗させる（estimatedArrival は Nullable）。
func TestErrorCompatibility(t *testing.T) {
	fake := fixture.ETA()
	fake.Down = true
	e := newEnvWith(t, memoryBackend(), gqllite.DefaultConfig(), fake)
	exec := func(q string) *gqllite.Response {
		return e.eng.Execute(context.Background(), t1, gqllite.Request{Query: q})
	}
	paths := func(r *gqllite.Response) []string {
		var out []string
		for _, er := range r.Errors {
			var parts []string
			for _, p := range er.Path {
				parts = append(parts, fmt.Sprint(p))
			}
			out = append(out, strings.Join(parts, "."))
		}
		sort.Strings(out)
		return out
	}

	t.Run("one error per position, merged fields count once", func(t *testing.T) {
		// 直接・名前付きフラグメント・インラインフラグメントで同じ応答キーを 3 回選んでも、位置は 1 つなのでエラーも 1 件
		r := exec(`query { carrier(id: "1") { estimatedArrival ...F ... on Carrier { estimatedArrival } } }
fragment F on Carrier { estimatedArrival }`)
		eqPaths(t, paths(r), "carrier.estimatedArrival")
		if raw, _ := r.MarshalJSON(); !strings.Contains(string(raw), `"data":{"carrier":{"estimatedArrival":null}}`) {
			t.Errorf("data: %s", raw)
		}
	})
	t.Run("aliases are separate positions", func(t *testing.T) {
		r := exec(`{ carrier(id: "1") { a: estimatedArrival b: estimatedArrival } }`)
		eqPaths(t, paths(r), "carrier.a", "carrier.b")
	})
	t.Run("list items each get their own path", func(t *testing.T) {
		r := exec(`{ carriers(first: 2) { nodes { estimatedArrival } } }`)
		eqPaths(t, paths(r), "carriers.nodes.0.estimatedArrival", "carriers.nodes.1.estimatedArrival")
	})
	t.Run("skip and include", func(t *testing.T) {
		r := exec(`{ carrier(id: "1") { name estimatedArrival @skip(if: true) x: estimatedArrival @include(if: false) } }`)
		if len(r.Errors) != 0 {
			t.Fatalf("skipped fields must not error: %v", r.Errors)
		}
		r = e.eng.Execute(context.Background(), t1, gqllite.Request{
			Query:     `query($on: Boolean!) { carrier(id: "1") { estimatedArrival @include(if: $on) } }`,
			Variables: map[string]any{"on": true},
		})
		eqPaths(t, paths(r), "carrier.estimatedArrival")
	})
	t.Run("interface fragments", func(t *testing.T) {
		r := exec(`{ carriers(first: 10, orderBy: OLDEST) { nodes { pilots { assignedTo {
			__typename
			... on Carrier { estimatedArrival }
		} } } } }`)
		// Pilot A1 の割り当て先だけが Carrier
		eqPaths(t, paths(r), "carriers.nodes.0.pilots.0.assignedTo.estimatedArrival")
	})
	t.Run("plan cache returns the same errors", func(t *testing.T) {
		q := `{ carriers(first: 2) { nodes { name estimatedArrival } } }`
		first, _ := exec(q).MarshalJSON()
		second := exec(q)
		if !second.Stats.PlanCached {
			t.Fatalf("second request did not use the plan cache")
		}
		raw, _ := second.MarshalJSON()
		if string(first) != string(raw) {
			t.Fatalf("cached plan changed the result:\n%s\n%s", first, raw)
		}
	})
	t.Run("request errors omit data", func(t *testing.T) {
		for _, q := range []string{
			`{ carrier(id: "1") { nope } }`,                    // 検証エラー
			`{ carrier(id: "1") { name `,                       // 構文エラー
			`query($id: ID!) { carrier(id: $id) { name } }`,    // 変数の不足
			`{ carriers(first: 2147483648) { nodes { id } } }`, // 引数の変換エラー
		} {
			r := exec(q)
			raw, _ := r.MarshalJSON()
			if r.HasData || strings.Contains(string(raw), `"data"`) || len(r.Errors) != 1 {
				t.Errorf("%s: %s", q, raw)
			}
		}
	})
}

func eqPaths(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("error paths = %v, want %v", got, want)
	}
}
