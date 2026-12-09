// Package sqlrepo は MySQL 8.0 向けの薄い取得層。
//
// GraphQL・フィールド・レスポンス・ドメイン型を一切知らず、
// 「テーブル・列のリスト・条件・スコープ」で行を引くことだけを行う。依存は sqlx と scope のみ。
//
// 安全性の要点:
//   - QuerySpec は有効な scope.Tenant が無いと作れず、作った SQL にはすべて `scope_col = ?` が入る
//   - 識別子（テーブル名・列名）は Table の許可リストにあるものだけを通す
//   - 値はすべてプレースホルダで渡す
//   - SELECT 以外の SQL は組み立てない
package sqlrepo

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/aq35/gqllite-lab/gqllite/scope"
)

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Table は許可リスト付きのテーブル定義。
type Table struct {
	name     string
	pk       string
	scopeCol string
	unscoped string // スコープ列の無い共有テーブルにした理由（空ならスコープ付き）
	allowed  map[string]bool
}

// NewTable はテーブル定義を作る。allowed は SQL に使ってよい列（db タグから作る）。
func NewTable(name, pk, scopeCol string, allowed []string) (*Table, error) {
	t := &Table{name: name, pk: pk, scopeCol: scopeCol, allowed: map[string]bool{}}
	for _, id := range append([]string{name, pk, scopeCol}, allowed...) {
		if !identRe.MatchString(id) {
			return nil, fmt.Errorf("sqlrepo: invalid identifier %q", id)
		}
	}
	for _, c := range allowed {
		t.allowed[c] = true
	}
	for _, c := range []string{pk, scopeCol} {
		if !t.allowed[c] {
			return nil, fmt.Errorf("sqlrepo: table %s: column %q is not in the allowed list", name, c)
		}
	}
	return t, nil
}

// NewUnscopedTable はスコープ列の無い共有テーブル（国コード・機種マスタなど）を作る。
// テナント条件は付かないが、QuerySpec を作るには引き続き有効なスコープ（認証済みのリクエスト）が必要。
// reason は監査用に残す理由で、空にはできない。
func NewUnscopedTable(name, pk, reason string, allowed []string) (*Table, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("sqlrepo: unscoped table %s needs a reason", name)
	}
	t := &Table{name: name, pk: pk, unscoped: reason, allowed: map[string]bool{}}
	for _, id := range append([]string{name, pk}, allowed...) {
		if !identRe.MatchString(id) {
			return nil, fmt.Errorf("sqlrepo: invalid identifier %q", id)
		}
	}
	for _, c := range allowed {
		t.allowed[c] = true
	}
	if !t.allowed[pk] {
		return nil, fmt.Errorf("sqlrepo: table %s: column %q is not in the allowed list", name, pk)
	}
	return t, nil
}

// Unscoped はスコープ列の無い共有テーブルなら、その理由を返す。
func (t *Table) Unscoped() (reason string, ok bool) { return t.unscoped, t.unscoped != "" }

// Name はテーブル名。
func (t *Table) Name() string { return t.name }

// PK は主キー列。
func (t *Table) PK() string { return t.pk }

// ScopeColumn はスコープ列。
func (t *Table) ScopeColumn() string { return t.scopeCol }

// Allows は列が許可リストにあるか。
func (t *Table) Allows(col string) bool { return t.allowed[col] }

// Order は ORDER BY の 1 列。
type Order struct {
	Column string
	Desc   bool
}

func (o Order) String() string {
	if o.Desc {
		return o.Column + " DESC"
	}
	return o.Column + " ASC"
}

// Op は絞り込み条件の演算子。ここにあるものだけを SQL にする。
type Op string

const (
	OpEq       Op = "="
	OpGte      Op = ">="
	OpLte      Op = "<="
	OpGt       Op = ">"
	OpLt       Op = "<"
	OpIn       Op = "IN"
	OpContains Op = "CONTAINS" // 部分一致（LIKE '%値%'。% と _ はエスケープする）
)

// Cond は絞り込み条件 1 つ。値はすべてプレースホルダで渡す。
type Cond struct {
	Column string
	Op     Op
	Value  any   // OpIn 以外
	Values []any // OpIn（0 件なら常に偽）
}

func (c Cond) String() string {
	if c.Op == OpIn {
		return fmt.Sprintf("%s IN %v", c.Column, c.Values)
	}
	return fmt.Sprintf("%s %s %v", c.Column, c.Op, c.Value)
}

func validOp(op Op) bool {
	switch op {
	case OpEq, OpGte, OpLte, OpGt, OpLt, OpIn, OpContains:
		return true
	}
	return false
}

// QuerySpec は検証済みの取得条件。Table.Spec でしか作れない。
type QuerySpec struct {
	table   *Table
	scope   scope.Tenant
	conds   []Cond
	columns []string
	inCol   string
	inKeys  []any
	hasIn   bool
	order   []Order
	after   []any
	limit   int
	partCol string
	perPart int
}

// Spec は取得条件を作る。スコープが無効、または許可リストに無い列を含むとエラー。
func (t *Table) Spec(s scope.Tenant, columns []string) (*QuerySpec, error) {
	if !s.Valid() {
		return nil, scope.ErrNoScope
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("sqlrepo: no columns to select from %s", t.name)
	}
	for _, c := range columns {
		if !t.allowed[c] {
			return nil, fmt.Errorf("sqlrepo: column %q is not allowed on %s", c, t.name)
		}
	}
	return &QuerySpec{table: t, scope: s, columns: append([]string(nil), columns...)}, nil
}

// WhereIn は `col IN (keys...)` を追加する。keys が 0 件なら SQL は発行されない。
func (q *QuerySpec) WhereIn(col string, keys []any) *QuerySpec {
	q.inCol, q.inKeys, q.hasIn = col, keys, true
	return q
}

// OrderBy は並び順を指定する。
func (q *QuerySpec) OrderBy(o ...Order) *QuerySpec { q.order = o; return q }

// Where は絞り込み条件を追加する（AND で結ぶ）。
func (q *QuerySpec) Where(conds ...Cond) *QuerySpec { q.conds = append(q.conds, conds...); return q }

// After はカーソル条件（OrderBy と同じ長さの値）を指定する。
func (q *QuerySpec) After(vals []any) *QuerySpec { q.after = vals; return q }

// Limit は件数の上限。
func (q *QuerySpec) Limit(n int) *QuerySpec { q.limit = n; return q }

// PerPartition は col ごとに n 件まで取得する（ROW_NUMBER() OVER (PARTITION BY col ...)）。
func (q *QuerySpec) PerPartition(col string, n int) *QuerySpec {
	q.partCol, q.perPart = col, n
	return q
}

// 読み取り用アクセサ（テストやメモリ実装で使う）
func (q *QuerySpec) Table() *Table            { return q.table }
func (q *QuerySpec) Scope() scope.Tenant      { return q.scope }
func (q *QuerySpec) Columns() []string        { return append([]string(nil), q.columns...) }
func (q *QuerySpec) InColumn() string         { return q.inCol }
func (q *QuerySpec) InKeys() []any            { return q.inKeys }
func (q *QuerySpec) Conditions() []Cond       { return q.conds }
func (q *QuerySpec) Ordering() []Order        { return q.order }
func (q *QuerySpec) AfterValues() []any       { return q.after }
func (q *QuerySpec) LimitValue() int          { return q.limit }
func (q *QuerySpec) Partition() (string, int) { return q.partCol, q.perPart }

func (q *QuerySpec) validate() error {
	if q == nil || q.table == nil {
		return fmt.Errorf("sqlrepo: nil query")
	}
	if !q.scope.Valid() {
		return scope.ErrNoScope
	}
	t := q.table
	check := func(c string) error {
		if !t.allowed[c] {
			return fmt.Errorf("sqlrepo: column %q is not allowed on %s", c, t.name)
		}
		return nil
	}
	if q.hasIn {
		if err := check(q.inCol); err != nil {
			return err
		}
	}
	for _, c := range q.conds {
		if err := check(c.Column); err != nil {
			return err
		}
		if !validOp(c.Op) {
			return fmt.Errorf("sqlrepo: unsupported operator %q", c.Op)
		}
		if c.Op == OpContains {
			if _, ok := c.Value.(string); !ok {
				return fmt.Errorf("sqlrepo: CONTAINS needs a string value")
			}
		}
	}
	for _, o := range q.order {
		if err := check(o.Column); err != nil {
			return err
		}
	}
	if len(q.after) > 0 && len(q.after) != len(q.order) {
		return fmt.Errorf("sqlrepo: cursor has %d values, order has %d columns", len(q.after), len(q.order))
	}
	if q.partCol != "" {
		if !q.hasIn || q.partCol != q.inCol {
			return fmt.Errorf("sqlrepo: PerPartition(%s) requires WhereIn on the same column", q.partCol)
		}
		if len(q.order) == 0 {
			return fmt.Errorf("sqlrepo: PerPartition requires OrderBy")
		}
		if q.perPart <= 0 {
			return fmt.Errorf("sqlrepo: PerPartition size must be > 0")
		}
	}
	return nil
}

// Statement は組み立て済みの SQL とプレースホルダ引数。
type Statement struct {
	SQL  string
	Args []any
}

// SelectStatements は SELECT 文を組み立てる。WhereIn のキーが 0 件なら空を返す。
// キーは batchSize 件ごとに分割する（親ごとのページングでも、親は 1 つの文に収まるので結果は変わらない）。
func (q *QuerySpec) SelectStatements(batchSize int) ([]Statement, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	if !q.hasIn {
		return []Statement{q.selectOne(nil)}, nil
	}
	var out []Statement
	for _, chunk := range chunks(q.inKeys, batchSize) {
		out = append(out, q.selectOne(chunk))
	}
	return out, nil
}

func (q *QuerySpec) where(sb *strings.Builder, args []any, keys []any) []any {
	var conds []string
	conds, args = q.table.scopeCond(conds, args, q.scope)
	conds, args = q.filterConds(conds, args)
	if q.hasIn {
		conds = append(conds, quote(q.inCol)+" IN ("+placeholders(len(keys))+")")
		args = append(args, keys...)
	}
	if len(q.after) > 0 {
		cond, cargs := cursorCondition(q.order, q.after)
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if len(conds) > 0 {
		sb.WriteString(" WHERE ")
		sb.WriteString(strings.Join(conds, " AND "))
	}
	return args
}

// filterConds は Where の条件を SQL にする。
func (q *QuerySpec) filterConds(conds []string, args []any) ([]string, []any) {
	for _, c := range q.conds {
		switch c.Op {
		case OpIn:
			if len(c.Values) == 0 {
				conds = append(conds, "1 = 0") // 空のリストに一致する行は無い（空の IN は発行しない）
				continue
			}
			conds = append(conds, quote(c.Column)+" IN ("+placeholders(len(c.Values))+")")
			args = append(args, c.Values...)
		case OpContains:
			conds = append(conds, quote(c.Column)+" LIKE ?")
			args = append(args, "%"+likeEscaper.Replace(c.Value.(string))+"%")
		default:
			conds = append(conds, quote(c.Column)+" "+string(c.Op)+" ?")
			args = append(args, c.Value)
		}
	}
	return conds, args
}

// likeEscaper は LIKE のワイルドカードを文字として扱う（MySQL・PostgreSQL の既定のエスケープ文字は \）。
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// scopeCond はテナント条件を足す（共有テーブルでは足さない）。
func (t *Table) scopeCond(conds []string, args []any, s scope.Tenant) ([]string, []any) {
	if t.unscoped != "" {
		return conds, args
	}
	return append(conds, quote(t.scopeCol)+" = ?"), append(args, s.ID())
}

func (q *QuerySpec) selectOne(keys []any) Statement {
	var sb strings.Builder
	var args []any
	t := q.table
	if q.partCol != "" {
		sb.WriteString("SELECT ")
		sb.WriteString(colList("`__t`.", q.columns))
		sb.WriteString(" FROM (SELECT ")
		sb.WriteString(colList("", q.columns))
		sb.WriteString(", ROW_NUMBER() OVER (PARTITION BY ")
		sb.WriteString(quote(q.partCol))
		sb.WriteString(" ORDER BY ")
		sb.WriteString(orderList(q.order))
		sb.WriteString(") AS `__rn` FROM ")
		sb.WriteString(quote(t.name))
		args = q.where(&sb, args, keys)
		sb.WriteString(") AS `__t` WHERE `__t`.`__rn` <= ? ORDER BY `__t`.")
		sb.WriteString(quote(q.partCol))
		sb.WriteString(", `__t`.`__rn`")
		args = append(args, q.perPart)
		return Statement{SQL: sb.String(), Args: args}
	}
	sb.WriteString("SELECT ")
	sb.WriteString(colList("", q.columns))
	sb.WriteString(" FROM ")
	sb.WriteString(quote(t.name))
	args = q.where(&sb, args, keys)
	if len(q.order) > 0 {
		sb.WriteString(" ORDER BY ")
		sb.WriteString(orderList(q.order))
	}
	if q.limit > 0 {
		sb.WriteString(" LIMIT ?")
		args = append(args, q.limit)
	}
	return Statement{SQL: sb.String(), Args: args}
}

// CountByStatements は `col` ごとの件数を数える文を組み立てる（カーソル・件数上限は無視する）。
func (q *QuerySpec) CountByStatements(col string, batchSize int) ([]Statement, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	if !q.hasIn || col != q.inCol {
		return nil, fmt.Errorf("sqlrepo: CountBy(%s) requires WhereIn on the same column", col)
	}
	t := q.table
	var out []Statement
	for _, chunk := range chunks(q.inKeys, batchSize) {
		conds, args := t.scopeCond(nil, nil, q.scope)
		conds, args = q.filterConds(conds, args)
		conds = append(conds, quote(col)+" IN ("+placeholders(len(chunk))+")")
		args = append(args, chunk...)
		out = append(out, Statement{
			SQL: fmt.Sprintf("SELECT %s AS `__key`, COUNT(*) AS `__count` FROM %s WHERE %s GROUP BY %s",
				quote(col), quote(t.name), strings.Join(conds, " AND "), quote(col)),
			Args: args,
		})
	}
	return out, nil
}

// CountStatement は全件数を数える文を組み立てる（カーソル・件数上限は無視する）。
func (q *QuerySpec) CountStatement() (Statement, error) {
	if err := q.validate(); err != nil {
		return Statement{}, err
	}
	t := q.table
	conds, args := t.scopeCond(nil, nil, q.scope)
	conds, args = q.filterConds(conds, args)
	sql := "SELECT COUNT(*) AS `__count` FROM " + quote(t.name)
	if len(conds) > 0 {
		sql += " WHERE " + strings.Join(conds, " AND ")
	}
	return Statement{SQL: sql, Args: args}, nil
}

// Store は行の取得を抽象化する。*Repo（MySQL）と *Memory（テスト用）が実装する。
type Store interface {
	Fetch(ctx context.Context, q *QuerySpec) ([]map[string]any, error)
	CountBy(ctx context.Context, q *QuerySpec, col string) (map[string]int64, error)
	Count(ctx context.Context, q *QuerySpec) (int64, error)
}

// Queryer は sqlx.DB / sqlx.Tx が満たす最小の interface。
type Queryer interface {
	QueryxContext(ctx context.Context, query string, args ...any) (*sqlx.Rows, error)
}

// Repo は SQL データベース（MySQL 8.0・PostgreSQL）を使う Store。
type Repo struct {
	db        Queryer
	batchSize int
	hook      func(Statement)
	dialect   Dialect
}

// NewRepo は MySQL 用の Repo を作る。batchSize は IN 句 1 回あたりの最大キー数。
func NewRepo(db Queryer, batchSize int) *Repo {
	return NewRepoDialect(db, batchSize, MySQL)
}

// NewPostgresRepo は PostgreSQL 用の Repo を作る（ドライバは pgx の stdlib など）。
func NewPostgresRepo(db Queryer, batchSize int) *Repo {
	return NewRepoDialect(db, batchSize, Postgres)
}

// NewRepoDialect は方言を指定して Repo を作る。
func NewRepoDialect(db Queryer, batchSize int, d Dialect) *Repo {
	if batchSize <= 0 {
		batchSize = 500
	}
	return &Repo{db: db, batchSize: batchSize, dialect: d}
}

// Dialect は SQL の方言を返す。
func (r *Repo) Dialect() Dialect { return r.dialect }

// OnStatement は SQL を発行するたびに呼ばれるフックを設定する（記録・テスト用）。
func (r *Repo) OnStatement(fn func(Statement)) { r.hook = fn }

func (r *Repo) query(ctx context.Context, st Statement) (out []map[string]any, err error) {
	st.SQL = r.dialect.Rewrite(st.SQL)
	if r.hook != nil {
		r.hook(st)
	}
	if trace := traceFrom(ctx); trace != nil {
		start := time.Now()
		defer func() { trace(StatementTrace{Statement: st, Rows: len(out), Elapsed: time.Since(start), Err: err}) }()
	}
	rows, err := r.db.QueryxContext(ctx, st.SQL, st.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m := map[string]any{}
		if err := rows.MapScan(m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// StatementTrace は実行した SQL 1 本の記録。
type StatementTrace struct {
	Statement
	Rows    int
	Elapsed time.Duration
	Err     error
	Memory  bool // Memory が「同じ意味の SQL」として報告したもの（実際には実行していない）
}

type traceKey struct{}

// WithTrace は、この ctx で実行した SQL を fn に報告させる（リクエスト単位のデバッグ表示用）。fn は並行に呼ばれうる。
func WithTrace(ctx context.Context, fn func(StatementTrace)) context.Context {
	return context.WithValue(ctx, traceKey{}, fn)
}

func traceFrom(ctx context.Context) func(StatementTrace) {
	fn, _ := ctx.Value(traceKey{}).(func(StatementTrace))
	return fn
}

// Fetch は行を取得する。値はドライバの型のまま（[]byte・int64・time.Time・nil）返す。
func (r *Repo) Fetch(ctx context.Context, q *QuerySpec) ([]map[string]any, error) {
	sts, err := q.SelectStatements(r.batchSize)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, st := range sts {
		rows, err := r.query(ctx, st)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// CountBy は col ごとの件数を返す（キーは KeyString で正規化）。
func (r *Repo) CountBy(ctx context.Context, q *QuerySpec, col string) (map[string]int64, error) {
	sts, err := q.CountByStatements(col, r.batchSize)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, st := range sts {
		rows, err := r.query(ctx, st)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			n, err := toInt64(row["__count"])
			if err != nil {
				return nil, err
			}
			out[KeyString(row["__key"])] = n
		}
	}
	return out, nil
}

// Count は全件数を返す。
func (r *Repo) Count(ctx context.Context, q *QuerySpec) (int64, error) {
	st, err := q.CountStatement()
	if err != nil {
		return 0, err
	}
	rows, err := r.query(ctx, st)
	if err != nil {
		return 0, err
	}
	if len(rows) != 1 {
		return 0, fmt.Errorf("sqlrepo: count returned %d rows", len(rows))
	}
	return toInt64(rows[0]["__count"])
}

// ColumnInfo は information_schema から読んだ列の情報。
type ColumnInfo struct {
	Name     string
	Nullable bool
}

// TableColumns は現在のデータベースにあるテーブル table の列を返す（information_schema.COLUMNS を読むだけ。DDL は実行しない）。
// テーブルが無ければ空のマップを返す。
func (r *Repo) TableColumns(ctx context.Context, table string) (map[string]ColumnInfo, error) {
	st := Statement{SQL: r.dialect.columnsSQL(), Args: []any{table}}
	rows, err := r.db.QueryxContext(ctx, st.SQL, st.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ColumnInfo{}
	for rows.Next() {
		var name, nullable string
		if err := rows.Scan(&name, &nullable); err != nil {
			return nil, err
		}
		out[name] = ColumnInfo{Name: name, Nullable: nullable == "YES"}
	}
	return out, rows.Err()
}

// ---- カーソル条件 ----

// cursorCondition は複合キーの「カーソルより後ろ」を、昇順・降順が混在しても正しくなる形で展開する。
//
//	ORDER BY a DESC, id DESC, after (va, vid)  →  ((a < ?) OR (a = ? AND id < ?))
func cursorCondition(order []Order, after []any) (string, []any) {
	var ors []string
	var args []any
	for i := range order {
		var ands []string
		for j := 0; j < i; j++ {
			ands = append(ands, quote(order[j].Column)+" = ?")
			args = append(args, after[j])
		}
		op := " > ?"
		if order[i].Desc {
			op = " < ?"
		}
		ands = append(ands, quote(order[i].Column)+op)
		args = append(args, after[i])
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	return "(" + strings.Join(ors, " OR ") + ")", args
}

// ---- ヘルパ ----

func quote(ident string) string { return "`" + ident + "`" }

func colList(prefix string, cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = prefix + quote(c)
	}
	return strings.Join(parts, ", ")
}

func orderList(order []Order) string {
	parts := make([]string, len(order))
	for i, o := range order {
		dir := " ASC"
		if o.Desc {
			dir = " DESC"
		}
		parts[i] = quote(o.Column) + dir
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
	if size <= 0 {
		size = 500
	}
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

// TimeLayout は日時をキー・カーソルとして文字列化するときの形式（UTC・マイクロ秒）。
const TimeLayout = "2006-01-02 15:04:05.000000"

// KeyString はキーの値を比較用の文字列に正規化する（ドライバの []byte と Go の string・int64 をそろえる）。
func KeyString(v any) string {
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
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case time.Time:
		return x.UTC().Format(TimeLayout)
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case []byte:
		return strconv.ParseInt(string(x), 10, 64)
	case string:
		return strconv.ParseInt(x, 10, 64)
	}
	return 0, fmt.Errorf("sqlrepo: cannot convert %T to int64", v)
}
