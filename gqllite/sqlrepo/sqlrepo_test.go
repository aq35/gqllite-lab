package sqlrepo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite/scope"
)

func testTable(t *testing.T) *Table {
	t.Helper()
	tbl, err := NewTable("drones", "id", "tenant_id", []string{"id", "tenant_id", "carrier_id", "name", "created_at"})
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

func t1(t *testing.T) scope.Tenant {
	s, err := scope.New("t1")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewTableRejectsBadIdentifiers(t *testing.T) {
	if _, err := NewTable("drones; DROP TABLE x", "id", "tenant_id", []string{"id", "tenant_id"}); err == nil {
		t.Error("bad table name accepted")
	}
	if _, err := NewTable("drones", "id", "tenant_id", []string{"id"}); err == nil {
		t.Error("scope column must be allowed")
	}
	if _, err := NewTable("drones", "id", "tenant_id", []string{"id", "tenant_id", "x`y"}); err == nil {
		t.Error("bad column name accepted")
	}
}

func TestSpecRequiresScopeAndAllowedColumns(t *testing.T) {
	tbl := testTable(t)
	if _, err := tbl.Spec(scope.Tenant{}, []string{"id"}); !errors.Is(err, scope.ErrNoScope) {
		t.Errorf("err = %v, want ErrNoScope", err)
	}
	if _, err := tbl.Spec(t1(t), []string{"id", "secret"}); err == nil {
		t.Error("disallowed column accepted")
	}
	q, _ := tbl.Spec(t1(t), []string{"id"})
	if _, err := q.WhereIn("secret", []any{1}).SelectStatements(500); err == nil {
		t.Error("disallowed IN column accepted")
	}
}

func TestSelectStatements(t *testing.T) {
	tbl := testTable(t)
	q, _ := tbl.Spec(t1(t), []string{"id", "name"})
	sts, err := q.WhereIn("carrier_id", nil).SelectStatements(500)
	if err != nil || len(sts) != 0 {
		t.Errorf("empty IN: %v %v", sts, err)
	}

	keys := make([]any, 1200)
	for i := range keys {
		keys[i] = int64(i)
	}
	q, _ = tbl.Spec(t1(t), []string{"id", "name"})
	sts, err = q.WhereIn("carrier_id", keys).SelectStatements(500)
	if err != nil {
		t.Fatal(err)
	}
	if len(sts) != 3 || len(sts[0].Args) != 501 || len(sts[2].Args) != 201 {
		t.Fatalf("chunks: %d statements", len(sts))
	}
	want := "SELECT `id`, `name` FROM `drones` WHERE `tenant_id` = ? AND `carrier_id` IN (" + placeholders(500) + ")"
	if sts[0].SQL != want || sts[0].Args[0] != "t1" {
		t.Errorf("SQL = %s", sts[0].SQL)
	}
}

func TestPagedStatement(t *testing.T) {
	tbl := testTable(t)
	q, _ := tbl.Spec(t1(t), []string{"id", "carrier_id", "created_at"})
	order := []Order{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}}
	sts, err := q.WhereIn("carrier_id", []any{int64(1), int64(2)}).OrderBy(order...).
		After([]any{"2026-01-01 00:00:00.000000", int64(5)}).PerPartition("carrier_id", 3).SelectStatements(500)
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT `__t`.`id`, `__t`.`carrier_id`, `__t`.`created_at` FROM (SELECT `id`, `carrier_id`, `created_at`, " +
		"ROW_NUMBER() OVER (PARTITION BY `carrier_id` ORDER BY `created_at` DESC, `id` DESC) AS `__rn` FROM `drones` " +
		"WHERE `tenant_id` = ? AND `carrier_id` IN (?, ?) AND ((`created_at` < ?) OR (`created_at` = ? AND `id` < ?))) AS `__t` " +
		"WHERE `__t`.`__rn` <= ? ORDER BY `__t`.`carrier_id`, `__t`.`__rn`"
	if sts[0].SQL != want {
		t.Errorf("SQL =\n%s\nwant\n%s", sts[0].SQL, want)
	}
	args := sts[0].Args
	if len(args) != 7 || args[0] != "t1" || args[6] != 3 {
		t.Errorf("args = %v", args)
	}
	if strings.Contains(sts[0].SQL, "JSON_ARRAYAGG") {
		t.Error("JSON_ARRAYAGG is not allowed")
	}
}

func TestPartitionRequiresMatchingIn(t *testing.T) {
	tbl := testTable(t)
	q, _ := tbl.Spec(t1(t), []string{"id"})
	if _, err := q.WhereIn("id", []any{1}).OrderBy(Order{Column: "id"}).PerPartition("carrier_id", 2).SelectStatements(10); err == nil {
		t.Error("partition on a different column accepted")
	}
}

func TestMemoryMatchesSemantics(t *testing.T) {
	m := NewMemory(map[string][]map[string]any{"drones": {
		{"id": int64(1), "tenant_id": "t1", "carrier_id": int64(1), "name": "a"},
		{"id": int64(2), "tenant_id": "t1", "carrier_id": int64(1), "name": "b"},
		{"id": int64(3), "tenant_id": "t1", "carrier_id": int64(1), "name": "c"},
		{"id": int64(4), "tenant_id": "t1", "carrier_id": int64(2), "name": "d"},
		{"id": int64(5), "tenant_id": "t2", "carrier_id": int64(1), "name": "x"},
	}})
	tbl := testTable(t)
	q, _ := tbl.Spec(t1(t), []string{"id", "carrier_id"})
	rows, err := m.Fetch(context.Background(), q.WhereIn("carrier_id", []any{int64(1), int64(2)}).
		OrderBy(Order{Column: "id", Desc: true}).After([]any{int64(3)}).PerPartition("carrier_id", 1))
	if err != nil {
		t.Fatal(err)
	}
	var ids []any
	for _, r := range rows {
		ids = append(ids, r["id"])
		if _, has := r["name"]; has {
			t.Error("unselected column returned")
		}
	}
	// carrier 1: id<3 の降順で先頭 1 件 = 2、carrier 2: 4 は after を満たさない
	if len(ids) != 1 || ids[0] != int64(2) {
		t.Errorf("ids = %v", ids)
	}
	q, _ = tbl.Spec(t1(t), []string{"id"})
	counts, err := m.CountBy(context.Background(), q.WhereIn("carrier_id", []any{int64(1), int64(2)}), "carrier_id")
	if err != nil || counts["1"] != 3 || counts["2"] != 1 {
		t.Errorf("counts = %v, %v", counts, err)
	}
}

func TestKeyString(t *testing.T) {
	for _, c := range []struct {
		in   any
		want string
	}{{[]byte("7"), "7"}, {int64(7), "7"}, {"7", "7"}, {nil, ""}} {
		if got := KeyString(c.in); got != c.want {
			t.Errorf("KeyString(%v) = %q", c.in, got)
		}
	}
}

func TestUnscopedTable(t *testing.T) {
	if _, err := NewUnscopedTable("models", "code", " ", []string{"code"}); err == nil {
		t.Error("unscoped table without a reason accepted")
	}
	tbl, err := NewUnscopedTable("models", "code", "shared master", []string{"code", "name"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Spec(scope.Tenant{}, []string{"code"}); !errors.Is(err, scope.ErrNoScope) {
		t.Errorf("unscoped tables still need an authenticated scope: %v", err)
	}
	q, _ := tbl.Spec(t1(t), []string{"code", "name"})
	sts, err := q.WhereIn("code", []any{"M1"}).SelectStatements(500)
	if err != nil {
		t.Fatal(err)
	}
	if want := "SELECT `code`, `name` FROM `models` WHERE `code` IN (?)"; sts[0].SQL != want || len(sts[0].Args) != 1 {
		t.Errorf("SQL = %s %v", sts[0].SQL, sts[0].Args)
	}
	q, _ = tbl.Spec(t1(t), []string{"code"})
	st, _ := q.CountStatement()
	if st.SQL != "SELECT COUNT(*) AS `__count` FROM `models`" || len(st.Args) != 0 {
		t.Errorf("count = %s", st.SQL)
	}
}

func TestWhereConditions(t *testing.T) {
	tbl := testTable(t)
	q, _ := tbl.Spec(t1(t), []string{"id"})
	q.Where(
		Cond{Column: "carrier_id", Op: OpIn, Values: []any{int64(1), int64(2)}},
		Cond{Column: "name", Op: OpContains, Value: `50%_off\`},
		Cond{Column: "id", Op: OpGte, Value: int64(3)},
	).OrderBy(Order{Column: "id"}).Limit(5)
	sts, err := q.SelectStatements(500)
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT `id` FROM `drones` WHERE `tenant_id` = ? AND `carrier_id` IN (?, ?) AND `name` LIKE ? AND `id` >= ? ORDER BY `id` ASC LIMIT ?"
	if sts[0].SQL != want {
		t.Errorf("SQL = %s", sts[0].SQL)
	}
	if got := sts[0].Args[3]; got != `%50\%\_off\\%` {
		t.Errorf("LIKE pattern = %q (wildcards must be escaped)", got)
	}
	// 件数にも絞り込みが入る
	cnt, _ := q.CountStatement()
	if !strings.Contains(cnt.SQL, "`name` LIKE ?") {
		t.Errorf("count SQL = %s", cnt.SQL)
	}
	// 空の IN は「一致なし」
	q, _ = tbl.Spec(t1(t), []string{"id"})
	sts, _ = q.Where(Cond{Column: "carrier_id", Op: OpIn}).SelectStatements(500)
	if !strings.Contains(sts[0].SQL, "1 = 0") {
		t.Errorf("empty IN: %s", sts[0].SQL)
	}
	// 許可リストに無い列・知らない演算子は拒否する
	q, _ = tbl.Spec(t1(t), []string{"id"})
	if _, err := q.Where(Cond{Column: "secret", Op: OpEq, Value: 1}).SelectStatements(500); err == nil {
		t.Error("disallowed column accepted")
	}
	q, _ = tbl.Spec(t1(t), []string{"id"})
	if _, err := q.Where(Cond{Column: "id", Op: "; DROP", Value: 1}).SelectStatements(500); err == nil {
		t.Error("unknown operator accepted")
	}

	m := NewMemory(map[string][]map[string]any{"drones": {
		{"id": int64(1), "tenant_id": "t1", "carrier_id": int64(1), "name": "Alpha"},
		{"id": int64(2), "tenant_id": "t1", "carrier_id": int64(2), "name": "alps"},
		{"id": int64(3), "tenant_id": "t1", "carrier_id": int64(3), "name": "beta"},
	}})
	q, _ = tbl.Spec(t1(t), []string{"id"})
	rows, _ := m.Fetch(context.Background(), q.Where(Cond{Column: "name", Op: OpContains, Value: "AL"}, Cond{Column: "carrier_id", Op: OpLt, Value: int64(3)}))
	if len(rows) != 2 {
		t.Errorf("memory rows = %v", rows)
	}
}

func TestPostgresRewrite(t *testing.T) {
	in := "SELECT `a`, `desc_col` FROM `t` WHERE `tenant_id` = ? AND `name` LIKE ? AND `x` IN (?, ?) ORDER BY `a` DESC, `id` ASC LIMIT ?"
	want := `SELECT "a", "desc_col" FROM "t" WHERE "tenant_id" = $1 AND "name" ILIKE $2 AND "x" IN ($3, $4) ORDER BY "a" DESC NULLS LAST, "id" ASC NULLS FIRST LIMIT $5`
	if got := Postgres.Rewrite(in); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := MySQL.Rewrite(in); got != in {
		t.Errorf("mysql must not change: %s", got)
	}
}
