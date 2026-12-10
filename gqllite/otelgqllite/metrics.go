package otelgqllite

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/aq35/gqllite-lab/gqllite"
)

// Metrics は低カーディナリティのメトリクスを記録するフックを返す。ラベルは結果の分類（outcome）・取得元の名前・
// エラーの分類（error.type）だけで、テナント・主体・操作の名前・ハッシュは入れない（系列の数が利用者の数に比例しないように）。
//
//	gqllite.requests            リクエスト数 {outcome}（partial は HTTP 200 でも部分的に失敗した応答。監視で数える）
//	gqllite.request.duration    実行時間（秒） {outcome}
//	gqllite.queue.wait          実行の枠の待ち時間（秒）
//	gqllite.source.calls        取得元・Batch の呼び出し {source, error.type}（成功は error.type = ""）
//	gqllite.response.errors     応答のエラー数 {code}
func Metrics(mp metric.MeterProvider) (gqllite.Hooks, error) {
	m := mp.Meter(ScopeName)
	requests, err := m.Int64Counter("gqllite.requests", metric.WithDescription("GraphQL requests by outcome"))
	if err != nil {
		return gqllite.Hooks{}, err
	}
	duration, err := m.Float64Histogram("gqllite.request.duration", metric.WithUnit("s"))
	if err != nil {
		return gqllite.Hooks{}, err
	}
	wait, err := m.Float64Histogram("gqllite.queue.wait", metric.WithUnit("s"))
	if err != nil {
		return gqllite.Hooks{}, err
	}
	calls, err := m.Int64Counter("gqllite.source.calls")
	if err != nil {
		return gqllite.Hooks{}, err
	}
	errs, err := m.Int64Counter("gqllite.response.errors")
	if err != nil {
		return gqllite.Hooks{}, err
	}
	call := func(ctx context.Context, name string, e error) {
		if ctx == nil {
			ctx = context.Background()
		}
		calls.Add(ctx, 1, metric.WithAttributes(attribute.String("source", name), attribute.String("error.type", gqllite.ErrorType(e))))
	}
	return gqllite.Hooks{
		OnRequest: func(ctx context.Context, _ gqllite.RequestInfo) (context.Context, func(*gqllite.Response)) {
			start := time.Now()
			return ctx, func(r *gqllite.Response) {
				outcome := metric.WithAttributes(attribute.String("outcome", string(r.Stats.Outcome)))
				requests.Add(ctx, 1, outcome)
				duration.Record(ctx, time.Since(start).Seconds(), outcome)
				wait.Record(ctx, r.Stats.QueueWait.Seconds())
				for _, e := range r.Errors {
					errs.Add(ctx, 1, metric.WithAttributes(attribute.String("code", e.Code())))
				}
			}
		},
		OnFetch: func(ev gqllite.FetchEvent) { call(ev.Ctx, ev.Table, ev.Err) },
		OnBatch: func(ev gqllite.BatchEvent) { call(ev.Ctx, ev.Name, ev.Err) },
	}, nil
}
