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
	schema  *ast.Schema
	tables  []*tableDef
	objects map[string]*objectDef // GraphQL の型名 → 定義
	root    map[string]*rootField
	rootSeq []string
	scalars map[string]func(any) (any, error)
	errs    []error
	columns []*node     // validate で集めた、使われているすべての列
	batches []*batchDef // validate で集めた、使われているすべての Batch / LoadEach
}

// NewRegistry は公開スキーマ（SDL）を読み込む。スキーマには gqllite 独自のディレクティブを書かない。
func NewRegistry(sdl string) (*Registry, error) {
	schema, err := gqlparser.LoadSchema(&ast.Source{Name: "schema.graphqls", Input: sdl})
	if err != nil {
		return nil, fmt.Errorf("gqllite: load schema: %w", err)
	}
	r := &Registry{
		schema:  schema,
		objects: map[string]*objectDef{},
		root:    map[string]*rootField{},
		scalars: map[string]func(any) (any, error){},
	}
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
	table   *tableDef
	fields  map[string]*fieldDef
	order   []string
}

type fieldDef struct {
	name  string
	value *node
	rel   *relation
	role  string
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
)

type relation struct {
	kind      relKind
	optional  bool  // BelongsToOpt（親のキーが *K）
	parentKey *node // 親の値
	child     *tableDef
	childKey  *node // 子の列（BelongsTo: 参照先のキー / HasMany: 外部キー）
	list      listOpts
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

// ListOption は一覧（Connection・リスト）の設定。
type ListOption func(*listOpts)

type listOpts struct {
	order        []Order
	maxFirst     int
	defaultFirst int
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
func (l listOpts) sqlOrder(t *tableDef) []sqlrepo.Order {
	var out []sqlrepo.Order
	hasPK := false
	desc := false
	for _, o := range l.order {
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
)

type rootField struct {
	name  string
	kind  rootKind
	table *tableDef
	key   *node  // rootLookup: 検索する列
	arg   string // rootLookup: 引数名
	list  listOpts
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
	}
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

// inputCompatible は引数の GraphQL の型と、Arg の Go の型 rt の対応を検証する。
func (r *Registry) inputCompatible(t *ast.Type, rt reflect.Type) error {
	if t.Elem != nil {
		return fmt.Errorf("list arguments are not supported")
	}
	if !t.NonNull {
		if rt.Kind() != reflect.Pointer {
			return fmt.Errorf("the argument is nullable, so use a pointer type instead of %s", rt)
		}
		rt = rt.Elem()
	} else if rt.Kind() == reflect.Pointer {
		return fmt.Errorf("the argument is non-null; use %s instead of %s", rt.Elem(), rt)
	}
	k := rt.Kind()
	ok := false
	switch t.Name() {
	case "Int":
		ok = k >= reflect.Int && k <= reflect.Int64
	case "Float":
		ok = k == reflect.Float32 || k == reflect.Float64
	case "String":
		ok = k == reflect.String
	case "ID":
		ok = k == reflect.String || (k >= reflect.Int && k <= reflect.Int64)
	case "Boolean":
		ok = k == reflect.Bool
	default:
		if def := r.schema.Types[t.Name()]; def != nil && def.Kind == ast.Enum {
			ok = k == reflect.String
			break
		}
		return fmt.Errorf("argument type %s is not supported (Int, Float, String, ID, Boolean, enum)", t.Name())
	}
	if !ok {
		return fmt.Errorf("Go type %s cannot receive %s", rt, t.Name())
	}
	return nil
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
	if len(f.Arguments) != 2 {
		return shape, fmt.Errorf("a Connection field takes only first and after")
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
func (r *Registry) compatible(t *ast.Type, rt reflect.Type) error {
	if t.Elem != nil {
		return fmt.Errorf("list-typed value fields are not supported")
	}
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
