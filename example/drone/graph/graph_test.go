package graph

// 受け入れテスト（issue #2）。DB を使わず、メモリ上のフリートだけで動く。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/example/drone/apperr"
	"github.com/aq35/gqllite-lab/example/drone/authz"
	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newEngine(t testing.TB, svc *fleet.Service) *gqllite.Engine {
	t.Helper()
	eng, err := New(svc, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func principal(sub, tenant string, role authz.Role, assigned string) *gqllite.Principal {
	return &gqllite.Principal{Subject: sub, TenantID: tenant, Roles: []string{string(role)},
		Data: authz.Principal{Subject: sub, TenantID: tenant, Role: role, AssignedDroneID: assigned}}
}

var (
	admin  = principal("admin", "t1", authz.Admin, "")
	op1    = principal("op1", "t1", authz.Operator, "d1")
	op3    = principal("op3", "t1", authz.Operator, "d3")
	opNone = principal("op0", "t1", authz.Operator, "")
	admin2 = principal("admin2", "t2", authz.Admin, "")
	guest  = principal("guest", "t1", "Guest", "")
	// アプリの主体（Data）が無い。Roles に Admin があっても機体は見せない
	noData = &gqllite.Principal{Subject: "nodata", TenantID: "t1", Roles: []string{"Admin"}}
)

func noErrors(t testing.TB, r *gqltest.Result) {
	t.Helper()
	if len(r.Errors) > 0 {
		t.Fatalf("errors: %s", r.Raw)
	}
}

func ids(v any) []string {
	list, _ := v.([]any)
	out := []string{}
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, fmt.Sprint(m["id"]))
		}
	}
	return out
}

func eq(t testing.TB, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

func TestViewer(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	r := gqltest.Do(t, eng, op1, `{ viewer { subject tenantId role assignedDrone { id name telemetry { version stale } } } }`, nil)
	noErrors(t, r)
	eq(t, "role", r.At("viewer", "role"), "Operator")
	eq(t, "assigned", r.At("viewer", "assignedDrone", "id"), "d1")
	eq(t, "stale", r.At("viewer", "assignedDrone", "telemetry", "stale"), false)

	r = gqltest.Do(t, eng, admin, `{ viewer { role assignedDrone { id } } }`, nil)
	noErrors(t, r)
	eq(t, "admin assigned", r.At("viewer", "assignedDrone"), nil)

	r = gqltest.Do(t, eng, nil, `{ viewer { subject } }`, nil)
	if len(r.Errors) != 1 || r.Errors[0].Code() != gqllite.CodeUnauthenticated || r.At("viewer") != nil {
		t.Errorf("anonymous viewer: %s", r.Raw)
	}
}

// 認可の表: 一覧・単件・リレーション・件数が、どの主体でも同じ「見てよい機体」の集合で絞られる。
func TestAuthorizationMatrix(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	const q = `{
	  drones(first: 50) { totalCount nodes { id flights(first: 50) { totalCount nodes { id drone { id } } } } }
	  d1: drone(id: "d1") { id } d2: drone(id: "d2") { id } d3: drone(id: "d3") { id } d4: drone(id: "d4") { id }
	  x1: drone(id: "x1") { id } unknown: drone(id: "nope") { id }
	}`
	cases := []struct {
		name    string
		p       *gqllite.Principal
		visible []string // 名前順
	}{
		{"admin", admin, []string{"d1", "d2", "d3", "d4"}},
		{"operator assigned d1", op1, []string{"d1"}},
		{"operator assigned d3", op3, []string{"d3"}},
		{"operator unassigned", opNone, []string{}},
		{"admin of other tenant", admin2, []string{"x1"}},
		{"unknown role", guest, []string{}},
		{"no app principal", noData, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := gqltest.Do(t, eng, c.p, q, nil)
			noErrors(t, r)
			eq(t, "list", ids(r.At("drones", "nodes")), c.visible)
			eq(t, "totalCount", r.At("drones", "totalCount"), float64(len(c.visible)))
			for _, id := range []string{"d1", "d2", "d3", "d4", "x1"} {
				got := r.At(id)
				if slices.Contains(c.visible, id) {
					eq(t, "single "+id, r.At(id, "id"), id)
				} else if got != nil {
					t.Errorf("single %s leaked: %v", id, got)
				}
			}
			// 見てはいけない機体は、存在しない機体と同じ（null、エラーなし）
			eq(t, "unknown", r.At("unknown"), nil)
			for i := range c.visible {
				fl := r.At("drones", "nodes", i, "flights")
				nodes, _ := r.At("drones", "nodes", i, "flights", "nodes").([]any)
				eq(t, "flights totalCount", fl.(map[string]any)["totalCount"], float64(len(nodes)))
				for j := range nodes {
					d := r.At("drones", "nodes", i, "flights", "nodes", j, "drone", "id")
					if !slices.Contains(c.visible, fmt.Sprint(d)) {
						t.Errorf("flight drone %v is not visible", d)
					}
				}
			}
		})
	}
	t.Run("anonymous", func(t *testing.T) {
		r := gqltest.Do(t, eng, nil, q, nil)
		if r.Data != nil || len(r.Errors) == 0 || strings.Contains(string(r.Raw), `"d1"`) {
			t.Fatalf("anonymous: %s", r.Raw)
		}
		for _, e := range r.Errors {
			if e.Code() != gqllite.CodeUnauthenticated {
				t.Errorf("code = %s", e.Code())
			}
		}
	})
}

func TestFieldPermissions(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	const q = `{ drone(id: "d1") { serialNumber maintenanceNote } }`
	r := gqltest.Do(t, eng, admin, q, nil)
	noErrors(t, r)
	eq(t, "admin note", r.At("drone", "maintenanceNote"), "note for d1")

	r = gqltest.Do(t, eng, op1, q, nil)
	eq(t, "operator serial", r.At("drone", "serialNumber"), "SN-d1")
	eq(t, "operator note", r.At("drone", "maintenanceNote"), nil)
	if len(r.Errors) != 1 || r.Errors[0].Code() != gqllite.CodeForbidden || r.Errors[0].PathString() != "drone.maintenanceNote" {
		t.Errorf("errors: %s", r.Raw)
	}
}

// 同じロールの別の利用者が計画のキャッシュを共有しても、見える機体は混ざらない。
func TestPlanCacheDoesNotMixUsers(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	const q = `{ drones { nodes { id telemetry { version } } } }`
	do := func(p *gqllite.Principal) (*gqllite.Response, []string) {
		resp := eng.Execute(context.Background(), p, gqllite.Request{Query: q})
		raw, _ := resp.MarshalJSON()
		var got []string
		for _, id := range []string{"d1", "d2", "d3", "d4"} {
			if strings.Contains(string(raw), `"id":"`+id+`"`) {
				got = append(got, id)
			}
		}
		return resp, got
	}
	r1, got1 := do(op1)
	r3, got3 := do(op3)
	if r1.Stats.PlanCached || !r3.Stats.PlanCached {
		t.Errorf("plan cached: op1=%v op3=%v (want false, true)", r1.Stats.PlanCached, r3.Stats.PlanCached)
	}
	eq(t, "op1", got1, []string{"d1"})
	eq(t, "op3", got3, []string{"d3"})
}

// I/O の回数は機体の数によらない（キーの分割だけが増える）。
func TestIOCountsDoNotGrowWithDrones(t *testing.T) {
	const q = `{ drones(first: 100) { totalCount nodes {
	  id name batteryLevel telemetry { version stale }
	  flights(first: 2) { totalCount nodes { id drone { name batteryLevel stale } } }
	} } }`
	for _, n := range []int{1, 20, 100} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			svc := fleet.Scaled(n)
			eng := newEngine(t, svc)
			rec := gqltest.Record(eng)
			r := gqltest.Do(t, eng, admin, q, nil)
			noErrors(t, r)
			eq(t, "drones", len(ids(r.At("drones", "nodes"))), n)
			chunks := (n + 49) / 50 // SourceMaxKeys(50)
			want := map[string]int{"ListDrones": 1, "Snapshots": 1, "FlightsByDrone": chunks, "GetDrones": chunks}
			for m, w := range want {
				eq(t, m+" calls", svc.Calls(m), w)
			}
			// 論理的な呼び出し（階層ごとに 1 回。分割を除く）は件数によらず一定
			for _, s := range []string{"fleet.ListDrones", "fleet.FlightsByDrone", "fleet.GetDrones"} {
				eq(t, s+" groups", rec.SourceGroups(s), 1)
			}
			// 階層 4（Flight.drone）のスナップショットは階層 2 の結果を再利用する
			eq(t, "snapshot batch calls", rec.BatchCount("fleet.Snapshots"), 1)
			eq(t, "snapshot keys", svc.Keys("Snapshots"), n)
			t.Logf("drones=%d: ListDrones=1 FlightsByDrone=%d GetDrones=%d Snapshots=1 (key chunks of 50)", n, chunks, chunks)
		})
	}
}

func TestAliasesAndPages(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	// 同じ ID・同じ条件のエイリアスは 1 回の取得にまとまる
	r := gqltest.Do(t, eng, admin, `{ a: drone(id: "d1") { name } b: drone(id: "d1") { model } c: drone(id: "d3") { name } }`, nil)
	noErrors(t, r)
	eq(t, "GetDrones calls", svc.Calls("GetDrones"), 1)
	eq(t, "GetDrones keys", svc.Keys("GetDrones"), 2)
	eq(t, "b.model", r.At("b", "model"), "QX-4")

	// 違うページ条件は結果を共有しない
	svc.ResetCounters()
	r = gqltest.Do(t, eng, admin, `{ x: drones(first: 1) { nodes { id } } y: drones(first: 3) { nodes { id } } }`, nil)
	noErrors(t, r)
	eq(t, "x", ids(r.At("x", "nodes")), []string{"d1"})
	eq(t, "y", ids(r.At("y", "nodes")), []string{"d1", "d2", "d3"})
	eq(t, "ListDrones calls", svc.Calls("ListDrones"), 2)

	// 親ごとのページング（空の結果・hasNext・件数・endCursor）
	r = gqltest.Do(t, eng, admin, `{ drones { nodes { id flights(first: 2) { totalCount pageInfo { hasNextPage endCursor } nodes { id } } } } }`, nil)
	noErrors(t, r)
	type want struct {
		total   float64
		hasNext bool
		ids     []string
	}
	for i, w := range []want{
		{3, true, []string{"d1-f1", "d1-f2"}},
		{0, false, []string{}},
		{5, true, []string{"d3-f1", "d3-f2"}},
		{1, false, []string{"d4-f1"}},
	} {
		eq(t, fmt.Sprint("total ", i), r.At("drones", "nodes", i, "flights", "totalCount"), w.total)
		eq(t, fmt.Sprint("hasNext ", i), r.At("drones", "nodes", i, "flights", "pageInfo", "hasNextPage"), w.hasNext)
		eq(t, fmt.Sprint("ids ", i), ids(r.At("drones", "nodes", i, "flights", "nodes")), w.ids)
	}
	eq(t, "empty endCursor", r.At("drones", "nodes", 1, "flights", "pageInfo", "endCursor"), nil)

	// 次のページ
	cur := r.At("drones", "nodes", 2, "flights", "pageInfo", "endCursor")
	r = gqltest.Do(t, eng, admin, `query($c: String) { drone(id: "d3") { flights(first: 2, after: $c) { nodes { id } } } }`, map[string]any{"c": cur})
	noErrors(t, r)
	eq(t, "page 2", ids(r.At("drone", "flights", "nodes")), []string{"d3-f3", "d3-f4"})

	// Query 直下の一覧の次のページ（並び順は名前、同名は ID）
	r = gqltest.Do(t, eng, admin, `{ drones(first: 2) { pageInfo { endCursor } nodes { id } } }`, nil)
	noErrors(t, r)
	r = gqltest.Do(t, eng, admin, `query($c: String) { drones(first: 2, after: $c) { pageInfo { hasNextPage } nodes { id } } }`, map[string]any{"c": r.At("drones", "pageInfo", "endCursor")})
	noErrors(t, r)
	eq(t, "drones page 2", ids(r.At("drones", "nodes")), []string{"d3", "d4"})
	eq(t, "drones hasNext", r.At("drones", "pageInfo", "hasNextPage"), false)

	// 別の一覧のカーソルは拒否する
	r = gqltest.Do(t, eng, admin, `query($c: String) { drones(after: $c) { nodes { id } } }`, map[string]any{"c": cur})
	if len(r.Errors) != 1 || r.Errors[0].Code() != gqllite.CodeBadUserInput {
		t.Errorf("foreign cursor: %s", r.Raw)
	}
}

func TestTotalCountOnlyWhenSelected(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	noErrors(t, gqltest.Do(t, eng, admin, `{ drones { nodes { flights { nodes { id } } } } }`, nil))
	eq(t, "no totals", svc.Calls("ListDrones.total")+svc.Calls("FlightsByDrone.total"), 0)
	noErrors(t, gqltest.Do(t, eng, admin, `{ drones { totalCount nodes { flights { totalCount } } } }`, nil))
	eq(t, "drones total", svc.Calls("ListDrones.total"), 1)
	eq(t, "flights total", svc.Calls("FlightsByDrone.total"), 1)
}

func TestPartialFailureAndErrorMapping(t *testing.T) {
	svc := fleet.Fixture()
	svc.FailSnapshot("d3", apperr.New(apperr.NotSupported, "telemetry is not supported", map[string]string{"model": "HX-8"}, errors.New("gateway v1 has no telemetry")))
	svc.FailFlights("d1", apperr.New(apperr.Internal, "flight log unavailable", nil, errors.New("db down at 10.0.0.5")))
	eng := newEngine(t, svc)
	ctx := apperr.WithRequestID(context.Background(), "req-123")
	resp := eng.Execute(ctx, admin, gqllite.Request{Query: `{
	  drones { nodes { id batteryLevel telemetry { version } } }
	  a: drone(id: "d1") { id flights { totalCount } }
	  c: drone(id: "d3") { id flights { totalCount } }
	}`})
	raw, _ := resp.MarshalJSON()
	s := string(raw)
	if strings.Contains(s, "gateway v1") || strings.Contains(s, "10.0.0.5") || strings.Contains(s, "flight log unavailable") {
		t.Fatalf("cause leaked: %s", s)
	}
	byPath := map[string]*gqllite.Error{}
	for _, e := range resp.Errors {
		byPath[strings.TrimSpace(fmt.Sprintln(e.Path...))] = e
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	eq(t, "error paths", paths, []string{"a flights", "drones nodes 2 batteryLevel", "drones nodes 2 telemetry"})
	tel := byPath["drones nodes 2 telemetry"]
	eq(t, "telemetry code", tel.Code(), "NOT_SUPPORTED")
	eq(t, "telemetry params", tel.Extensions["params"], map[string]any{"model": "HX-8"})
	eq(t, "request id", tel.Extensions["requestId"], "req-123")
	fl := byPath["a flights"]
	eq(t, "flights code", fl.Code(), gqllite.CodeInternal)
	eq(t, "flights message", fl.Message, "internal error")
	eq(t, "flights request id", fl.Extensions["requestId"], "req-123")
	// 失敗した親だけが null になり、同じ呼び出しの他の親は成功する
	if !strings.Contains(s, `"a":null`) || !strings.Contains(s, `"c":{"id":"d3","flights":{"totalCount":5}}`) {
		t.Errorf("partial result: %s", s)
	}
	eq(t, "FlightsByDrone calls", svc.Calls("FlightsByDrone"), 1)
	if !strings.Contains(s, `"id":"d1","batteryLevel":"HIGH","telemetry":{"version":1}`) {
		t.Errorf("other drones' telemetry: %s", s)
	}
}

// 取得の途中でバックエンドの版が進んでも、リクエストの中ではどこに現れても同じ版を返す。次のリクエストは新しい版を返す。
func TestSnapshotConsistentWithinRequest(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	bumped := false
	svc.AfterSnapshots = func() {
		if bumped {
			return
		}
		bumped = true
		for _, id := range []fleet.DroneID{"d1", "d3"} {
			svc.PutSnapshot(id, func(s *fleet.Snapshot) { s.BatteryPct -= 10 })
		}
	}
	const q = `{
	  drones { nodes { id telemetry { version batteryPct } flights(first: 1) { nodes { drone { id batteryLevel telemetry { version batteryPct } } } } } }
	  viewer { assignedDrone { telemetry { version } } }
	}`
	versions := func(r *gqltest.Result) map[string][]any {
		out := map[string][]any{}
		nodes, _ := r.At("drones", "nodes").([]any)
		for i := range nodes {
			id := fmt.Sprint(r.At("drones", "nodes", i, "id"))
			out[id] = append(out[id], r.At("drones", "nodes", i, "telemetry", "version"))
			if v := r.At("drones", "nodes", i, "flights", "nodes", 0, "drone", "telemetry", "version"); v != nil {
				out[id] = append(out[id], v)
			}
		}
		return out
	}
	r := gqltest.Do(t, eng, admin, q, nil)
	noErrors(t, r)
	eq(t, "snapshot calls", svc.Calls("Snapshots"), 1)
	eq(t, "d1 versions", versions(r)["d1"], []any{float64(1), float64(1)})
	eq(t, "d3 versions", versions(r)["d3"], []any{float64(1), float64(1)})
	eq(t, "d1 battery (nested)", r.At("drones", "nodes", 0, "flights", "nodes", 0, "drone", "telemetry", "batteryPct"), float64(82))

	r = gqltest.Do(t, eng, op1, `{ drone(id: "d1") { telemetry { version batteryPct } } }`, nil)
	noErrors(t, r)
	eq(t, "next request version", r.At("drone", "telemetry", "version"), float64(2))
	eq(t, "next request battery", r.At("drone", "telemetry", "batteryPct"), float64(72))
}

// 値のリスト（ラッパーのオブジェクトなし）。null（テレメトリなし）と空のリストを区別する。
func TestValueLists(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	r := gqltest.Do(t, eng, admin, `{ drones { nodes { id caps: capabilities reasonCodes } } }`, nil)
	noErrors(t, r)
	eq(t, "d1 caps", r.At("drones", "nodes", 0, "caps"), []any{"HOLD", "RETURN_HOME", "LAND"})
	eq(t, "d1 reasons", r.At("drones", "nodes", 0, "reasonCodes"), []any{})
	eq(t, "d2 caps", r.At("drones", "nodes", 1, "caps"), []any{"TAKE_OFF"})
	eq(t, "d3 caps (stale)", r.At("drones", "nodes", 2, "caps"), []any{})
	eq(t, "d3 reasons", r.At("drones", "nodes", 2, "reasonCodes"), []any{"TELEMETRY_STALE", "BATTERY_LOW"})
	eq(t, "d4 caps (no telemetry)", r.At("drones", "nodes", 3, "caps"), nil)
}

// 計算フィールドだけを選んでも、すべてを選んでも同じ結果になる。
func TestIsolation(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	gqltest.CheckIsolation(t, eng, admin, `{ drones { nodes { %s } } }`, []any{"drones", "nodes"}, "Drone")
	gqltest.CheckIsolation(t, eng, admin, `{ drones { nodes { telemetry { %s } } } }`, []any{"drones", "nodes"}, "Telemetry")
}

func TestQuerySendsNoCommands(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	noErrors(t, gqltest.Do(t, eng, admin, `{ viewer { role } drones { totalCount nodes { id serialNumber maintenanceNote batteryLevel stale returnHomeAvailable telemetry { version mode } flights { totalCount nodes { id drone { id } } } } } }`, nil))
	eq(t, "commands", svc.CommandsSent(), 0)
}

func TestCancellation(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	started := make(chan struct{})
	svc.Block = func(ctx context.Context, method string) error {
		if method == "ListDrones" {
			close(started)
			<-ctx.Done() // 取得元は ctx のキャンセルを守る
			return ctx.Err()
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	resp := eng.Execute(ctx, admin, gqllite.Request{Query: `{ drones { nodes { id } } }`})
	if len(resp.Errors) != 1 || resp.Errors[0].Code() != gqllite.CodeTimeout || resp.Data != nil {
		raw, _ := resp.MarshalJSON()
		t.Fatalf("canceled: %s", raw)
	}
}

func TestLimits(t *testing.T) {
	cfg := gqllite.DevelopmentConfig()
	cfg.MaxCost = 1000
	eng, err := New(fleet.Fixture(), cfg, quiet())
	if err != nil {
		t.Fatal(err)
	}
	r := gqltest.Do(t, eng, admin, `{ drones(first: 101) { nodes { id } } }`, nil)
	if len(r.Errors) != 1 || r.Errors[0].Code() != gqllite.CodeBadUserInput {
		t.Errorf("first over max: %s", r.Raw)
	}
	r = gqltest.Do(t, eng, admin, `{ drones(first: 100) { nodes { flights(first: 50) { nodes { id } } } } }`, nil)
	if len(r.Errors) != 1 || r.Errors[0].Code() != gqllite.CodeQueryTooCostly {
		t.Errorf("cost: %s", r.Raw)
	}
}
