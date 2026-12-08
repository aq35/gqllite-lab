package gqllite

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"
)

// Row は 1 行分の値（キーは列名）。
type Row map[string]any

// DB は実行エンジンが使う最小限のクエリ interface。テストでは差し替えられる。
type DB interface {
	Query(ctx context.Context, query string, args ...any) ([]Row, error)
}

type sqlDB struct{ db *sql.DB }

// NewSQLDB は *sql.DB（go-sql-driver/mysql、parseTime=true 推奨）を DB に変換する。
func NewSQLDB(db *sql.DB) DB { return &sqlDB{db: db} }

func (s *sqlDB) Query(ctx context.Context, query string, args ...any) ([]Row, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []Row
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		r := make(Row, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				r[c] = string(b) // ドライバのバッファは再利用されるのでコピーする
			} else {
				r[c] = vals[i]
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RequiredRow は @requires で宣言した列だけを公開する読み取り専用の行。
// 宣言していない列を読もうとするとエラーになるので、「たまたま SELECT されていた列」への依存を防げる。
type RequiredRow struct {
	field string
	cols  map[string]any
}

func newRequiredRow(field string, declared []string, row Row) RequiredRow {
	cols := make(map[string]any, len(declared))
	for _, c := range declared {
		cols[c] = row[c]
	}
	return RequiredRow{field: field, cols: cols}
}

// NewRequiredRowForTest はリゾルバの単体テスト用に RequiredRow を作る。
func NewRequiredRowForTest(field string, cols map[string]any) RequiredRow {
	cp := make(map[string]any, len(cols))
	for k, v := range cols {
		cp[k] = v
	}
	return RequiredRow{field: field, cols: cp}
}

// Value は宣言済みの列の値を返す（NULL なら nil）。
func (r RequiredRow) Value(col string) (any, error) {
	v, ok := r.cols[col]
	if !ok {
		return nil, fmt.Errorf("gqllite: %s: column %q is not declared in @requires", r.field, col)
	}
	return v, nil
}

// String は列の値を文字列として返す。
func (r RequiredRow) String(col string) (string, error) {
	v, err := r.Value(col)
	if err != nil || v == nil {
		return "", err
	}
	return keyString(v), nil
}

// Float64 は列の値を float64 として返す。
func (r RequiredRow) Float64(col string) (float64, error) {
	v, err := r.Value(col)
	if err != nil || v == nil {
		return 0, err
	}
	return toFloat(v)
}

// Int64 は列の値を int64 として返す。
func (r RequiredRow) Int64(col string) (int64, error) {
	v, err := r.Value(col)
	if err != nil || v == nil {
		return 0, err
	}
	return toInt64(v)
}

// Time は列の値を time.Time として返す（DSN に parseTime=true が必要）。
func (r RequiredRow) Time(col string) (time.Time, error) {
	v, err := r.Value(col)
	if err != nil || v == nil {
		return time.Time{}, err
	}
	t, ok := v.(time.Time)
	if !ok {
		return time.Time{}, fmt.Errorf("gqllite: %s: column %q is %T, not time.Time", r.field, col, v)
	}
	return t, nil
}

func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
	case string:
		return strconv.ParseFloat(x, 64)
	case []byte:
		return strconv.ParseFloat(string(x), 64)
	}
	return 0, fmt.Errorf("cannot convert %T to float", v)
}

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case uint64:
		return int64(x), nil
	case float64:
		if x != float64(int64(x)) {
			return 0, fmt.Errorf("%v is not an integer", x)
		}
		return int64(x), nil
	case string:
		return strconv.ParseInt(x, 10, 64)
	case []byte:
		return strconv.ParseInt(string(x), 10, 64)
	}
	return 0, fmt.Errorf("cannot convert %T to int", v)
}
