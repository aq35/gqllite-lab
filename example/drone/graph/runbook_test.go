package graph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/example/drone/fleetdb/fleetdbtest"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/schemadiff"
)

// ランブック（docs/runbook.md）の障害を、HTTP の経路でそのまま再現する（issue #4）。
// 各テストは「何が見えるか（応答・ステータス・ログ・readiness）」を確かめる。運用者が見る信号が出ることの確認。

type server struct {
	h    *gqllite.Handler
	eng  *gqllite.Engine
	logs *bytes.Buffer
}

func serve(t *testing.T, reader fleet.Reader, cfg gqllite.Config) *server {
	t.Helper()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	eng, err := New(reader, cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]*gqllite.Principal{"admin": admin, "op1": op1}
	h := gqllite.NewHandler(eng, func(r *http.Request) (*gqllite.Principal, error) { return users[r.Header.Get("X-Demo-User")], nil }, logger)
	if p, ok := reader.(interface{ Ping(context.Context) error }); ok {
		h.AddReadyCheck("fleet", p.Ping)
	}
	return &server{h: h, eng: eng, logs: logs}
}

func (s *server) post(user, query, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(fmt.Sprintf(`{"query":%q}`, query)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Demo-User", user)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec
}

func (s *server) ready() int {
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec.Code
}

func has(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %s:\n%s", what, w, text)
		}
	}
}

const telemetryQuery = `{ drones { nodes { id telemetry { mode } flights(first: 1) { totalCount } } } }`

// R1 過負荷: 503 OVERLOADED（reason・Retry-After）、ログの outcome=rejected、LoadStats.Rejected。
func TestRunbookOverload(t *testing.T) {
	svc := fleet.Fixture()
	cfg := gqllite.DefaultConfig()
	cfg.MaxInFlight, cfg.MaxQueued, cfg.MaxQueueWait = 1, 0, time.Millisecond
	s := serve(t, svc, cfg)
	block, entered := make(chan struct{}), make(chan struct{})
	svc.AfterSnapshots = func() { svc.AfterSnapshots = nil; close(entered); <-block }
	done := make(chan struct{})
	go func() { s.post("admin", telemetryQuery, ""); close(done) }()
	<-entered
	rec := s.post("op1", telemetryQuery, "")
	close(block)
	<-done
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("status %d %v", rec.Code, rec.Header())
	}
	has(t, "body", rec.Body.String(), `"code":"OVERLOADED"`, `"reason":"queue_full"`)
	has(t, "logs", s.logs.String(), `"outcome":"rejected"`)
	if s.eng.LoadStats().Rejected[gqllite.ReasonQueueFull] != 1 {
		t.Errorf("stats = %+v", s.eng.LoadStats())
	}
}

// R2 取得元が遅い: QueryTimeout で打ち切り、その位置だけ TIMEOUT（他は返る）。ログは WARN。
func TestRunbookSlowSource(t *testing.T) {
	svc := fleet.Fixture()
	cfg := gqllite.DefaultConfig()
	cfg.QueryTimeout = 50 * time.Millisecond
	s := serve(t, svc, cfg)
	svc.AfterSnapshots = func() { time.Sleep(200 * time.Millisecond) }
	start := time.Now()
	rec := s.post("admin", telemetryQuery, "application/graphql-response+json")
	if time.Since(start) > 2*time.Second {
		t.Errorf("not cut at QueryTimeout: %v", time.Since(start))
	}
	has(t, "body", rec.Body.String(), `"code":"TIMEOUT"`)
	has(t, "logs", s.logs.String(), `"level":"WARN"`, `"error_codes":["TIMEOUT"`)
}

// R3 部分的な失敗: application/json では HTTP 200 のまま。outcome=partial（WARN）で検出する。
// application/graphql-response+json なら 294。
func TestRunbookPartialFailure(t *testing.T) {
	svc := fleet.Fixture()
	svc.FailSnapshot("d3", errors.New("telemetry gateway: connection reset"))
	s := serve(t, svc, gqllite.DefaultConfig())
	rec := s.post("admin", telemetryQuery, "")
	if rec.Code != http.StatusOK {
		t.Errorf("application/json status = %d", rec.Code)
	}
	has(t, "body", rec.Body.String(), `"data":`, `"INTERNAL_SERVER_ERROR"`)
	has(t, "logs", s.logs.String(), `"outcome":"partial"`, `"level":"WARN"`)
	if strings.Contains(rec.Body.String()+s.logs.String(), "connection reset") {
		t.Error("the cause leaked")
	}
	if rec := s.post("admin", telemetryQuery, "application/graphql-response+json"); rec.Code != gqllite.StatusPartialSuccess {
		t.Errorf("graphql-response+json status = %d", rec.Code)
	}
}

// downReader は取得元（DB）の停止を真似る。エラーには DSN が入っている（漏れてはいけない）。
type downReader struct{ fleet.Reader }

var errDown = errors.New("dial tcp: postgres://fleet:Pa55word@db.internal:5432/fleet: connection refused")

func (downReader) Ping(context.Context) error { return errDown }
func (downReader) ListDrones(context.Context, string, fleet.Visibility, int, string, bool, []string) (fleet.Page[fleet.Drone], []string, error) {
	return fleet.Page[fleet.Drone]{}, nil, errDown
}

// R4 DB・取得元の停止: readiness が 503（確認の名前だけ）、応答は内部エラー（原因・DSN は出さない）。
func TestRunbookSourceDown(t *testing.T) {
	check := func(t *testing.T, reader fleet.Reader) {
		s := serve(t, reader, gqllite.DefaultConfig())
		if code := s.ready(); code != http.StatusServiceUnavailable {
			t.Errorf("readyz = %d", code)
		}
		rec := s.post("admin", telemetryQuery, "application/graphql-response+json")
		has(t, "body", rec.Body.String(), `"INTERNAL_SERVER_ERROR"`)
		has(t, "logs", s.logs.String(), `readiness check failed`, `"check":"fleet"`, `"outcome":"`)
		for _, leak := range []string{"Pa55word", "db.internal", "gqllite:gqllite", "dial tcp"} {
			if strings.Contains(rec.Body.String()+s.logs.String(), leak) {
				t.Errorf("leaked %q", leak)
			}
		}
	}
	t.Run("memory", func(t *testing.T) { check(t, downReader{fleet.Fixture()}) })
	for _, db := range fleetdbtest.Available() {
		t.Run(db.Name, func(t *testing.T) {
			store := db.Open(t, "fr_", fleet.Fixture())
			if err := store.Close(); err != nil { // 接続を閉じて停止を再現する
				t.Fatal(err)
			}
			check(t, store)
		})
	}
}

// R5 監査の送り先の障害は gqllite の TestAuditBufferNeverDropsSilently（失った件数・gap・警告）で再現する。

// R6 公開スキーマの破壊的な変更: schemadiff が BREAKING を返し、CI（schema-diff）が止める。
func TestRunbookBreakingSchemaChange(t *testing.T) {
	sdl, err := os.ReadFile("../schema.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(sdl), "statusLabel: String!", "statusLabel: String", 1)
	broken = strings.Replace(broken, "  \"権限 drone.serial:read が必要\"\n  serialNumber: String\n", "", 1)
	cs, err := schemadiff.Diff(string(sdl), broken)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range cs {
		lines = append(lines, c.String())
	}
	got := strings.Join(lines, "\n")
	has(t, "diff", got, "BREAKING  Drone.serialNumber: field removed", "BREAKING  Drone.statusLabel: type changed from String! to String")
}

// R7 Trusted Documents への移行と戻し: trusted-report で許可リストに無いクエリを観測し（受け付ける）、
// trusted で拒否し、設定だけで trusted-report に戻せる。
func TestRunbookTrustedDocuments(t *testing.T) {
	known := `{ drones { totalCount } }`
	cfg := gqllite.DefaultConfig()
	cfg.TrustedDocuments = map[string]string{gqllite.QueryHash(known): known}

	cfg.PersistedQueries = gqllite.PersistedTrustedReport
	report := serve(t, fleet.Fixture(), cfg)
	if rec := report.post("admin", `{ drones { nodes { id } } }`, ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "errors") {
		t.Errorf("report mode rejected: %d %s", rec.Code, rec.Body.String())
	}
	has(t, "logs", report.logs.String(), `"untrusted_document":true`, `"operation_hash":"`)
	report.logs.Reset()
	report.post("admin", known, "")
	if strings.Contains(report.logs.String(), "untrusted_document") {
		t.Error("a trusted document was reported")
	}

	cfg.PersistedQueries = gqllite.PersistedTrusted
	enforce := serve(t, fleet.Fixture(), cfg)
	rec := enforce.post("admin", `{ drones { nodes { id } } }`, "application/graphql-response+json")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), gqllite.CodePersistedNotAllowed) {
		t.Errorf("enforce: %d %s", rec.Code, rec.Body.String())
	}
	if rec := enforce.post("admin", known, ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "errors") {
		t.Errorf("trusted document rejected: %s", rec.Body.String())
	}
}
