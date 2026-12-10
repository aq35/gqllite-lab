package graph

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aq35/gqllite-lab/example/drone/apperr"
	"github.com/aq35/gqllite-lab/example/drone/authz"
	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/example/drone/fleetdb/fleetdbtest"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
)

// 取得元の契約テスト（issue #3）: gqltest.SourceContract をインメモリ（fleet.Service）と DB（fleetdb.Store）の
// 両方に適用する。期待値は実装を動かして作らず、業務仕様（authz の規則と「名前順、同名は ID 順」）から書いた。

// contractFixture は同名の機体（並びのタイ）・テレメトリの無い機体・別テナントを含む固定データ。
// 登録の順番は並び順と逆にしてある（挿入順に頼った実装を見つける）。
//
//	t1: c2 Alpha, c1 Alpha（同名。ID 順で c1 が先）, c3 Bravo, c4 Charlie, c5 Delta（テレメトリなし）
//	t2: z1 Zulu
func contractFixture() *fleet.Service {
	s := fleet.New(func() time.Time { return fleet.Base })
	add := func(tenant string, id fleet.DroneID, name string) {
		s.AddDrone(fleet.Drone{ID: id, TenantID: tenant, Name: name, Model: "QX-4", SerialNumber: "SN-" + string(id), MaintenanceNote: "note " + string(id)})
	}
	add("t2", "z1", "Zulu")
	add("t1", "c5", "Delta")
	add("t1", "c4", "Charlie")
	add("t1", "c3", "Bravo")
	add("t1", "c2", "Alpha")
	add("t1", "c1", "Alpha")
	for i, id := range []fleet.DroneID{"c1", "c2", "c3", "c4", "z1"} {
		s.PutSnapshot(id, func(sn *fleet.Snapshot) {
			*sn = fleet.Snapshot{ObservedAt: fleet.Base, BatteryPct: 50 + i, Mode: "IDLE"}
		})
	}
	return s
}

var (
	opC2      = principal("opc2", "t1", authz.Operator, "c2")
	opForeign = principal("opz1", "t1", authz.Operator, "z1") // 担当が別テナントの機体（見えてはいけない）
	opGhost   = principal("opgh", "t1", authz.Operator, "nope")
	unknown   = principal("", "t1", authz.Admin, "") // 主体の識別子が空
)

// contractExpect は仕様から書いた、主体ごとに見えるべき機体（並び順どおり）。
var contractExpect = []gqltest.Visible{
	{Name: "admin", Principal: admin, IDs: []string{"c1", "c2", "c3", "c4", "c5"}},
	{Name: "operator", Principal: opC2, IDs: []string{"c2"}},
	{Name: "operator-unassigned", Principal: opNone, IDs: nil},
	{Name: "operator-foreign-assignment", Principal: opForeign, IDs: nil},
	{Name: "operator-missing-assignment", Principal: opGhost, IDs: nil},
	{Name: "guest", Principal: guest, IDs: nil},
	{Name: "no-app-principal", Principal: noData, IDs: nil},
	{Name: "empty-subject", Principal: unknown, IDs: nil},
	{Name: "admin-other-tenant", Principal: admin2, IDs: []string{"z1"}},
}

// adapter は契約テストの対象の実装 1 つ。
type adapter struct {
	name string
	open func(t *testing.T, svc *fleet.Service) fleet.Reader
	// 実装ごとの操作（版を進める・詳細を消す・失敗を入れる）。無い能力は nil（その確認は行わない）。
	advance func(r fleet.Reader, id fleet.DroneID)
	onSnap  func(r fleet.Reader, f func())
	drop    func(t *testing.T, r fleet.Reader, id fleet.DroneID, version int64)
	fail    func(r fleet.Reader, id fleet.DroneID, err error)
}

func adapters() []adapter {
	out := []adapter{{
		name:    "memory",
		open:    func(_ *testing.T, svc *fleet.Service) fleet.Reader { return svc },
		advance: func(r fleet.Reader, id fleet.DroneID) { r.(*fleet.Service).PutSnapshot(id, func(*fleet.Snapshot) {}) },
		onSnap:  func(r fleet.Reader, f func()) { r.(*fleet.Service).AfterSnapshots = f },
		drop: func(_ *testing.T, r fleet.Reader, id fleet.DroneID, v int64) {
			r.(*fleet.Service).DropDiagnostics(id, v)
		},
		fail: func(r fleet.Reader, id fleet.DroneID, err error) { r.(*fleet.Service).FailSnapshot(id, err) },
	}}
	for _, db := range fleetdbtest.Available() {
		out = append(out, adapter{
			name: db.Name,
			open: func(t *testing.T, svc *fleet.Service) fleet.Reader { return db.Open(t, "fc_", svc) },
			advance: func(r fleet.Reader, id fleet.DroneID) {
				st := r.(interface {
					PutSnapshot(context.Context, string, fleet.DroneID, func(*fleet.Snapshot)) error
				})
				if err := st.PutSnapshot(context.Background(), "t1", id, func(*fleet.Snapshot) {}); err != nil {
					panic(err)
				}
			},
			onSnap: func(r fleet.Reader, f func()) { setAfterSnapshots(r, f) },
			drop: func(t *testing.T, r fleet.Reader, id fleet.DroneID, v int64) {
				st := r.(interface {
					DropDiagnostics(context.Context, string, fleet.DroneID, int64) error
				})
				if err := st.DropDiagnostics(context.Background(), "t1", id, v); err != nil {
					t.Fatal(err)
				}
			},
			// DB の実装には失敗を入れる手段が無い（部分的な失敗の確認はメモリの実装で行う）
		})
	}
	return out
}

func TestSourceContract(t *testing.T) {
	if len(fleetdbtest.Available()) == 0 {
		t.Log("no DSN: the contract runs on the memory implementation only (set GQLLITE_TEST_MYSQL_DSN / GQLLITE_TEST_PG_DSN for the DB)")
	}
	const listQuery = `query($first: Int, $after: String) { drones(first: $first, after: $after) { totalCount nodes { id } pageInfo { hasNextPage endCursor } } }`
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			var cur fleet.Reader // いま実行している Engine の実装（Engine を作るたびに新しい固定データ）
			engine := func(t *testing.T) *gqllite.Engine {
				cur = a.open(t, contractFixture())
				eng, err := New(cur, gqllite.DevelopmentConfig(), quiet())
				if err != nil {
					t.Fatal(err)
				}
				return eng
			}
			// advanceOnce は次の Snapshots の直後に c1 の版を 1 つ進める。
			advanceOnce := func(t *testing.T) {
				r := cur
				var once sync.Once
				a.onSnap(r, func() {
					once.Do(func() {
						a.onSnap(r, nil)
						a.advance(r, "c1")
					})
				})
			}
			c := gqltest.SourceContract{
				Engine:    engine,
				List:      &gqltest.ListContract{Source: "fleet.ListDrones", Query: listQuery, Path: []string{"drones"}, Expect: contractExpect},
				Item:      &gqltest.ItemContract{Source: "fleet.GetDrones", Query: `query($id: ID!) { drone(id: $id) { id } }`, Path: []string{"drone"}, Unknown: "zz-unknown"},
				Anonymous: &gqltest.AnonymousContract{ErrorCode: gqllite.CodeUnauthenticated},
				Cancel:    true,
				Parts: &gqltest.PartsContract{Source: "fleet.ListDrones", Principal: admin, Cases: []gqltest.PartsCase{
					{Query: `{ drones { nodes { id name statusLabel } } }`, Fields: nil},
					{Query: `{ drones { nodes { serialNumber } } }`, Fields: []string{fleet.PartSerial}},
					{Query: `{ drones { nodes { maintenanceNote serialNumber } } }`, Fields: []string{fleet.PartMaintenance, fleet.PartSerial}},
					{Query: `{ a: drones { nodes { serialNumber } } b: drones { nodes { maintenanceNote } } }`, Fields: []string{fleet.PartMaintenance, fleet.PartSerial}},
				}},
				Snapshot: &gqltest.SnapshotContract{
					Principal:     admin,
					Query:         `{ one: drone(id: "c1") { telemetry { version } } drones { nodes { telemetry { version } } } again: drone(id: "c1") { telemetry { version } } }`,
					VersionPaths:  [][]any{{"one", "telemetry", "version"}, {"drones", "nodes", 0, "telemetry", "version"}, {"again", "telemetry", "version"}},
					AdvanceDuring: advanceOnce,
					Detail: &gqltest.PinnedDetail{
						Query:             `{ drone(id: "c1") { telemetry { version diagnostics { version } } } }`,
						VersionPath:       []any{"drone", "telemetry", "version"},
						DetailVersionPath: []any{"drone", "telemetry", "diagnostics", "version"},
						DetailPath:        "drone.telemetry.diagnostics",
						DropPinned:        func(t *testing.T) { a.drop(t, cur, "c1", 1) },
						UnavailableCode:   string(apperr.VersionUnavailable),
					},
				},
			}
			if a.fail != nil {
				c.PartialFailure = &gqltest.FailureContract{
					Inject: func(t *testing.T, _ *gqllite.Engine) {
						a.fail(cur, "c3", apperr.New(apperr.NotSupported, "telemetry is not supported", nil, fmt.Errorf("gateway down")))
					},
					Query:     `{ drones { nodes { id telemetry { mode } } } }`,
					Principal: admin,
					FailPath:  "drones.nodes.2.telemetry",
					ErrorCode: "NOT_SUPPORTED",
					OKPaths:   [][]any{{"drones", "nodes", 0, "telemetry"}, {"drones", "nodes", 3, "telemetry"}},
				}
			}
			c.Run(t)

			// 1 回の呼び出しのキーの上限（50）を超える要求は分割される（固定データは大きいものを使う。100 機の飛行記録 → 2 回）
			split := gqltest.SourceContract{
				Engine: func(t *testing.T) *gqllite.Engine {
					eng, err := New(a.open(t, fleet.Scaled(120)), gqllite.DevelopmentConfig(), quiet())
					if err != nil {
						t.Fatal(err)
					}
					return eng
				},
				Split: &gqltest.SplitContract{Source: "fleet.FlightsByDrone", Query: `{ drones(first: 100) { nodes { flights(first: 1) { nodes { id } } } } }`, Principal: admin, Keys: 100, MaxKeys: 50},
			}
			split.Run(t)
		})
	}
}

// TestIsolationOnBothSources は、フィールド 1 つだけを選んだときと全部を選んだときの値が一致することを
// （部分取得で取る列が変わる）両方の実装で確かめる。
func TestIsolationOnBothSources(t *testing.T) {
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			eng, err := New(a.open(t, fleet.Fixture()), gqllite.DevelopmentConfig(), quiet())
			if err != nil {
				t.Fatal(err)
			}
			gqltest.CheckIsolation(t, eng, admin, `{ drones { nodes { %s } } }`, []any{"drones", "nodes"}, "Drone")
			gqltest.CheckIsolation(t, eng, admin, `{ drones { nodes { telemetry { %s } } } }`, []any{"drones", "nodes"}, "Telemetry")
		})
	}
}

func setAfterSnapshots(r fleet.Reader, f func()) {
	st := r.(interface{ SetAfterSnapshots(func()) })
	st.SetAfterSnapshots(f)
}
