package otelgqllite_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	carrier "github.com/aq35/gqllite-lab/example/carrier"
	"github.com/aq35/gqllite-lab/example/carrier/fixture"
	"github.com/aq35/gqllite-lab/example/carrier/graph"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
	"github.com/aq35/gqllite-lab/gqllite/otelgqllite"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

func TestSpans(t *testing.T) {
	r, err := gqllite.NewRegistry(carrier.SchemaSDL)
	if err != nil {
		t.Fatal(err)
	}
	graph.Register(r, fixture.Services())
	eng, err := gqllite.New(r, sqlrepo.NewMemory(fixture.Rows()), gqllite.DevelopmentConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := gqltest.Record(eng) // 既存のフックと一緒に使える
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	eng.SetHooks(gqllite.CombineHooks(eng.Hooks(), otelgqllite.Hooks(tp)))

	p := &gqllite.Principal{Subject: "u1", TenantID: "t1"}
	res := eng.Execute(context.Background(), p, gqllite.Request{
		OperationName: "Fleet",
		Query:         `query Fleet { carriers(first: 2) { nodes { name estimatedArrival drones(first: 2) { nodes { name } } } } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatal(res.Errors)
	}
	if rec.FetchCount("", "") == 0 {
		t.Error("recorder lost its events")
	}
	spans := exp.GetSpans()
	var names []string
	var root tracetest.SpanStub
	for _, s := range spans {
		names = append(names, s.Name)
		if s.Name == "graphql.query Fleet" {
			root = s
		}
	}
	sort.Strings(names)
	want := "gqllite.batch eta.EstimateBatch gqllite.fetch carriers gqllite.fetch drones graphql.query Fleet"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("spans = %s\nwant    %s", got, want)
	}
	for _, s := range spans {
		if s.Name != root.Name && s.Parent.SpanID() != root.SpanContext.SpanID() {
			t.Errorf("%s is not a child of the request span", s.Name)
		}
		if s.Name != root.Name && (s.StartTime.Before(root.StartTime) || s.EndTime.After(root.EndTime)) {
			t.Errorf("%s is outside the request span", s.Name)
		}
	}
	attrs := map[string]string{}
	for _, a := range root.Attributes {
		attrs[string(a.Key)] = a.Value.Emit()
	}
	if attrs["gqllite.tenant"] != "t1" || attrs["gqllite.fetches"] != "2" || attrs["graphql.operation.name"] != "Fleet" || attrs["gqllite.cost"] == "" {
		t.Errorf("attrs = %v", attrs)
	}
	if _, ok := attrs["graphql.document"]; ok {
		t.Error("the query text must not be recorded by default")
	}
}
