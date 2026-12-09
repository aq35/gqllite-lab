package sqlrepo

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Memory は QuerySpec をメモリ上の行に対して評価する Store。テスト用。
//
// MySQL の Repo と同じ意味（スコープ・IN・カーソル・並び順・親ごとの件数・LIMIT・列の射影）で動くので、
// 実行エンジンのテストを DB なしで行える。結果には SELECT した列しか含めないので、
// 宣言していない列に依存したコードはここで失敗する。
type Memory struct {
	mu     sync.Mutex
	tables map[string][]map[string]any
}

// NewMemory はテーブル名ごとの行（値は int64・float64・string・time.Time・nil など）から Memory を作る。
func NewMemory(tables map[string][]map[string]any) *Memory {
	return &Memory{tables: tables}
}

func (m *Memory) filtered(q *QuerySpec) ([]map[string]any, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	rows := m.tables[q.table.name]
	m.mu.Unlock()

	var keys map[string]bool
	if q.hasIn {
		keys = map[string]bool{}
		for _, k := range q.inKeys {
			keys[KeyString(k)] = true
		}
	}
	var out []map[string]any
	for _, r := range rows {
		if q.table.unscoped == "" && KeyString(r[q.table.scopeCol]) != q.scope.ID() {
			continue
		}
		if keys != nil && !keys[KeyString(r[q.inCol])] {
			continue
		}
		if len(q.after) > 0 && !afterCursor(r, q.order, q.after) {
			continue
		}
		if !matchConds(r, q.conds) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// Fetch は Repo.Fetch と同じ意味で行を返す。
func (m *Memory) Fetch(ctx context.Context, q *QuerySpec) ([]map[string]any, error) {
	if trace := traceFrom(ctx); trace != nil {
		if sts, err := q.SelectStatements(500); err == nil {
			for _, st := range sts {
				trace(StatementTrace{Statement: st, Memory: true})
			}
		}
	}
	if q.hasIn && len(q.inKeys) == 0 {
		if err := q.validate(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	rows, err := m.filtered(q)
	if err != nil {
		return nil, err
	}
	less := func(a, b map[string]any) bool {
		for _, o := range q.order {
			c := compare(a[o.Column], b[o.Column])
			if c == 0 {
				continue
			}
			if o.Desc {
				return c > 0
			}
			return c < 0
		}
		return false
	}
	if q.partCol != "" {
		sort.SliceStable(rows, func(i, j int) bool {
			if c := compare(rows[i][q.partCol], rows[j][q.partCol]); c != 0 {
				return c < 0
			}
			return less(rows[i], rows[j])
		})
		var out []map[string]any
		count := map[string]int{}
		for _, r := range rows {
			k := KeyString(r[q.partCol])
			if count[k] < q.perPart {
				count[k]++
				out = append(out, project(r, q.columns))
			}
		}
		return out, nil
	}
	if len(q.order) > 0 {
		sort.SliceStable(rows, func(i, j int) bool { return less(rows[i], rows[j]) })
	}
	if q.limit > 0 && len(rows) > q.limit {
		rows = rows[:q.limit]
	}
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = project(r, q.columns)
	}
	return out, nil
}

// CountBy は Repo.CountBy と同じ意味で件数を返す。
func (m *Memory) CountBy(_ context.Context, q *QuerySpec, col string) (map[string]int64, error) {
	if !q.hasIn || col != q.inCol {
		return nil, fmt.Errorf("sqlrepo: CountBy(%s) requires WhereIn on the same column", col)
	}
	cp := *q
	cp.after = nil
	rows, err := m.filtered(&cp)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, r := range rows {
		out[KeyString(r[col])]++
	}
	return out, nil
}

// Count は Repo.Count と同じ意味で件数を返す。
func (m *Memory) Count(_ context.Context, q *QuerySpec) (int64, error) {
	cp := *q
	cp.after, cp.hasIn = nil, false
	rows, err := m.filtered(&cp)
	if err != nil {
		return 0, err
	}
	return int64(len(rows)), nil
}

// matchConds は Where の条件を評価する。CONTAINS は MySQL の既定の照合順序に合わせて大文字・小文字を区別しない。
func matchConds(r map[string]any, conds []Cond) bool {
	for _, c := range conds {
		v := r[c.Column]
		if v == nil {
			return false // SQL の NULL との比較は偽
		}
		ok := false
		switch c.Op {
		case OpEq:
			ok = compare(v, c.Value) == 0
		case OpGte:
			ok = compare(v, c.Value) >= 0
		case OpLte:
			ok = compare(v, c.Value) <= 0
		case OpGt:
			ok = compare(v, c.Value) > 0
		case OpLt:
			ok = compare(v, c.Value) < 0
		case OpIn:
			for _, x := range c.Values {
				if compare(v, x) == 0 {
					ok = true
					break
				}
			}
		case OpContains:
			ok = strings.Contains(strings.ToLower(KeyString(v)), strings.ToLower(c.Value.(string)))
		}
		if !ok {
			return false
		}
	}
	return true
}

func project(r map[string]any, cols []string) map[string]any {
	out := make(map[string]any, len(cols))
	for _, c := range cols {
		out[c] = r[c]
	}
	return out
}

func afterCursor(r map[string]any, order []Order, after []any) bool {
	for i, o := range order {
		c := compare(r[o.Column], after[i])
		if c == 0 {
			continue
		}
		if o.Desc {
			return c < 0
		}
		return c > 0
	}
	return false // カーソルと同じ行は含めない
}

// compare は MySQL の比較を近似する（数値・文字列・日時）。
func compare(a, b any) int {
	if ta, ok := a.(time.Time); ok {
		a = ta.UTC().Format(TimeLayout)
	}
	if tb, ok := b.(time.Time); ok {
		b = tb.UTC().Format(TimeLayout)
	}
	fa, aNum := toFloat(a)
	fb, bNum := toFloat(b)
	if aNum && bNum {
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		return 0
	}
	sa, sb := KeyString(a), KeyString(b)
	switch {
	case sa < sb:
		return -1
	case sa > sb:
		return 1
	}
	return 0
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case int32:
		return float64(x), true
	case float64:
		return x, true
	case float32:
		return float64(x), true
	}
	return 0, false
}
