// Package licensing は操縦免許の照会サービスのクライアント。一括照会の API が無い（1 件ずつしか引けない）例。
package licensing

import (
	"context"
	"sync"
)

// Client は免許の状態を 1 件ずつ照会する。
type Client interface {
	// Status は tenantID の免許 number の状態を返す。見つからなければ found は false。
	Status(ctx context.Context, tenantID, number string) (status string, found bool, err error)
}

// Fake はテスト・開発用の実装。
type Fake struct {
	Statuses map[string]map[string]string // テナント → 免許番号 → 状態

	mu    sync.Mutex
	Calls int
}

// Status は Client の実装。
func (f *Fake) Status(_ context.Context, tenantID, number string) (string, bool, error) {
	f.mu.Lock()
	f.Calls++
	f.mu.Unlock()
	s, ok := f.Statuses[tenantID][number]
	return s, ok, nil
}
