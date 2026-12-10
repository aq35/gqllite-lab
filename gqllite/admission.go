package gqllite

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// ==== 負荷の制御（issue #4）====
//
// Engine.Execute の入口で、プロセス全体の同時実行数を制限する。上限を超えたリクエストは、上限つきの待ち行列で
// 上限つきの時間だけ待ち、それでも入れなければ OVERLOADED（HTTP 503・Retry-After）で拒否する。
// 1 テナント（と匿名）が使える数は、実行中と待ち合わせて MaxInFlightPerTenant（MaxInFlightAnonymous）まで。
// 1 つのテナントが枠と待ち行列を占有して、ほかのテナントを止めることはない。
//
// 取得元ごとの同時実行数は SourceConcurrency・Concurrency（Batch）で別に制限する（プロセス全体で共有）。
// gqllite は失敗した取得を自動で再試行しない（docs/operations.md）。

// 拒否の理由（extensions.reason。機械が読む値）
const (
	ReasonQueueFull      = "queue_full"
	ReasonQueueTimeout   = "queue_timeout"
	ReasonTenantLimit    = "tenant_limit"
	ReasonAnonymousLimit = "anonymous_limit"
)

// CodeOverloaded は過負荷で受け付けなかったリクエストのコード。
const CodeOverloaded = "OVERLOADED"

const anonymousKey = "\x00anonymous"

type admission struct {
	slots     chan struct{} // nil なら無制限
	maxQueued int
	wait      time.Duration
	perTenant int
	anonymous int

	mu     sync.Mutex
	queued int
	perKey map[string]int // テナント → 実行中と待ち行列の数。0 になったら消す（大きさは実行中＋待ち行列で上限が決まる）

	rejected sync.Map // 理由 → *atomic.Int64
}

func newAdmission(cfg Config) *admission {
	a := &admission{maxQueued: cfg.MaxQueued, wait: cfg.MaxQueueWait, perTenant: cfg.MaxInFlightPerTenant, anonymous: cfg.MaxInFlightAnonymous, perKey: map[string]int{}}
	if cfg.MaxInFlight > 0 {
		a.slots = make(chan struct{}, cfg.MaxInFlight)
	}
	return a
}

// acquire は実行の枠を取る。取れなければ理由を返す（release は nil）。
func (a *admission) acquire(ctx context.Context, p *Principal) (release func(), reason string) {
	key, limit, limitReason := anonymousKey, a.anonymous, ReasonAnonymousLimit
	if p != nil && p.TenantID != "" {
		key, limit, limitReason = p.TenantID, a.perTenant, ReasonTenantLimit
	}
	a.mu.Lock()
	if limit > 0 && a.perKey[key] >= limit {
		a.mu.Unlock()
		return nil, a.reject(limitReason)
	}
	a.perKey[key]++
	a.mu.Unlock()
	leave := func() {
		a.mu.Lock()
		if a.perKey[key]--; a.perKey[key] <= 0 {
			delete(a.perKey, key)
		}
		a.mu.Unlock()
	}
	if a.slots == nil {
		return onceFunc(leave), ""
	}
	done := onceFunc(func() { <-a.slots; leave() })
	select {
	case a.slots <- struct{}{}:
		return done, ""
	default:
	}
	a.mu.Lock()
	if a.queued >= a.maxQueued {
		a.mu.Unlock()
		leave()
		return nil, a.reject(ReasonQueueFull)
	}
	a.queued++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.queued--
		a.mu.Unlock()
	}()
	timer := time.NewTimer(a.wait)
	defer timer.Stop()
	select {
	case a.slots <- struct{}{}:
		return done, ""
	case <-timer.C:
	case <-ctx.Done():
	}
	leave()
	return nil, a.reject(ReasonQueueTimeout)
}

func (a *admission) reject(reason string) string {
	c, _ := a.rejected.LoadOrStore(reason, new(atomic.Int64))
	c.(*atomic.Int64).Add(1)
	return reason
}

func onceFunc(f func()) func() {
	var once sync.Once
	return func() { once.Do(f) }
}

// LoadStats は負荷の制御の状態（readiness・メトリクス・テストに使う）。
type LoadStats struct {
	InFlight int
	Queued   int
	Tenants  int              // 実行中か待っているテナントの数（内部の表の大きさ）
	Rejected map[string]int64 // 理由 → 拒否した数（起動からの累計）
}

// LoadStats は今の負荷の状態を返す。
func (e *Engine) LoadStats() LoadStats {
	a := e.admit
	a.mu.Lock()
	s := LoadStats{Queued: a.queued, Tenants: len(a.perKey), Rejected: map[string]int64{}}
	a.mu.Unlock()
	if a.slots != nil {
		s.InFlight = len(a.slots)
	}
	a.rejected.Range(func(k, v any) bool {
		s.Rejected[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return s
}

func overloaded(reason string) *Error {
	e := NewError(CodeOverloaded, "the server is busy; retry later")
	e.Extensions["reason"] = reason
	e.Extensions["retryAfterSeconds"] = 1
	return e
}

// ---- 取得元ごとの同時実行数 ----

// limiter は取得元・Batch ごとの、プロセス全体で共有する同時実行数の上限。
type limiter chan struct{}

// enter は枠を取るまで待つ（ctx が終わったらそのエラー）。nil なら無制限。
func (l limiter) enter(ctx context.Context) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SourceConcurrency は、この取得元をプロセス全体で同時に呼ぶ数の上限（既定は無制限）。
// 待っている間も QueryTimeout・SourceTimeout は進む。下流（DB の接続プール・外部 API の上限）に合わせる。
func SourceConcurrency(n int) SourceOption {
	return func(d *sourceDef) {
		if n > 0 {
			d.limit = make(limiter, n)
		}
	}
}

// Concurrency は、この Batch をプロセス全体で同時に呼ぶ数の上限（既定は無制限）。
func Concurrency(n int) BatchOption {
	return func(b *batchDef) {
		if n > 0 {
			b.limit = make(limiter, n)
		}
	}
}
