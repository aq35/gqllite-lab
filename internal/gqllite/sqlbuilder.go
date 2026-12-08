package gqllite

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Scope は行スコープ認可の条件（テナント）。
// フィールドは非公開で、NewScope 以外では有効な値を作れない。ゼロ値は「スコープなし」で、SQL を組み立てられない。
type Scope struct {
	tenantID string
}

// NewScope はテナント ID からスコープを作る。空文字は受け付けない。
func NewScope(tenantID string) (Scope, error) {
	if strings.TrimSpace(tenantID) == "" {
		return Scope{}, ErrNoScope
	}
	return Scope{tenantID: tenantID}, nil
}

// Valid はスコープが設定済みかどうか。
func (s Scope) Valid() bool { return s.tenantID != "" }

// SQL は組み立て済みのクエリとプレースホルダ引数。
type SQL struct {
	Text string
	Args []any
}

// Builder は MySQL 8.0 向けの SELECT ビルダ。
// 有効な Scope を渡さないと作れず、作った SQL にはすべて `tenant_column = ?` が入る。
// そのため、テナント条件の付け忘れによる全件取得は型の上で起こらない。
type Builder struct {
	scope     Scope
	batchSize int
}

// NewBuilder はスコープ付きのビルダを作る。スコープが無効なら ErrNoScope を返す。
func NewBuilder(scope Scope, batchSize int) (*Builder, error) {
	if !scope.Valid() {
		return nil, ErrNoScope
	}
	if batchSize <= 0 {
		return nil, fmt.Errorf("gqllite: batch size must be > 0")
	}
	return &Builder{scope: scope, batchSize: batchSize}, nil
}

func (b *Builder) check() error {
	if b == nil || !b.scope.Valid() {
		return ErrNoScope
	}
	return nil
}

// SelectByKeys は `key_col IN (...)` で行を引く（@lookup・belongsTo・ページングなしの hasMany）。
// keys が 0 件なら SQL を 1 本も返さない。BatchSize 件ごとに分割する。
func (b *Builder) SelectByKeys(t *TableMeta, cols []string, keyCol string, keys []any, orderBy []OrderCol) ([]SQL, error) {
	if err := b.check(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	var out []SQL
	for _, chunk := range chunks(keys, b.batchSize) {
		var sb strings.Builder
		args := make([]any, 0, len(chunk)+1)
		sb.WriteString("SELECT ")
		sb.WriteString(colList("", cols))
		sb.WriteString(" FROM ")
		sb.WriteString(q(t.Table))
		sb.WriteString(" WHERE ")
		sb.WriteString(q(t.TenantColumn))
		sb.WriteString(" = ?")
		args = append(args, b.scope.tenantID)
		sb.WriteString(" AND ")
		sb.WriteString(q(keyCol))
		sb.WriteString(" IN (")
		sb.WriteString(placeholders(len(chunk)))
		sb.WriteString(")")
		args = append(args, chunk...)
		if len(orderBy) > 0 {
			sb.WriteString(" ORDER BY ")
			sb.WriteString(q(keyCol))
			sb.WriteString(", ")
			sb.WriteString(orderList("", orderBy))
		}
		out = append(out, SQL{Text: sb.String(), Args: args})
	}
	return out, nil
}

// SelectPartitioned は親ごとのページング（1:N）を ROW_NUMBER() で 1 本の SQL にまとめる。
// 各親につき first+1 件まで取得し、+1 件目の有無で hasNextPage を判定する。
func (b *Builder) SelectPartitioned(t *TableMeta, cols []string, partCol string, keys []any, page *PageArgs) ([]SQL, error) {
	if err := b.check(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	var out []SQL
	for _, chunk := range chunks(keys, b.batchSize) {
		var sb strings.Builder
		args := make([]any, 0, len(chunk)+len(page.After)*2+2)
		sb.WriteString("SELECT ")
		sb.WriteString(colList("`__t`.", cols))
		sb.WriteString(" FROM (SELECT ")
		sb.WriteString(colList("", cols))
		sb.WriteString(", ROW_NUMBER() OVER (PARTITION BY ")
		sb.WriteString(q(partCol))
		sb.WriteString(" ORDER BY ")
		sb.WriteString(orderList("", page.OrderBy))
		sb.WriteString(") AS `__rn` FROM ")
		sb.WriteString(q(t.Table))
		sb.WriteString(" WHERE ")
		sb.WriteString(q(t.TenantColumn))
		sb.WriteString(" = ?")
		args = append(args, b.scope.tenantID)
		sb.WriteString(" AND ")
		sb.WriteString(q(partCol))
		sb.WriteString(" IN (")
		sb.WriteString(placeholders(len(chunk)))
		sb.WriteString(")")
		args = append(args, chunk...)
		if len(page.After) > 0 {
			cond, cargs := cursorCondition(page.OrderBy, page.After)
			sb.WriteString(" AND ")
			sb.WriteString(cond)
			args = append(args, cargs...)
		}
		sb.WriteString(") AS `__t` WHERE `__t`.`__rn` <= ? ORDER BY `__t`.")
		sb.WriteString(q(partCol))
		sb.WriteString(", `__t`.`__rn`")
		args = append(args, page.First+1)
		out = append(out, SQL{Text: sb.String(), Args: args})
	}
	return out, nil
}

// SelectPage は Query 直下の一覧（親なし）を Keyset 方式で引く。
func (b *Builder) SelectPage(t *TableMeta, cols []string, page *PageArgs) (SQL, error) {
	if err := b.check(); err != nil {
		return SQL{}, err
	}
	var sb strings.Builder
	args := []any{b.scope.tenantID}
	sb.WriteString("SELECT ")
	sb.WriteString(colList("", cols))
	sb.WriteString(" FROM ")
	sb.WriteString(q(t.Table))
	sb.WriteString(" WHERE ")
	sb.WriteString(q(t.TenantColumn))
	sb.WriteString(" = ?")
	if len(page.After) > 0 {
		cond, cargs := cursorCondition(page.OrderBy, page.After)
		sb.WriteString(" AND ")
		sb.WriteString(cond)
		args = append(args, cargs...)
	}
	sb.WriteString(" ORDER BY ")
	sb.WriteString(orderList("", page.OrderBy))
	sb.WriteString(" LIMIT ?")
	args = append(args, page.First+1)
	return SQL{Text: sb.String(), Args: args}, nil
}

// CountByKeys は親ごとの件数（totalCount）を数える。カーソル条件は含めない。
func (b *Builder) CountByKeys(t *TableMeta, partCol string, keys []any) ([]SQL, error) {
	if err := b.check(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	var out []SQL
	for _, chunk := range chunks(keys, b.batchSize) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, b.scope.tenantID)
		args = append(args, chunk...)
		text := fmt.Sprintf("SELECT %s AS `__key`, COUNT(*) AS `__count` FROM %s WHERE %s = ? AND %s IN (%s) GROUP BY %s",
			q(partCol), q(t.Table), q(t.TenantColumn), q(partCol), placeholders(len(chunk)), q(partCol))
		out = append(out, SQL{Text: text, Args: args})
	}
	return out, nil
}

// Count は Query 直下の一覧の件数を数える。
func (b *Builder) Count(t *TableMeta) (SQL, error) {
	if err := b.check(); err != nil {
		return SQL{}, err
	}
	return SQL{
		Text: fmt.Sprintf("SELECT COUNT(*) AS `__count` FROM %s WHERE %s = ?", q(t.Table), q(t.TenantColumn)),
		Args: []any{b.scope.tenantID},
	}, nil
}

// cursorCondition は複合キーの「カーソルより後ろ」を、昇順・降順が混在しても正しくなる形で展開する。
//
//	ORDER BY a DESC, id DESC, after (va, vid)  →  (a < ?) OR (a = ? AND id < ?)
func cursorCondition(order []OrderCol, after []any) (string, []any) {
	var ors []string
	var args []any
	for i := range order {
		var ands []string
		for j := 0; j < i; j++ {
			ands = append(ands, q(order[j].Column)+" = ?")
			args = append(args, after[j])
		}
		op := " > ?"
		if order[i].Desc {
			op = " < ?"
		}
		ands = append(ands, q(order[i].Column)+op)
		args = append(args, after[i])
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	return "(" + strings.Join(ors, " OR ") + ")", args
}

// ---- カーソル ----

const cursorTimeLayout = "2006-01-02 15:04:05.000000"

// encodeCursor は行のソート列（主キーを含む）の値を Base64 にする。
func encodeCursor(row Row, order []OrderCol) string {
	vals := make([]any, len(order))
	for i, o := range order {
		vals[i] = cursorValue(row[o.Column])
	}
	b, _ := json.Marshal(vals)
	return base64.RawURLEncoding.EncodeToString(b)
}

func cursorValue(v any) any {
	switch x := v.(type) {
	case time.Time:
		return x.UTC().Format(cursorTimeLayout)
	case []byte:
		return string(x)
	}
	return v
}

func decodeCursor(s string, n int) ([]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var vals []any
	if err := dec.Decode(&vals); err != nil {
		return nil, err
	}
	if len(vals) != n {
		return nil, fmt.Errorf("cursor has %d values, want %d", len(vals), n)
	}
	for i, v := range vals {
		switch x := v.(type) {
		case json.Number:
			if iv, err := x.Int64(); err == nil {
				vals[i] = iv
			} else if fv, err := x.Float64(); err == nil {
				vals[i] = fv
			} else {
				return nil, err
			}
		case string, bool, nil:
		default:
			return nil, fmt.Errorf("unsupported cursor value %T", v)
		}
	}
	return vals, nil
}

// ---- ヘルパ ----

// q は識別子をバッククォートで囲む。識別子は Catalog 構築時に [A-Za-z_][A-Za-z0-9_]* で検証済み。
func q(ident string) string { return "`" + ident + "`" }

func colList(prefix string, cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = prefix + q(c)
	}
	return strings.Join(parts, ", ")
}

func orderList(prefix string, order []OrderCol) string {
	parts := make([]string, len(order))
	for i, o := range order {
		dir := " ASC"
		if o.Desc {
			dir = " DESC"
		}
		parts[i] = prefix + q(o.Column) + dir
	}
	return strings.Join(parts, ", ")
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?, ", n-1) + "?"
}

func chunks(keys []any, size int) [][]any {
	var out [][]any
	for len(keys) > size {
		out = append(out, keys[:size])
		keys = keys[size:]
	}
	if len(keys) > 0 {
		out = append(out, keys)
	}
	return out
}

// keyString は DB やクエリ引数から来たキー値を、比較用の文字列に正規化する。
func keyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case uint64:
		return strconv.FormatUint(x, 10)
	case time.Time:
		return x.UTC().Format(cursorTimeLayout)
	}
	return fmt.Sprint(v)
}
