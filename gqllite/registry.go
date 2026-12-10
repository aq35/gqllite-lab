package gqllite

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// Registry は公開スキーマと、Go コードで宣言した解決方法の対応を持つ。
// 登録が終わったら gqllite.New に渡す。gqllite.New が起動時の検証をまとめて行う。
type Registry struct {
	schema     *ast.Schema
	schemaHash string // SDL の SHA-256（追跡に使う）
	tables     []*tableDef
	objects    map[string]*objectDef // GraphQL の型名 → 定義
	root       map[string]*rootField
	rootSeq    []string
	scalars    map[string]func(any) (any, error)
	inputs     map[string]scalarInput
	errs       []error
	columns    []*node      // validate で集めた、使われているすべての列
	batches    []*batchDef  // validate で集めた、使われているすべての Batch / LoadEach
	sources    []*sourceDef // NewItemSource・NewListSource で登録した取得元
	permFn     func(p *Principal, perm string) bool
	perms      []string // validate で集めた RequirePermission の権限名（並べ替え済み）
}

// NewRegistry は公開スキーマ（SDL）を読み込む。スキーマには gqllite 独自のディレクティブを書かない。
func NewRegistry(sdl string) (*Registry, error) {
	schema, err := gqlparser.LoadSchema(&ast.Source{Name: "schema.graphqls", Input: sdl})
	if err != nil {
		return nil, fmt.Errorf("gqllite: load schema: %w", err)
	}
	// gqlparser の組み込みの説明の誤記を、仕様（graphql-js）と同じ文に直す
	if d := schema.Types["String"]; d != nil {
		d.Description = strings.Replace(d.Description, "`String`scalar", "`String` scalar", 1)
	}
	r := &Registry{
		schemaHash: OperationHash(sdl),
		schema:     schema,
		objects:    map[string]*objectDef{},
		root:       map[string]*rootField{},
		scalars:    map[string]func(any) (any, error){},
	}
	ScalarInput(r, "DateTime", parseDateTimeInput)
	r.scalars["DateTime"] = func(v any) (any, error) {
		t, ok := v.(time.Time)
		if !ok {
			return nil, fmt.Errorf("DateTime cannot represent %T", v)
		}
		return t.UTC().Format(time.RFC3339Nano), nil
	}
	return r, nil
}

// Schema は読み込んだスキーマを返す。
func (r *Registry) Schema() *ast.Schema { return r.schema }

// Scalar はカスタムスカラーの出力変換を登録する（DateTime は time.Time 用が組み込み済み）。
func (r *Registry) Scalar(name string, serialize func(v any) (any, error)) {
	r.scalars[name] = serialize
}

func (r *Registry) errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

// ---- テーブル ----

type tableDef struct {
	name     string
	goType   reflect.Type
	pk       *node
	scope    *node
	repo     *sqlrepo.Table
	object   *objectDef
	unscoped string // 共有テーブルにした理由（NewUnscopedTable）

	policy    *Policy // RestrictTable
	policyKey *node
}

// Table は DB のテーブルと、その行の形を表す Go の構造体 T の対応。
type Table[T any] struct{ d *tableDef }

// NewTable はテーブルを登録する。scope 列（テナント）は必須で、すべての SQL に `scope = ?` が付く。
// SQL に使える列は、T の db タグから作った許可リストに限られる。
func NewTable[T any, K comparable](r *Registry, name string, pk Column[T, K], scopeCol Column[T, string]) *Table[T] {
	d := &tableDef{name: name, goType: typeOf[T](), pk: pk.n, scope: scopeCol.n}
	r.tables = append(r.tables, d)
	if pk.n.err != nil || scopeCol.n.err != nil {
		r.errs = append(r.errs, errors.Join(pk.n.err, scopeCol.n.err))
		return &Table[T]{d}
	}
	t, err := sqlrepo.NewTable(name, pk.n.column, scopeCol.n.column, dbColumns(d.goType))
	if err != nil {
		r.errorf("gqllite: table %s: %w", name, err)
	}
	d.repo = t
	return &Table[T]{d}
}

// NewUnscopedTable はスコープ列の無い共有テーブル（国コード・機種マスタなど）を登録する。
// どのテナントからも同じ行が見えるので、テナント固有のデータを置いてはいけない。
// reason は必須で、起動時のログと Explain に出る（監査用）。
func NewUnscopedTable[T any, K comparable](r *Registry, name string, pk Column[T, K], reason string) *Table[T] {
	d := &tableDef{name: name, goType: typeOf[T](), pk: pk.n, unscoped: reason}
	r.tables = append(r.tables, d)
	if pk.n.err != nil {
		r.errs = append(r.errs, pk.n.err)
		return &Table[T]{d}
	}
	t, err := sqlrepo.NewUnscopedTable(name, pk.n.column, reason, dbColumns(d.goType))
	if err != nil {
		r.errorf("gqllite: table %s: %w", name, err)
	}
	d.repo = t
	return &Table[T]{d}
}

// ---- オブジェクト型 ----

type objectDef struct {
	gqlName string
	table   *tableDef    // テーブルの行（Bind）。BindSource なら nil
	goType  reflect.Type // BindSource の値の型
	fields  map[string]*fieldDef
	order   []string
}

func (o *objectDef) source() bool { return o.table == nil }

type fieldDef struct {
	name  string
	value *node
	rel   *relation
	role  string
	perm  string // RequirePermission
}

// Object は GraphQL のオブジェクト型と Table[T] の対応。
type Object[T any] struct {
	r *Registry
	d *objectDef
}

// Bind は GraphQL のオブジェクト型を、テーブル t の行に結び付ける。
func Bind[T any](r *Registry, graphqlType string, t *Table[T]) *Object[T] {
	if _, dup := r.objects[graphqlType]; dup {
		r.errorf("gqllite: type %s is bound twice", graphqlType)
	}
	if t.d.object != nil {
		r.errorf("gqllite: table %s is already bound to %s", t.d.name, t.d.object.gqlName)
	}
	d := &objectDef{gqlName: graphqlType, table: t.d, fields: map[string]*fieldDef{}}
	t.d.object = d
	r.objects[graphqlType] = d
	return &Object[T]{r: r, d: d}
}

// BindSource は GraphQL のオブジェクト型を、テーブルではなく Go の値 T（外部サービスの結果など）に結び付ける。
// 値は親のフィールドから Nested・NestedOpt・NestedList で渡す。フィールドは Prop・Self を使った計算で結び付ける。
//
//	report := gqllite.Batch("weather.Current", point, weatherBatch)            // Value[Carrier, Maybe[weather.Report]]
//	c.Field("weather", gqllite.NestedOpt(report))                              // weather: Weather
//	w := gqllite.BindSource[weather.Report](r, "Weather")
//	w.Field("windKph", gqllite.Prop(func(r weather.Report) float64 { return r.WindKph }))
//
// SQL は発行しない。値の中のキーから、さらにテーブル（BelongsTo など）や Batch をたどれる。
func BindSource[T any](r *Registry, graphqlType string) *Object[T] {
	if _, dup := r.objects[graphqlType]; dup {
		r.errorf("gqllite: type %s is bound twice", graphqlType)
	}
	rt := typeOf[T]()
	for _, o := range r.objects {
		if o.goType == rt {
			r.errorf("gqllite: Go type %s is bound to both %s and %s (BindSource)", rt, o.gqlName, graphqlType)
		}
	}
	d := &objectDef{gqlName: graphqlType, goType: rt, fields: map[string]*fieldDef{}}
	r.objects[graphqlType] = d
	return &Object[T]{r: r, d: d}
}

// FieldOption はフィールドの設定。
type FieldOption func(*fieldDef)

// RequireRole はフィールドを使えるロールを制限する（フィールド認可）。Nullable のフィールドにだけ付けられる。
func RequireRole(role string) FieldOption { return func(f *fieldDef) { f.role = role } }

// Field は公開フィールド name に、値かリレーションを結び付ける。
func (o *Object[T]) Field(name string, b Bindable[T], opts ...FieldOption) {
	if _, dup := o.d.fields[name]; dup {
		o.r.errorf("gqllite: %s.%s is bound twice", o.d.gqlName, name)
		return
	}
	bd := b.bindingFor(nil)
	f := &fieldDef{name: name, value: bd.value, rel: bd.rel}
	for _, opt := range opts {
		opt(f)
	}
	if f.value != nil && f.value.name == "" {
		f.value.name = o.d.gqlName + "." + name
	}
	o.d.fields[name] = f
	o.d.order = append(o.d.order, name)
}

// ---- リレーション ----

type relKind int

const (
	relBelongsTo relKind = iota + 1
	relHasMany
	relNested // 親の値（Go の値）を BindSource のオブジェクトとして書く
	relOneOf  // 判別値で参照先のテーブル（型）を選ぶ（Union / Interface）
	relSource // 親の値をキーに取得元（ItemSource・ListSource）から取る
)

type nestedMode int

const (
	nestedOne  nestedMode = iota + 1 // Value[P, T]
	nestedOpt                        // Value[P, Maybe[T]]
	nestedList                       // Value[P, []T]
)

type relation struct {
	kind      relKind
	optional  bool  // BelongsToOpt（親のキーが *K）
	parentKey *node // 親の値
	child     *tableDef
	childKey  *node // 子の列（BelongsTo: 参照先のキー / HasMany: 外部キー）
	list      listOpts

	// relNested
	mode      nestedMode
	childType reflect.Type // T
	obj       *objectDef   // 起動時に childType から決める

	// relOneOf（parentKey は判別値）と、その各分岐（relBelongsTo）
	variants []*relation
	discr    *node  // 分岐: 判別値
	tag      string // 分岐: この分岐を選ぶ判別値（KeyString で正規化）

	// relSource
	src *sourceDef
}

// childObject はリレーションの子のオブジェクト型。
func (rel *relation) childObject() *objectDef {
	switch rel.kind {
	case relNested:
		return rel.obj
	case relOneOf:
		return nil // 分岐ごとに異なる
	case relSource:
		return rel.src.obj
	}
	return rel.child.object
}

type relBinding[T any] struct{ rel *relation }

func (b relBinding[T]) bindingFor(*T) binding { return binding{rel: b.rel} }

// BelongsTo は親の値 fk が、子テーブルの列 key を指すリレーション（N:1）。
func BelongsTo[T, C any, K comparable](fk Value[T, K], child *Table[C], key Column[C, K]) Bindable[T] {
	return relBinding[T]{&relation{kind: relBelongsTo, parentKey: fk.valueNode(), child: child.d, childKey: key.n}}
}

// BelongsToOpt は BelongsTo の外部キーが NULL になりうる版。NULL なら子は null になる（Nullable のフィールド専用）。
func BelongsToOpt[T, C any, K comparable](fk Value[T, *K], child *Table[C], key Column[C, K]) Bindable[T] {
	return relBinding[T]{&relation{kind: relBelongsTo, optional: true, parentKey: fk.valueNode(), child: child.d, childKey: key.n}}
}

// HasMany は子テーブルの外部キー fk が、親の値 parentKey を指すリレーション（1:N）。
// 公開フィールドの型がリストならページングなし、Connection 型なら親ごとのページング付きで解決する。
func HasMany[T, C any, K comparable](parentKey Value[T, K], child *Table[C], fk Column[C, K], opts ...ListOption) Bindable[T] {
	return relBinding[T]{&relation{kind: relHasMany, parentKey: parentKey.valueNode(), child: child.d, childKey: fk.n, list: newListOpts(opts)}}
}

// Nested は親の値 v（Go の値 T）を、BindSource で結び付けたオブジェクトとして書く。
func Nested[P, T any](v Value[P, T]) Bindable[P] {
	return relBinding[P]{&relation{kind: relNested, mode: nestedOne, parentKey: v.valueNode(), childType: typeOf[T]()}}
}

// NestedOpt は Nested の結果が無いことがある版（Batch の結果など）。結果が無ければ null（Nullable のフィールド専用）。
func NestedOpt[P, T any](v Value[P, Maybe[T]]) Bindable[P] {
	return relBinding[P]{&relation{kind: relNested, mode: nestedOpt, parentKey: v.valueNode(), childType: typeOf[T]()}}
}

// NestedList は親の値 v（[]T）を、BindSource のオブジェクトのリストとして書く。
func NestedList[P, T any](v Value[P, []T]) Bindable[P] {
	return relBinding[P]{&relation{kind: relNested, mode: nestedList, parentKey: v.valueNode(), childType: typeOf[T]()}}
}

// Variant は OneOf の分岐 1 つ。When / WhenOpt で作る。
type Variant[T any] struct {
	tag any
	rel *relation
}

// When は「判別値が tag なら、親の値 fk で子テーブルの列 key を引く」分岐を作る。
// tag は判別値と同じ値（ポインタの判別値なら、指す先の値）で書く。
func When[T, C any, K comparable](tag any, fk Value[T, K], child *Table[C], key Column[C, K]) Variant[T] {
	return Variant[T]{tag: tag, rel: &relation{kind: relBelongsTo, parentKey: fk.valueNode(), child: child.d, childKey: key.n}}
}

// WhenOpt は When の外部キーが NULL になりうる版。NULL なら null になる。
func WhenOpt[T, C any, K comparable](tag any, fk Value[T, *K], child *Table[C], key Column[C, K]) Variant[T] {
	return Variant[T]{tag: tag, rel: &relation{kind: relBelongsTo, optional: true, parentKey: fk.valueNode(), child: child.d, childKey: key.n}}
}

// OneOf は判別値 discr によって参照先のテーブル（GraphQL の型）が変わるリレーション。Union と Interface のフィールドに使う。
//
//	// pilots.assigned_type が "CARRIER" なら carriers、"DRONE" なら drones を assigned_id で引く
//	p.Field("assignedTo", gqllite.OneOf(assignedType,
//	    gqllite.WhenOpt("CARRIER", assignedID, carriers, carrierID),
//	    gqllite.WhenOpt("DRONE", assignedID, drones, droneID)))   // assignedTo: Machine（Carrier と Drone が実装する Interface）
//
// どの分岐にも当てはまらない行は null（Non-Null のフィールドなら内部エラー）。分岐ごとに 1 回の取得にまとまる。
// 各分岐の型は、フィールドの型（Union のメンバー・Interface の実装）でなければならない（起動時に検証）。
func OneOf[T, D any](discr Value[T, D], variants ...Variant[T]) Bindable[T] {
	rel := &relation{kind: relOneOf, parentKey: discr.valueNode()}
	for _, v := range variants {
		v.rel.discr = rel.parentKey
		k, ok := plainKey(v.tag)
		if !ok {
			panic("gqllite: OneOf: a variant tag must not be nil")
		}
		v.rel.tag = sqlrepo.KeyString(k)
		rel.variants = append(rel.variants, v.rel)
	}
	return relBinding[T]{rel}
}

// ListOption は一覧（Connection・リスト）の設定。
type ListOption func(*listOpts)

type listOpts struct {
	order        []Order
	maxFirst     int
	defaultFirst int
	filters      []filterDef
	sort         *sortDef
}

// filterDef は引数 arg の値で列を絞り込む条件。
type filterDef struct {
	arg string
	col *node
	op  sqlrepo.Op
}

// sortDef は列挙型の引数 arg で並び順を選ばせる設定。
type sortDef struct {
	arg     string
	options map[string][]Order
}

// FilterCond は一覧の絞り込みに使う「列と演算子」。Eq・In などで作り、Filter で引数に結び付ける。
type FilterCond[T any] struct {
	col *node
	op  sqlrepo.Op
}

// Eq は「列 = 引数」。
func Eq[T, V any](c Column[T, V]) FilterCond[T] { return FilterCond[T]{c.n, sqlrepo.OpEq} }

// Gte は「列 >= 引数」。
func Gte[T, V any](c Column[T, V]) FilterCond[T] { return FilterCond[T]{c.n, sqlrepo.OpGte} }

// Lte は「列 <= 引数」。
func Lte[T, V any](c Column[T, V]) FilterCond[T] { return FilterCond[T]{c.n, sqlrepo.OpLte} }

// Gt は「列 > 引数」。
func Gt[T, V any](c Column[T, V]) FilterCond[T] { return FilterCond[T]{c.n, sqlrepo.OpGt} }

// Lt は「列 < 引数」。
func Lt[T, V any](c Column[T, V]) FilterCond[T] { return FilterCond[T]{c.n, sqlrepo.OpLt} }

// In は「列 IN (引数のリスト)」。引数はリスト型（[X!]）にする。空のリストは「一致なし」。
func In[T, V any](c Column[T, V]) FilterCond[T] { return FilterCond[T]{c.n, sqlrepo.OpIn} }

// Contains は文字列の部分一致（LIKE '%引数%'。% と _ は文字として扱う）。
// 大文字・小文字は区別しない（MySQL は既定の照合順序、PostgreSQL は ILIKE、Memory も同じ）。
func Contains[T any, V ~string](c Column[T, V]) FilterCond[T] {
	return FilterCond[T]{c.n, sqlrepo.OpContains}
}

// Filter は Connection のフィールドの引数 arg で一覧を絞り込む。引数が省略・null なら条件を付けない。
//
//	gqllite.List(carriers, gqllite.Filter("status", gqllite.Eq(carrierStatus)), gqllite.Filter("minBattery", gqllite.Gte(carrierBattery)))
//	// スキーマ: carriers(first: Int, after: String, status: CarrierStatus, minBattery: Int): CarrierConnection!
//
// 起動時に、引数がスキーマにあること、型が列と合うこと、列がそのテーブルのものであることを検証する。
// 絞り込みは件数（totalCount）にも効く。
func Filter[T any](arg string, cond FilterCond[T]) ListOption {
	return func(l *listOpts) { l.filters = append(l.filters, filterDef{arg: arg, col: cond.col, op: cond.op}) }
}

// SortBy は列挙型の引数 arg で並び順を選ばせる。options のキーは列挙型の値と過不足なく一致させる。
// 引数が省略・null なら OrderBy の並び順を使う。主キーは自動で末尾に補う（カーソルは並び順ごとに別物になる）。
func SortBy(arg string, options map[string][]Order) ListOption {
	return func(l *listOpts) { l.sort = &sortDef{arg: arg, options: options} }
}

func newListOpts(opts []ListOption) listOpts {
	var o listOpts
	for _, f := range opts {
		f(&o)
	}
	return o
}

// OrderBy は並び順を指定する。主キーが含まれていなければ、末尾に自動で補う。
func OrderBy(o ...Order) ListOption { return func(l *listOpts) { l.order = o } }

// MaxFirst は first の上限（Config.MaxPageSize とは小さいほうが有効）。
func MaxFirst(n int) ListOption { return func(l *listOpts) { l.maxFirst = n } }

// DefaultFirst は first 省略時の件数。
func DefaultFirst(n int) ListOption { return func(l *listOpts) { l.defaultFirst = n } }

// sqlOrder は並び順を SQL 用に変換し、主キーを補う。
func (l listOpts) sqlOrder(t *tableDef) []sqlrepo.Order { return sqlOrder(l.order, t) }

func sqlOrder(order []Order, t *tableDef) []sqlrepo.Order {
	var out []sqlrepo.Order
	hasPK := false
	desc := false
	for _, o := range order {
		out = append(out, sqlrepo.Order{Column: o.n.column, Desc: o.desc})
		if o.n == t.pk || o.n.column == t.pk.column {
			hasPK = true
		}
		desc = o.desc
	}
	if !hasPK {
		out = append(out, sqlrepo.Order{Column: t.pk.column, Desc: desc})
	}
	return out
}

// ---- Query 直下 ----

type rootKind int

const (
	rootLookup rootKind = iota + 1
	rootList
	rootSource // RootValue・LookupFrom・ListFrom
)

type rootField struct {
	name  string
	kind  rootKind
	table *tableDef
	key   *node  // rootLookup: 検索する列
	arg   string // rootLookup・LookupFrom: 引数名
	list  listOpts
	src   *sourceDef // rootSource
}

// RootBindable は Query のフィールドに結び付けられるもの。
type RootBindable interface{ rootBinding() *rootField }

func (f *rootField) rootBinding() *rootField { return f }

// Lookup は引数 arg の値で、テーブル t の列 key を検索して 1 件返す（Nullable のフィールド専用）。
func Lookup[T any, K comparable](t *Table[T], key Column[T, K], arg string) RootBindable {
	return &rootField{kind: rootLookup, table: t.d, key: key.n, arg: arg}
}

// List はテーブル t の一覧を Connection 型で返す（Keyset ページング）。
func List[T any](t *Table[T], opts ...ListOption) RootBindable {
	return &rootField{kind: rootList, table: t.d, list: newListOpts(opts)}
}

// Root は Query 型の登録口。
type Root struct{ r *Registry }

// Query は Query 型の登録口を返す。
func (r *Registry) Query() *Root { return &Root{r: r} }

// Field は Query のフィールド name に解決方法を結び付ける。
func (q *Root) Field(name string, b RootBindable) {
	if _, dup := q.r.root[name]; dup {
		q.r.errorf("gqllite: Query.%s is bound twice", name)
		return
	}
	f := *b.rootBinding()
	f.name = name
	q.r.root[name] = &f
	q.r.rootSeq = append(q.r.rootSeq, name)
}

// ---- 起動時の検証 ----

type connShape struct {
	conn, edge, pageInfo string
	node                 string
}

// validate は登録内容とスキーマを照合する。問題はすべてまとめて返す。
func (r *Registry) validate() error {
	errs := append([]error(nil), r.errs...)
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	s := r.schema

	if s.Mutation != nil || s.Subscription != nil {
		add("gqllite: Mutation/Subscription are not supported (Query only)")
	}
	r.checkInputTypes(add)

	// 値の DAG：構築エラー・循環・depth
	state := map[*node]int{} // 0: 未訪問, 1: 訪問中, 2: 完了
	var visit func(n *node, path []string)
	visit = func(n *node, path []string) {
		switch state[n] {
		case 1:
			add("gqllite: dependency cycle: %s -> %s", strings.Join(path, " -> "), n)
			return
		case 2:
			return
		}
		state[n] = 1
		if n.err != nil {
			errs = append(errs, n.err)
		}
		d := 0
		n.hasArg = n.kind == nArg
		for _, in := range n.inputs {
			visit(in, append(path, n.String()))
			if in.hasArg {
				n.hasArg = true
			}
			if in.owner != n.owner {
				add("gqllite: %s: input %s belongs to %s, not %s", n, in, in.owner, n.owner)
			}
			if in.depth > d {
				d = in.depth
			}
		}
		if n.kind == nBatch {
			d++
		}
		if n.kind == nColumn {
			r.columns = append(r.columns, n)
		}
		if n.kind == nBatch {
			r.batches = append(r.batches, n.batch)
		}
		n.depth = d
		state[n] = 2
	}

	connTypes := map[string]bool{}
	usedSource := map[*objectDef]bool{}
	perms := map[string]bool{}
	tableObject := func(t *tableDef) string {
		if t.object == nil {
			add("gqllite: table %s is not bound to any GraphQL type (use Bind)", t.name)
			return ""
		}
		return t.object.gqlName
	}
	checkOrder := func(where string, l listOpts, t *tableDef) {
		for _, o := range l.order {
			if o.n.owner != t.goType {
				add("gqllite: %s: OrderBy column %s does not belong to table %s", where, o.n, t.name)
			}
			visit(o.n, nil)
		}
	}

	// Query
	for _, f := range s.Query.Fields {
		if strings.HasPrefix(f.Name, "__") {
			continue
		}
		rf := r.root[f.Name]
		if rf == nil {
			add("gqllite: Query.%s has no binding", f.Name)
			continue
		}
		if rf.kind == rootSource {
			r.checkRootSource(f, rf, usedSource, connTypes, add)
			continue
		}
		obj := tableObject(rf.table)
		switch rf.kind {
		case rootLookup:
			visit(rf.key, nil)
			if rf.key.owner != rf.table.goType {
				add("gqllite: Query.%s: lookup column %s does not belong to table %s", f.Name, rf.key, rf.table.name)
			}
			if f.Type.Elem != nil || f.Type.NonNull || f.Type.Name() != obj {
				add("gqllite: Query.%s: Lookup must return a nullable %s", f.Name, obj)
			}
			arg := f.Arguments.ForName(rf.arg)
			if arg == nil {
				add("gqllite: Query.%s has no argument %q", f.Name, rf.arg)
			}
			if k := rf.key.out.Kind(); k != reflect.String && k != reflect.Int64 && k != reflect.Int {
				add("gqllite: Query.%s: lookup key type %s is not supported (string or int64)", f.Name, rf.key.out)
			}
		case rootList:
			checkOrder("Query."+f.Name, rf.list, rf.table)
			r.checkListArgs("Query."+f.Name, f, rf.list, rf.table, visit, add)
			if shape, err := r.connection(f); err != nil {
				add("gqllite: Query.%s: %v", f.Name, err)
			} else {
				connTypes[shape.conn], connTypes[shape.edge], connTypes[shape.pageInfo] = true, true, true
				if shape.node != obj {
					add("gqllite: Query.%s: connection node type %s does not match %s", f.Name, shape.node, obj)
				}
			}
		}
	}
	for _, name := range r.rootSeq {
		if s.Query.Fields.ForName(name) == nil {
			add("gqllite: Query.%s is bound but not in the schema", name)
		}
	}

	// オブジェクト型
	names := make([]string, 0, len(r.objects))
	for n := range r.objects {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		od := r.objects[name]
		def := s.Types[name]
		if def == nil || def.Kind != ast.Object {
			add("gqllite: Bind(%q): no such object type in the schema", name)
			continue
		}
		if od.source() && !usedSource[od] {
			usedSource[od] = false
		}
		for _, f := range def.Fields {
			if strings.HasPrefix(f.Name, "__") {
				continue
			}
			fd := od.fields[f.Name]
			where := name + "." + f.Name
			if fd == nil {
				add("gqllite: %s has no binding", where)
				continue
			}
			if fd.role != "" && f.Type.NonNull {
				add("gqllite: %s: RequireRole is only allowed on nullable fields", where)
			}
			if fd.perm != "" {
				if f.Type.NonNull {
					add("gqllite: %s: RequirePermission is only allowed on nullable fields", where)
				}
				if r.permFn == nil {
					add("gqllite: %s: RequirePermission(%q) needs Registry.Permissions", where, fd.perm)
				}
				perms[fd.perm] = true
			}
			if fd.value != nil {
				visit(fd.value, nil)
				r.checkArgs(where, f, fd.value, add)
				if err := r.compatible(f.Type, fd.value.out); err != nil {
					add("gqllite: %s: %v", where, err)
				}
				continue
			}
			rel := fd.rel
			visit(rel.parentKey, nil)
			if rel.kind == relNested {
				r.checkNested(where, f, rel, add)
				if rel.obj != nil {
					usedSource[rel.obj] = true
				}
				continue
			}
			if rel.kind == relOneOf {
				r.checkOneOf(where, f, rel, visit, tableObject, add)
				continue
			}
			if rel.kind == relSource {
				r.checkRelSource(where, f, rel, usedSource, connTypes, add)
				continue
			}
			visit(rel.childKey, nil)
			if rel.parentKey.hasArg {
				add("gqllite: %s: relation keys cannot depend on arguments", where)
			}
			if rel.childKey.owner != rel.child.goType {
				add("gqllite: %s: key column %s does not belong to table %s", where, rel.childKey, rel.child.name)
			}
			child := tableObject(rel.child)
			switch rel.kind {
			case relBelongsTo:
				if f.Type.Elem != nil || f.Type.Name() != child {
					add("gqllite: %s: BelongsTo must return %s", where, child)
				}
				if rel.optional && f.Type.NonNull {
					add("gqllite: %s: BelongsToOpt must be nullable", where)
				}
				if len(f.Arguments) > 0 {
					add("gqllite: %s: arguments on BelongsTo are not supported", where)
				}
			case relHasMany:
				checkOrder(where, rel.list, rel.child)
				if f.Type.Elem != nil {
					if f.Type.Name() != child {
						add("gqllite: %s: HasMany list must contain %s", where, child)
					}
					if len(f.Arguments) > 0 {
						add("gqllite: %s: arguments on HasMany lists are not supported (use a Connection)", where)
					}
					continue
				}
				r.checkListArgs(where, f, rel.list, rel.child, visit, add)
				shape, err := r.connection(f)
				if err != nil {
					add("gqllite: %s: %v", where, err)
					continue
				}
				connTypes[shape.conn], connTypes[shape.edge], connTypes[shape.pageInfo] = true, true, true
				if shape.node != child {
					add("gqllite: %s: connection node type %s does not match %s", where, shape.node, child)
				}
			}
		}
		for _, fname := range od.order {
			if def.Fields.ForName(fname) == nil {
				add("gqllite: %s.%s is bound but not in the schema", name, fname)
			}
		}
	}

	for od, used := range usedSource {
		if !used {
			add("gqllite: BindSource(%q) is not reached by any Nested field or source", od.gqlName)
		}
	}
	r.perms = sortedKeys(perms)
	for _, d := range r.sources {
		if d.obj == nil {
			add("gqllite: %s is not used by any field", d)
		}
	}

	// 結び付けの無いオブジェクト型（Connection の補助型を除く）
	typeNames := make([]string, 0, len(s.Types))
	for n := range s.Types {
		typeNames = append(typeNames, n)
	}
	sort.Strings(typeNames)
	for _, n := range typeNames {
		def := s.Types[n]
		if def.Kind != ast.Object || def.BuiltIn || strings.HasPrefix(n, "__") || def == s.Query || connTypes[n] {
			continue
		}
		if r.objects[n] == nil {
			add("gqllite: object type %s has no Bind", n)
		}
	}
	for _, t := range r.tables {
		visit(t.pk, nil)
		if t.scope != nil {
			visit(t.scope, nil)
		}
		if t.object == nil {
			add("gqllite: table %s is not bound to any GraphQL type (use Bind)", t.name)
		}
		if t.policy != nil {
			visit(t.policyKey, nil)
			if t.policyKey.owner != t.goType || t.policyKey.kind != nColumn {
				add("gqllite: RestrictTable(%s): key %s is not a column of the table", t.name, t.policyKey)
			}
		}
	}
	r.checkParts(add)
	return errors.Join(errs...)
}

// checkArgs は値 v が使う引数（Arg）と、フィールド f の引数を照合する。
func (r *Registry) checkArgs(where string, f *ast.FieldDefinition, v *node, add func(string, ...any)) {
	used := map[string]bool{}
	seen := map[*node]bool{}
	var walk func(n *node)
	walk = func(n *node) {
		if seen[n] || !n.hasArg {
			return
		}
		seen[n] = true
		if n.kind == nArg {
			used[n.field] = true
			a := f.Arguments.ForName(n.field)
			if a == nil {
				add("gqllite: %s: Arg(%q) is not an argument of this field", where, n.field)
				return
			}
			if err := r.inputCompatible(a.Type, n.out); err != nil {
				add("gqllite: %s: argument %s: %v", where, n.field, err)
			}
		}
		for _, in := range n.inputs {
			walk(in)
		}
	}
	walk(v)
	for _, a := range f.Arguments {
		if !used[a.Name] {
			add("gqllite: %s: argument %s is not used by the binding (use gqllite.Arg)", where, a.Name)
		}
	}
}

// checkOneOf は OneOf のフィールドを検証する。
func (r *Registry) checkOneOf(where string, f *ast.FieldDefinition, rel *relation, visit func(*node, []string), tableObject func(*tableDef) string, add func(string, ...any)) {
	def := r.schema.Types[f.Type.Name()]
	if f.Type.Elem != nil || def == nil || (def.Kind != ast.Union && def.Kind != ast.Interface) {
		add("gqllite: %s: OneOf must return a union or an interface (not a list)", where)
		return
	}
	if len(f.Arguments) > 0 {
		add("gqllite: %s: arguments on OneOf are not supported", where)
	}
	if len(rel.variants) == 0 {
		add("gqllite: %s: OneOf has no variants", where)
	}
	if rel.parentKey.hasArg {
		add("gqllite: %s: relation keys cannot depend on arguments", where)
	}
	possible := map[string]bool{}
	for _, t := range r.schema.GetPossibleTypes(def) {
		possible[t.Name] = true
	}
	tags := map[string]bool{}
	for _, v := range rel.variants {
		visit(v.parentKey, nil)
		visit(v.childKey, nil)
		if v.parentKey.hasArg {
			add("gqllite: %s: relation keys cannot depend on arguments", where)
		}
		if tags[v.tag] {
			add("gqllite: %s: OneOf has two variants for %q", where, v.tag)
		}
		tags[v.tag] = true
		if v.childKey.owner != v.child.goType {
			add("gqllite: %s: key column %s does not belong to table %s", where, v.childKey, v.child.name)
		}
		if obj := tableObject(v.child); obj != "" && !possible[obj] {
			add("gqllite: %s: variant %q returns %s, which is not a possible type of %s", where, v.tag, obj, def.Name)
		}
	}
}

// checkNested は Nested・NestedOpt・NestedList のフィールドを検証する。
func (r *Registry) checkNested(where string, f *ast.FieldDefinition, rel *relation, add func(string, ...any)) {
	for _, o := range r.objects {
		if o.source() && o.goType == rel.childType {
			rel.obj = o
		}
	}
	if rel.obj == nil {
		add("gqllite: %s: no BindSource for Go type %s", where, rel.childType)
		return
	}
	if rel.parentKey.hasArg {
		add("gqllite: %s: Nested values cannot depend on arguments", where)
	}
	if len(f.Arguments) > 0 {
		add("gqllite: %s: arguments on Nested fields are not supported", where)
	}
	if f.Type.Name() != rel.obj.gqlName {
		add("gqllite: %s: Nested value of %s must return %s", where, rel.childType, rel.obj.gqlName)
	}
	switch rel.mode {
	case nestedList:
		if f.Type.Elem == nil {
			add("gqllite: %s: NestedList must return a list of %s", where, rel.obj.gqlName)
		}
	case nestedOpt:
		if f.Type.Elem != nil || f.Type.NonNull {
			add("gqllite: %s: NestedOpt may have no result; the field must be a nullable %s", where, rel.obj.gqlName)
		}
	default:
		if f.Type.Elem != nil {
			add("gqllite: %s: Nested must return %s (use NestedList for lists)", where, rel.obj.gqlName)
		}
	}
}

// checkListArgs は Connection のフィールドの引数（first・after 以外）と、Filter・SortBy の登録を照合する。
func (r *Registry) checkListArgs(where string, f *ast.FieldDefinition, l listOpts, t *tableDef, visit func(*node, []string), add func(string, ...any)) {
	bound := map[string]bool{"first": true, "after": true}
	checkCol := func(what string, n *node) bool {
		visit(n, nil)
		if n.owner != t.goType {
			add("gqllite: %s: %s column %s does not belong to table %s", where, what, n, t.name)
			return false
		}
		return true
	}
	for _, fd := range l.filters {
		if bound[fd.arg] {
			add("gqllite: %s: argument %s is bound twice", where, fd.arg)
		}
		bound[fd.arg] = true
		a := f.Arguments.ForName(fd.arg)
		if a == nil {
			add("gqllite: %s: Filter(%q) is not an argument of this field", where, fd.arg)
			continue
		}
		if !checkCol("Filter", fd.col) {
			continue
		}
		col := fd.col.out
		if col.Kind() == reflect.Pointer {
			col = col.Elem()
		}
		at := a.Type
		switch fd.op {
		case sqlrepo.OpIn:
			if at.Elem == nil || !at.Elem.NonNull {
				add("gqllite: %s: In(%s) needs a list argument of non-null values ([X!]), got %s", where, fd.col, at)
				continue
			}
			at = at.Elem
		case sqlrepo.OpContains:
			if at.Name() != "String" || at.Elem != nil {
				add("gqllite: %s: Contains needs a String argument, got %s", where, at)
				continue
			}
		default:
			if at.Elem != nil {
				add("gqllite: %s: argument %s must not be a list (use In)", where, fd.arg)
				continue
			}
		}
		if err := r.inputCompatible(&ast.Type{NamedType: at.Name(), NonNull: true}, col); err != nil {
			add("gqllite: %s: Filter(%q) on %s: %v", where, fd.arg, fd.col, err)
		}
	}
	if s := l.sort; s != nil {
		if bound[s.arg] {
			add("gqllite: %s: argument %s is bound twice", where, s.arg)
		}
		bound[s.arg] = true
		a := f.Arguments.ForName(s.arg)
		var def *ast.Definition
		if a != nil {
			def = r.schema.Types[a.Type.Name()]
		}
		switch {
		case a == nil:
			add("gqllite: %s: SortBy(%q) is not an argument of this field", where, s.arg)
		case a.Type.Elem != nil || def == nil || def.Kind != ast.Enum:
			add("gqllite: %s: SortBy(%q) needs an enum argument, got %s", where, s.arg, a.Type)
		default:
			for _, ev := range def.EnumValues {
				if _, ok := s.options[ev.Name]; !ok {
					add("gqllite: %s: SortBy(%q) has no order for %s.%s", where, s.arg, def.Name, ev.Name)
				}
			}
			keys := make([]string, 0, len(s.options))
			for k := range s.options {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if def.EnumValues.ForName(k) == nil {
					add("gqllite: %s: SortBy(%q): %s is not a value of %s", where, s.arg, k, def.Name)
				}
				if len(s.options[k]) == 0 {
					add("gqllite: %s: SortBy(%q): %s has no columns", where, s.arg, k)
				}
				for _, o := range s.options[k] {
					checkCol("SortBy", o.n)
				}
			}
		}
	}
	for _, a := range f.Arguments {
		if !bound[a.Name] {
			add("gqllite: %s: argument %s is not bound (use gqllite.Filter or gqllite.SortBy)", where, a.Name)
		}
	}
}

// connection は Connection 型の形を検証する。
func (r *Registry) connection(f *ast.FieldDefinition) (connShape, error) {
	s := r.schema
	var shape connShape
	if f.Type.Elem != nil || !f.Type.NonNull {
		return shape, fmt.Errorf("must return a non-null Connection type")
	}
	if a := f.Arguments.ForName("first"); a == nil || a.Type.Name() != "Int" {
		return shape, fmt.Errorf("a Connection field needs a `first: Int` argument")
	}
	if a := f.Arguments.ForName("after"); a == nil || a.Type.Name() != "String" {
		return shape, fmt.Errorf("a Connection field needs an `after: String` argument")
	}
	conn := s.Types[f.Type.Name()]
	if conn == nil || conn.Kind != ast.Object {
		return shape, fmt.Errorf("%s is not an object type", f.Type.Name())
	}
	shape.conn = conn.Name
	setNode := func(name string) error {
		if shape.node != "" && shape.node != name {
			return fmt.Errorf("%s: edges and nodes have different node types", conn.Name)
		}
		shape.node = name
		return nil
	}
	for _, cf := range conn.Fields {
		switch cf.Name {
		case "__typename":
		case "edges":
			edge := s.Types[cf.Type.Name()]
			if edge == nil || cf.Type.Elem == nil {
				return shape, fmt.Errorf("%s.edges must be a list of edges", conn.Name)
			}
			shape.edge = edge.Name
			for _, ef := range edge.Fields {
				switch ef.Name {
				case "__typename":
				case "cursor":
					if ef.Type.Name() != "String" || !ef.Type.NonNull {
						return shape, fmt.Errorf("%s.cursor must be String!", edge.Name)
					}
				case "node":
					if err := setNode(ef.Type.Name()); err != nil {
						return shape, err
					}
				default:
					return shape, fmt.Errorf("unsupported edge field %s.%s", edge.Name, ef.Name)
				}
			}
		case "nodes":
			if cf.Type.Elem == nil {
				return shape, fmt.Errorf("%s.nodes must be a list", conn.Name)
			}
			if err := setNode(cf.Type.Name()); err != nil {
				return shape, err
			}
		case "pageInfo":
			pi := s.Types[cf.Type.Name()]
			shape.pageInfo = pi.Name
			for _, pf := range pi.Fields {
				switch pf.Name {
				case "__typename", "hasNextPage", "endCursor":
				default:
					return shape, fmt.Errorf("unsupported PageInfo field %s", pf.Name)
				}
			}
		case "totalCount":
			if cf.Type.Name() != "Int" {
				return shape, fmt.Errorf("%s.totalCount must be Int", conn.Name)
			}
		default:
			return shape, fmt.Errorf("unsupported Connection field %s.%s", conn.Name, cf.Name)
		}
	}
	if shape.node == "" {
		return shape, fmt.Errorf("%s has neither edges nor nodes", conn.Name)
	}
	return shape, nil
}

// compatible は GraphQL の型と Go の型 rt の対応を検証する（設計書 §11.4）。
//
// リスト型（[T]・[T!]・[T]!・[T!]!、入れ子も可）には Go の slice・array を対応させ、要素の型を再帰的に照合する。
// Nullable の位置は nil になりうる型（Maybe・ポインタ・slice）でよい。nil の slice は null、空の slice は [] になる。
func (r *Registry) compatible(t *ast.Type, rt reflect.Type) error {
	if elem, ok := maybeElem(rt); ok {
		if t.NonNull {
			return fmt.Errorf("%s may have no result; bind it to a nullable field or wrap it with Must", rt)
		}
		rt = elem
	}
	if rt.Kind() == reflect.Pointer {
		if t.NonNull {
			return fmt.Errorf("%s may be nil but the field is non-null", rt)
		}
		rt = rt.Elem()
	}
	if t.Elem != nil {
		if rt.Kind() != reflect.Slice && rt.Kind() != reflect.Array {
			return fmt.Errorf("Go type %s cannot be returned as a list %s (use a slice)", rt, t)
		}
		if err := r.compatible(t.Elem, rt.Elem()); err != nil {
			return fmt.Errorf("list element: %w", err)
		}
		return nil
	}
	if rt.Kind() == reflect.Slice && rt.Elem().Kind() != reflect.Uint8 {
		return fmt.Errorf("Go type %s is a slice but %s is not a list", rt, t)
	}
	name := t.Name()
	def := r.schema.Types[name]
	if def == nil || !def.IsLeafType() {
		return fmt.Errorf("%s is not a scalar or enum", name)
	}
	k := rt.Kind()
	ok := false
	switch name {
	case "String":
		ok = k == reflect.String
	case "Int":
		ok = k >= reflect.Int && k <= reflect.Int64
	case "Float":
		ok = k == reflect.Float32 || k == reflect.Float64
	case "Boolean":
		ok = k == reflect.Bool
	case "ID":
		ok = k == reflect.String || (k >= reflect.Int && k <= reflect.Int64)
	default:
		if def.Kind == ast.Enum {
			ok = k == reflect.String
		} else if _, has := r.scalars[name]; has {
			ok = true
			if name == "DateTime" {
				ok = rt == timeType
			}
		} else {
			return fmt.Errorf("custom scalar %s has no serializer (Registry.Scalar)", name)
		}
	}
	if !ok {
		return fmt.Errorf("Go type %s cannot be returned as %s", rt, name)
	}
	return nil
}

// checkParts は Part の名前が、その型の値を返すすべての取得元の SourceParts に宣言されていることを検証する。
func (r *Registry) checkParts(add func(string, ...any)) {
	for _, od := range r.objects {
		if od.goType == nil {
			continue
		}
		used := map[string]string{} // 部分 → フィールド
		seen := map[*node]bool{}
		var walk func(field string, n *node)
		walk = func(field string, n *node) {
			if n == nil || seen[n] {
				return
			}
			seen[n] = true
			if n.part != "" && n.owner == od.goType {
				used[n.part] = field
			}
			for _, in := range n.inputs {
				walk(field, in)
			}
		}
		for _, name := range od.order {
			f := od.fields[name]
			walk(od.gqlName+"."+name, f.value)
			if f.rel != nil {
				walk(od.gqlName+"."+name, f.rel.parentKey)
			}
		}
		if len(used) == 0 {
			continue
		}
		parts := make([]string, 0, len(used))
		for p := range used {
			parts = append(parts, p)
		}
		sort.Strings(parts)
		for _, d := range r.sources {
			if d.goType != od.goType {
				continue
			}
			for _, p := range parts {
				switch {
				case d.parts == nil:
					add("gqllite: %s: Part(%q) is used, but %s declares no parts (use gqllite.SourceParts)", used[p], p, d)
				case !d.parts[p]:
					add("gqllite: %s: Part(%q) is not declared by %s (SourceParts)", used[p], p, d)
				}
			}
		}
	}
}
