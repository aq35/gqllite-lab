// Package domain はドローンの読み取り側の純粋な判断（I/O をしない）。
// gqllite の計算フィールド（DeriveN・Prop）から呼ぶ。テストは表で書ける。
package domain

import "time"

// StaleAfter はテレメトリを「古い」とみなすまでの時間。
const StaleAfter = 30 * time.Second

// IsStale は、機体が値を観測した時刻（observedAt）が、取得した時刻（fetchedAt）から見て古いか。
// capturedAt（バックエンドがスナップショットを作った時刻）ではなく observedAt で判断する:
// バックエンドが新しい版を作っても、機体からの報告が途絶えていれば古い。
func IsStale(observedAt, fetchedAt time.Time) bool {
	return fetchedAt.Sub(observedAt) > StaleAfter
}

// BatteryLevel はバッテリー残量（%）の段階。
func BatteryLevel(pct int) string {
	switch {
	case pct >= 70:
		return "HIGH"
	case pct >= 40:
		return "MEDIUM"
	case pct >= 15:
		return "LOW"
	}
	return "CRITICAL"
}

// Capabilities は、いまの状態で UI に出してよい操作（表示用。順序は固定）。
func Capabilities(mode string, pct int, stale bool) []string {
	out := []string{} // 何もできないときは空のリスト（null ではない）
	if stale {
		return out
	}
	switch mode {
	case "FLYING":
		out = append(out, "HOLD")
		if pct >= 5 {
			out = append(out, "RETURN_HOME")
		}
		out = append(out, "LAND")
	case "IDLE", "LANDED":
		if pct >= 30 {
			out = append(out, "TAKE_OFF")
		}
	}
	return out
}

// ReasonCodes は、操作が制限されている理由（表示用。順序は固定。制限がなければ空）。
func ReasonCodes(mode string, pct int, stale bool) []string {
	out := []string{}
	if stale {
		out = append(out, "TELEMETRY_STALE")
	}
	if pct < 15 {
		out = append(out, "BATTERY_LOW")
	}
	if mode == "RETURNING" {
		out = append(out, "RETURNING")
	}
	return out
}

// StatusLabel は一覧に出す短い状態（台帳の名前とテレメトリの複数の値から作る）。
// hasTelemetry が false なら、ほかの値は使わない（未取得の値をゼロとして扱わない）。
func StatusLabel(name string, hasTelemetry bool, mode string, pct int, stale bool) string {
	if !hasTelemetry {
		return name + " · NO_TELEMETRY"
	}
	s := name + " · " + mode + " · " + BatteryLevel(pct)
	if stale {
		s += " · STALE"
	}
	return s
}

// ReturnHomeAvailable は「帰還」操作を UI に出してよいか（表示用の判断。実際の操作の可否はコマンド側が判断する）。
// 飛行中で、テレメトリが新しく、バッテリーが残っていること。
func ReturnHomeAvailable(mode string, pct int, stale bool) bool {
	return mode == "FLYING" && !stale && pct >= 5
}
