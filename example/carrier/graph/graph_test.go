package graph_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	carrier "github.com/aq35/gqllite-lab/example/carrier"
	"github.com/aq35/gqllite-lab/example/carrier/eta"
	"github.com/aq35/gqllite-lab/example/carrier/fixture"
	"github.com/aq35/gqllite-lab/example/carrier/graph"
	"github.com/aq35/gqllite-lab/example/carrier/licensing"
	"github.com/aq35/gqllite-lab/example/carrier/weather"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/gen"
	"github.com/aq35/gqllite-lab/gqllite/gqltest"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// ==== テスト環境 ====
//
// 同じテストを sqlrepo.Memory と MySQL 8.0（GQLLITE_TEST_MYSQL_DSN があるとき）の両方で実行する。

type env struct {
	eng     *gqllite.Engine
	rec     *gqltest.Recorder
	eta     *eta.Fake
	lic     *licensing.Fake
	weather *weather.Fake
	sql     *sqlLog // MySQL のときだけ
}

type sqlLog struct {
	mu  sync.Mutex
	sts []sqlrepo.Statement
}

func (l *sqlLog) add(st sqlrepo.Statement) { l.mu.Lock(); l.sts = append(l.sts, st); l.mu.Unlock() }

type backend struct {
	name  string
	store func(t *testing.T) (sqlrepo.Store, *sqlLog)
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func memoryBackend() backend {
	return backend{name: "memory", store: func(t *testing.T) (sqlrepo.Store, *sqlLog) {
		return sqlrepo.NewMemory(fixture.Rows()), nil
	}}
}

// sqlDB は実データベース 1 つ（テストの間に 1 回だけ作って流し込む）。
type sqlDB struct {
	name, driver, env, schema string
	dialect                   sqlrepo.Dialect
	once                      sync.Once
	db                        *sqlx.DB
	err                       error
}

var (
	mysqlDB = &sqlDB{name: "mysql", driver: "mysql", env: "GQLLITE_TEST_MYSQL_DSN", schema: "../db/schema.sql", dialect: sqlrepo.MySQL}
	pgDB    = &sqlDB{name: "postgres", driver: "pgx", env: "GQLLITE_TEST_PG_DSN", schema: "../db/schema_postgres.sql", dialect: sqlrepo.Postgres}
)

func (d *sqlDB) open(t *testing.T) *sqlx.DB {
	d.once.Do(func() { d.db, d.err = openSeeded(d.driver, os.Getenv(d.env), d.schema) })
	if d.err != nil {
		t.Fatalf("%s: %v", d.name, d.err)
	}
	return d.db
}

func (d *sqlDB) backend() (backend, bool) {
	if os.Getenv(d.env) == "" {
		return backend{}, false
	}
	return backend{name: d.name, store: func(t *testing.T) (sqlrepo.Store, *sqlLog) {
		log := &sqlLog{}
		repo := sqlrepo.NewRepoDialect(d.open(t), 500, d.dialect)
		repo.OnStatement(log.add)
		return repo, log
	}}, true
}

func mysqlBackend() (backend, bool) { return mysqlDB.backend() }

// openSeeded は example/carrier/db の DDL と seed.sql を流し込む。
func openSeeded(driver, dsn, schema string) (*sqlx.DB, error) {
	db, err := sqlx.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	for _, file := range []string{schema, "../db/seed.sql"} {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, stmt := range strings.Split(string(b), ";") {
			if s := stripComments(stmt); s != "" {
				if _, err := db.Exec(s); err != nil {
					return nil, err
				}
			}
		}
	}
	return db, nil
}

func stripComments(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "--") {
			out = append(out, l)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func backends() []backend {
	out := []backend{memoryBackend()}
	for _, d := range []*sqlDB{mysqlDB, pgDB} {
		if b, ok := d.backend(); ok {
			out = append(out, b)
		}
	}
	return out
}

func newEnvWith(t *testing.T, b backend, cfg gqllite.Config, fake *eta.Fake) *env {
	t.Helper()
	return newEnvPolicy(t, b, cfg, fake, nil)
}

func newEnvPolicy(t *testing.T, b backend, cfg gqllite.Config, fake *eta.Fake, policy *gqllite.Policy) *env {
	t.Helper()
	r, err := gqllite.NewRegistry(carrier.SchemaSDL)
	if err != nil {
		t.Fatal(err)
	}
	lic := fixture.Licensing()
	wf := fixture.Weather()
	graph.Register(r, graph.Services{ETA: fake, Licensing: lic, Weather: wf, DronePolicy: policy})
	store, log := b.store(t)
	eng, err := gqllite.New(r, store, cfg, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{eng: eng, rec: gqltest.Record(eng), eta: fake, lic: lic, weather: wf, sql: log}
	if log != nil {
		t.Cleanup(func() { e.checkTenantPredicate(t) })
	}
	return e
}

// checkTenantPredicate は発行したすべての SQL にテナント条件が付いていることを確かめる。
func (e *env) checkTenantPredicate(t *testing.T) {
	e.sql.mu.Lock()
	defer e.sql.mu.Unlock()
	for _, st := range e.sql.sts {
		if strings.Contains(st.SQL, "FROM `models`") || strings.Contains(st.SQL, `FROM "models"`) {
			continue // 共有マスタ（NewUnscopedTable）だけはテナント条件が無い
		}
		if !strings.Contains(st.SQL, "`tenant_id` = ?") && !strings.Contains(st.SQL, `"tenant_id" = $`) {
			t.Errorf("SQL without tenant predicate: %s", st.SQL)
		}
	}
}

// forEach はテストを各バックエンドで実行する。
func forEach(t *testing.T, fn func(t *testing.T, b backend)) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) { fn(t, b) })
	}
}

func newEnv(t *testing.T, b backend) *env {
	return newEnvWith(t, b, gqllite.DevelopmentConfig(), fixture.ETA())
}

var (
	t1    = &gqllite.Principal{Subject: "u1", TenantID: "t1"}
	t1Adm = &gqllite.Principal{Subject: "admin", TenantID: "t1", Roles: []string{"ADMIN"}}
	t2    = &gqllite.Principal{Subject: "u2", TenantID: "t2"}
)

func do(t *testing.T, e *env, p *gqllite.Principal, q string) *gqltest.Result {
	t.Helper()
	return gqltest.Do(t, e.eng, p, q, nil)
}

func noErrors(t *testing.T, r *gqltest.Result) {
	t.Helper()
	if len(r.Errors) > 0 {
		t.Fatalf("unexpected errors: %s", r.Raw)
	}
}

func codes(r *gqltest.Result) []string {
	var out []string
	for _, e := range r.Errors {
		out = append(out, e.Code()+"@"+e.PathString())
	}
	return out
}

func names(list any, key string) []any {
	var out []any
	l, _ := list.([]any)
	for _, it := range l {
		m, _ := it.(map[string]any)
		out = append(out, m[key])
	}
	return out
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !equalJSON(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

func equalJSON(a, b any) bool {
	switch x := a.(type) {
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equalJSON(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k := range x {
			if !equalJSON(x[k], y[k]) {
				return false
			}
		}
		return true
	case float64:
		switch y := b.(type) {
		case int:
			return x == float64(y)
		case float64:
			return x == y
		}
		return false
	}
	return a == b
}

// ==== テスト ====

func TestBoard(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, t1, `query Board { carriers(first: 20) { nodes { name displayName canDispatch estimatedArrival } } }`)
		noErrors(t, r)
		nodes := r.At("carriers", "nodes")
		eq(t, "names", names(nodes, "name"), []any{"Charlie", "Bravo", "Alpha"})
		eq(t, "displayName", names(nodes, "displayName"), []any{"Charlie (CH-3)", "Bravo (BR-2)", "Alpha (AL-1)"})
		eq(t, "canDispatch", names(nodes, "canDispatch"), []any{false, false, true})
		eq(t, "estimatedArrival", names(nodes, "estimatedArrival"), []any{"2026-03-01T09:03:00Z", "2026-03-01T09:02:00Z", "2026-03-01T09:01:00Z"})
		// 設計書 §12.6: SQL 1 本 + API 1 回
		if n := e.rec.FetchCount("", ""); n != 1 {
			t.Errorf("fetches = %d, want 1", n)
		}
		if n := e.rec.BatchCount("eta.EstimateBatch"); n != 1 {
			t.Errorf("batch calls = %d, want 1", n)
		}
		// 非公開の入力列も取得している（status・battery_pct・code・lat・lng）
		cols := e.rec.Fetches()[0].Columns
		for _, c := range []string{"code", "status", "battery_pct", "lat", "lng", "created_at"} {
			if !slices.Contains(cols, c) {
				t.Errorf("column %s not fetched: %v", c, cols)
			}
		}
	})
}

func TestNoNPlusOne(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		q := `{ carriers(first: 50) { nodes {
			mountedDrone { name carrier { name } }
			drones(first: 2) { totalCount nodes { name batteryLevel carrier { displayName estimatedArrival } } }
			pilots { name license }
			estimatedArrival
		} } }`
		r := do(t, e, t1, q)
		noErrors(t, r)
		// 階層 1: carriers / 階層 2: drones(byKey)・drones(page)+countBy・pilots / 階層 3: carriers(byKey) をまとめて
		want := map[string]int{"carriers": 2, "drones": 3, "pilots": 1}
		for table, n := range want {
			if got := e.rec.FetchCount("", table); got != n {
				t.Errorf("%s fetches = %d, want %d", table, got, n)
			}
		}
		// 階層 1 で 1 回（行数によらない）。階層 3 の carriers は階層 1 と同じキーなので、リクエスト内の再利用で呼ばない（§20.5）
		if n := e.rec.BatchCount("eta.EstimateBatch"); n != 1 {
			t.Errorf("batch calls = %d, want 1", n)
		}
		eq(t, "pilots of Alpha", names(r.At("carriers", "nodes", 2, "pilots"), "name"), []any{"Pilot A1", "Pilot A2"})
		eq(t, "license null", r.At("carriers", "nodes", 2, "pilots", 1, "license"), nil)
		eq(t, "mountedDrone of Bravo", r.At("carriers", "nodes", 1, "mountedDrone"), nil)
		eq(t, "mountedDrone of Alpha", r.At("carriers", "nodes", 2, "mountedDrone", "carrier", "name"), "Alpha")
		eq(t, "drones of Alpha", names(r.At("carriers", "nodes", 2, "drones", "nodes"), "name"), []any{"A-1", "A-2"})
		eq(t, "totalCount of Alpha", r.At("carriers", "nodes", 2, "drones", "totalCount"), 3)
		eq(t, "batteryLevel", names(r.At("carriers", "nodes", 2, "drones", "nodes"), "batteryLevel"), []any{"HIGH", "MEDIUM"})
	})
}

func TestAliasesShareFetches(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, t1, `{
			a: carriers(first: 2) { nodes { name d1: drones(first: 1) { nodes { name } } } }
			b: carriers(first: 2) { nodes { canDispatch d2: drones(first: 1) { nodes { battery } } } }
			x: carrier(id: "1") { name }
			y: carrier(id: "2") { name }
		}`)
		noErrors(t, r)
		// a と b は同じ取得条件なので 1 つの集合（列は和集合）。x と y は 1 つの IN にまとまる。
		if n := e.rec.FetchCount("fetch", "carriers"); n != 2 {
			t.Errorf("carriers fetches = %d, want 2", n)
		}
		if n := e.rec.FetchCount("fetch", "drones"); n != 1 {
			t.Errorf("drones fetches = %d, want 1", n)
		}
		eq(t, "b.canDispatch", names(r.At("b", "nodes"), "canDispatch"), []any{false, false})
		eq(t, "a.d1", names(r.At("a", "nodes", 0, "d1", "nodes"), "name"), []any{"C-1"})
		eq(t, "b.d2", names(r.At("b", "nodes", 0, "d2", "nodes"), "battery"), []any{50})
		eq(t, "x", r.At("x", "name"), "Alpha")
		eq(t, "y", r.At("y", "name"), "Bravo")
	})
}

func TestTenantIsolation(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, t2, `{ carriers(first: 10) { totalCount nodes { name estimatedArrival drones(first: 5) { nodes { name } } } } carrier(id: "1") { name } drone(id: "11") { name } }`)
		noErrors(t, r)
		eq(t, "t2 carriers", names(r.At("carriers", "nodes"), "name"), []any{"Other"})
		eq(t, "t2 totalCount", r.At("carriers", "totalCount"), 1)
		eq(t, "t2 eta", r.At("carriers", "nodes", 0, "estimatedArrival"), "2026-03-01T09:04:00Z")
		eq(t, "t2 carrier(1)", r.At("carrier"), nil)
		eq(t, "t2 drone(11)", r.At("drone"), nil)
		for _, f := range e.rec.Fetches() {
			if f.Scope != "t2" {
				t.Errorf("fetch with scope %q", f.Scope)
			}
		}
		for _, bc := range e.rec.Batches() {
			if bc.Scope != "t2" {
				t.Errorf("batch with scope %q", bc.Scope)
			}
		}
	})
}

func TestNoScope(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, nil, `{ __typename carriers(first: 1) { nodes { name } } }`)
		if got := codes(r); len(got) != 1 || got[0] != "UNAUTHENTICATED@carriers" {
			t.Errorf("errors = %v", got)
		}
		if r.Data != nil {
			t.Errorf("data = %v, want null (carriers is non-null)", r.Data)
		}
		if n := len(e.rec.Fetches()) + len(e.rec.Batches()); n != 0 {
			t.Errorf("I/O happened without a scope: %d", n)
		}
		// スコープが要らないフィールドは動く
		r = do(t, e, nil, `{ __typename }`)
		noErrors(t, r)
		eq(t, "__typename", r.At("__typename"), "Query")
		// 空白だけのテナントもスコープなし
		r = do(t, e, &gqllite.Principal{Subject: "x", TenantID: "  "}, `{ carrier(id: "1") { name } }`)
		if got := codes(r); len(got) != 1 || got[0] != "UNAUTHENTICATED@carrier" {
			t.Errorf("errors = %v", got)
		}
	})
}

func TestFieldAuthorization(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		q := `{ carrier(id: "1") { name internalSecretCode } }`
		r := do(t, e, t1Adm, q)
		noErrors(t, r)
		eq(t, "admin secret", r.At("carrier", "internalSecretCode"), "SECRET-A")

		e.rec.Reset()
		r = do(t, e, t1, q)
		if got := codes(r); len(got) != 1 || got[0] != "FORBIDDEN@carrier.internalSecretCode" {
			t.Errorf("errors = %v", got)
		}
		eq(t, "name", r.At("carrier", "name"), "Alpha")
		eq(t, "secret", r.At("carrier", "internalSecretCode"), nil)
		// 拒否したフィールドの列は取得しない
		for _, f := range e.rec.Fetches() {
			if slices.Contains(f.Columns, "internal_secret_code") {
				t.Errorf("denied column fetched: %v", f.Columns)
			}
		}
		r = do(t, e, &gqllite.Principal{TenantID: "t1"}, q)
		if got := codes(r); len(got) != 1 || got[0] != "UNAUTHENTICATED@carrier.internalSecretCode" {
			t.Errorf("anonymous errors = %v", got)
		}
	})
}

func TestPagination(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		var ids []any
		after := ""
		for i := 0; i < 5; i++ {
			arg := ""
			if after != "" {
				arg = `, after: "` + after + `"`
			}
			r := do(t, e, t1, `{ carriers(first: 1`+arg+`) { edges { cursor node { id } } pageInfo { hasNextPage endCursor } } }`)
			noErrors(t, r)
			ids = append(ids, r.At("carriers", "edges", 0, "node", "id"))
			eq(t, "cursor == endCursor", r.At("carriers", "edges", 0, "cursor"), r.At("carriers", "pageInfo", "endCursor"))
			if r.At("carriers", "pageInfo", "hasNextPage") != true {
				break
			}
			after = r.At("carriers", "pageInfo", "endCursor").(string)
		}
		// created_at DESC, id DESC（Bravo と Charlie は同時刻なので id で決まる）
		eq(t, "ids", ids, []any{"3", "2", "1"})

		// 親ごとのページング：after は各親の中で効く
		r := do(t, e, t1, `{ carrier(id: "1") { drones(first: 2) { nodes { name } pageInfo { hasNextPage endCursor } } } }`)
		noErrors(t, r)
		eq(t, "page 1", names(r.At("carrier", "drones", "nodes"), "name"), []any{"A-1", "A-2"})
		eq(t, "hasNext", r.At("carrier", "drones", "pageInfo", "hasNextPage"), true)
		cur := r.At("carrier", "drones", "pageInfo", "endCursor").(string)
		r = do(t, e, t1, `{ carrier(id: "1") { drones(first: 2, after: "`+cur+`") { nodes { name } pageInfo { hasNextPage } } } }`)
		noErrors(t, r)
		eq(t, "page 2", names(r.At("carrier", "drones", "nodes"), "name"), []any{"A-3"})
		eq(t, "hasNext 2", r.At("carrier", "drones", "pageInfo", "hasNextPage"), false)

		// first: 0 は行を返さないが、件数と hasNextPage はわかる
		r = do(t, e, t1, `{ carriers(first: 0) { totalCount nodes { id } pageInfo { hasNextPage endCursor } } }`)
		noErrors(t, r)
		eq(t, "first 0 nodes", r.At("carriers", "nodes"), []any{})
		eq(t, "first 0 total", r.At("carriers", "totalCount"), 3)
		eq(t, "first 0 hasNext", r.At("carriers", "pageInfo", "hasNextPage"), true)
		eq(t, "first 0 endCursor", r.At("carriers", "pageInfo", "endCursor"), nil)
	})
}

func TestRejectedBeforeIO(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		cfg := gqllite.DevelopmentConfig()
		cfg.MaxDepth = 4
		cfg.MaxAliases = 2
		e := newEnvWith(t, b, cfg, fixture.ETA())
		cases := map[string]string{
			`{ carriers { nodes { mountedDrone { carrier { name } } } } }`:                         "QUERY_TOO_DEEP",
			`{ a: carrier(id: "1") { id } b: carrier(id: "2") { id } c: carrier(id: "3") { id } }`: "TOO_MANY_ALIASES",
			`{ carriers(first: 51) { nodes { id } } }`:                                             "BAD_USER_INPUT",
			`{ carriers(first: -1) { nodes { id } } }`:                                             "BAD_USER_INPUT",
			`{ carriers(after: "not-a-cursor") { nodes { id } } }`:                                 "BAD_USER_INPUT",
			`{ carrier(id: "abc") { id } }`:                                                        "BAD_USER_INPUT",
			`{ carrier(id: "1") { nope } }`:                                                        "GRAPHQL_VALIDATION_FAILED",
			`{ carrier(id: "1") { `:                                                                "GRAPHQL_PARSE_FAILED",
			`mutation { x }`:                                                                       "GRAPHQL_VALIDATION_FAILED",
		}
		for q, code := range cases {
			r := do(t, e, t1, q)
			if len(r.Errors) != 1 || r.Errors[0].Code() != code {
				t.Errorf("%s: errors = %v, want %s", q, codes(r), code)
			}
			if r.Data != nil {
				t.Errorf("%s: data should be absent", q)
			}
		}
		if n := len(e.rec.Fetches()); n != 0 {
			t.Errorf("rejected queries did %d fetches", n)
		}
	})
}

func TestBatchFailures(t *testing.T) {
	q := `{ carriers(first: 10) { nodes { name estimatedArrival } } }`
	t.Run("one key fails", func(t *testing.T) {
		fake := fixture.ETA()
		fake.Fail = map[int64]bool{2: true}
		e := newEnvWith(t, memoryBackend(), gqllite.DevelopmentConfig(), fake)
		r := do(t, e, t1, q)
		eq(t, "eta", names(r.At("carriers", "nodes"), "estimatedArrival"), []any{"2026-03-01T09:03:00Z", nil, "2026-03-01T09:01:00Z"})
		eq(t, "names", names(r.At("carriers", "nodes"), "name"), []any{"Charlie", "Bravo", "Alpha"})
		if got := codes(r); len(got) != 1 || got[0] != "INTERNAL_SERVER_ERROR@carriers.nodes.1.estimatedArrival" {
			t.Errorf("errors = %v", got)
		}
	})
	t.Run("unknown key is null without error", func(t *testing.T) {
		fake := fixture.ETA()
		fake.Tenants["t1"] = []int64{1}
		e := newEnvWith(t, memoryBackend(), gqllite.DevelopmentConfig(), fake)
		r := do(t, e, t1, q)
		noErrors(t, r)
		eq(t, "eta", names(r.At("carriers", "nodes"), "estimatedArrival"), []any{nil, nil, "2026-03-01T09:01:00Z"})
	})
	t.Run("service down", func(t *testing.T) {
		fake := fixture.ETA()
		fake.Down = true
		e := newEnvWith(t, memoryBackend(), gqllite.DefaultConfig(), fake)
		r := do(t, e, t1, q)
		eq(t, "names", names(r.At("carriers", "nodes"), "name"), []any{"Charlie", "Bravo", "Alpha"})
		// 既定は仕様どおり、位置ごとに 1 件（それぞれの path）
		if got, want := strings.Join(codes(r), " "), "INTERNAL_SERVER_ERROR@carriers.nodes.0.estimatedArrival INTERNAL_SERVER_ERROR@carriers.nodes.1.estimatedArrival INTERNAL_SERVER_ERROR@carriers.nodes.2.estimatedArrival"; got != want {
			t.Errorf("errors = %s", got)
		}
		for _, er := range r.Errors {
			if er.Message != "internal error" {
				t.Errorf("not masked: %+v", er)
			}
		}

		// SummarizeErrors（オプトイン）: 3 行とも同じ原因なので 1 件にまとめ、影響した path を extensions に入れる（設計書 R4）
		cfg := gqllite.DefaultConfig()
		cfg.SummarizeErrors = true
		e = newEnvWith(t, memoryBackend(), cfg, fake)
		r = do(t, e, t1, q)
		if len(r.Errors) != 1 {
			t.Fatalf("errors = %v", codes(r))
		}
		er := r.Errors[0]
		if er.Code() != "INTERNAL_SERVER_ERROR" || er.Message != "internal error" {
			t.Errorf("not masked: %+v", er)
		}
		eq(t, "affectedCount", er.Extensions["affectedCount"], 3)
		eq(t, "affectedPaths", er.Extensions["affectedPaths"], []any{
			[]any{"carriers", "nodes", 0.0, "estimatedArrival"},
			[]any{"carriers", "nodes", 1.0, "estimatedArrival"},
			[]any{"carriers", "nodes", 2.0, "estimatedArrival"},
		})
	})
	t.Run("timeout", func(t *testing.T) {
		fake := fixture.ETA()
		fake.Delay = 2 * time.Second
		e := newEnvWith(t, memoryBackend(), gqllite.DevelopmentConfig(), fake)
		start := time.Now()
		r := do(t, e, t1, q)
		if d := time.Since(start); d > time.Second {
			t.Errorf("took %v; the batch timeout did not apply", d)
		}
		if len(r.Errors) != 3 || r.Errors[0].Code() != "TIMEOUT" || r.Errors[2].Code() != "TIMEOUT" {
			t.Errorf("errors = %s", r.Raw)
		}
		eq(t, "names", names(r.At("carriers", "nodes"), "name"), []any{"Charlie", "Bravo", "Alpha"})
	})
}

func TestNullPropagation(t *testing.T) {
	rows := fixture.Rows()
	rows["carriers"][0]["battery_pct"] = nil // Alpha の battery_pct が NULL（DB の不整合）
	b := backend{name: "memory", store: func(*testing.T) (sqlrepo.Store, *sqlLog) { return sqlrepo.NewMemory(rows), nil }}

	e := newEnvWith(t, b, gqllite.DevelopmentConfig(), fixture.ETA())
	// carrier は Nullable なので carrier だけが null になる
	r := do(t, e, t1, `{ carrier(id: "1") { name canDispatch } other: carrier(id: "2") { canDispatch } }`)
	if got := codes(r); len(got) != 1 || got[0] != "UNEXPECTED_NULL@carrier.canDispatch" {
		t.Errorf("errors = %v", got)
	}
	eq(t, "carrier", r.At("carrier"), nil)
	eq(t, "other", r.At("other", "canDispatch"), false)

	// [Carrier!]! の要素 → nodes → carriers（Non-Null）→ data が null
	r = do(t, e, t1, `{ carriers { nodes { name canDispatch } } }`)
	if r.Data != nil {
		t.Errorf("data = %v, want null", r.Data)
	}
	if got := codes(r); len(got) != 1 || got[0] != "UNEXPECTED_NULL@carriers.nodes.2.canDispatch" {
		t.Errorf("errors = %v", got)
	}
	// 列を使わないフィールドだけなら影響しない
	r = do(t, e, t1, `{ carriers { nodes { name } } }`)
	noErrors(t, r)

	// 本番設定では内部エラーの詳細を隠す
	e = newEnvWith(t, b, gqllite.DefaultConfig(), fixture.ETA())
	r = do(t, e, t1, `{ carrier(id: "1") { canDispatch } }`)
	if len(r.Errors) != 1 || r.Errors[0].Code() != "INTERNAL_SERVER_ERROR" || r.Errors[0].Message != "internal error" {
		t.Errorf("not masked: %s", r.Raw)
	}
}

func TestIsolationOfFields(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		gqltest.CheckIsolation(t, e.eng, t1Adm, `{ carriers(first: 50) { nodes { %s } } }`, []any{"carriers", "nodes"}, "Carrier")
		gqltest.CheckIsolation(t, e.eng, t1, `{ carrier(id: "1") { drones(first: 50) { nodes { %s } } } }`, []any{"carrier", "drones", "nodes"}, "Drone")
		gqltest.CheckIsolation(t, e.eng, t1, `{ carrier(id: "1") { pilots { %s } } }`, []any{"carrier", "pilots"}, "Pilot")
	})
}

func TestETABatchContract(t *testing.T) {
	q := func(id int64) eta.Query { return eta.Query{CarrierID: id, Lat: 1, Lng: 2} }
	gqltest.BatchContract(t, "t1", graph.ETABatch(fixture.ETA()), []eta.Query{q(1), q(2)}, []eta.Query{q(4)})
}

func TestIntrospection(t *testing.T) {
	q, err := os.ReadFile("testdata/introspection.graphql")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, memoryBackend())
	r := do(t, e, nil, string(q))
	noErrors(t, r)
	types, _ := r.At("__schema", "types").([]any)
	var typeNames []any
	for _, ty := range types {
		typeNames = append(typeNames, ty.(map[string]any)["name"])
	}
	for _, want := range []string{"Carrier", "CarrierStatus", "DateTime", "DroneConnection", "PageInfo"} {
		if !slices.Contains(typeNames, any(want)) {
			t.Errorf("type %s missing", want)
		}
	}
	for _, d := range names(r.At("__schema", "directives"), "name") {
		if d == "defer" {
			t.Error("@defer should be hidden")
		}
	}
	if n := len(e.rec.Fetches()); n != 0 {
		t.Errorf("introspection did %d fetches", n)
	}

	e = newEnvWith(t, memoryBackend(), gqllite.DefaultConfig(), fixture.ETA())
	r = do(t, e, nil, `{ __type(name: "Carrier") { name } }`)
	if len(r.Errors) != 1 || r.Errors[0].Code() != "INTROSPECTION_DISABLED" {
		t.Errorf("errors = %v", codes(r))
	}
}

func TestFragmentsAndDirectives(t *testing.T) {
	e := newEnv(t, memoryBackend())
	r := gqltest.Do(t, e.eng, t1, `query($skip: Boolean!) {
		carrier(id: "1") { ...F name @skip(if: $skip) ... on Carrier { code: displayName } }
	}
	fragment F on Carrier { id battery }`, map[string]any{"skip": true})
	noErrors(t, r)
	eq(t, "id", r.At("carrier", "id"), "1")
	eq(t, "battery", r.At("carrier", "battery"), 85)
	eq(t, "code", r.At("carrier", "code"), "Alpha (AL-1)")
	if _, has := r.At("carrier").(map[string]any)["name"]; has {
		t.Error("name should be skipped")
	}
}

func TestVerifyDatabaseSQL(t *testing.T) {
	for _, d := range []*sqlDB{mysqlDB, pgDB} {
		t.Run(d.name, func(t *testing.T) {
			b, ok := d.backend()
			if !ok {
				t.Skip(d.env + " is not set")
			}
			e := newEnv(t, b)
			w, err := e.eng.VerifyDatabase(context.Background(), sqlrepo.NewRepoDialect(d.open(t), 500, d.dialect))
			if err != nil || len(w) != 0 {
				t.Errorf("warnings = %v, err = %v", w, err)
			}
		})
	}
}

func TestUnscopedMaster(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		q := `{ carriers { nodes { name model { code name maxPayloadKg } } } }`
		r := do(t, e, t1, q)
		noErrors(t, r)
		eq(t, "models", names(r.At("carriers", "nodes"), "model"), []any{
			map[string]any{"code": "M1", "name": "Heavy Lifter", "maxPayloadKg": 25.5},
			map[string]any{"code": "M2", "name": "Scout", "maxPayloadKg": 3.0},
			map[string]any{"code": "M1", "name": "Heavy Lifter", "maxPayloadKg": 25.5},
		})
		if n := e.rec.FetchCount("fetch", "models"); n != 1 {
			t.Errorf("models fetches = %d", n)
		}
		// 別テナントからも同じマスタが見える
		r = do(t, e, t2, q)
		noErrors(t, r)
		eq(t, "t2 model", r.At("carriers", "nodes", 0, "model", "name"), "Scout")
		// それでも認証（スコープ）は必要
		r = do(t, e, nil, `{ carrier(id: "1") { model { name } } }`)
		if got := codes(r); len(got) != 1 || got[0] != "UNAUTHENTICATED@carrier" {
			t.Errorf("errors = %v", got)
		}
	})
}

func TestArguments(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := gqltest.Do(t, e.eng, t1, `query($lat: Float!) {
			carriers { nodes {
				here: distanceKm(lat: 35.68, lng: 139.76)
				osaka: distanceKm(lat: $lat, lng: 135.50)
				again: distanceKm(lat: 35.68, lng: 139.76)
				a: etaTo(lat: 1, lng: 2)
				b: etaTo(lat: 3, lng: 4)
			} }
		}`, map[string]any{"lat": 34.69})
		noErrors(t, r)
		eq(t, "here", names(r.At("carriers", "nodes"), "here"), []any{3.5, 5.5, 0.0})
		eq(t, "osaka", names(r.At("carriers", "nodes"), "osaka"), []any{399.3, 397.5, 402.5})
		eq(t, "again", names(r.At("carriers", "nodes"), "again"), names(r.At("carriers", "nodes"), "here"))
		eq(t, "a", names(r.At("carriers", "nodes"), "a"), []any{"2026-03-01T09:03:00Z", "2026-03-01T09:02:00Z", "2026-03-01T09:01:00Z"})
		// 引数の違う 2 つのエイリアスも、1 回の Batch 呼び出し（キーは 3 行 × 2 通り）
		bs := e.rec.Batches()
		if len(bs) != 1 || len(bs[0].Keys) != 6 {
			t.Errorf("batches = %+v", bs)
		}
		if n := e.rec.FetchCount("", ""); n != 1 {
			t.Errorf("fetches = %d", n)
		}
	})
}

func TestLoadEach(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, t1, `{ carriers { nodes { pilots { name license licenseStatus } } } }`)
		noErrors(t, r)
		eq(t, "Alpha pilots", names(r.At("carriers", "nodes", 2, "pilots"), "licenseStatus"), []any{"VALID", nil})
		eq(t, "Bravo pilots", names(r.At("carriers", "nodes", 1, "pilots"), "licenseStatus"), []any{"SUSPENDED"})
		// 重複除去したキー（"L-001"・""・"L-201"）の数だけ呼ぶ。空キーは関数内で即「結果なし」
		if n := e.rec.BatchCount("licensing.Status"); n != 3 {
			t.Errorf("loader calls = %d, want 3", n)
		}
		if e.lic.Calls != 2 {
			t.Errorf("service calls = %d, want 2", e.lic.Calls)
		}
	})
}

var update = flag.Bool("update", false, "testdata のゴールデンファイルを更新する")

// TestExplainGolden は登録内容の一覧をゴールデンファイルと比べる。
// 登録を変えたらレビューで差分が見えるように、`go test ./example/carrier/graph -run Explain -update` で更新してコミットする。
func TestExplainGolden(t *testing.T) {
	got := newEnv(t, memoryBackend()).eng.Explain().Text()
	const file = "testdata/explain.golden"
	if *update {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("explain output changed; rerun with -update and review the diff\n%s", got)
	}
}

// TestSensitiveColumnsOnlyReachAdmins は機微な列が ADMIN 限定のフィールドにしか流れないことを確かめる（§10.4）。
func TestSensitiveColumnsOnlyReachAdmins(t *testing.T) {
	flows := newEnv(t, memoryBackend()).eng.Explain().ColumnFlows()
	for _, col := range []string{"carriers.internal_secret_code"} {
		for _, f := range flows[col] {
			if !strings.HasSuffix(f, "[ADMIN]") {
				t.Errorf("%s flows into %s, which is not restricted to ADMIN", col, f)
			}
		}
	}
}

func TestReadiness(t *testing.T) {
	e := newEnv(t, memoryBackend())
	r := do(t, e, t1, `{ carriers { nodes { name readiness } } }`)
	noErrors(t, r)
	// Charlie: battery 25 / Bravo: MAINTENANCE / Alpha: ACTIVE・85%・ドローンあり
	eq(t, "readiness", names(r.At("carriers", "nodes"), "readiness"), []any{"LOW_BATTERY", "UNAVAILABLE", "READY"})
}

// TestGeneratedFieldsUpToDate は schema/fields_gen.go がスキーマから再生成したものと一致することを確かめる。
func TestGeneratedFieldsUpToDate(t *testing.T) {
	want, err := gen.Fields(carrier.SchemaSDL, "schema")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../schema/fields_gen.go")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Error("schema/fields_gen.go is stale; run go generate ./example/carrier")
	}
}

func TestDebugExtension(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		q := gqllite.Request{Query: `{ carriers(first: 2) { nodes { name estimatedArrival drones(first: 1) { nodes { name } } pilots { licenseStatus } } } }`}
		resp := e.eng.ExecuteWith(context.Background(), t1, q, gqllite.ExecOptions{Debug: true})
		d := resp.Debug
		if d == nil {
			t.Fatal("no debug")
		}
		if len(d.Levels) != 2 || len(d.Levels[0].Fetches) != 1 || len(d.Levels[0].Batches) != 1 {
			t.Errorf("levels = %+v", d.Levels)
		}
		if len(d.SQL) == 0 || !strings.Contains(strings.ReplaceAll(d.SQL[0].Text, `"`, "`"), "FROM `carriers`") {
			t.Errorf("sql = %+v", d.SQL)
		}
		// バインド値（テナント ID・キー）は既定では型だけ（issue #4）
		if len(d.SQL) > 0 && len(d.SQL[0].Args) == 0 {
			t.Errorf("no bind values recorded: %+v", d.SQL[0])
		}
		for _, s := range d.SQL {
			for _, a := range s.Args {
				if str, ok := a.(string); !ok || !strings.HasPrefix(str, "<") {
					t.Errorf("bind value is not redacted: %#v in %s", a, s.Text)
				}
			}
		}
		if len(d.Sets) != 3 || d.TimingMs["total"] <= 0 {
			t.Errorf("sets = %d timing = %v", len(d.Sets), d.TimingMs)
		}
		raw, _ := json.Marshal(resp)
		if !strings.Contains(string(raw), `"extensions":{"debug":`) {
			t.Errorf("no extensions in %s", raw)
		}
		// 本番設定では付かない
		cfg := gqllite.DefaultConfig()
		e2 := newEnvWith(t, b, cfg, fixture.ETA())
		if r := e2.eng.ExecuteWith(context.Background(), t1, q, gqllite.ExecOptions{Debug: true}); r.Debug != nil {
			t.Error("debug leaked with DebugEnabled=false")
		}
	})
}

func TestErrorSummaryOptions(t *testing.T) {
	q := `{ carriers(first: 10) { nodes { name estimatedArrival } } }`
	fake := fixture.ETA()
	fake.Down = true

	// 要約しない設定なら path ごとに 1 件
	cfg := gqllite.DevelopmentConfig()
	cfg.SummarizeErrors = false
	r := do(t, newEnvWith(t, memoryBackend(), cfg, fake), t1, q)
	if len(r.Errors) != 3 {
		t.Errorf("errors = %v", codes(r))
	}
	// 件数の上限を超えた分は TOO_MANY_ERRORS 1 件にまとめる
	cfg.MaxErrors = 2
	r = do(t, newEnvWith(t, memoryBackend(), cfg, fake), t1, q)
	if got := strings.Join(codes(r), " "); got != "INTERNAL_SERVER_ERROR@carriers.nodes.0.estimatedArrival INTERNAL_SERVER_ERROR@carriers.nodes.1.estimatedArrival TOO_MANY_ERRORS@" {
		t.Errorf("errors = %s", got)
	}
}

func TestPlanCache(t *testing.T) {
	e := newEnv(t, memoryBackend())
	q := gqllite.Request{Query: `query($n: Int) { carriers(first: $n) { nodes { name internalSecretCode } } }`, Variables: map[string]any{"n": 2}}
	ctx := context.Background()
	first := e.eng.Execute(ctx, t1, q)
	second := e.eng.Execute(ctx, t1, q)
	if first.Stats.PlanCached || !second.Stats.PlanCached {
		t.Errorf("plan cache: first=%v second=%v", first.Stats.PlanCached, second.Stats.PlanCached)
	}
	// 計画はロールに依存する（拒否したフィールドの列は取得しない）ので、ロールが違えば別の計画になる
	adm := e.eng.Execute(ctx, t1Adm, q)
	if adm.Stats.PlanCached {
		t.Error("admin reused the plan of a non-admin")
	}
	b, _ := json.Marshal(adm)
	if !strings.Contains(string(b), "SECRET-B") {
		t.Errorf("admin response: %s", b)
	}
	b, _ = json.Marshal(second)
	if strings.Contains(string(b), "SECRET") || !strings.Contains(string(b), "FORBIDDEN") {
		t.Errorf("non-admin response: %s", b)
	}
	// 変数が違えば別の計画
	q.Variables = map[string]any{"n": 1}
	if r := e.eng.Execute(ctx, t1, q); r.Stats.PlanCached {
		t.Error("different variables reused the plan")
	}
	// 別テナントでも同じロールなら計画は共有してよい（テナントは実行時に SQL に入る）
	if r := e.eng.Execute(ctx, &gqllite.Principal{Subject: "u9", TenantID: "t2"}, gqllite.Request{Query: q.Query, Variables: map[string]any{"n": 2}}); !r.Stats.PlanCached {
		t.Error("same roles in another tenant did not reuse the plan")
	} else if b, _ := json.Marshal(r); strings.Contains(string(b), "Alpha") || !strings.Contains(string(b), "Other") {
		t.Errorf("tenant isolation with a cached plan: %s", b)
	}
}

func TestPruneChildrenOfNulledRows(t *testing.T) {
	rows := fixture.Rows()
	rows["carriers"][0]["battery_pct"] = nil // Alpha（id 1）の canDispatch が UNEXPECTED_NULL になる
	b := backend{name: "memory", store: func(*testing.T) (sqlrepo.Store, *sqlLog) { return sqlrepo.NewMemory(rows), nil }}
	e := newEnvWith(t, b, gqllite.DevelopmentConfig(), fixture.ETA())

	// carrier は Nullable：Alpha は null になるので、Alpha のドローンは取得しない
	res := e.eng.Execute(context.Background(), t1, gqllite.Request{Query: `{
		a: carrier(id: "1") { canDispatch drones(first: 5) { nodes { name } } }
		b: carrier(id: "2") { canDispatch drones(first: 5) { nodes { name } } }
	}`})
	if res.Stats.PrunedRows != 1 {
		t.Errorf("pruned = %d, want 1", res.Stats.PrunedRows)
	}
	for _, ev := range e.rec.Fetches() {
		if ev.Table == "drones" && slices.ContainsFunc(ev.Keys, func(k any) bool { return k == int64(1) }) {
			t.Errorf("fetched drones of a nulled carrier: %+v", ev)
		}
	}
	b2, _ := json.Marshal(res)
	if !strings.Contains(string(b2), `"a":null`) || !strings.Contains(string(b2), `"B-1"`) {
		t.Errorf("response: %s", b2)
	}

	// 同じ行が別の位置では null にならないなら取得する
	e.rec.Reset()
	res = e.eng.Execute(context.Background(), t1, gqllite.Request{Query: `{
		a: carrier(id: "1") { canDispatch drones(first: 5) { nodes { name } } }
		c: carrier(id: "1") { name drones(first: 5) { nodes { name } } }
	}`})
	if res.Stats.PrunedRows != 0 {
		t.Errorf("pruned = %d, want 0", res.Stats.PrunedRows)
	}
	b2, _ = json.Marshal(res)
	if !strings.Contains(string(b2), `"A-1"`) {
		t.Errorf("response: %s", b2)
	}
}

func TestFiltersAndSort(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		list := func(args string) []any {
			t.Helper()
			r := do(t, e, t1, `{ carriers(`+args+`) { totalCount nodes { name } } }`)
			noErrors(t, r)
			return names(r.At("carriers", "nodes"), "name")
		}
		eq(t, "default order", list("first: 10"), []any{"Charlie", "Bravo", "Alpha"})
		eq(t, "status", list("status: ACTIVE"), []any{"Charlie", "Alpha"})
		eq(t, "statusIn", list("statusIn: [MAINTENANCE, RETIRED]"), []any{"Bravo"})
		eq(t, "empty statusIn", list("statusIn: []"), []any(nil))
		eq(t, "minBattery", list("minBattery: 80, orderBy: BATTERY_DESC"), []any{"Bravo", "Alpha"})
		eq(t, "nameContains (wildcards are literal)", list(`nameContains: "%"`), []any(nil))
		eq(t, "nameContains", list(`nameContains: "ar"`), []any{"Charlie"})
		eq(t, "orderBy NAME", list("orderBy: NAME"), []any{"Alpha", "Bravo", "Charlie"})
		eq(t, "null filter is ignored", list("status: null, orderBy: OLDEST"), []any{"Alpha", "Bravo", "Charlie"})

		// totalCount も絞り込みに従う。別の条件は別の取得になる
		r := do(t, e, t1, `{
			a: carriers(status: ACTIVE) { totalCount }
			b: carriers(minBattery: 50) { totalCount }
		}`)
		noErrors(t, r)
		eq(t, "a.totalCount", r.At("a", "totalCount"), 2)
		eq(t, "b.totalCount", r.At("b", "totalCount"), 2)

		// 変数から渡した値も列の型に変換する
		res := gqltest.Do(t, e.eng, t1, `query($s: [CarrierStatus!], $min: Int) { carriers(statusIn: $s, minBattery: $min) { nodes { name } } }`,
			map[string]any{"s": []any{"ACTIVE"}, "min": json.Number("30")})
		eq(t, "vars", names(res.At("carriers", "nodes"), "name"), []any{"Alpha"})

		// HasMany の Connection にも絞り込み（件数も）
		r = do(t, e, t1, `{ carrier(id: "1") { drones(minBattery: 50) { totalCount nodes { name } } } }`)
		noErrors(t, r)
		eq(t, "drones", names(r.At("carrier", "drones", "nodes"), "name"), []any{"A-1", "A-2"})
		eq(t, "drones.totalCount", r.At("carrier", "drones", "totalCount"), 2)

		// ページングは並び順ごと。並び順が違うカーソルは拒否する
		r = do(t, e, t1, `{ carriers(first: 1, orderBy: NAME) { nodes { name } pageInfo { endCursor } } }`)
		cur, _ := r.At("carriers", "pageInfo", "endCursor").(string)
		eq(t, "page 2", list(`first: 1, orderBy: NAME, after: "`+cur+`"`), []any{"Bravo"})
		r = do(t, e, t1, `{ carriers(first: 1, after: "`+cur+`") { nodes { name } } }`)
		if got := codes(r); len(got) != 1 || !strings.HasPrefix(got[0], "BAD_USER_INPUT") {
			t.Errorf("cursor of another order: %v", got)
		}
		// テナントの条件は絞り込みと独立
		r = do(t, e, t2, `{ carriers(nameContains: "a") { nodes { name } } }`)
		eq(t, "t2", names(r.At("carriers", "nodes"), "name"), []any(nil))
	})
}

func TestSourceObjects(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, t1, `{ carriers(first: 10, orderBy: NAME) { nodes {
			name
			weather { condition windKph flyable alerts { level message } __typename }
			again: weather { flyable }
		} } }`)
		noErrors(t, r)
		nodes := r.At("carriers", "nodes")
		eq(t, "condition", names(nodes, "weather"), []any{
			map[string]any{"condition": "CLEAR", "windKph": 12.0, "flyable": true, "alerts": []any{}, "__typename": "Weather"},
			map[string]any{"condition": "RAIN", "windKph": 35.0, "flyable": false, "__typename": "Weather", "alerts": []any{
				map[string]any{"level": "WARNING", "message": "強風"}, map[string]any{"level": "ADVISORY", "message": "大雨"},
			}},
			map[string]any{"condition": "RAIN", "windKph": 35.0, "flyable": false, "__typename": "Weather", "alerts": []any{
				map[string]any{"level": "WARNING", "message": "強風"}, map[string]any{"level": "ADVISORY", "message": "大雨"},
			}},
		})
		eq(t, "alias", r.At("carriers", "nodes", 0, "again", "flyable"), true)
		// 3 件のキャリアは 2 地点。エイリアスがあっても天気サービスは 1 回、SQL はキャリアの 1 回だけ
		if e.weather.Calls != 1 || len(e.weather.Points[0]) != 2 {
			t.Errorf("weather calls = %d %v", e.weather.Calls, e.weather.Points)
		}
		if n := e.rec.FetchCount("", ""); n != 1 {
			t.Errorf("fetches = %d, want 1", n)
		}

		// 結果が無ければ null（エラーなし）
		r = do(t, e, t2, `{ carriers { nodes { name weather { condition } } } }`)
		noErrors(t, r)
		eq(t, "t2 weather", r.At("carriers", "nodes", 0, "weather"), nil)
	})

	// サービスが落ちていれば weather だけが null になる
	e := newEnv(t, memoryBackend())
	e.weather.Down = true
	r := do(t, e, t1, `{ carrier(id: "1") { name weather { condition } } }`)
	eq(t, "name", r.At("carrier", "name"), "Alpha")
	eq(t, "weather", r.At("carrier", "weather"), nil)
	if got := codes(r); len(got) != 1 || got[0] != "INTERNAL_SERVER_ERROR@carrier.weather" {
		t.Errorf("errors = %v", got)
	}
}

func TestInterfaceOneOf(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		e := newEnv(t, b)
		r := do(t, e, t1, `{ carriers(first: 10, orderBy: OLDEST) { nodes { pilots { name assignedTo {
			__typename id name
			... on Carrier { status }
			... on Drone { battery }
		} } } } }`)
		noErrors(t, r)
		eq(t, "carrier 1", r.At("carriers", "nodes", 0, "pilots"), []any{
			map[string]any{"name": "Pilot A1", "assignedTo": map[string]any{"__typename": "Carrier", "id": "2", "name": "Bravo", "status": "MAINTENANCE"}},
			map[string]any{"name": "Pilot A2", "assignedTo": map[string]any{"__typename": "Drone", "id": "12", "name": "A-2", "battery": 50.0}},
		})
		eq(t, "unassigned", r.At("carriers", "nodes", 1, "pilots", 0, "assignedTo"), nil)
		// carriers・pilots・分岐ごとに 1 回（carriers と drones）
		if n := e.rec.FetchCount("", ""); n != 4 {
			t.Errorf("fetches = %d, want 4", n)
		}

		// 別テナントの行は引かれない（t2 のパイロットは t2 のドローン）
		r = do(t, e, t2, `{ carriers { nodes { pilots { assignedTo { __typename name } } } } }`)
		noErrors(t, r)
		eq(t, "t2", r.At("carriers", "nodes", 0, "pilots", 0, "assignedTo"), map[string]any{"__typename": "Drone", "name": "X-1"})
	})
}

func TestCostAnalysis(t *testing.T) {
	q := gqllite.Request{Query: `{ carriers(first: 10) { nodes { name drones(first: 5) { nodes { name } } pilots { name } } } }`}
	// carriers 1+10、drones 1+10×5、pilots 1+10×10（リストの推定 10 件）
	const want = 11 + 51 + 101
	e := newEnv(t, memoryBackend())
	res := e.eng.Execute(context.Background(), t1, q)
	if len(res.Errors) > 0 || res.Stats.Cost != want {
		t.Fatalf("cost = %d, errors = %v", res.Stats.Cost, res.Errors)
	}

	// 上限を超えれば I/O の前に拒否する
	cfg := gqllite.DevelopmentConfig()
	cfg.MaxCost = want - 1
	e = newEnvWith(t, memoryBackend(), cfg, fixture.ETA())
	res = e.eng.Execute(context.Background(), t1, q)
	if len(res.Errors) != 1 || res.Errors[0].Code() != gqllite.CodeQueryTooCostly || res.HasData {
		t.Fatalf("errors = %v", res.Errors)
	}
	if got := res.Errors[0].Extensions["cost"]; got != int64(want) {
		t.Errorf("extensions.cost = %v", got)
	}
	if n := e.rec.FetchCount("", ""); n != 0 {
		t.Errorf("fetches = %d, want 0", n)
	}
	// first を減らせば通る
	res = e.eng.Execute(context.Background(), t1, gqllite.Request{Query: `{ carriers(first: 2) { nodes { name } } }`})
	if len(res.Errors) > 0 || res.Stats.Cost != 3 {
		t.Errorf("cost = %d, errors = %v", res.Stats.Cost, res.Errors)
	}
}

// リソース単位の認可（SQL）: 一覧・単件・リレーション・件数に同じ絞り込みが付く。DenyAll なら SQL を発行しない。
func TestRestrictTable(t *testing.T) {
	policy := gqllite.NewPolicy("drones.visible", func(_ context.Context, p *gqllite.Principal) (gqllite.Access, error) {
		switch p.Subject {
		case "admin":
			return gqllite.AllowAll(), nil
		case "op":
			return gqllite.AllowKeys(int64(11), int64(31), int64(41)), nil // 41 は別テナント（テナント条件で落ちる）
		}
		return gqllite.DenyAll(), nil
	})
	const q = `{
	  carriers(first: 50) { nodes { name drones(first: 10) { totalCount nodes { name } } } }
	  d11: drone(id: 11) { name } d12: drone(id: 12) { name } d41: drone(id: 41) { name }
	}`
	forEach(t, func(t *testing.T, b backend) {
		e := newEnvPolicy(t, b, gqllite.DevelopmentConfig(), fixture.ETA(), policy)
		visible := func(r *gqltest.Result) (map[string][]any, map[string]any) {
			byCarrier, totals := map[string][]any{}, map[string]any{}
			nodes, _ := r.At("carriers", "nodes").([]any)
			for i := range nodes {
				name := fmt.Sprint(r.At("carriers", "nodes", i, "name"))
				byCarrier[name] = names(r.At("carriers", "nodes", i, "drones", "nodes"), "name")
				totals[name] = r.At("carriers", "nodes", i, "drones", "totalCount")
			}
			return byCarrier, totals
		}

		r := do(t, e, &gqllite.Principal{Subject: "op", TenantID: "t1"}, q)
		noErrors(t, r)
		got, totals := visible(r)
		eq(t, "Alpha drones", got["Alpha"], []any{"A-1"})
		eq(t, "Alpha total", totals["Alpha"], float64(1))
		eq(t, "Bravo drones", got["Bravo"], []any(nil))
		eq(t, "Bravo total", totals["Bravo"], float64(0))
		eq(t, "Charlie drones", got["Charlie"], []any{"C-1"})
		eq(t, "d11", r.At("d11", "name"), "A-1")
		eq(t, "d12 (forbidden = not found)", r.At("d12"), nil)
		eq(t, "d41 (other tenant)", r.At("d41"), nil)

		e.rec.Reset()
		r = do(t, e, &gqllite.Principal{Subject: "nobody", TenantID: "t1"}, q)
		noErrors(t, r)
		got, totals = visible(r)
		eq(t, "denied Alpha", got["Alpha"], []any(nil))
		eq(t, "denied total", totals["Alpha"], float64(0))
		eq(t, "denied d11", r.At("d11"), nil)
		if n := e.rec.FetchCount("", "drones"); n != 0 {
			t.Errorf("drones fetches with DenyAll = %d, want 0", n)
		}

		r = do(t, e, &gqllite.Principal{Subject: "admin", TenantID: "t1"}, q)
		noErrors(t, r)
		got, _ = visible(r)
		eq(t, "admin Alpha", got["Alpha"], []any{"A-1", "A-2", "A-3"})
	})
}
