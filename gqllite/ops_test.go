package gqllite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/otelgqllite"
)

// 運用の保証（issue #4）: 情報の境界・負荷の制御・追跡・監査・稼働の確認。

const opsSDL = `
type Query {
  item(id: ID!): Item
  items(first: Int, after: String): ItemConnection!
}
type Item { id: ID! detail: String secret: String }
type ItemConnection { nodes: [Item!]! totalCount: Int! pageInfo: PageInfo! }
type PageInfo { hasNextPage: Boolean! endCursor: String }
`

type opsItem struct{ ID string }

// opsCtl は取得元・Batch の振る舞いを変える。
type opsCtl struct {
	mu       sync.Mutex
	block    chan struct{} // nil でなければ、閉じるまで取得元が戻らない
	entered  chan struct{} // 取得元に入ったら通知する
	srcErr   error
	batchErr error
	panicVal any
	active   atomic.Int64
	maxSeen  atomic.Int64
}

func (c *opsCtl) enter(ctx context.Context) error {
	n := c.active.Add(1)
	defer c.active.Add(-1)
	for {
		m := c.maxSeen.Load()
		if n <= m || c.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	c.mu.Lock()
	block, entered := c.block, c.entered
	c.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

var opsPolicy = gqllite.NewPolicy("item.visible", func(_ context.Context, p *gqllite.Principal) (gqllite.Access, error) {
	if p.HasRole("ADMIN") {
		return gqllite.AllowAll(), nil
	}
	return gqllite.AllowKeys("a"), nil
})

func opsEngine(t *testing.T, cfg gqllite.Config, c *opsCtl, logger *slog.Logger, srcOpts ...gqllite.SourceOption) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(opsSDL)
	if err != nil {
		t.Fatal(err)
	}
	all := []opsItem{{"a"}, {"b"}, {"c"}}
	items := gqllite.NewItemSource(r, "items.get", func(ctx context.Context, req gqllite.ItemRequest[string]) (gqllite.BatchResult[string, opsItem], error) {
		if err := c.enter(ctx); err != nil {
			return gqllite.BatchResult[string, opsItem]{}, err
		}
		if c.srcErr != nil {
			return gqllite.BatchResult[string, opsItem]{}, c.srcErr
		}
		res := gqllite.BatchResult[string, opsItem]{Values: map[string]opsItem{}}
		for _, k := range req.Keys {
			if req.Access.Allows(k) && (k == "a" || k == "b" || k == "c") {
				res.Values[k] = opsItem{k}
			}
		}
		return res, nil
	}, srcOpts...).Restrict(func(x opsItem) any { return x.ID }, opsPolicy)
	list := gqllite.NewListSource(r, "items.list", func(ctx context.Context, req gqllite.PageRequest[gqllite.NoKey]) (map[gqllite.NoKey]gqllite.Page[opsItem], error) {
		if err := c.enter(ctx); err != nil {
			return nil, err
		}
		var xs []opsItem
		for _, x := range all {
			if req.Access.Allows(x.ID) {
				xs = append(xs, x)
			}
		}
		return map[gqllite.NoKey]gqllite.Page[opsItem]{{}: {Items: xs, Total: len(xs)}}, nil
	}, func(x opsItem) string { return x.ID }, srcOpts...).Restrict(func(x opsItem) any { return x.ID }, opsPolicy)
	detail := gqllite.Batch("items.detail", gqllite.Prop(func(x opsItem) string { return x.ID }),
		func(ctx context.Context, req gqllite.BatchRequest[string]) (gqllite.BatchResult[string, string], error) {
			if c.panicVal != nil {
				panic(c.panicVal)
			}
			if c.batchErr != nil {
				return gqllite.BatchResult[string, string]{}, c.batchErr
			}
			gqllite.Annotate(ctx, "detail.keys", fmt.Sprint(len(req.Keys)))
			out := map[string]string{}
			for _, k := range req.Keys {
				out[k] = "detail-" + k
			}
			return gqllite.BatchResult[string, string]{Values: out}, nil
		})
	o := gqllite.BindSource[opsItem](r, "Item")
	o.Field("id", gqllite.Prop(func(x opsItem) string { return x.ID }))
	o.Field("detail", detail)
	o.Field("secret", gqllite.Prop(func(x opsItem) string { return "s" }), gqllite.RequirePermission("item.secret"))
	r.Permissions(func(p *gqllite.Principal, perm string) bool { return p.HasRole("ADMIN") })
	r.Query().Field("item", gqllite.LookupFrom(items, "id"))
	r.Query().Field("items", gqllite.ListFrom(list))
	if logger == nil {
		logger = quiet()
	}
	eng, err := gqllite.New(r, nil, cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

var (
	opsAdmin = &gqllite.Principal{Subject: "admin-1", TenantID: "t1", Roles: []string{"ADMIN"}}
	opsUser  = &gqllite.Principal{Subject: "user-1", TenantID: "t1"}
)

// ---- 情報の境界 ----

// 秘密の値（DSN・JWT・Cookie・バインド値・panic の値・エラーのメッセージ）が、応答・ログ・トレース・監査のどこにも出ない。
func TestNoSecretsInResponseLogsTracesAudit(t *testing.T) {
	const (
		dsnSecret    = "postgres://app:S3cr3tPW@db.internal:5432/prod"
		jwtSecret    = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1In0.SIGNATURESECRET"
		cookieSecret = "session=COOKIESECRET"
		argSecret    = "ARG-SECRET-4111111111111111"
		panicSecret  = "PANIC-SECRET-token=abc"
	)
	secrets := []string{"S3cr3tPW", "SIGNATURESECRET", "COOKIESECRET", argSecret, "PANIC-SECRET"}

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := gqllite.DefaultConfig() // 本番の既定値
	cfg.ServiceVersion = "test-1"
	c := &opsCtl{srcErr: fmt.Errorf("dial %s: connection refused", dsnSecret), panicVal: panicSecret}
	eng := opsEngine(t, cfg, c, logger)

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	var audit []gqllite.AuditEvent
	var amu sync.Mutex
	aud := gqllite.NewAuditor(eng, gqllite.AuditSinkFunc(func(_ context.Context, evs []gqllite.AuditEvent) error {
		amu.Lock()
		defer amu.Unlock()
		audit = append(audit, evs...)
		return nil
	}), gqllite.AuditConfig{FlushInterval: 10 * time.Millisecond}, logger)
	eng.SetHooks(gqllite.CombineHooks(otelgqllite.Hooks(tp), aud.Hooks()))

	auth := func(r *http.Request) (*gqllite.Principal, error) { return opsAdmin, nil }
	h := gqllite.NewHandler(eng, auth, logger)
	var bodies []string
	for _, q := range []string{
		`{ item(id: "` + argSecret + `") { id } }`, // 取得元のエラー（DSN を含む）
		`{ items { nodes { id detail } } }`,         // Batch の panic
	} {
		if q == `{ items { nodes { id detail } } }` {
			c.srcErr = nil
		}
		body, _ := json.Marshal(map[string]any{"query": q})
		req := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwtSecret)
		req.Header.Set("Cookie", cookieSecret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		bodies = append(bodies, rec.Body.String())
	}
	if err := aud.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodies[0], "INTERNAL_SERVER_ERROR") || !strings.Contains(bodies[1], "INTERNAL_SERVER_ERROR") {
		t.Fatalf("expected masked internal errors: %v", bodies)
	}
	var spans bytes.Buffer
	for _, s := range exp.GetSpans() {
		b, _ := json.Marshal(struct {
			Name   string
			Attrs  any
			Events any
			Status any
		}{s.Name, s.Attributes, s.Events, s.Status})
		spans.Write(b)
	}
	auditJSON, _ := json.Marshal(audit)
	for name, text := range map[string]string{"response": strings.Join(bodies, "\n"), "logs": logs.String(), "traces": spans.String(), "audit": string(auditJSON)} {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s contains %q:\n%s", name, s, text)
			}
		}
	}
	// 分類は残る（調査に使える）
	if !strings.Contains(spans.String(), "error.type") || !strings.Contains(logs.String(), `"panic_type":"string"`) || !strings.Contains(logs.String(), "fingerprint") {
		t.Errorf("classification is missing:\nlogs: %s\nspans: %s", logs.String(), spans.String())
	}
	if len(audit) != 2 || audit[0].OperationHash == "" || audit[0].Outcome != gqllite.OutcomePartial || audit[0].Subject != "admin-1" {
		t.Errorf("audit = %+v", audit)
	}
}

// panic の値は LogPanicValues のときだけログに出る。
func TestPanicValueOptIn(t *testing.T) {
	var logs bytes.Buffer
	cfg := gqllite.DefaultConfig()
	cfg.LogPanicValues = true
	eng := opsEngine(t, cfg, &opsCtl{panicVal: "VISIBLE"}, slog.New(slog.NewJSONHandler(&logs, nil)))
	eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { nodes { detail } } }`})
	if !strings.Contains(logs.String(), "VISIBLE") {
		t.Errorf("panic value not logged with LogPanicValues: %s", logs.String())
	}
}

func TestErrorType(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{gqllite.NewError("NOT_SUPPORTED", "x"), "NOT_SUPPORTED"},
		{fmt.Errorf("wrap: %w", context.DeadlineExceeded), "TIMEOUT"},
		{context.Canceled, "CANCELED"},
		{errors.New("pq: password authentication failed for user secret"), "INTERNAL_SERVER_ERROR"},
	} {
		if got := gqllite.ErrorType(c.err); got != c.want {
			t.Errorf("ErrorType(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// ---- 負荷の制御 ----

func loadCfg() gqllite.Config {
	cfg := gqllite.DefaultConfig()
	cfg.MaxInFlight, cfg.MaxQueued, cfg.MaxQueueWait = 2, 1, 50*time.Millisecond
	cfg.MaxInFlightPerTenant, cfg.MaxInFlightAnonymous = 0, 0
	return cfg
}

// blockAll は n 件のリクエストを取得元で止めて、実行中にする。
func blockAll(t *testing.T, eng *gqllite.Engine, c *opsCtl, ps []*gqllite.Principal) (release func(), results chan *gqllite.Response) {
	t.Helper()
	b, entered := make(chan struct{}), make(chan struct{}, len(ps))
	c.mu.Lock()
	c.block, c.entered = b, entered
	c.mu.Unlock()
	results = make(chan *gqllite.Response, len(ps))
	for _, p := range ps {
		go func() {
			results <- eng.Execute(context.Background(), p, gqllite.Request{Query: `{ items { nodes { id } } }`})
		}()
	}
	for range ps {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("requests did not start")
		}
	}
	c.mu.Lock()
	c.entered = nil // 次の取得は止めるが、通知はしない
	c.mu.Unlock()
	return onceFn(func() {
		c.mu.Lock()
		if c.block == b {
			c.block = nil
		}
		c.mu.Unlock()
		close(b)
	}), results
}

func onceFn(f func()) func() {
	var once sync.Once
	return func() { once.Do(f) }
}

func code(r *gqllite.Response) (string, string) {
	if len(r.Errors) == 0 {
		return "", ""
	}
	reason, _ := r.Errors[0].Extensions["reason"].(string)
	return r.Errors[0].Code(), reason
}

func TestAdmissionQueueAndRejection(t *testing.T) {
	c := &opsCtl{}
	eng := opsEngine(t, loadCfg(), c, nil)
	release, results := blockAll(t, eng, c, []*gqllite.Principal{opsAdmin, opsUser})
	if s := eng.LoadStats(); s.InFlight != 2 {
		t.Fatalf("in flight = %d", s.InFlight)
	}
	// 3 件目は待ち行列で待って、時間切れ（queue_timeout）
	r := eng.Execute(context.Background(), opsUser, gqllite.Request{Query: `{ items { totalCount } }`})
	if c, reason := code(r); c != gqllite.CodeOverloaded || reason != gqllite.ReasonQueueTimeout || r.HasData || r.Stats.Outcome != gqllite.OutcomeRejected || r.Stats.QueueWait < 40*time.Millisecond {
		t.Errorf("queued: %v %v outcome=%s wait=%v", c, reason, r.Stats.Outcome, r.Stats.QueueWait)
	}
	// 待ち行列が埋まっていれば、すぐに queue_full
	waiting := make(chan *gqllite.Response, 1)
	go func() {
		waiting <- eng.Execute(context.Background(), opsUser, gqllite.Request{Query: `{ items { totalCount } }`})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for eng.LoadStats().Queued != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	r = eng.Execute(context.Background(), opsUser, gqllite.Request{Query: `{ items { totalCount } }`})
	if _, reason := code(r); reason != gqllite.ReasonQueueFull {
		t.Errorf("full queue: %v", r.Errors)
	}
	<-waiting
	release()
	for range 2 {
		if r := <-results; len(r.Errors) > 0 {
			t.Errorf("blocked request failed: %v", r.Errors)
		}
	}
	// 枠は漏れない（すべて返したあとは 0）
	s := eng.LoadStats()
	if s.InFlight != 0 || s.Queued != 0 || s.Tenants != 0 {
		t.Errorf("leaked: %+v", s)
	}
	if s.Rejected[gqllite.ReasonQueueTimeout] < 1 || s.Rejected[gqllite.ReasonQueueFull] != 1 {
		t.Errorf("rejected = %v", s.Rejected)
	}
}

// 1 テナントが使える数には上限があり、ほかのテナントは影響を受けない（匿名の上限は admission_internal_test.go）。
func TestAdmissionTenantFairness(t *testing.T) {
	cfg := loadCfg()
	cfg.MaxInFlight, cfg.MaxQueued = 4, 4
	cfg.MaxInFlightPerTenant, cfg.MaxInFlightAnonymous = 2, 1
	c := &opsCtl{}
	eng := opsEngine(t, cfg, c, nil)
	t1a := &gqllite.Principal{Subject: "a", TenantID: "t1", Roles: []string{"ADMIN"}}
	release, results := blockAll(t, eng, c, []*gqllite.Principal{t1a, t1a})
	r := eng.Execute(context.Background(), t1a, gqllite.Request{Query: `{ items { totalCount } }`})
	if _, reason := code(r); reason != gqllite.ReasonTenantLimit {
		t.Errorf("tenant over its share: %v", r.Errors)
	}
	// 別テナントは入れる
	t2 := &gqllite.Principal{Subject: "b", TenantID: "t2", Roles: []string{"ADMIN"}}
	release2, results2 := blockAll(t, eng, c, []*gqllite.Principal{t2})
	release()
	release2()
	for range 2 {
		<-results
	}
	<-results2
	if s := eng.LoadStats(); s.InFlight != 0 || s.Tenants != 0 {
		t.Errorf("leaked: %+v", s)
	}
}

// キャンセル・panic でも枠を返す。
func TestAdmissionNoPermitLeak(t *testing.T) {
	cfg := loadCfg()
	cfg.MaxInFlight, cfg.MaxQueued = 1, 0
	eng := opsEngine(t, cfg, &opsCtl{panicVal: "boom"}, nil)
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		if i%2 == 0 {
			cancel()
		}
		eng.Execute(ctx, opsAdmin, gqllite.Request{Query: `{ items { nodes { detail } } }`})
		cancel()
	}
	r := eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { totalCount } }`})
	if len(r.Errors) > 0 {
		t.Errorf("permit leaked: %v", r.Errors)
	}
	if s := eng.LoadStats(); s.InFlight != 0 || s.Tenants != 0 {
		t.Errorf("leaked: %+v", s)
	}
}

// 取得元ごとの同時実行数の上限はリクエストをまたいで効く。
func TestSourceConcurrency(t *testing.T) {
	cfg := gqllite.DefaultConfig()
	c := &opsCtl{}
	eng := opsEngine(t, cfg, c, nil, gqllite.SourceConcurrency(2))
	c.mu.Lock()
	c.block = make(chan struct{})
	c.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { totalCount } }`})
		}()
	}
	time.Sleep(50 * time.Millisecond)
	c.mu.Lock()
	close(c.block)
	c.block = nil
	c.mu.Unlock()
	wg.Wait()
	if m := c.maxSeen.Load(); m != 2 {
		t.Errorf("max concurrent calls = %d, want 2", m)
	}
}

// ---- 追跡 ----

func TestTraceabilityStats(t *testing.T) {
	eng := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{}, nil)
	ctx := gqllite.WithRequestID(context.Background(), "req-1")
	q := `{ a: item(id: "a") { id detail secret } b: item(id: "a") { id detail } items { nodes { id detail } } }`
	r := eng.Execute(ctx, opsUser, gqllite.Request{Query: q})
	if r.Stats.Outcome != gqllite.OutcomePartial { // secret は FORBIDDEN
		t.Errorf("outcome = %s (%v)", r.Stats.Outcome, r.Errors)
	}
	if r.Stats.OperationHash != gqllite.OperationHash(q) || len(r.Stats.OperationHash) != 64 {
		t.Errorf("hash = %s", r.Stats.OperationHash)
	}
	if len(r.Stats.Access) != 1 || r.Stats.Access[0] != (gqllite.AccessDecision{Policy: "item.visible", Decision: "keys", Keys: 1}) {
		t.Errorf("access = %+v", r.Stats.Access)
	}
	if len(r.Stats.Denied) != 1 || r.Stats.Denied[0] != (gqllite.Denial{Field: "Item.secret", Rule: "perm:item.secret"}) {
		t.Errorf("denied = %+v", r.Stats.Denied)
	}
	if r.Stats.Annotations["detail.keys"] == "" {
		t.Errorf("annotations = %v", r.Stats.Annotations)
	}
	r2 := eng.Execute(ctx, opsUser, gqllite.Request{Query: q})
	if !r2.Stats.PlanCached || r.Stats.PlanCached {
		t.Errorf("plan cache: first=%v second=%v", r.Stats.PlanCached, r2.Stats.PlanCached)
	}
	// 計画の再利用とデータの再利用は別（データはリクエストをまたがない）
	if r2.Stats.Fetches+r2.Stats.BatchCalls != r.Stats.Fetches+r.Stats.BatchCalls {
		t.Errorf("data was reused across requests: %+v vs %+v", r.Stats, r2.Stats)
	}
}

func TestOutcomeClassification(t *testing.T) {
	eng := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{}, nil)
	for q, want := range map[string]gqllite.Outcome{
		`{ items { totalCount } }`: gqllite.OutcomeSuccess,
		`{ items { nope } }`:       gqllite.OutcomeRequestError,
		`{ items { totalCount `:    gqllite.OutcomeRequestError,
	} {
		if got := eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: q}).Stats.Outcome; got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
	if got := eng.Execute(context.Background(), nil, gqllite.Request{Query: `{ items { totalCount } }`}).Stats.Outcome; got != gqllite.OutcomeUnauthenticated {
		t.Errorf("anonymous: %s", got)
	}
	slow := opsEngine(t, func() gqllite.Config { c := gqllite.DefaultConfig(); c.QueryTimeout = 20 * time.Millisecond; return c }(), &opsCtl{block: make(chan struct{})}, nil)
	if got := slow.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { totalCount } }`}).Stats.Outcome; got != gqllite.OutcomeTimeout {
		t.Errorf("timeout: %s", got)
	}
}

func TestRequestAndTraceIDs(t *testing.T) {
	for _, c := range []struct {
		in string
		ok bool
	}{{"abc-123", true}, {"a.b_c:d", true}, {"", false}, {"has space", false}, {"line\nbreak", false}, {strings.Repeat("x", 65), false}} {
		if gqllite.ValidRequestID(c.in) != c.ok {
			t.Errorf("ValidRequestID(%q) != %v", c.in, c.ok)
		}
	}
	for _, c := range []struct {
		in, want string
	}{
		{"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "4bf92f3577b34da6a3ce929d0e0e4736"},
		{"00-00000000000000000000000000000000-00f067aa0ba902b7-01", ""},
		{"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01", ""},
		{"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", ""},
		{"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01", ""},
		{"garbage", ""},
	} {
		if got, _ := gqllite.ParseTraceparent(c.in); got != c.want {
			t.Errorf("ParseTraceparent(%q) = %q", c.in, got)
		}
	}
	var logs bytes.Buffer
	eng := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{}, nil)
	h := gqllite.NewHandler(eng, func(*http.Request) (*gqllite.Principal, error) { return opsAdmin, nil }, slog.New(slog.NewJSONHandler(&logs, nil)))
	do := func(reqID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ items { totalCount } }"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-ID", reqID)
		req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if got := do("client-1").Header().Get("X-Request-ID"); got != "client-1" {
		t.Errorf("valid id not echoed: %q", got)
	}
	if got := do("bad id\r\nX-Injected: 1").Header().Get("X-Request-ID"); len(got) != 24 {
		t.Errorf("invalid id was used: %q", got)
	}
	for _, want := range []string{`"request_id":"client-1"`, `"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"`, `"operation_hash":"`, `"outcome":"success"`, `"gqllite_version":"` + gqllite.Version, `"schema_hash":"`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s: %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "X-Injected") {
		t.Error("an invalid request id reached the logs")
	}
}

// 部分的な成功（HTTP 200）を、ログの警告と outcome=partial のメトリクスで検出できる。
func TestPartialSuccessIsVisible(t *testing.T) {
	var logs bytes.Buffer
	eng := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{batchErr: errors.New("detail down")}, nil)
	reader := sdkmetric.NewManualReader()
	mh, err := otelgqllite.Metrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatal(err)
	}
	eng.SetHooks(mh)
	h := gqllite.NewHandler(eng, func(*http.Request) (*gqllite.Principal, error) { return opsAdmin, nil }, slog.New(slog.NewJSONHandler(&logs, nil)))
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ items { nodes { id detail } } }"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), `"outcome":"partial"`) {
		t.Errorf("partial success not logged as a warning: %s", logs.String())
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					for _, kv := range p.Attributes.ToSlice() {
						found[m.Name+" "+string(kv.Key)+"="+kv.Value.Emit()] = true
						if kv.Key == "tenant" || kv.Key == "subject" || kv.Key == "operation_hash" {
							t.Errorf("high-cardinality label %s on %s", kv.Key, m.Name)
						}
					}
				}
			}
		}
	}
	for _, want := range []string{"gqllite.requests outcome=partial", "gqllite.source.calls error.type=INTERNAL_SERVER_ERROR", "gqllite.source.calls source=items.detail"} {
		if !found[want] {
			t.Errorf("metric %s not found in %v", want, found)
		}
	}
}

func TestResponseSizeLimit(t *testing.T) {
	cfg := gqllite.DefaultConfig()
	cfg.MaxResponseBytes = 40
	eng := opsEngine(t, cfg, &opsCtl{}, nil)
	h := gqllite.NewHandler(eng, func(*http.Request) (*gqllite.Principal, error) { return opsAdmin, nil }, quiet())
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ items { nodes { id detail } } }"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/graphql-response+json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "RESPONSE_TOO_LARGE") || strings.Contains(rec.Body.String(), "detail-") {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestOverloadHTTP(t *testing.T) {
	cfg := loadCfg()
	cfg.MaxInFlight, cfg.MaxQueued = 1, 0
	c := &opsCtl{}
	eng := opsEngine(t, cfg, c, nil)
	release, results := blockAll(t, eng, c, []*gqllite.Principal{opsAdmin})
	defer func() { release(); <-results }()
	h := gqllite.NewHandler(eng, func(*http.Request) (*gqllite.Principal, error) { return opsAdmin, nil }, quiet())
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ items { totalCount } }"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), `"reason":"queue_full"`) {
		t.Errorf("%d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
}

// ---- 監査 ----

func TestAuditBufferNeverDropsSilently(t *testing.T) {
	eng := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{}, nil)
	block := make(chan struct{})
	var got []gqllite.AuditEvent
	var mu sync.Mutex
	fail := atomic.Bool{}
	sink := gqllite.AuditSinkFunc(func(ctx context.Context, evs []gqllite.AuditEvent) error {
		<-block
		if fail.Load() {
			return errors.New("sink down: postgres://u:PW@h")
		}
		mu.Lock()
		defer mu.Unlock()
		got = append(got, evs...)
		return nil
	})
	aud := gqllite.NewAuditor(eng, sink, gqllite.AuditConfig{Buffer: 2, BatchSize: 1, FlushInterval: time.Hour}, quiet())
	eng.SetHooks(aud.Hooks())
	for i := 0; i < 10; i++ {
		eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { totalCount } }`})
	}
	s := aud.Stats()
	if s.Dropped == 0 || s.Pending > 2 {
		t.Fatalf("buffer is not bounded: %+v", s)
	}
	close(block)
	if err := aud.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	var requests, gap int64
	for _, ev := range got {
		switch ev.Kind {
		case "request":
			requests++
		case "gap":
			gap += ev.Dropped
		}
	}
	// 送れたイベントと、欠落として知らせた件数で、全件の行方が分かる
	if requests+gap != 10 || gap != aud.Stats().Dropped {
		t.Errorf("requests=%d gap=%d stats=%+v", requests, gap, aud.Stats())
	}

	// 送り先が失敗したバッチは欠落として数え、次に送れたバッチで gap として知らせる
	eng2 := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{}, nil)
	got = nil
	block = make(chan struct{})
	close(block)
	fail.Store(true)
	aud2 := gqllite.NewAuditor(eng2, sink, gqllite.AuditConfig{BatchSize: 1, FlushInterval: time.Hour}, quiet())
	eng2.SetHooks(aud2.Hooks())
	eng2.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { totalCount } }`})
	deadline := time.Now().Add(2 * time.Second)
	for aud2.Stats().Failed == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	fail.Store(false)
	eng2.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items { totalCount } }`})
	_ = aud2.Close(context.Background())
	if len(got) != 2 || got[0].Kind != "gap" || got[0].Dropped != 1 || got[1].Kind != "request" {
		t.Errorf("after a sink failure: %+v (stats %+v)", got, aud2.Stats())
	}
}

// ---- 稼働の確認と停止 ----

func TestHealthAndDrain(t *testing.T) {
	eng := opsEngine(t, gqllite.DefaultConfig(), &opsCtl{}, nil)
	h := gqllite.NewHandler(eng, nil, quiet())
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := get("/healthz"); rec.Code != 200 {
		t.Errorf("live: %d", rec.Code)
	}
	if rec := get("/readyz"); rec.Code != 200 || !strings.Contains(rec.Body.String(), eng.SchemaHash()) {
		t.Errorf("ready: %d %s", rec.Code, rec.Body.String())
	}
	var down atomic.Bool
	h.AddReadyCheck("db", func(ctx context.Context) error {
		if down.Load() {
			return errors.New("dial tcp: postgres://u:PW@db")
		}
		return nil
	})
	down.Store(true)
	if rec := get("/readyz"); rec.Code != 503 || !strings.Contains(rec.Body.String(), `"db"`) || strings.Contains(rec.Body.String(), "PW") {
		t.Errorf("not ready: %d %s", rec.Code, rec.Body.String())
	}
	down.Store(false)
	h.Drain()
	if rec := get("/readyz"); rec.Code != 503 || !strings.Contains(rec.Body.String(), "draining") {
		t.Errorf("draining: %d %s", rec.Code, rec.Body.String())
	}
	if rec := get("/healthz"); rec.Code != 200 {
		t.Errorf("live while draining: %d", rec.Code)
	}
	// 停止の準備中も、届いたリクエストは処理する
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ __typename }"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("graphql while draining: %d", rec.Code)
	}
	_, _ = io.Discard.Write(nil)
}
