// Package otelgqllite は gqllite の実行を OpenTelemetry のトレースにする。
//
//	eng.SetHooks(gqllite.CombineHooks(eng.Hooks(), otelgqllite.Hooks(otel.GetTracerProvider())))
//
// リクエストごとに "graphql.query" スパン（operation 名・コスト・SQL 回数・エラーコード）を張り、
// その子に Store の取得（"gqllite.fetch <table>"）と Batch の呼び出し（"gqllite.batch <name>"）のスパンを作る。
// テナント ID は属性に入れるが、主体（ユーザー）やクエリ本文・キーの値は入れない（個人情報を送らない）。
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

type options struct{ includeQuery bool }

// WithQuery はクエリ本文を graphql.document 属性に入れる（本文に値を直接書くクライアントでは個人情報を含みうる）。
func WithQuery() Option { return func(o *options) { o.includeQuery = true } }

// Hooks はトレースを作るフックを返す。
func Hooks(tp trace.TracerProvider, opts ...Option) gqllite.Hooks {
	var o options
	for _, f := range opts {
		f(&o)
	}
	tr := tp.Tracer(ScopeName)
	return gqllite.Hooks{
		OnRequest: func(ctx context.Context, info gqllite.RequestInfo) (context.Context, func(*gqllite.Response)) {
			name := "graphql.query"
			if info.OperationName != "" {
				name += " " + info.OperationName
			}
			attrs := []attribute.KeyValue{attribute.String("graphql.operation.type", "query")}
			if info.OperationName != "" {
				attrs = append(attrs, attribute.String("graphql.operation.name", info.OperationName))
			}
			if info.PersistedHash != "" {
				attrs = append(attrs, attribute.String("graphql.persisted_query.hash", info.PersistedHash))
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
					attribute.Int("gqllite.depth", r.Stats.Depth),
					attribute.Int64("gqllite.cost", r.Stats.Cost),
					attribute.Int("gqllite.fetches", r.Stats.Fetches),
					attribute.Int("gqllite.batch_calls", r.Stats.BatchCalls),
					attribute.Bool("gqllite.plan_cached", r.Stats.PlanCached),
					attribute.Int("gqllite.errors", len(r.Errors)),
				)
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
			_, span := tr.Start(ctx, "gqllite.fetch "+ev.Table, trace.WithSpanKind(trace.SpanKindClient), trace.WithTimestamp(ev.Start),
				trace.WithAttributes(
					attribute.String("db.operation.name", ev.Op),
					attribute.String("db.collection.name", ev.Table),
					attribute.Int("gqllite.level", ev.Level),
					attribute.Int("gqllite.keys", len(ev.Keys)),
					attribute.Int("gqllite.rows", ev.Rows),
				))
			if ev.Err != nil {
				span.RecordError(ev.Err)
				span.SetStatus(codes.Error, "fetch failed")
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
				span.RecordError(ev.Err)
				span.SetStatus(codes.Error, "batch failed")
			}
			span.End(trace.WithTimestamp(ev.Start.Add(ev.Elapsed)))
		},
	}
}
