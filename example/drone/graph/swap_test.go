package graph

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/example/drone/fleetdb/fleetdbtest"
	"github.com/aq35/gqllite-lab/gqllite"
)

// 取得元の差し替え（issue #3）: 同じ固定データ・時刻・主体で、インメモリ（fleet.Service）と DB（fleetdb.Store）の
// 公開結果（認可・並び順・ページング・null・エラー）が一致する。公開スキーマ・domain・authz・Register は同じものを使う。
//
// 一致するだけでは正しさの証明にならないので、期待値そのものは graph_test.go・detail_test.go（仕様から書いた値）と
// fleet の契約テスト（fleettest）で別に確かめている。

var swapQueries = []string{
	`{ viewer { subject role assignedDrone { id name } } }`,
	`{ drones { totalCount nodes { id name model statusLabel batteryLevel stale returnHomeAvailable capabilities reasonCodes } pageInfo { hasNextPage endCursor } } }`,
	`{ drones(first: 2) { edges { cursor node { id } } pageInfo { hasNextPage endCursor } } }`,
	`{ drones(first: 0) { totalCount nodes { id } pageInfo { hasNextPage } } }`,
	`{ a: drone(id: "d1") { id serialNumber maintenanceNote } b: drone(id: "d3") { id serialNumber } c: drone(id: "x1") { id } d: drone(id: "nope") { id } }`,
	`{ drones { nodes { id telemetry { version capturedAt observedAt stale batteryPct mode latitude longitude altitudeM diagnostics { version motorTempsC errorCodes } } } } }`,
	`{ drones { nodes { id flights(first: 2) { totalCount nodes { id startedAt distanceM drone { id } } pageInfo { hasNextPage endCursor } } } } }`,
	`{ drone(id: "d3") { flights(first: 10) { edges { cursor node { id } } } } }`,
	`{ drones(after: "bogus") { nodes { id } } }`,
	`{ drone(id: "d1") { flights(after: "bogus") { nodes { id } } } }`,
}

var swapPrincipals = map[string]*gqllite.Principal{
	"admin": admin, "op1": op1, "op3": op3, "opNone": opNone, "admin2": admin2, "guest": guest, "noData": noData, "anonymous": nil,
}

func TestSwapMemoryAndDB(t *testing.T) {
	dbs := fleetdbtest.Available()
	if len(dbs) == 0 {
		t.Skip("set GQLLITE_TEST_MYSQL_DSN and/or GQLLITE_TEST_PG_DSN to compare with the DB implementation")
	}
	memSvc := fleet.Fixture()
	mem := newEngine(t, memSvc)
	for _, db := range dbs {
		t.Run(db.Name, func(t *testing.T) {
			store := db.Open(t, "fg_", fleet.Fixture())
			dbe, err := New(store, gqllite.DevelopmentConfig(), quiet())
			if err != nil {
				t.Fatal(err)
			}
			run := func(eng *gqllite.Engine, p *gqllite.Principal, q string, vars map[string]any) string {
				resp := eng.Execute(context.Background(), p, gqllite.Request{Query: q, Variables: vars})
				b, _ := resp.MarshalJSON()
				return string(b)
			}
			for name, p := range swapPrincipals {
				for _, q := range swapQueries {
					want, got := run(mem, p, q, nil), run(dbe, p, q, nil)
					if want != got {
						t.Errorf("%s %s\nmemory: %s\ndb:     %s", name, q, want, got)
					}
				}
				// ページを最後までたどる（カーソルはそれぞれの実装が返したもの）
				for _, first := range []int{1, 2, 3, 5} {
					pagesMem, pagesDB := walk(t, mem, p, first), walk(t, dbe, p, first)
					if pagesMem != pagesDB {
						t.Errorf("%s first=%d\nmemory: %s\ndb:     %s", name, first, pagesMem, pagesDB)
					}
				}
			}
			// 部分取得: DB の実装は要求された列だけを読む。メモリの実装は全部を返す
			run(dbe, admin, `{ drones { nodes { name } } }`, nil)
			eq(t, "columns without parts", store.LastColumns("ListDrones"), []string{"id", "tenant_id", "name", "model"})
			run(dbe, admin, `{ drones { nodes { serialNumber } } }`, nil)
			eq(t, "columns with serial", store.LastColumns("ListDrones"), []string{"id", "tenant_id", "name", "model", "serial_number"})
		})
	}
}

// walk は drones と d3 の flights のページを first 件ずつ最後までたどり、結果を JSON で返す。
func walk(t *testing.T, eng *gqllite.Engine, p *gqllite.Principal, first int) string {
	t.Helper()
	var out []any
	for _, q := range []string{
		`query($first: Int, $after: String) { list: drones(first: $first, after: $after) { totalCount nodes { id } pageInfo { hasNextPage endCursor } } }`,
		`query($first: Int, $after: String) { drone(id: "d3") { list: flights(first: $first, after: $after) { totalCount nodes { id } pageInfo { hasNextPage endCursor } } } }`,
	} {
		var after any
		for i := 0; i < 20; i++ {
			resp := eng.Execute(context.Background(), p, gqllite.Request{Query: q, Variables: map[string]any{"first": first, "after": after}})
			b, _ := resp.MarshalJSON()
			out = append(out, json.RawMessage(b))
			var r struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			_ = json.Unmarshal(b, &r)
			var conn struct {
				PageInfo struct {
					HasNextPage bool    `json:"hasNextPage"`
					EndCursor   *string `json:"endCursor"`
				} `json:"pageInfo"`
			}
			raw := r.Data["list"]
			if d, ok := r.Data["drone"]; ok {
				var x struct {
					List json.RawMessage `json:"list"`
				}
				_ = json.Unmarshal(d, &x)
				raw = x.List
			}
			if json.Unmarshal(raw, &conn) != nil || !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == nil {
				break
			}
			after = *conn.PageInfo.EndCursor
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}
