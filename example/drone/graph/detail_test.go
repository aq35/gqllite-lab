package graph

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
)

// 大きな詳細（診断）は選ばれたときだけ、スナップショットと同じ版を指定して取得する。

func TestDiagnosticsOnlyWhenSelected(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	r := gqltest.Do(t, eng, admin, `{ drones { nodes { id telemetry { version } } } }`, nil)
	noErrors(t, r)
	eq(t, "DiagnosticsAt calls (not selected)", svc.Calls("DiagnosticsAt"), 0)

	r = gqltest.Do(t, eng, admin, `{ drones { nodes { id telemetry { version diagnostics { version motorTempsC errorCodes } } } } }`, nil)
	noErrors(t, r)
	// 3 機分を 1 回で
	eq(t, "DiagnosticsAt calls", svc.Calls("DiagnosticsAt"), 1)
	eq(t, "DiagnosticsAt keys", svc.Keys("DiagnosticsAt"), 3)
	nodes := r.At("drones", "nodes").([]any)
	for _, n := range nodes {
		tel, _ := n.(map[string]any)["telemetry"].(map[string]any)
		if tel == nil {
			continue // d4 はテレメトリなし
		}
		dg := tel["diagnostics"].(map[string]any)
		if dg["version"] != tel["version"] {
			t.Errorf("diagnostics version %v != telemetry version %v", dg["version"], tel["version"])
		}
	}
	// d3（バッテリー 12%）だけがエラーコードを持つ（業務仕様の期待値）
	eq(t, "d3 error codes", r.At("drones", "nodes", 2, "telemetry", "diagnostics", "errorCodes"), []any{"E_BATTERY"})
}

// 取得の途中で新しい版ができても、詳細はスナップショットと同じ版を返す（最新を混ぜない）。
func TestDiagnosticsPinnedToSnapshotVersion(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	svc.AfterSnapshots = func() {
		svc.AfterSnapshots = nil
		svc.PutSnapshot("d1", func(sn *fleet.Snapshot) { sn.BatteryPct = 10 }) // 版 2 ができる（版 1 の詳細は残る）
	}
	r := gqltest.Do(t, eng, admin, `{ drone(id: "d1") { telemetry { version batteryPct diagnostics { version motorTempsC } } } }`, nil)
	noErrors(t, r)
	eq(t, "telemetry version", r.At("drone", "telemetry", "version"), 1.0)
	eq(t, "diagnostics version", r.At("drone", "telemetry", "diagnostics", "version"), 1.0)
	eq(t, "battery (version 1)", r.At("drone", "telemetry", "batteryPct"), 82.0)
	// 版 1 の値（バッテリー 82%）から作った温度。版 2（10%）の値ではない
	eq(t, "motor temps", r.At("drone", "telemetry", "diagnostics", "motorTempsC"), []any{31.8, 32.3, 32.8, 33.3})

	// 次のリクエストは新しい版を見る
	r = gqltest.Do(t, eng, admin, `{ drone(id: "d1") { telemetry { version diagnostics { version } } } }`, nil)
	noErrors(t, r)
	eq(t, "next request version", r.At("drone", "telemetry", "diagnostics", "version"), 2.0)
}

// 指定した版の詳細が取れなければ null と VERSION_UNAVAILABLE。最新の版で置き換えない。
func TestDiagnosticsVersionUnavailable(t *testing.T) {
	svc := fleet.Fixture()
	eng := newEngine(t, svc)
	svc.AfterSnapshots = func() {
		svc.AfterSnapshots = nil
		// 取得の途中で 2 つ新しい版ができ、版 1 の詳細は保持期間を過ぎて消える
		svc.PutSnapshot("d1", func(sn *fleet.Snapshot) {})
		svc.PutSnapshot("d1", func(sn *fleet.Snapshot) {})
	}
	resp := eng.Execute(context.Background(), admin, gqllite.Request{Query: `{ drone(id: "d1") { name telemetry { version diagnostics { version } } } }`})
	raw, _ := resp.MarshalJSON()
	if !strings.Contains(string(raw), `"telemetry":{"version":1,"diagnostics":null}`) {
		t.Fatalf("got %s", raw)
	}
	if len(resp.Errors) != 1 || resp.Errors[0].Code() != "VERSION_UNAVAILABLE" || strings.TrimSpace(fmt.Sprintln(resp.Errors[0].Path...)) != "drone telemetry diagnostics" {
		t.Fatalf("errors: %s", raw)
	}
	eq(t, "params", resp.Errors[0].Extensions["params"], map[string]any{"droneId": "d1", "version": "1"})
}

// 台帳とスナップショットの複数の値から作るフィールド。テレメトリが無いことと、値がゼロであることを区別する。
func TestStatusLabel(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	r := gqltest.Do(t, eng, admin, `{ drones { nodes { statusLabel } } }`, nil)
	noErrors(t, r)
	eq(t, "labels", r.At("drones", "nodes"), []any{
		map[string]any{"statusLabel": "Alpha · FLYING · HIGH"},
		map[string]any{"statusLabel": "Bravo · IDLE · MEDIUM"},
		map[string]any{"statusLabel": "Charlie · FLYING · CRITICAL · STALE"},
		map[string]any{"statusLabel": "Delta · NO_TELEMETRY"},
	})
}

// 台帳の部分（serial・maintenance）は、選ばれたときだけ取得元に伝わる。メモリの実装は全量を返す（Fetched は nil）。
func TestDronePartsReachTheSource(t *testing.T) {
	eng := newEngine(t, fleet.Fixture())
	rec := gqltest.Record(eng)
	cases := []struct {
		query string
		want  string
	}{
		{`{ drones { nodes { name } } }`, "[]"},
		{`{ drones { nodes { serialNumber } } }`, "[serial]"},
		{`{ drones { nodes { serialNumber maintenanceNote } } }`, "[maintenance serial]"},
		// 同じ一覧をエイリアスで別の部分を選ぶ → 1 回で和集合
		{`{ a: drones { nodes { serialNumber } } b: drones { nodes { maintenanceNote } } }`, "[maintenance serial]"},
	}
	for _, c := range cases {
		rec.Reset()
		r := gqltest.Do(t, eng, admin, c.query, nil)
		noErrors(t, r)
		got := rec.SourceFields("fleet.ListDrones")
		if len(got) != 1 || "["+strings.Join(got[0], " ")+"]" != c.want {
			t.Errorf("%s: fields = %v, want %s", c.query, got, c.want)
		}
	}
}
