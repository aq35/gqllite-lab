package gqllite

// MySQL 8.0 を使った結合テスト。GQLLITE_TEST_MYSQL_DSN が無ければスキップする。
//
//	GQLLITE_TEST_MYSQL_DSN='gqllite:gqllite@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go test ./...

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

func mysqlExecutor(t *testing.T, cfg Config) (*Executor, *sqlRecorder) {
	t.Helper()
	dsn := os.Getenv("GQLLITE_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("GQLLITE_TEST_MYSQL_DSN is not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, file := range []string{"../../db/schema.sql", "../../db/seed.sql"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range strings.Split(string(b), ";") {
			if lines := stripComments(stmt); lines != "" {
				if _, err := db.Exec(lines); err != nil {
					t.Fatalf("%s: %v\n%s", file, err, lines)
				}
			}
		}
	}
	e, err := NewExecutor(testCatalog(t), NewSQLDB(db), cfg, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	rec := &sqlRecorder{}
	e.OnSQL(rec.record)
	return e, rec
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

func run(t *testing.T, e *Executor, p *Principal, query string, vars map[string]any) map[string]any {
	t.Helper()
	resp := e.Execute(context.Background(), p, Request{Query: query, Variables: vars})
	var out map[string]any
	if err := json.Unmarshal([]byte(mustJSON(t, resp)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// sameJSON はキー順を無視して比較する（v は json.Unmarshal 済みの値）。
func sameJSON(t *testing.T, v any, want string) bool {
	t.Helper()
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(v, w)
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	return v
}

func TestMySQLNestedQueryHasNoNPlusOne(t *testing.T) {
	e, rec := mysqlExecutor(t, DefaultConfig())
	admin := &Principal{Subject: "u1", TenantID: "t1", Roles: []string{"ADMIN"}}
	q := `query($n: Int) {
		carriers(first: $n) {
			totalCount
			nodes {
				name statusLabel internalSecretCode
				mountedDrone { name carrier { name } }
				drones(first: 1) { totalCount nodes { name } pageInfo { hasNextPage } }
				pilots { name }
			}
		}
	}`

	// 件数を変えても SQL の本数は変わらない
	counts := map[int]int{}
	for _, n := range []int{1, 3} {
		before := len(rec.all())
		out := run(t, e, admin, q, map[string]any{"n": n})
		if out["errors"] != nil {
			t.Fatalf("errors: %v", out["errors"])
		}
		counts[n] = len(rec.all()) - before
	}
	// carriers + count / mountedDrone / drones + count / pilots / mountedDrone.carrier
	if counts[1] != 7 || counts[3] != 7 {
		t.Fatalf("SQL counts = %v, want 7 regardless of page size", counts)
	}

	out := run(t, e, admin, q, map[string]any{"n": 3})
	nodes := dig(out, "data", "carriers", "nodes").([]any)
	gotNames := []string{}
	for _, n := range nodes {
		gotNames = append(gotNames, n.(map[string]any)["name"].(string))
	}
	// created_at DESC, id DESC（Bravo と Charlie は created_at が同じなので id で順序が決まる）
	if strings.Join(gotNames, ",") != "Charlie,Bravo,Alpha" {
		t.Errorf("order = %v", gotNames)
	}
	if got := dig(out, "data", "carriers", "totalCount"); got != float64(3) {
		t.Errorf("totalCount = %v, want 3 (tenant t1 only)", got)
	}
	// 親ごとのページング（ROW_NUMBER）
	alpha := nodes[2]
	if dig(alpha, "drones", "totalCount") != float64(3) || dig(alpha, "drones", "nodes", 0, "name") != "A-3" ||
		dig(alpha, "drones", "pageInfo", "hasNextPage") != true {
		t.Errorf("Alpha drones = %v", dig(alpha, "drones"))
	}
	bravo := nodes[1]
	if dig(bravo, "drones", "pageInfo", "hasNextPage") != false || dig(bravo, "mountedDrone") != nil {
		t.Errorf("Bravo = %v", bravo)
	}
	if dig(alpha, "internalSecretCode") != "SECRET-A" || dig(alpha, "statusLabel") != "active (120.5 km/h)" {
		t.Errorf("Alpha = %v", alpha)
	}

	for _, s := range rec.all() {
		if !strings.Contains(s.Text, "`tenant_id` = ?") || s.Args[0] != "t1" {
			t.Errorf("SQL without tenant scope: %s %v", s.Text, s.Args)
		}
	}
}

func TestMySQLCursorPaginationWalksAllRows(t *testing.T) {
	e, _ := mysqlExecutor(t, DefaultConfig())
	p := &Principal{TenantID: "t1"}
	var ids []string
	var after any
	for i := 0; i < 10; i++ {
		out := run(t, e, p, `query($a: String) { carriers(first: 1, after: $a) { edges { cursor node { id } } pageInfo { hasNextPage endCursor } } }`,
			map[string]any{"a": after})
		conn := dig(out, "data", "carriers")
		for _, edge := range dig(conn, "edges").([]any) {
			ids = append(ids, dig(edge, "node", "id").(string))
		}
		if dig(conn, "pageInfo", "hasNextPage") != true {
			break
		}
		after = dig(conn, "pageInfo", "endCursor")
	}
	if strings.Join(ids, ",") != "3,2,1" {
		t.Fatalf("walked ids = %v, want 3,2,1", ids)
	}

	// ネストしたリレーションでもカーソルが効く（Alpha のドローン 3 件を 2 件ずつ）
	out := run(t, e, p, `{ carrier(id: "1") { drones(first: 2) { nodes { id } pageInfo { endCursor } } } }`, nil)
	cursor := dig(out, "data", "carrier", "drones", "pageInfo", "endCursor")
	out = run(t, e, p, `query($a: String) { carrier(id: "1") { drones(first: 2, after: $a) { nodes { id } pageInfo { hasNextPage } } } }`,
		map[string]any{"a": cursor})
	if got := dig(out, "data", "carrier", "drones"); !sameJSON(t, got, `{"nodes":[{"id":"11"}],"pageInfo":{"hasNextPage":false}}`) {
		t.Fatalf("second page = %s", mustJSON(t, got))
	}
}

func TestMySQLTenantIsolation(t *testing.T) {
	e, _ := mysqlExecutor(t, DefaultConfig())
	t2 := &Principal{TenantID: "t2"}
	out := run(t, e, t2, `{ carrier(id: "1") { name } drone(id: "41") { name carrier { name } } carriers { totalCount nodes { drones { totalCount } } } }`, nil)
	if out["errors"] != nil {
		t.Fatalf("errors: %v", out["errors"])
	}
	want := `{"carrier":null,"drone":{"name":"X-1","carrier":{"name":"Other"}},"carriers":{"totalCount":1,"nodes":[{"drones":{"totalCount":1}}]}}`
	if !sameJSON(t, out["data"], want) {
		t.Fatalf("t2 sees %s\nwant %s", mustJSON(t, out["data"]), want)
	}
}

func TestMySQLBatchSharingAndChunking(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BatchSize = 2
	e, rec := mysqlExecutor(t, cfg)
	p := &Principal{TenantID: "t1"}

	before := len(rec.all())
	out := run(t, e, p, `{ carriers(first: 3) { nodes {
		a: drones(first: 1) { nodes { id } }
		b: drones(first: 1) { nodes { name } }
		c: drones(first: 2) { nodes { id } }
	} } }`, nil)
	if out["errors"] != nil {
		t.Fatalf("errors: %v", out["errors"])
	}
	// carriers 1 本 + (a,b 共有バッチ: キー 3 件 / 2 件ずつ = 2 本) + (c: 2 本)
	sqls := rec.all()[before:]
	if len(sqls) != 5 {
		for _, s := range sqls {
			t.Log(s.Text, s.Args)
		}
		t.Fatalf("SQL count = %d, want 5", len(sqls))
	}
	if got := dig(out, "data", "carriers", "nodes", 2, "b", "nodes", 0, "name"); got != "A-3" {
		t.Errorf("aliased batch b = %v", got)
	}
}

func TestMySQLForbiddenFieldIsNotFetched(t *testing.T) {
	e, rec := mysqlExecutor(t, DefaultConfig())
	out := run(t, e, &Principal{Subject: "viewer", TenantID: "t1"}, `{ carrier(id: "1") { name internalSecretCode } }`, nil)
	if !sameJSON(t, out["data"], `{"carrier":{"name":"Alpha","internalSecretCode":null}}`) {
		t.Fatalf("data = %s", mustJSON(t, out["data"]))
	}
	if code := dig(out, "errors", 0, "extensions", "code"); code != CodeForbidden {
		t.Fatalf("code = %v", code)
	}
	for _, s := range rec.all() {
		if strings.Contains(s.Text, "internal_secret_code") {
			t.Fatalf("forbidden column was selected: %s", s.Text)
		}
	}
}
