// Package fixture は db/seed.sql と同じ内容のテストデータ（sqlrepo.Memory 用）と、ETA サービスの偽物を提供する。
package fixture

import (
	"time"

	"github.com/aq35/gqllite-lab/example/carrier/eta"
	"github.com/aq35/gqllite-lab/example/carrier/graph"
	"github.com/aq35/gqllite-lab/example/carrier/licensing"
	"github.com/aq35/gqllite-lab/example/carrier/weather"
)

func ts(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		panic(err)
	}
	return t
}

// Rows は seed.sql と同じ行を返す（呼ぶたびに新しいマップを作る）。
func Rows() map[string][]map[string]any {
	carrier := func(id int64, tenant, name, code, status string, battery int64, lat, lng float64, created, model string, mounted, secret any) map[string]any {
		return map[string]any{
			"id": id, "tenant_id": tenant, "name": name, "code": code, "status": status, "battery_pct": battery,
			"lat": lat, "lng": lng, "created_at": ts(created), "model_code": model, "mounted_drone_id": mounted, "internal_secret_code": secret,
		}
	}
	drone := func(id int64, tenant string, carrierID int64, name string, battery int64, created string) map[string]any {
		return map[string]any{"id": id, "tenant_id": tenant, "carrier_id": carrierID, "name": name, "battery": battery, "created_at": ts(created)}
	}
	pilot := func(id int64, tenant string, carrierID int64, name string, license, assignedType, assignedID any) map[string]any {
		return map[string]any{"id": id, "tenant_id": tenant, "carrier_id": carrierID, "name": name, "license": license,
			"assigned_type": assignedType, "assigned_id": assignedID}
	}
	return map[string][]map[string]any{
		"carriers": {
			carrier(1, "t1", "Alpha", "AL-1", "ACTIVE", 85, 35.68, 139.76, "2026-01-01 00:00:00", "M1", int64(11), "SECRET-A"),
			carrier(2, "t1", "Bravo", "BR-2", "MAINTENANCE", 90, 35.69, 139.70, "2026-01-02 00:00:00", "M2", nil, "SECRET-B"),
			carrier(3, "t1", "Charlie", "CH-3", "ACTIVE", 25, 35.66, 139.73, "2026-01-02 00:00:00", "M1", int64(31), nil),
			carrier(4, "t2", "Other", "OT-4", "ACTIVE", 99, 34.69, 135.50, "2026-01-03 00:00:00", "M2", int64(41), "SECRET-X"),
		},
		"models": {
			{"code": "M1", "name": "Heavy Lifter", "max_payload_kg": 25.5},
			{"code": "M2", "name": "Scout", "max_payload_kg": 3.0},
		},
		"drones": {
			drone(11, "t1", 1, "A-1", 90, "2026-02-01 00:00:00"),
			drone(12, "t1", 1, "A-2", 50, "2026-02-02 00:00:00"),
			drone(13, "t1", 1, "A-3", 20, "2026-02-03 00:00:00"),
			drone(21, "t1", 2, "B-1", 60, "2026-02-01 00:00:00"),
			drone(31, "t1", 3, "C-1", 50, "2026-02-01 00:00:00"),
			drone(32, "t1", 3, "C-2", 40, "2026-02-01 00:00:00"),
			drone(41, "t2", 4, "X-1", 30, "2026-02-01 00:00:00"),
		},
		"pilots": {
			pilot(101, "t1", 1, "Pilot A1", "L-001", "CARRIER", int64(2)),
			pilot(102, "t1", 1, "Pilot A2", nil, "DRONE", int64(12)),
			pilot(201, "t1", 2, "Pilot B1", "L-201", nil, nil),
			pilot(401, "t2", 4, "Pilot X1", "L-401", "DRONE", int64(41)),
		},
	}
}

// ETABase は偽の ETA サービスの基準時刻。
var ETABase = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

// Licensing は免許照会サービスの偽物を返す。
func Licensing() *licensing.Fake {
	return &licensing.Fake{Statuses: map[string]map[string]string{
		"t1": {"L-001": "VALID", "L-201": "SUSPENDED"},
		"t2": {"L-401": "VALID"},
	}}
}

// Services はサンプルの外部サービス（すべて偽物）を返す。
func Services() graph.Services {
	return graph.Services{ETA: ETA(), Licensing: Licensing(), Weather: Weather()}
}

// Weather は天気サービスの偽物を返す。Alpha は (35.7, 139.8)、Bravo と Charlie は (35.7, 139.7)、t2 の地点の天気は無い。
func Weather() *weather.Fake {
	return &weather.Fake{Reports: map[weather.Point]weather.Report{
		{Lat: 35.7, Lng: 139.8}: {Condition: "CLEAR", WindKph: 12},
		{Lat: 35.7, Lng: 139.7}: {Condition: "RAIN", WindKph: 35, Alerts: []weather.Alert{
			{Level: "WARNING", Message: "強風"}, {Level: "ADVISORY", Message: "大雨"},
		}},
	}}
}

// ETA はテナントごとのキャリアを知っている偽の ETA サービスを返す。
func ETA() *eta.Fake {
	return &eta.Fake{Base: ETABase, Tenants: map[string][]int64{"t1": {1, 2, 3}, "t2": {4}}}
}
