package gqllite

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// ==== 監査（issue #4）====
//
// Auditor は、リクエストごとの監査イベント（誰が・どのテナントで・どの操作を・どの認可の判定で・どうなったか）を
// AuditSink に非同期で渡す。リクエストの処理は監査の送り先の遅れ・失敗で止まらない。
//
// 契約:
//   - バッファは上限つき（AuditConfig.Buffer）。満杯なら新しいイベントを捨てる。
//   - 捨てたこと・送り先が失敗したことは黙らない。捨てた件数を数え（Stats）、ログに警告を出し、
//     次に送れたバッチの先頭に欠落の記録（Kind = "gap"、Dropped = 件数）を入れる。送り先は欠落を検出できる。
//   - 送り先の失敗は自動で再試行しない（そのバッチは欠落として数える）。再試行・永続化は送り先の責務。
//   - イベントに入れるのは、識別子・分類・ハッシュ・判定だけ。クエリ本文・変数・エラーのメッセージ・認証の値は入れない。
//     主体（Subject）は監査の目的のために入れる（AuditConfig.PseudonymizeSubject で指紋にできる）。

// AuditEvent は監査イベント 1 件。
type AuditEvent struct {
	Kind           string           `json:"kind"` // "request" / "gap"
	Time           time.Time        `json:"time"`
	RequestID      string           `json:"requestId,omitempty"`
	TraceID        string           `json:"traceId,omitempty"`
	Tenant         string           `json:"tenant,omitempty"`
	Subject        string           `json:"subject,omitempty"`
	OperationName  string           `json:"operationName,omitempty"`
	OperationHash  string           `json:"operationHash,omitempty"`
	Outcome        Outcome          `json:"outcome,omitempty"`
	ErrorCodes     []string         `json:"errorCodes,omitempty"`
	Access         []AccessDecision `json:"access,omitempty"`
	Denied         []Denial         `json:"denied,omitempty"`
	DurationMs     float64          `json:"durationMs,omitempty"`
	GqlliteVersion string           `json:"gqlliteVersion,omitempty"`
	ServiceVersion string           `json:"serviceVersion,omitempty"`
	SchemaHash     string           `json:"schemaHash,omitempty"`
	// UntrustedDocument は許可リストに無いクエリだった（PersistedTrustedReport）
	UntrustedDocument bool `json:"untrustedDocument,omitempty"`
	// Dropped は Kind = "gap" のとき、このイベントより前に失ったイベントの数。
	Dropped int64 `json:"dropped,omitempty"`
}

// AuditSink は監査イベントの送り先（ファイル・キュー・監査ログのサービス）。1 つの goroutine から順に呼ばれる。
// ctx の期限（AuditConfig.WriteTimeout）を守ること。エラーを返したバッチは欠落として数える。
type AuditSink interface {
	WriteAudit(ctx context.Context, events []AuditEvent) error
}

// AuditSinkFunc は関数を AuditSink にする。
type AuditSinkFunc func(ctx context.Context, events []AuditEvent) error

// WriteAudit は f を呼ぶ。
func (f AuditSinkFunc) WriteAudit(ctx context.Context, events []AuditEvent) error {
	return f(ctx, events)
}

// AuditConfig は Auditor の設定。0 の項目は既定値。
type AuditConfig struct {
	Buffer        int           // 送り待ちのイベントの上限（既定 1024）
	BatchSize     int           // 1 回に送る最大件数（既定 100）
	FlushInterval time.Duration // バッチが満たなくても送る間隔（既定 1 秒）
	WriteTimeout  time.Duration // 1 回の送信の期限（既定 5 秒）
	// PseudonymizeSubject は Subject の代わりにその指紋（SHA-256 の先頭 12 桁）を入れる
	PseudonymizeSubject bool
	// Filter が false を返したイベントは送らない（例: 成功した匿名のリクエスト）。欠落には数えない
	Filter func(AuditEvent) bool
}

// AuditStats は Auditor の状態。
type AuditStats struct {
	Written int64 // 送り先が受け取ったイベント数（gap を除く）
	Dropped int64 // 失ったイベント数（満杯・送り先の失敗）
	Failed  int64 // 失敗したバッチの数
	Pending int   // 送り待ち
}

// Auditor は監査イベントを集めて送る。
type Auditor struct {
	eng  *Engine
	sink AuditSink
	cfg  AuditConfig
	log  *slog.Logger

	ch      chan AuditEvent
	done    chan struct{}
	closing chan struct{}
	once    sync.Once

	written, dropped, failed atomic.Int64
	gap                      atomic.Int64 // まだ gap として送っていない欠落の数
	lastWarn                 atomic.Int64 // 最後に警告した時刻（UnixNano）
}

// NewAuditor は Auditor を作り、送る goroutine を始める。Engine のフックには Hooks を足す:
//
//	eng.SetHooks(gqllite.CombineHooks(eng.Hooks(), auditor.Hooks()))
func NewAuditor(eng *Engine, sink AuditSink, cfg AuditConfig, logger *slog.Logger) *Auditor {
	if cfg.Buffer <= 0 {
		cfg.Buffer = 1024
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	a := &Auditor{eng: eng, sink: sink, cfg: cfg, log: logger, ch: make(chan AuditEvent, cfg.Buffer), done: make(chan struct{}), closing: make(chan struct{})}
	go a.loop()
	return a
}

// Hooks はリクエストの終わりに監査イベントを積むフック。
func (a *Auditor) Hooks() Hooks {
	return Hooks{OnRequest: func(ctx context.Context, info RequestInfo) (context.Context, func(*Response)) {
		start := time.Now()
		return ctx, func(r *Response) {
			ev := AuditEvent{Kind: "request", Time: start.UTC(), RequestID: info.RequestID, TraceID: info.TraceID,
				OperationName: info.OperationName, OperationHash: r.Stats.OperationHash, Outcome: r.Stats.Outcome,
				Access: r.Stats.Access, Denied: r.Stats.Denied, UntrustedDocument: r.Stats.UntrustedDocument, DurationMs: float64(time.Since(start).Microseconds()) / 1000,
				GqlliteVersion: Version, ServiceVersion: a.eng.cfg.ServiceVersion, SchemaHash: a.eng.SchemaHash()}
			if p := info.Principal; p != nil {
				ev.Tenant, ev.Subject = p.TenantID, p.Subject
				if a.cfg.PseudonymizeSubject && p.Subject != "" {
					ev.Subject = "fp:" + fingerprint(p.Subject)
				}
			}
			for _, e := range r.Errors {
				ev.ErrorCodes = append(ev.ErrorCodes, e.Code())
			}
			a.enqueue(ev)
		}
	}}
}

func (a *Auditor) enqueue(ev AuditEvent) {
	if a.cfg.Filter != nil && !a.cfg.Filter(ev) {
		return
	}
	select {
	case <-a.closing:
		a.lose(1, "closed")
		return
	default:
	}
	select {
	case a.ch <- ev:
	default:
		a.lose(1, "buffer full")
	}
}

// lose は失ったイベントを数え、次のバッチで gap として知らせる。警告は FlushInterval に 1 回まで。
func (a *Auditor) lose(n int64, why string) {
	a.dropped.Add(n)
	a.gap.Add(n)
	now := time.Now().UnixNano()
	if last := a.lastWarn.Load(); now-last >= int64(a.cfg.FlushInterval) && a.lastWarn.CompareAndSwap(last, now) {
		a.log.Warn("gqllite: audit events lost", "reason", why, "dropped_total", a.dropped.Load())
	}
}

func (a *Auditor) loop() {
	defer close(a.done)
	tick := time.NewTicker(a.cfg.FlushInterval)
	defer tick.Stop()
	batch := make([]AuditEvent, 0, a.cfg.BatchSize)
	flush := func() {
		if n := a.gap.Swap(0); n > 0 {
			batch = append([]AuditEvent{{Kind: "gap", Time: time.Now().UTC(), Dropped: n}}, batch...)
		}
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.cfg.WriteTimeout)
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = a.eng.panicked("audit sink", "", p)
				}
			}()
			return a.sink.WriteAudit(ctx, batch)
		}()
		cancel()
		requests := int64(0)
		for _, ev := range batch {
			if ev.Kind == "request" {
				requests++
			}
		}
		if err != nil {
			a.failed.Add(1)
			var gapped int64
			for _, ev := range batch {
				gapped += ev.Dropped
			}
			a.lose(requests, "sink failed: "+ErrorType(err)) // 送れなかったリクエストのイベント
			a.gap.Add(gapped)                                // 送れなかった gap の件数も次に持ち越す
		} else {
			a.written.Add(requests)
		}
		batch = batch[:0]
	}
	for {
		select {
		case ev := <-a.ch:
			batch = append(batch, ev)
			if len(batch) >= a.cfg.BatchSize {
				flush()
			}
		case <-tick.C:
			flush()
		case <-a.closing:
			for {
				select {
				case ev := <-a.ch:
					batch = append(batch, ev)
					if len(batch) >= a.cfg.BatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// Close は新しいイベントを受け付けるのをやめ、残りを送って終わる（ctx の期限まで待つ）。
func (a *Auditor) Close(ctx context.Context) error {
	a.once.Do(func() { close(a.closing) })
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stats は Auditor の状態。
func (a *Auditor) Stats() AuditStats {
	return AuditStats{Written: a.written.Load(), Dropped: a.dropped.Load(), Failed: a.failed.Load(), Pending: len(a.ch)}
}
