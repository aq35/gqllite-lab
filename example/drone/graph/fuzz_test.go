package graph

import (
	"context"
	"testing"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/gqllite"
)

// FuzzDroneCursor は、クライアントが書き換えたカーソルを機体・飛行記録の一覧に渡す（issue #4）。
// 取得元のカーソルの解析（fleet.ParseDroneCursor・ParseFlightCursor）まで届く値でも、内部エラーにならず
// BAD_USER_INPUT か正常な結果になること。
func FuzzDroneCursor(f *testing.F) {
	eng, err := New(fleet.Fixture(), gqllite.DefaultConfig(), quiet())
	if err != nil {
		f.Fatal(err)
	}
	first := eng.Execute(context.Background(), admin, gqllite.Request{Query: `{ drones(first: 1) { pageInfo { endCursor } } drone(id: "d3") { flights(first: 1) { pageInfo { endCursor } } } }`})
	raw, _ := first.MarshalJSON()
	f.Add(string(raw))
	for _, s := range []string{"", "bogus", `{"n":"Alpha","i":"d1"}`, `{"t":"x"}`, "s:e30", "\x00"} {
		f.Add(s)
	}
	const q = `query($a: String) { drones(first: 2, after: $a) { nodes { id } } drone(id: "d3") { flights(first: 2, after: $a) { nodes { id } } } }`
	f.Fuzz(func(t *testing.T, cursor string) {
		r := eng.Execute(context.Background(), admin, gqllite.Request{Query: q, Variables: map[string]any{"a": cursor}})
		for _, e := range r.Errors {
			if e.Code() != gqllite.CodeBadUserInput {
				t.Fatalf("cursor %q: %s %s", cursor, e.Code(), e.Message)
			}
		}
	})
}
