package gqllite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aq35/gqllite-lab/gqllite/scope"
)

// ---- 型付きの値（Value）----
//
// Value[T, V] は「型 T のオブジェクト 1 件につき、型 V の値が 1 つ決まる」ことを表す。
// 列（Col）・計算（DeriveN / DeriveRow）・一括取得（Batch）・Must を同じ型で扱う。
// 型パラメータを使ったメソッド（bindingFor(*T) など）で、別のテーブル型の値との取り違えをコンパイル時に防ぐ。

// Bindable は Object[T].Field に結び付けられるもの（値かリレーション）。
type Bindable[T any] interface {
	bindingFor(*T) binding
}

// Input は計算の入力として宣言できるもの。
type Input[T any] interface {
	inputFor(*T) *node
}

// Value は型 T のオブジェクトに対する型 V の値。
type Value[T, V any] interface {
	Bindable[T]
	Input[T]
	valueNode() *node
	valueType(*V)
}

type binding struct {
	value *node
	rel   *relation
}

type nodeKind int

const (
	nColumn nodeKind = iota + 1
	nDerive
	nBatch
	nArg   // フィールドの引数（計画のときに nConst に置き換える）
	nConst // 引数の値を埋め込んだ定数（計画ごとに作る）
	nSelf  // 取得元がカスタムのオブジェクト（BindSource）の値そのもの
)

// node は Value の型を消した内部表現。登録後は変更しない。
type node struct {
	id    int64
	kind  nodeKind
	name  string
	owner reflect.Type // T
	out   reflect.Type // V
	err   error        // 構築時のエラー（起動時にまとめて報告する）

	column string                 // nColumn: 列名（db タグ）
	field  string                 // nColumn: Go のフィールド名
	decode func(any) (any, error) // nColumn: ドライバの値 → V

	inputs []*node                  // nDerive: 入力 / nBatch: [キー]
	fn     func([]any) (any, error) // nDerive

	batch *batchDef // nBatch

	constVal any // nConst

	part string // Part: 取得元の語彙での「部分」の名前（その部分を取得した行でだけ読める）

	depth  int  // 起動時に計算: 列=0, 計算=入力の最大, Batch=キー+1
	hasArg bool // 起動時に計算: 推移的に nArg に依存するか
}

var nodeSeq atomic.Int64

func newNode[T, V any](kind nodeKind, name string) *node {
	return &node{id: nodeSeq.Add(1), kind: kind, name: name, owner: typeOf[T](), out: typeOf[V]()}
}

func typeOf[X any]() reflect.Type { return reflect.TypeOf((*X)(nil)).Elem() }

func (n *node) String() string {
	if n.name != "" {
		return n.name
	}
	return fmt.Sprintf("value#%d", n.id)
}

// valueImpl は Value の共通実装。
type valueImpl[T, V any] struct{ n *node }

func (v valueImpl[T, V]) bindingFor(*T) binding { return binding{value: v.n} }
func (v valueImpl[T, V]) inputFor(*T) *node     { return v.n }
func (v valueImpl[T, V]) valueNode() *node      { return v.n }
func (v valueImpl[T, V]) valueType(*V)          {}

// Named は診断メッセージ用の名前を付ける（計画やエラーには影響しない）。
func Named[T, V any](name string, v Value[T, V]) Value[T, V] {
	v.valueNode().name = name
	return v
}

// ---- 列 ----

// Column は DB の列を表す値。列名は構造体フィールドの db タグから読む。
type Column[T, V any] struct{ valueImpl[T, V] }

// Col は構造体フィールドのセレクタから列トークンを作る。
//
//	carrierBattery := gqllite.Col(func(c *domain.Carrier) *int { return &c.Battery })
//
// セレクタは T のゼロ値に対して 1 回だけ呼ばれ、返ったポインタの位置と型からフィールドを特定する。
// フィールド以外を指していたり、db タグが無かったりした場合は、起動時（gqllite.New）にエラーになる。
func Col[T, V any](sel func(*T) *V) Column[T, V] {
	n := newNode[T, V](nColumn, "")
	n.field, n.column, n.err = resolveColumn(sel)
	n.name = n.owner.Name() + "." + n.field
	if n.err == nil {
		n.decode, n.err = decoderFor(n.out)
		if n.err != nil {
			n.err = fmt.Errorf("%s: %w", n.name, n.err)
		}
	}
	return Column[T, V]{valueImpl[T, V]{n}}
}

// Asc / Desc は並び順の指定を作る。
func (c Column[T, V]) Asc() Order  { return Order{n: c.n} }
func (c Column[T, V]) Desc() Order { return Order{n: c.n, desc: true} }

// Order は並び順の 1 列。
type Order struct {
	n    *node
	desc bool
}

func resolveColumn[T, V any](sel func(*T) *V) (field, column string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("gqllite: column selector for %s panicked: %v", typeOf[T](), r)
		}
	}()
	if typeOf[T]().Kind() != reflect.Struct {
		return "", "", fmt.Errorf("gqllite: Col: %s is not a struct", typeOf[T]())
	}
	p := new(T)
	got := sel(p)
	if got == nil {
		return "", "", fmt.Errorf("gqllite: Col on %s: selector returned nil", typeOf[T]())
	}
	addr := reflect.ValueOf(got).Pointer()
	want := typeOf[V]()
	var walk func(v reflect.Value) (string, string, bool)
	walk = func(v reflect.Value) (string, string, bool) {
		for i := 0; i < v.NumField(); i++ {
			f, sf := v.Field(i), v.Type().Field(i)
			// 埋め込み構造体と先頭フィールドは同じアドレスなので、型も一致することを条件にする
			if f.CanAddr() && f.Addr().Pointer() == addr && f.Type() == want {
				return sf.Name, sf.Tag.Get("db"), true
			}
			if sf.Anonymous && f.Kind() == reflect.Struct {
				if name, tag, ok := walk(f); ok {
					return name, tag, true
				}
			}
		}
		return "", "", false
	}
	name, tag, ok := walk(reflect.ValueOf(p).Elem())
	if !ok {
		return "", "", fmt.Errorf("gqllite: Col on %s: selector does not return the address of a struct field", typeOf[T]())
	}
	if tag == "" || tag == "-" {
		return name, "", fmt.Errorf("gqllite: %s.%s has no db tag", typeOf[T]().Name(), name)
	}
	return name, tag, nil
}

// dbColumns は構造体（埋め込みを含む）の db タグの一覧（許可リスト）を返す。
func dbColumns(t reflect.Type) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			sf := t.Field(i)
			if sf.Anonymous && sf.Type.Kind() == reflect.Struct {
				walk(sf.Type)
				continue
			}
			tag := sf.Tag.Get("db")
			if tag != "" && tag != "-" && !seen[tag] {
				seen[tag] = true
				out = append(out, tag)
			}
		}
	}
	walk(t)
	return out
}

// ---- ドライバの値 → V の変換 ----

var timeType = reflect.TypeOf(time.Time{})

// errUnexpectedNull は NULL を受け付けない型の列が NULL だったときのエラー。
var errUnexpectedNull = errors.New("unexpected NULL")

func decoderFor(rt reflect.Type) (func(any) (any, error), error) {
	if rt.Kind() == reflect.Pointer {
		inner, err := decoderFor(rt.Elem())
		if err != nil {
			return nil, err
		}
		return func(v any) (any, error) {
			if v == nil {
				return reflect.Zero(rt).Interface(), nil
			}
			x, err := inner(v)
			if err != nil {
				return nil, err
			}
			p := reflect.New(rt.Elem())
			p.Elem().Set(reflect.ValueOf(x))
			return p.Interface(), nil
		}, nil
	}
	if rt == timeType {
		return func(v any) (any, error) {
			switch x := v.(type) {
			case nil:
				return nil, errUnexpectedNull
			case time.Time:
				return x, nil
			case []byte:
				return parseTime(string(x))
			case string:
				return parseTime(x)
			}
			return nil, fmt.Errorf("cannot convert %T to time.Time", v)
		}, nil
	}
	switch rt.Kind() {
	case reflect.String:
		return func(v any) (any, error) {
			switch x := v.(type) {
			case nil:
				return nil, errUnexpectedNull
			case string:
				return reflect.ValueOf(x).Convert(rt).Interface(), nil
			case []byte:
				return reflect.ValueOf(string(x)).Convert(rt).Interface(), nil
			case int64:
				return reflect.ValueOf(strconv.FormatInt(x, 10)).Convert(rt).Interface(), nil
			}
			return nil, fmt.Errorf("cannot convert %T to %s", v, rt)
		}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return func(v any) (any, error) {
			if v == nil {
				return nil, errUnexpectedNull
			}
			n, err := toInt64(v)
			if err != nil {
				return nil, err
			}
			z := reflect.New(rt).Elem()
			if z.OverflowInt(n) {
				return nil, fmt.Errorf("%d overflows %s", n, rt)
			}
			z.SetInt(n)
			return z.Interface(), nil
		}, nil
	case reflect.Float32, reflect.Float64:
		return func(v any) (any, error) {
			if v == nil {
				return nil, errUnexpectedNull
			}
			f, err := toFloat(v)
			if err != nil {
				return nil, err
			}
			return reflect.ValueOf(f).Convert(rt).Interface(), nil
		}, nil
	case reflect.Bool:
		return func(v any) (any, error) {
			switch x := v.(type) {
			case nil:
				return nil, errUnexpectedNull
			case bool:
				return reflect.ValueOf(x).Convert(rt).Interface(), nil
			}
			n, err := toInt64(v)
			if err != nil {
				return nil, err
			}
			return reflect.ValueOf(n != 0).Convert(rt).Interface(), nil
		}, nil
	}
	return nil, fmt.Errorf("unsupported column type %s", rt)
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02 15:04:05.999999", time.RFC3339Nano, "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q", s)
}

// ---- 引数 ----

// Arg はフィールドの引数 name の値。計算や Batch のキーの入力に使える。
//
//	distance := gqllite.Derive4(carrierLat, carrierLng,
//	    gqllite.Arg[domain.Carrier, float64]("lat"), gqllite.Arg[domain.Carrier, float64]("lng"), geo.DistanceKm)
//	c.Field("distanceKm", distance) // スキーマ: distanceKm(lat: Float!, lng: Float!): Float!
//
// 起動時に、結び付けたフィールドにその引数があり、型が合うこと（Nullable の引数はポインタ型）を検証する。
// 同じフィールドでも引数の値が違えば別の値として計算し、Batch のキーにも引数の値が入る。
func Arg[T, V any](name string) Value[T, V] {
	n := newNode[T, V](nArg, "$"+name)
	n.field = name // 引数名
	n.decode, n.err = inputDecoderFor(n.out)
	if n.err != nil {
		n.err = fmt.Errorf("gqllite: Arg(%q): %w", name, n.err)
	}
	return valueImpl[T, V]{n}
}

// ---- 取得元がカスタムのオブジェクト ----

// Self は BindSource で結び付けたオブジェクトの値そのもの（型 T の Go の値）。Derive の入力に使う。
func Self[T any]() Value[T, T] {
	return valueImpl[T, T]{newNode[T, T](nSelf, "self:"+typeOf[T]().String())}
}

// Prop は BindSource のオブジェクトの値から、フィールドの値を取り出す（Derive1(Self[T](), fn) と同じ）。
//
//	w := gqllite.BindSource[weather.Report](r, "Weather")
//	w.Field("windKph", gqllite.Prop(func(r weather.Report) float64 { return r.WindKph }))
func Prop[T, V any](fn func(T) V) Value[T, V] {
	return Derive1(Self[T](), fn)
}

// Part は取得元が部分取得できる値の一部（取得元の語彙での名前 part）を読む Prop。
//
//	d.Field("serialNumber", gqllite.Part(fleet.PartSerial, func(d fleet.Drone) string { return d.SerialNumber }))
//
// 選ばれたフィールド・計算・Batch のキー・リレーションのキーが（推移的に）使う Part の名前の集合が、
// 取得元の ItemRequest.Fields・PageRequest.Fields に渡る（GraphQL のフィールド名・エイリアスは渡さない）。
// 取得元は取得した部分を BatchResult.Fetched・Page.Fetched で返す（nil なら全部を取得した）。
// 取得していない部分を読もうとすると、ゼロ値で計算せずにそのフィールドのエラー（INTERNAL）にする。
// 取得元は SourceParts で部分の名前を宣言しておく（宣言に無い名前は起動時にエラー）。
func Part[T, V any](part string, fn func(T) V) Value[T, V] {
	v := Derive1(Self[T](), fn)
	v.valueNode().part = part
	v.valueNode().name = typeOf[T]().Name() + "." + part
	return v
}

// ---- 計算（純粋関数）----

func derive[T, R any](kind string, inputs []*node, fn func([]any) (any, error)) Value[T, R] {
	n := newNode[T, R](nDerive, "")
	n.inputs, n.fn = inputs, fn
	_ = kind
	return valueImpl[T, R]{n}
}

// Derive1 は 1 つの値から計算する。fn は入力の値だけを受け取る純粋関数にする。
func Derive1[T, A, R any](a Value[T, A], fn func(A) R) Value[T, R] {
	return derive[T, R]("Derive1", []*node{a.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A)), nil
	})
}

// Derive2 は 2 つの値から計算する。
func Derive2[T, A, B, R any](a Value[T, A], b Value[T, B], fn func(A, B) R) Value[T, R] {
	return derive[T, R]("Derive2", []*node{a.valueNode(), b.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A), x[1].(B)), nil
	})
}

// Derive3 は 3 つの値から計算する。
func Derive3[T, A, B, C, R any](a Value[T, A], b Value[T, B], c Value[T, C], fn func(A, B, C) R) Value[T, R] {
	return derive[T, R]("Derive3", []*node{a.valueNode(), b.valueNode(), c.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A), x[1].(B), x[2].(C)), nil
	})
}

// Derive4 は 4 つの値から計算する。
func Derive4[T, A, B, C, D, R any](a Value[T, A], b Value[T, B], c Value[T, C], d Value[T, D], fn func(A, B, C, D) R) Value[T, R] {
	return derive[T, R]("Derive4", []*node{a.valueNode(), b.valueNode(), c.valueNode(), d.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A), x[1].(B), x[2].(C), x[3].(D)), nil
	})
}

// Derive1E は Derive1 の error を返せる版。
func Derive1E[T, A, R any](a Value[T, A], fn func(A) (R, error)) Value[T, R] {
	return derive[T, R]("Derive1E", []*node{a.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A))
	})
}

// Derive2E は Derive2 の error を返せる版。
func Derive2E[T, A, B, R any](a Value[T, A], b Value[T, B], fn func(A, B) (R, error)) Value[T, R] {
	return derive[T, R]("Derive2E", []*node{a.valueNode(), b.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A), x[1].(B))
	})
}

// Derive3E は Derive3 の error を返せる版。
func Derive3E[T, A, B, C, R any](a Value[T, A], b Value[T, B], c Value[T, C], fn func(A, B, C) (R, error)) Value[T, R] {
	return derive[T, R]("Derive3E", []*node{a.valueNode(), b.valueNode(), c.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A), x[1].(B), x[2].(C))
	})
}

// Derive4E は Derive4 の error を返せる版。
func Derive4E[T, A, B, C, D, R any](a Value[T, A], b Value[T, B], c Value[T, C], d Value[T, D], fn func(A, B, C, D) (R, error)) Value[T, R] {
	return derive[T, R]("Derive4E", []*node{a.valueNode(), b.valueNode(), c.valueNode(), d.valueNode()}, func(x []any) (any, error) {
		return fn(x[0].(A), x[1].(B), x[2].(C), x[3].(D))
	})
}

// ---- Row[T]（入力が 5 個以上の計算）----

// ErrUndeclaredInput は DeriveRow の requires で宣言していない入力を読んだときのエラー。
var ErrUndeclaredInput = errors.New("input is not declared in DeriveRow requires")

// Row は DeriveRow に渡される、宣言した入力だけを持つ読み取り専用のビュー。
type Row[T any] struct {
	vals map[*node]any
}

// Get は宣言済みの入力の値を返す。宣言していない入力ならゼロ値ではなく ErrUndeclaredInput を返す。
func Get[T, V any](r Row[T], v Value[T, V]) (V, error) {
	var zero V
	x, ok := r.vals[v.valueNode()]
	if !ok {
		return zero, &internalError{code: CodeUndeclaredInput, err: fmt.Errorf("%w: %s", ErrUndeclaredInput, v.valueNode())}
	}
	return x.(V), nil
}

// DeriveRow は requires で宣言した入力から計算する。fn の中では Get で宣言済みの入力だけを読める。
func DeriveRow[T, R any](requires []Input[T], fn func(Row[T]) (R, error)) Value[T, R] {
	inputs := make([]*node, len(requires))
	for i, in := range requires {
		inputs[i] = in.inputFor(nil)
	}
	return derive[T, R]("DeriveRow", inputs, func(x []any) (any, error) {
		vals := make(map[*node]any, len(inputs))
		for i, n := range inputs {
			vals[n] = x[i]
		}
		return fn(Row[T]{vals: vals})
	})
}

// ---- 型付きの入力構造体 ----

// DeriveStruct は宣言した入力を構造体 In に詰めて fn に渡す計算。入力が多いときに DeriveRow の代わりに使う。
//
//	type dispatchIn struct {
//	    Status  domain.Status // 列の入力は、フィールド名を列の Go のフィールド名と同じにする
//	    Battery int
//	    ETA     gqllite.Maybe[time.Time] `gqllite:"eta"` // 列以外の入力は順番で対応する（タグは説明用）
//	}
//	v := gqllite.DeriveStruct(func(in dispatchIn) (bool, error) { ... }, carrierStatus, carrierBattery, arrival)
//
// fn は In のフィールドしか読めないので、宣言していない入力へのアクセスはコンパイルエラーになる（DeriveRow の Get は実行時エラー）。
// In のフィールドの数・順番・型と入力の対応、列の入力の名前の一致は、起動時に検証する。
func DeriveStruct[T, In, R any](fn func(In) (R, error), inputs ...Input[T]) Value[T, R] {
	nodes := make([]*node, len(inputs))
	for i, in := range inputs {
		nodes[i] = in.inputFor(nil)
	}
	it := typeOf[In]()
	v := derive[T, R]("DeriveStruct", nodes, func(x []any) (any, error) {
		in := reflect.New(it).Elem()
		for i, val := range x {
			if val != nil {
				in.Field(i).Set(reflect.ValueOf(val))
			}
		}
		return fn(in.Interface().(In))
	})
	v.valueNode().err = checkInputStruct(it, nodes)
	return v
}

func checkInputStruct(it reflect.Type, nodes []*node) error {
	if it.Kind() != reflect.Struct {
		return fmt.Errorf("gqllite: DeriveStruct: %s is not a struct", it)
	}
	if it.NumField() != len(nodes) {
		return fmt.Errorf("gqllite: DeriveStruct: %s has %d fields but %d inputs are declared", it, it.NumField(), len(nodes))
	}
	for i, n := range nodes {
		f := it.Field(i)
		if !f.IsExported() {
			return fmt.Errorf("gqllite: DeriveStruct: %s.%s must be exported", it, f.Name)
		}
		if f.Type != n.out {
			return fmt.Errorf("gqllite: DeriveStruct: %s.%s is %s but input %d (%s) is %s", it, f.Name, f.Type, i+1, n, n.out)
		}
		if n.kind == nColumn {
			name := f.Name
			if tag := f.Tag.Get("gqllite"); tag != "" {
				name = tag
			}
			if name != n.field {
				return fmt.Errorf("gqllite: DeriveStruct: %s.%s receives column %s; name the field %s (or tag it `gqllite:\"%s\"`)", it, f.Name, n, n.field, n.field)
			}
		}
	}
	return nil
}

// ---- 一括取得（Batch）----

// Maybe は「結果が無いことがある」値。結果なしを型で区別し、ゼロ値と取り違えないようにする。
type Maybe[V any] struct {
	Val V
	OK  bool
}

func (Maybe[V]) gqlliteMaybeElem() reflect.Type { return typeOf[V]() }

type maybeType interface{ gqlliteMaybeElem() reflect.Type }

var maybeIface = typeOf[maybeType]()

// maybeElem は rt が Maybe[X] なら X を返す。
func maybeElem(rt reflect.Type) (reflect.Type, bool) {
	if rt.Implements(maybeIface) {
		return reflect.Zero(rt).Interface().(maybeType).gqlliteMaybeElem(), true
	}
	return nil, false
}

// BatchRequest はカスタム取得に渡される要求。
type BatchRequest[K comparable] struct {
	Keys      []K          // 重複除去済み。順序は保証しない
	Scope     scope.Tenant // 行スコープ。サービスは必ず検索条件に使うこと
	Principal *Principal   // 主体（追加の判定用）
}

// BatchResult はカスタム取得の結果。要求したキーについてだけ、Values か Errors に入れる。
// どちらにも無いキーは「結果なし」として扱う。
type BatchResult[K comparable, V any] struct {
	Values map[K]V
	Errors map[K]error
	// Fetched は ItemSource だけが使う: Values に含まれる部分（Part の名前）。nil なら全部を含む（全量取得）。
	// 要求された Fields より少なければ、足りない部分を読むフィールドはエラーになる（ゼロ値で計算しない）。
	Fetched []string
}

// BatchOption は Batch の設定。
type BatchOption func(*batchDef)

// Timeout はこの Batch の呼び出しだけに期限を付ける。
func Timeout(d time.Duration) BatchOption { return func(b *batchDef) { b.timeout = d } }

// MaxKeys は 1 回の呼び出しに渡すキーの最大数（超えたら分割して複数回呼ぶ）。
func MaxKeys(n int) BatchOption { return func(b *batchDef) { b.maxKeys = n } }

type batchDef struct {
	id      int64
	name    string
	timeout time.Duration
	maxKeys int
	each    bool    // LoadEach（キー 1 件ずつ呼ぶ。N+1 防止の保証範囲外）
	limit   limiter // Concurrency
	call    func(ctx context.Context, s scope.Tenant, p *Principal, keys []any) (map[any]any, map[any]error, error)
	wrap    func(v any, ok bool) any
}

// Batch はキーの集合をまとめて取得する値を作る。同じ Batch を使う要求は、階層・段ごとに 1 回の呼び出しにまとまる。
// 結果は Maybe[V] で、結果が無いキーは Maybe{OK: false} になる。Non-Null のフィールドに使うときは Must で包む。
func Batch[T any, K comparable, V any](
	name string, key Value[T, K],
	fn func(ctx context.Context, req BatchRequest[K]) (BatchResult[K, V], error),
	opts ...BatchOption,
) Value[T, Maybe[V]] {
	b := &batchDef{id: nodeSeq.Add(1), name: name}
	for _, o := range opts {
		o(b)
	}
	b.call = func(ctx context.Context, s scope.Tenant, p *Principal, keys []any) (map[any]any, map[any]error, error) {
		ks := make([]K, len(keys))
		for i, k := range keys {
			ks[i] = k.(K)
		}
		res, err := fn(ctx, BatchRequest[K]{Keys: ks, Scope: s, Principal: p})
		vals := make(map[any]any, len(res.Values))
		for k, v := range res.Values {
			vals[k] = v
		}
		errs := make(map[any]error, len(res.Errors))
		for k, e := range res.Errors {
			errs[k] = e
		}
		return vals, errs, err
	}
	b.wrap = func(v any, ok bool) any {
		if !ok {
			return Maybe[V]{}
		}
		return Maybe[V]{Val: v.(V), OK: true}
	}
	n := newNode[T, Maybe[V]](nBatch, name)
	n.inputs = []*node{key.valueNode()}
	n.batch = b
	return valueImpl[T, Maybe[V]]{n}
}

// LoadRequest は LoadEach の関数に渡される要求（キー 1 件）。
type LoadRequest[K comparable] struct {
	Key       K
	Scope     scope.Tenant // 行スコープ。必ず検索条件に使うこと
	Principal *Principal
}

// LoadEach はキー 1 件ずつ取得する値を作る。一括取得の API が無い外部サービス向け。
//
// **N+1 防止の保証範囲外**：呼び出し回数は行（の重複除去したキー）の数だけ増える。
// 同時実行数は Config.DBConcurrency で制限する。起動時に警告を出し、Explain にも印を付ける。
// 一括取得できるなら Batch を使うこと。found が false なら「結果なし」（Maybe{OK: false}）。
func LoadEach[T any, K comparable, V any](
	name string, key Value[T, K],
	fn func(ctx context.Context, req LoadRequest[K]) (v V, found bool, err error),
	opts ...BatchOption,
) Value[T, Maybe[V]] {
	v := Batch(name, key, func(ctx context.Context, req BatchRequest[K]) (BatchResult[K, V], error) {
		res := BatchResult[K, V]{Values: map[K]V{}, Errors: map[K]error{}}
		for _, k := range req.Keys { // MaxKeys(1) なので 1 件
			val, found, err := fn(ctx, LoadRequest[K]{Key: k, Scope: req.Scope, Principal: req.Principal})
			switch {
			case err != nil:
				res.Errors[k] = err
			case found:
				res.Values[k] = val
			}
		}
		return res, nil
	}, opts...)
	b := v.valueNode().batch
	b.each, b.maxKeys = true, 1
	return v
}

// Must は結果が無ければ NOT_FOUND エラーにする。Batch の結果を Non-Null のフィールドや計算の入力に使うときに包む。
func Must[T, V any](v Value[T, Maybe[V]]) Value[T, V] {
	src := v.valueNode()
	return derive[T, V]("Must", []*node{src}, func(x []any) (any, error) {
		m := x[0].(Maybe[V])
		if !m.OK {
			return nil, NewError(CodeNotFound, "no result from %s", src)
		}
		return m.Val, nil
	})
}

// ---- 数値変換 ----

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case int16:
		return int64(x), nil
	case int8:
		return int64(x), nil
	case uint64:
		return int64(x), nil
	case uint32:
		return int64(x), nil
	case json.Number:
		return x.Int64()
	case float64:
		if x != float64(int64(x)) {
			return 0, fmt.Errorf("%v is not an integer", x)
		}
		return int64(x), nil
	case []byte:
		return strconv.ParseInt(string(x), 10, 64)
	case string:
		return strconv.ParseInt(x, 10, 64)
	}
	return 0, fmt.Errorf("cannot convert %T to an integer", v)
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
	case json.Number:
		return x.Float64()
	case []byte:
		return strconv.ParseFloat(string(x), 64)
	case string:
		return strconv.ParseFloat(x, 64)
	}
	return 0, fmt.Errorf("cannot convert %T to a float", v)
}
