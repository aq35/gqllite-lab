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

// ReturnHomeAvailable は「帰還」操作を UI に出してよいか（表示用の判断。実際の操作の可否はコマンド側が判断する）。
// 飛行中で、テレメトリが新しく、バッテリーが残っていること。
func ReturnHomeAvailable(mode string, pct int, stale bool) bool {
	return mode == "FLYING" && !stale && pct >= 5
}
