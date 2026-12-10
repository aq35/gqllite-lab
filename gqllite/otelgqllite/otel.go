// Package otelgqllite は gqllite の実行を OpenTelemetry のトレースにする。
//
//	eng.SetHooks(gqllite.CombineHooks(eng.Hooks(), otelgqllite.Hooks(otel.GetTracerProvider())))
//
// リクエストごとに "graphql.query" スパン（operation 名・コスト・SQL 回数・エラーコード）を張り、
// その子に Store の取得（"gqllite.fetch <table>"）と Batch の呼び出し（"gqllite.batch <name>"）のスパンを作る。
// テナント ID・リクエスト ID・操作のハッシュは属性に入れるが、主体（ユーザー）・クエリ本文・キーの値・エラーのメッセージは
// 入れない（個人情報・秘密を送らない）。失敗は error.type（gqllite.ErrorType の分類）で記録する。
// メトリクスは Metrics（metrics.go）。
package otelgqllite

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/aq35/gqllite-lab/gqllite"
)

// ScopeName は Tracer の名前。
const ScopeName = "github.com/aq35/gqllite-lab/gqllite/otelgqllite"

// Option は Hooks の設定。
type Option func(*options)

type options struct{ includeQuery, rawErrors bool }

// WithQuery はクエリ本文を graphql.document 属性に入れる（本文に値を直接書くクライアントでは個人情報を含みうる）。
func WithQuery() Option { return func(o *options) { o.includeQuery = true } }

// WithRawErrors は取得の失敗をエラーのメッセージごと記録する（span.RecordError）。
// 既定では分類（error.type。gqllite.ErrorType）だけを記録する。DB のエラーは DSN・SQL・バインド値を含みうるので、
// 送り先のトレースのバックエンドがそれを保管してよいときだけ使う。
func WithRawErrors() Option { return func(o *options) { o.rawErrors = true } }

// Hooks はトレースを作るフックを返す。
func Hooks(tp trace.TracerProvider, opts ...Option) gqllite.Hooks {
	var o options
	for _, f := range opts {
		f(&o)
	}
	tr := tp.Tracer(ScopeName)
	failed := func(span trace.Span, err error, what string) {
		typ := gqllite.ErrorType(err)
		span.SetAttributes(attribute.String("error.type", typ))
		if o.rawErrors {
			span.RecordError(err)
		}
		span.SetStatus(codes.Error, what+" failed: "+typ)
	}
	return gqllite.Hooks{
		OnRequest: func(ctx context.Context, info gqllite.RequestInfo) (context.Context, func(*gqllite.Response)) {
			name := "graphql.query"
			if info.OperationName != "" {
				name += " " + info.OperationName
			}
			attrs := []attribute.KeyValue{attribute.String("graphql.operation.type", "query"), attribute.String("gqllite.version", gqllite.Version)}
			if info.OperationName != "" {
				attrs = append(attrs, attribute.String("graphql.operation.name", info.OperationName))
			}
			if info.OperationHash != "" {
				attrs = append(attrs, attribute.String("graphql.operation.hash", info.OperationHash))
			}
			if info.PersistedHash != "" {
				attrs = append(attrs, attribute.String("graphql.persisted_query.hash", info.PersistedHash))
			}
			if info.RequestID != "" {
				attrs = append(attrs, attribute.String("gqllite.request_id", info.RequestID))
			}
			if o.includeQuery && info.Query != "" {
				attrs = append(attrs, attribute.String("graphql.document", info.Query))
			}
			if info.Principal != nil {
				attrs = append(attrs, attribute.String("gqllite.tenant", info.Principal.TenantID))
			}
			ctx, span := tr.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
			return ctx, func(r *gqllite.Response) {
				span.SetAttributes(
					attribute.String("gqllite.outcome", string(r.Stats.Outcome)),
					attribute.Int("gqllite.depth", r.Stats.Depth),
					attribute.Int64("gqllite.cost", r.Stats.Cost),
					attribute.Int("gqllite.fetches", r.Stats.Fetches),
					attribute.Int("gqllite.batch_calls", r.Stats.BatchCalls),
					attribute.Bool("gqllite.plan_cached", r.Stats.PlanCached),
					attribute.Int("gqllite.memo_hits", r.Stats.MemoHits),
					attribute.Float64("gqllite.queue_wait_ms", float64(r.Stats.QueueWait.Microseconds())/1000),
					attribute.Int("gqllite.errors", len(r.Errors)),
				)
				if r.Stats.UntrustedDocument {
					span.SetAttributes(attribute.Bool("gqllite.untrusted_document", true))
				}
				if len(r.Stats.Access) > 0 {
					list := make([]string, 0, len(r.Stats.Access))
					for _, a := range r.Stats.Access {
						list = append(list, a.Policy+"="+a.Decision)
					}
					span.SetAttributes(attribute.StringSlice("gqllite.access", list))
				}
				if len(r.Stats.Denied) > 0 {
					list := make([]string, 0, len(r.Stats.Denied))
					for _, d := range r.Stats.Denied {
						list = append(list, d.Field+" "+d.Rule)
					}
					span.SetAttributes(attribute.StringSlice("gqllite.denied", list))
				}
				for k, v := range r.Stats.Annotations {
					span.SetAttributes(attribute.String("app."+k, v))
				}
				if len(r.Errors) > 0 {
					codesSeen := map[string]bool{}
					var list []string
					for _, e := range r.Errors {
						if c := e.Code(); !codesSeen[c] {
							codesSeen[c] = true
							list = append(list, c)
						}
					}
					span.SetAttributes(attribute.StringSlice("gqllite.error_codes", list))
					if !r.HasData || r.Data == nil {
						span.SetStatus(codes.Error, list[0])
					}
				}
				span.End()
			}
		},
		OnFetch: func(ev gqllite.FetchEvent) {
			ctx := ev.Ctx
			if ctx == nil {
				ctx = context.Background()
			}
			attrs := []attribute.KeyValue{
				attribute.String("db.operation.name", ev.Op),
				attribute.String("db.collection.name", ev.Table),
				attribute.Int("gqllite.level", ev.Level),
				attribute.Int("gqllite.keys", len(ev.Keys)),
				attribute.Int("gqllite.rows", ev.Rows),
			}
			if len(ev.Fields) > 0 {
				attrs = append(attrs, attribute.StringSlice("gqllite.fields", ev.Fields))
			}
			_, span := tr.Start(ctx, "gqllite.fetch "+ev.Table, trace.WithSpanKind(trace.SpanKindClient), trace.WithTimestamp(ev.Start), trace.WithAttributes(attrs...))
			if ev.Err != nil {
				failed(span, ev.Err, "fetch")
			}
			span.End(trace.WithTimestamp(ev.Start.Add(ev.Elapsed)))
		},
		OnBatch: func(ev gqllite.BatchEvent) {
			ctx := ev.Ctx
			if ctx == nil {
				ctx = context.Background()
			}
			_, span := tr.Start(ctx, "gqllite.batch "+ev.Name, trace.WithSpanKind(trace.SpanKindClient), trace.WithTimestamp(ev.Start),
				trace.WithAttributes(
					attribute.String("gqllite.batch", ev.Name),
					attribute.Bool("gqllite.load_each", ev.Each),
					attribute.Int("gqllite.level", ev.Level),
					attribute.Int("gqllite.keys", len(ev.Keys)),
					attribute.Int("gqllite.returned", len(ev.Returned)),
				))
			if ev.Err != nil {
				failed(span, ev.Err, "batch")
			}
			span.End(trace.WithTimestamp(ev.Start.Add(ev.Elapsed)))
		},
	}
}
