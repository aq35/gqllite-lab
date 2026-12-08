package gqllite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func newFakeExecutor(t *testing.T, cfg Config, tables map[string][]Row, resolvers map[string]ResolverFunc) (*Executor, *sqlRecorder) {
	t.Helper()
	if resolvers == nil {
		resolvers = testResolvers()
	}
	cat, err := LoadCatalog(loadTestSchema(t), resolvers)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewExecutor(cat, &fakeDB{tables: tables}, cfg, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	rec := &sqlRecorder{}
	e.OnSQL(rec.record)
	return e, rec
}

func fakeTables() map[string][]Row {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return map[string][]Row{
		"carriers": {
			{"id": int64(1), "name": "Alpha", "status": "ACTIVE", "speed_kmh": 120.5, "created_at": ts, "mounted_drone_id": int64(11)},
			{"id": int64(2), "name": "Bravo", "status": "MAINTENANCE", "speed_kmh": 80.0, "created_at": ts, "mounted_drone_id": nil},
		},
		"drones": {
			{"id": int64(11), "name": "A-1", "battery": int64(90), "created_at": ts, "carrier_id": int64(1)},
			{"id": int64(99), "name": "Orphan", "battery": int64(10), "created_at": ts, "carrier_id": int64(777)},
		},
		"pilots": {
			{"id": int64(101), "name": "P1", "license": nil, "carrier_id": int64(1)},
			{"id": int64(102), "name": "P2", "license": "L-2", "carrier_id": int64(1)},
		},
	}
}

func exec(t *testing.T, e *Executor, p *Principal, query string) string {
	t.Helper()
	resp := e.Execute(context.Background(), p, Request{Query: query})
	return mustJSON(t, resp)
}

var t1 = &Principal{Subject: "u1", TenantID: "t1"}

func TestExecuteBreadthFirstBatches(t *testing.T) {
	e, rec := newFakeExecutor(t, DefaultConfig(), fakeTables(), nil)
	got := exec(t, e, t1, `{
		a: carrier(id: "1") { name statusLabel mountedDrone { name } pilots { name license } }
		b: carrier(id: "2") { name mountedDrone { name } pilots { name } }
	}`)
	want := `{"data":{
		"a":{"name":"Alpha","statusLabel":"active (120.5 km/h)","mountedDrone":{"name":"A-1"},"pilots":[{"name":"P1","license":null},{"name":"P2","license":"L-2"}]},
		"b":{"name":"Bravo","mountedDrone":null,"pilots":[]}}}`
	if got != normJSON(t, want) {
		t.Fatalf("got  %s\nwant %s", got, normJSON(t, want))
	}
	// 階層 1: carriers 1 本（a と b は条件が同じなのでバッチを共有）
	// 階層 2: drones 1 本（b は FK が NULL なのでキーに入らない）＋ pilots 1 本
	sqls := rec.all()
	if len(sqls) != 3 {
		t.Fatalf("SQL count = %d, want 3: %v", len(sqls), sqls)
	}
	if !strings.Contains(sqls[0].Text, "`id` IN (?, ?)") {
		t.Errorf("lookups were not batched: %s", sqls[0].Text)
	}
}

func TestExecuteNullPropagation(t *testing.T) {
	e, _ := newFakeExecutor(t, DefaultConfig(), fakeTables(), nil)
	// Drone.carrier は Carrier!（Non-Null）。参照先が無いので drone 自体が null になり、兄弟の other は残る。
	got := exec(t, e, t1, `{ drone(id: "99") { name carrier { name } } other: drone(id: "11") { name } }`)
	want := `{"data":{"drone":null,"other":{"name":"A-1"}},
		"errors":[{"message":"Carrier not found","path":["drone","carrier"],"extensions":{"code":"NOT_FOUND"}}]}`
	if got != normJSON(t, want) {
		t.Fatalf("got  %s\nwant %s", got, normJSON(t, want))
	}
}

func TestExecuteNullableResolverErrorKeepsSiblings(t *testing.T) {
	res := testResolvers()
	res["Carrier.statusLabel"] = func(context.Context, RequiredRow, map[string]any) (any, error) {
		return nil, errors.New("db password is hunter2")
	}
	e, _ := newFakeExecutor(t, DefaultConfig(), fakeTables(), res)
	// statusLabel は String!（Non-Null）なので carrier が null に。内部エラーの詳細はマスクされる。
	got := exec(t, e, t1, `{ carrier(id: "1") { name statusLabel } drone(id: "11") { name } }`)
	want := `{"data":{"carrier":null,"drone":{"name":"A-1"}},
		"errors":[{"message":"internal error","path":["carrier","statusLabel"],"extensions":{"code":"INTERNAL_SERVER_ERROR"}}]}`
	if got != normJSON(t, want) {
		t.Fatalf("got  %s\nwant %s", got, normJSON(t, want))
	}
}

func TestExecuteResolverPanicIsContained(t *testing.T) {
	res := testResolvers()
	res["Carrier.statusLabel"] = func(context.Context, RequiredRow, map[string]any) (any, error) { panic("boom") }
	cfg := DefaultConfig()
	cfg.MaskInternalErrors = false
	e, _ := newFakeExecutor(t, cfg, fakeTables(), res)
	got := exec(t, e, t1, `{ carrier(id: "1") { statusLabel } }`)
	if !strings.Contains(got, "resolver panic: boom") || !strings.Contains(got, `"carrier":null`) {
		t.Fatalf("got %s", got)
	}
}

func TestExecuteWithoutScopeIssuesNoSQL(t *testing.T) {
	e, rec := newFakeExecutor(t, DefaultConfig(), fakeTables(), nil)
	got := exec(t, e, &Principal{Subject: "u1"}, `{ carrier(id: "1") { name } __typename }`)
	want := `{"data":{"carrier":null,"__typename":"Query"},
		"errors":[{"message":"tenant scope is required","path":["carrier"],"extensions":{"code":"UNAUTHENTICATED"}}]}`
	if got != normJSON(t, want) {
		t.Fatalf("got  %s\nwant %s", got, normJSON(t, want))
	}
	if n := len(rec.all()); n != 0 {
		t.Fatalf("SQL count = %d, want 0", n)
	}
}

func TestExecuteRequestErrorsOmitData(t *testing.T) {
	e, rec := newFakeExecutor(t, DefaultConfig(), fakeTables(), nil)
	for _, q := range []string{`{ carrier(id: "1") { nope } }`, `{ carrier(`, `mutation { x }`} {
		got := exec(t, e, t1, q)
		if strings.Contains(got, `"data"`) || !strings.Contains(got, `"errors"`) {
			t.Errorf("%s → %s", q, got)
		}
	}
	if n := len(rec.all()); n != 0 {
		t.Fatalf("SQL count = %d, want 0", n)
	}
}

func TestExecuteFragmentsAndTypename(t *testing.T) {
	e, _ := newFakeExecutor(t, DefaultConfig(), fakeTables(), nil)
	got := exec(t, e, t1, `
		query Q { carrier(id: "1") { ...C ... on Carrier { id } } }
		fragment C on Carrier { __typename name mountedDrone { __typename id } }`)
	want := `{"data":{"carrier":{"__typename":"Carrier","name":"Alpha","mountedDrone":{"__typename":"Drone","id":"11"},"id":"1"}}}`
	if got != normJSON(t, want) {
		t.Fatalf("got  %s\nwant %s", got, normJSON(t, want))
	}
}

func TestASTCache(t *testing.T) {
	e, _ := newFakeExecutor(t, DefaultConfig(), fakeTables(), nil)
	q := `{ drone(id: "11") { name } }`
	if r := e.Execute(context.Background(), t1, Request{Query: q}); r.Stats.CacheHit {
		t.Fatal("first request should miss the cache")
	}
	if r := e.Execute(context.Background(), t1, Request{Query: q}); !r.Stats.CacheHit {
		t.Fatal("second request should hit the cache")
	}
}
