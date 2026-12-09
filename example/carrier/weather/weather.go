// Package weather は天気サービスのクライアント。結果が構造体（入れ子のリストを含む）の例。
// GraphQL・gqllite を知らない。
package weather

import (
	"context"
	"errors"
	"math"
	"sync"
)

// Point は天気を引く地点（0.1 度単位に丸める。近くのキャリアは同じ地点として 1 回で引ける）。
type Point struct {
	Lat, Lng float64
}

// At は緯度・経度を 0.1 度単位に丸めた地点を返す。
func At(lat, lng float64) Point {
	return Point{Lat: math.Round(lat*10) / 10, Lng: math.Round(lng*10) / 10}
}

// Alert は気象警報。
type Alert struct {
	Level   string // ADVISORY / WARNING
	Message string
}

// Report はある地点の現在の天気。
type Report struct {
	Condition string // CLEAR / CLOUDY / RAIN / STORM
	WindKph   float64
	Alerts    []Alert
}

// Client は地点の天気をまとめて引く。結果が無い地点はマップに入らない。
type Client interface {
	Current(ctx context.Context, points []Point) (map[Point]Report, error)
}

// ErrUnavailable はサービスが使えないときのエラー。
var ErrUnavailable = errors.New("weather: service unavailable")

// Fake はテスト・開発用の実装。
type Fake struct {
	Reports map[Point]Report
	Down    bool

	mu     sync.Mutex
	Calls  int
	Points [][]Point
}

// Current は Client の実装。
func (f *Fake) Current(_ context.Context, points []Point) (map[Point]Report, error) {
	f.mu.Lock()
	f.Calls++
	f.Points = append(f.Points, points)
	f.mu.Unlock()
	if f.Down {
		return nil, ErrUnavailable
	}
	out := map[Point]Report{}
	for _, p := range points {
		if r, ok := f.Reports[p]; ok {
			out[p] = r
		}
	}
	return out, nil
}
