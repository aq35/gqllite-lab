// Package domain はキャリア業務のデータと純粋関数。GraphQL・DB・HTTP を知らない（標準ライブラリだけに依存する）。
package domain

import (
	"math"
	"time"
)

// Status はキャリアの稼働状態。
type Status string

// Status の値。
const (
	StatusActive      Status = "ACTIVE"
	StatusMaintenance Status = "MAINTENANCE"
	StatusRetired     Status = "RETIRED"
)

// Carrier は carriers テーブルの行の形。db タグが列名の唯一の情報源。
type Carrier struct {
	ID                 int64     `db:"id"`
	TenantID           string    `db:"tenant_id"`
	Name               string    `db:"name"`
	Code               string    `db:"code"`
	Status             Status    `db:"status"`
	Battery            int       `db:"battery_pct"`
	Lat                float64   `db:"lat"`
	Lng                float64   `db:"lng"`
	CreatedAt          time.Time `db:"created_at"`
	ModelCode          string    `db:"model_code"`
	MountedDroneID     *int64    `db:"mounted_drone_id"`
	InternalSecretCode *string   `db:"internal_secret_code"`
}

// Model は機種マスタ（models テーブル）。全テナント共通の参照データ。
type Model struct {
	Code         string  `db:"code"`
	Name         string  `db:"name"`
	MaxPayloadKg float64 `db:"max_payload_kg"`
}

// Drone は drones テーブルの行の形。
type Drone struct {
	ID        int64     `db:"id"`
	TenantID  string    `db:"tenant_id"`
	CarrierID int64     `db:"carrier_id"`
	Name      string    `db:"name"`
	Battery   int       `db:"battery"`
	CreatedAt time.Time `db:"created_at"`
}

// Pilot は pilots テーブルの行の形。
type Pilot struct {
	ID        int64   `db:"id"`
	TenantID  string  `db:"tenant_id"`
	CarrierID int64   `db:"carrier_id"`
	Name      string  `db:"name"`
	License   *string `db:"license"`
	// AssignedType は担当機の種類（"CARRIER" / "DRONE"）。AssignedID はその ID。
	AssignedType *string `db:"assigned_type"`
	AssignedID   *int64  `db:"assigned_id"`
}

// MinDispatchBattery は出動に必要なバッテリー残量（%）。
const MinDispatchBattery = 30

// DisplayName は表示名を作る。
func DisplayName(name, code string) string { return name + " (" + code + ")" }

// CanDispatch は出動可能かを判定する。
func CanDispatch(status Status, battery int) bool {
	return status == StatusActive && battery >= MinDispatchBattery
}

// DistanceKm は 2 地点間の大円距離（km）を返す。
func DistanceKm(lat1, lng1, lat2, lng2 float64) float64 {
	const r = 6371.0
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dlat, dlng := rad(lat2-lat1), rad(lng2-lng1)
	a := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(rad(lat1))*math.Cos(rad(lat2))*math.Sin(dlng/2)*math.Sin(dlng/2)
	return math.Round(2*r*math.Asin(math.Sqrt(a))*10) / 10
}

// Readiness は出動準備の状況を返す。
func Readiness(canDispatch bool, status Status, battery int, mountedDroneID *int64) string {
	switch {
	case status != StatusActive:
		return "UNAVAILABLE"
	case battery < MinDispatchBattery:
		return "LOW_BATTERY"
	case mountedDroneID == nil:
		return "NEEDS_DRONE"
	case canDispatch:
		return "READY"
	}
	return "UNAVAILABLE"
}

// BatteryLevel はバッテリー残量の区分を返す。
// Flyable は天気が飛行に適しているか（嵐でなく、風速 30km/h 未満）。
func Flyable(condition string, windKph float64) bool {
	return condition != "STORM" && windKph < 30
}

func BatteryLevel(pct int) string {
	switch {
	case pct >= 70:
		return "HIGH"
	case pct >= MinDispatchBattery:
		return "MEDIUM"
	default:
		return "LOW"
	}
}
