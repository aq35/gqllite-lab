// Package eta は到着予定時刻を予測する外部サービスのクライアント。GraphQL を知らない。
package eta

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Query は予測の要求 1 件。比較可能なので map のキーにできる。
type Query struct {
	CarrierID int64
	Lat, Lng  float64
}

// Client は到着予定の予測サービス。
type Client interface {
	// EstimateBatch はテナント tenantID のキャリアについてだけ到着予定を返す。
	// 予測できないキーは values にも errs にも入れない。
	EstimateBatch(ctx context.Context, tenantID string, qs []Query) (values map[Query]time.Time, errs map[Query]error, err error)
}

// ErrUnavailable はサービス全体が使えないことを表す。
var ErrUnavailable = errors.New("eta: service unavailable")

// Fake はテスト・開発用の決定的な実装。
// 到着予定は Base + CarrierID 分。Tenants に載っていないキャリアは予測しない（他テナントのデータを返さない）。
type Fake struct {
	Base    time.Time
	Tenants map[string][]int64 // テナント → 予測できるキャリア ID
	Fail    map[int64]bool     // このキャリアは個別にエラー
	Down    bool               // サービス全体のエラー
	Delay   time.Duration      // 応答の遅延（タイムアウトの確認用）

	mu    sync.Mutex
	Calls int
}

// EstimateBatch は Client の実装。
func (f *Fake) EstimateBatch(ctx context.Context, tenantID string, qs []Query) (map[Query]time.Time, map[Query]error, error) {
	f.mu.Lock()
	f.Calls++
	f.mu.Unlock()
	if f.Delay > 0 {
		select {
		case <-time.After(f.Delay):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	if f.Down {
		return nil, nil, ErrUnavailable
	}
	known := map[int64]bool{}
	for _, id := range f.Tenants[tenantID] {
		known[id] = true
	}
	vals := map[Query]time.Time{}
	errs := map[Query]error{}
	for _, q := range qs {
		switch {
		case !known[q.CarrierID]:
		case f.Fail[q.CarrierID]:
			errs[q] = errors.New("eta: estimation failed")
		default:
			vals[q] = f.Base.Add(time.Duration(q.CarrierID) * time.Minute)
		}
	}
	return vals, errs, nil
}
