package gqllite

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var droneTable = &TableMeta{TypeName: "Drone", Table: "drones", PK: "id", TenantColumn: "tenant_id"}

func mustBuilder(t *testing.T, batch int) *Builder {
	t.Helper()
	s, err := NewScope("t1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewBuilder(s, batch)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestScopeIsRequired(t *testing.T) {
	if _, err := NewScope("  "); !errors.Is(err, ErrNoScope) {
		t.Fatalf("NewScope(blank) err = %v, want ErrNoScope", err)
	}
	if _, err := NewBuilder(Scope{}, 500); !errors.Is(err, ErrNoScope) {
		t.Fatalf("NewBuilder(zero scope) err = %v, want ErrNoScope", err)
	}
	var b *Builder // nil のビルダでも無条件 SQL は作れない
	if _, err := b.SelectPage(droneTable, []string{"id"}, &PageArgs{First: 1}); !errors.Is(err, ErrNoScope) {
		t.Fatalf("nil builder err = %v, want ErrNoScope", err)
	}
}

func TestEverySQLHasTenantPredicate(t *testing.T) {
	b := mustBuilder(t, 500)
	page := &PageArgs{First: 2, OrderBy: []OrderCol{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}}, After: []any{"2026-01-01 00:00:00.000000", int64(5)}}
	var all []SQL
	add := func(s []SQL, err error) {
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, s...)
	}
	add(b.SelectByKeys(droneTable, []string{"id"}, "carrier_id", []any{1}, nil))
	add(b.SelectPartitioned(droneTable, []string{"id", "carrier_id"}, "carrier_id", []any{1}, page))
	add(b.CountByKeys(droneTable, "carrier_id", []any{1}))
	s, err := b.SelectPage(droneTable, []string{"id"}, page)
	add([]SQL{s}, err)
	s, err = b.Count(droneTable)
	add([]SQL{s}, err)

	for _, s := range all {
		if !strings.Contains(s.Text, "`tenant_id` = ?") {
			t.Errorf("missing tenant predicate: %s", s.Text)
		}
		if s.Args[0] != "t1" {
			t.Errorf("first arg = %v, want tenant t1: %s", s.Args[0], s.Text)
		}
		if n := strings.Count(s.Text, "?"); n != len(s.Args) {
			t.Errorf("placeholders = %d, args = %d: %s", n, len(s.Args), s.Text)
		}
	}
}

func TestEmptyKeysIssueNoSQL(t *testing.T) {
	b := mustBuilder(t, 500)
	if s, err := b.SelectByKeys(droneTable, []string{"id"}, "id", nil, nil); err != nil || s != nil {
		t.Fatalf("SelectByKeys(no keys) = %v, %v", s, err)
	}
	if s, err := b.SelectPartitioned(droneTable, []string{"id"}, "carrier_id", []any{}, &PageArgs{First: 1}); err != nil || s != nil {
		t.Fatalf("SelectPartitioned(no keys) = %v, %v", s, err)
	}
	if s, err := b.CountByKeys(droneTable, "carrier_id", nil); err != nil || s != nil {
		t.Fatalf("CountByKeys(no keys) = %v, %v", s, err)
	}
}

func TestKeysAreChunked(t *testing.T) {
	b := mustBuilder(t, 500)
	keys := make([]any, 1201)
	for i := range keys {
		keys[i] = i
	}
	sqls, err := b.SelectByKeys(droneTable, []string{"id"}, "id", keys, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sqls) != 3 {
		t.Fatalf("chunks = %d, want 3", len(sqls))
	}
	if got := len(sqls[0].Args) - 1; got != 500 {
		t.Errorf("first chunk keys = %d, want 500", got)
	}
	if got := len(sqls[2].Args) - 1; got != 201 {
		t.Errorf("last chunk keys = %d, want 201", got)
	}
}

func TestPartitionedSQL(t *testing.T) {
	b := mustBuilder(t, 500)
	page := &PageArgs{First: 10, OrderBy: []OrderCol{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}}}
	sqls, err := b.SelectPartitioned(droneTable, []string{"id", "name", "carrier_id", "created_at"}, "carrier_id", []any{1, 2}, page)
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT `__t`.`id`, `__t`.`name`, `__t`.`carrier_id`, `__t`.`created_at` FROM (" +
		"SELECT `id`, `name`, `carrier_id`, `created_at`, ROW_NUMBER() OVER (PARTITION BY `carrier_id` ORDER BY `created_at` DESC, `id` DESC) AS `__rn` " +
		"FROM `drones` WHERE `tenant_id` = ? AND `carrier_id` IN (?, ?)) AS `__t` " +
		"WHERE `__t`.`__rn` <= ? ORDER BY `__t`.`carrier_id`, `__t`.`__rn`"
	if sqls[0].Text != want {
		t.Fatalf("SQL =\n%s\nwant\n%s", sqls[0].Text, want)
	}
	if last := sqls[0].Args[len(sqls[0].Args)-1]; last != 11 {
		t.Errorf("row limit = %v, want first+1 = 11", last)
	}
}

func TestCursorCondition(t *testing.T) {
	cond, args := cursorCondition(
		[]OrderCol{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}},
		[]any{"2026-01-02 00:00:00.000000", int64(3)},
	)
	want := "((`created_at` < ?) OR (`created_at` = ? AND `id` < ?))"
	if cond != want {
		t.Fatalf("cond = %s, want %s", cond, want)
	}
	if len(args) != 3 || args[2] != int64(3) {
		t.Fatalf("args = %v", args)
	}

	mixed, _ := cursorCondition([]OrderCol{{Column: "name"}, {Column: "id", Desc: true}}, []any{"a", int64(1)})
	if mixed != "((`name` > ?) OR (`name` = ? AND `id` < ?))" {
		t.Fatalf("mixed direction cond = %s", mixed)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	order := []OrderCol{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}}
	ts := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	c := encodeCursor(Row{"created_at": ts, "id": int64(42)}, order)
	vals, err := decodeCursor(c, 2)
	if err != nil {
		t.Fatal(err)
	}
	if vals[0] != "2026-01-02 03:04:05.123456" || vals[1] != int64(42) {
		t.Fatalf("decoded = %#v", vals)
	}
	if _, err := decodeCursor(c, 3); err == nil {
		t.Fatal("cursor with wrong arity must be rejected")
	}
	if _, err := decodeCursor("not base64!!", 2); err == nil {
		t.Fatal("garbage cursor must be rejected")
	}
}
