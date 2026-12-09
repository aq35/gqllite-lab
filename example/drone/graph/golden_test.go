package graph

import (
	"testing"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
)

// 変更の確認（issue #4）: 認可・機微な値の流れ（Explain）と、代表的なクエリの計画・I/O・コスト・認可の判定を
// golden にする。スキーマ・登録・認可の規則・取得元の変更で変わった箇所が、PR の差分としてレビューできる。
//
//	GQLLITE_UPDATE_GOLDEN=1 go test ./example/drone/graph -run TestGolden

func TestGoldenExplain(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	gqltest.Golden(t, "testdata/explain.golden", eng.Explain().Text())
}

func TestGoldenQueryReport(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	const list = `{ drones(first: 20) { totalCount nodes { id name statusLabel telemetry { version stale } } } }`
	const detail = `{ drone(id: "d1") { id serialNumber maintenanceNote telemetry { version diagnostics { version errorCodes } } flights(first: 2) { totalCount nodes { id drone { name } } } } }`
	cases := []gqltest.ReportCase{
		{Name: "list/admin", Principal: admin, Query: list},
		{Name: "list/operator", Principal: op1, Query: list},
		{Name: "list/operator-unassigned", Principal: opNone, Query: list},
		{Name: "list/anonymous", Principal: nil, Query: list},
		{Name: "detail/admin", Principal: admin, Query: detail},
		{Name: "detail/operator", Principal: op1, Query: detail},
		{Name: "detail/guest", Principal: guest, Query: detail},
		{Name: "nested/admin", Principal: admin, Query: `{ drones(first: 100) { nodes { telemetry { mode } flights(first: 2) { nodes { drone { batteryLevel } } } } } }`},
	}
	gqltest.Golden(t, "testdata/queries.golden", gqltest.QueryReport(t, eng, cases))
}
