package gqllite

// サービス由来の取得元（設計書 §20）。
//
// DB のテーブルを経由せず、アプリのサービス・モジュールの一括取得 API を Query 直下とリレーションに接続する。
// 取得した値は BindSource で登録した Go の型 T として書くので、フィールドの書き方（Prop・DeriveN・Batch・Nested）は
// Nested と同じで、SQL の経路と別のフィールド実行機構は持たない。
//
//	RootValue(fn)              … 主体から作る単一オブジェクト（viewer）
//	LookupFrom(items, "id")    … ID 指定の単件（ItemSource）
//	ListFrom(list)             … Query 直下のページング付き一覧（ListSource[NoKey, T]）
//	BelongsToFrom(fk, items)   … 親の値から単件（ItemSource。親のキーをまとめて 1 回）
//	HasManyFrom(key, list)     … 親ごとのページング付き一覧（ListSource。親のキーとページ条件をまとめて 1 回）

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/aq35/gqllite-lab/gqllite/scope"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// NoKey は Query 直下の一覧（ListFrom）の ListSource のキーの型。親が無いので値は常に NoKey{}。
type NoKey struct{}

// ItemRequest は ItemSource の取得関数に渡す要求。
type ItemRequest[K comparable] struct {
	Keys []K // 重複なし。最大 MaxKeys 件ずつ
	// Fields は必要な部分（SourceParts で宣言した名前。並べ替え済み）。選ばれたフィールドとその依存（計算・Batch の
	// キー・リレーションのキー）が使う Part の和集合で、同じ呼び出しを共有する要求をすべて満たす。
	// 部分取得できない取得元は無視して全部を返してよい（Fetched は nil のまま）。
	Fields    []string
	Access    Access       // 取得元に登録した Policy の判定（Restrict していなければ AllowAll）
	Scope     scope.Tenant // 認証済みのテナント
	Principal *Principal
}

// ItemFunc は ItemSource の取得関数。結果は Batch と同じ形で、見つからない・見せられないキーは
// Values にも Errors にも入れない（null になる。見せられないものを NOT_FOUND・FORBIDDEN のエラーにしない）。
// キーごとの失敗は Errors に入れる（そのキーを使うフィールドだけがエラーになる）。
// ctx のキャンセル（Timeout・リクエストの中断）を守ること（§20.6）。
type ItemFunc[K comparable, T any] func(ctx context.Context, req ItemRequest[K]) (BatchResult[K, T], error)

// PageRequest は ListSource の取得関数に渡す要求。すべての親（Keys）に同じページ条件を適用する。
type PageRequest[K comparable] struct {
	Keys      []K      // 親のキー（重複なし。最大 MaxKeys 件ずつ）。ListFrom では [NoKey{}]
	First     int      // 親ごとに返す最大件数（検証済み: 0 <= First <= MaxFirst）
	After     string   // 取得元が Cursor で返した文字列（"" なら先頭から）。どの親にも同じ値を適用する
	WantTotal bool     // totalCount が選ばれているときだけ true。false なら Page.Total を数えなくてよい
	Fields    []string // 必要な部分（ItemRequest.Fields と同じ）
	Access    Access   // 認可の判定。一覧と件数の両方に、ページングの前に適用すること（§20.4）
	Scope     scope.Tenant
	Principal *Principal
}

// Page は親 1 つ分の結果。
type Page[T any] struct {
	Items   []T  // 並び順どおり、最大 First 件
	HasNext bool // First 件の後ろにまだあるか
	Total   int  // WantTotal のときの件数（Access と同じ絞り込みを適用した件数）
	// Err はこの親だけの失敗（部分的な失敗）。その親の Connection だけがエラーになる
	Err error
	// Fetched は Items に含まれる部分（BatchResult.Fetched と同じ）。nil なら全部
	Fetched []string
}

// PageFunc は ListSource の取得関数。結果の無い親はマップに入れなくてよい（空のページになる）。
type PageFunc[K comparable, T any] func(ctx context.Context, req PageRequest[K]) (map[K]Page[T], error)

// SourceOption は取得元の設定。
type SourceOption func(*sourceDef)

// SourceMaxKeys は 1 回の呼び出しに渡すキーの最大数（既定は Config.BatchMaxKeys）。超えた分は分割して呼ぶ。
func SourceMaxKeys(n int) SourceOption { return func(d *sourceDef) { d.maxKeys = n } }

// SourceTimeout は 1 回の呼び出しの期限。context を無視する実装を止めることはできない（期限後の結果は捨てる）。
func SourceTimeout(d time.Duration) SourceOption { return func(s *sourceDef) { s.timeout = d } }

// SourceParts は取得元が部分取得できる部分の名前（取得元の語彙）を宣言する。Part はこの名前だけを使える。
// 宣言しない取得元は全量取得だけを行う（Part を使うと起動時にエラー）。
func SourceParts(names ...string) SourceOption {
	return func(d *sourceDef) {
		d.parts = map[string]bool{}
		for _, n := range names {
			d.parts[n] = true
		}
	}
}

// SourcePageSize は ListSource の first の既定値と上限（Config.MaxPageSize とは小さいほうが有効）。
func SourcePageSize(defaultFirst, maxFirst int) SourceOption {
	return func(d *sourceDef) { d.defaultFirst, d.maxFirst = defaultFirst, maxFirst }
}

type sourceKind int

const (
	sourceItem sourceKind = iota + 1
	sourceList
	sourceValue
)

type pageAny struct {
	items   []any
	hasNext bool
	total   int
	err     error
	fetched map[string]bool // nil なら全部
}

// partSet は部分の名前の集合にする（nil は「全部」）。
func partSet(names []string) map[string]bool {
	if names == nil {
		return nil
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// covers は取得済みの部分 have が、必要な部分 need をすべて含むか（have が nil なら全部）。
func covers(have map[string]bool, need []string) bool {
	if have == nil {
		return true
	}
	for _, n := range need {
		if !have[n] {
			return false
		}
	}
	return true
}

type sourceDef struct {
	id      int64
	name    string
	kind    sourceKind
	goType  reflect.Type // T
	keyType reflect.Type // K
	obj     *objectDef   // 起動時に goType から決める

	item   func(ctx context.Context, keys []any, fields []string, acc Access, s scope.Tenant, p *Principal) (map[string]any, map[string]error, map[string]bool, error)
	page   func(ctx context.Context, keys []any, fields []string, first int, after string, total bool, acc Access, s scope.Tenant, p *Principal) (map[string]pageAny, error)
	parts  map[string]bool // SourceParts（nil なら部分取得しない）
	value  func(ctx context.Context, p *Principal) (any, error)
	cursor func(any) string

	policy    *Policy
	accessKey func(any) any // 値 → Policy の判定に使うリソースのキー

	maxKeys, maxFirst, defaultFirst int
	timeout                         time.Duration
	limit                           limiter // SourceConcurrency
}

func (d *sourceDef) String() string { return "source " + d.name }

// convertKeys は plainKey で正規化したキーを K の値に戻す。
func convertKeys[K comparable](keys []any) []K {
	out := make([]K, 0, len(keys))
	kt := typeOf[K]()
	for _, k := range keys {
		if kv, ok := k.(K); ok {
			out = append(out, kv)
			continue
		}
		rv := reflect.ValueOf(k)
		if rv.IsValid() && rv.Type().ConvertibleTo(kt) {
			out = append(out, rv.Convert(kt).Interface().(K))
		}
	}
	return out
}

func keyOf(k any) string {
	if p, ok := plainKey(k); ok {
		return sqlrepo.KeyString(p)
	}
	return sqlrepo.KeyString(k)
}

func newSource(r *Registry, name string, kind sourceKind, goType, keyType reflect.Type, opts []SourceOption) *sourceDef {
	d := &sourceDef{id: nodeSeq.Add(1), name: name, kind: kind, goType: goType, keyType: keyType}
	for _, o := range opts {
		o(d)
	}
	r.sources = append(r.sources, d)
	return d
}

// ItemSource は ID などのキーで値 T をまとめて取得する取得元。
type ItemSource[K comparable, T any] struct{ d *sourceDef }

// NewItemSource は単件の取得元を登録する。T は BindSource で GraphQL の型に結び付けておく。
func NewItemSource[K comparable, T any](r *Registry, name string, fn ItemFunc[K, T], opts ...SourceOption) *ItemSource[K, T] {
	d := newSource(r, name, sourceItem, typeOf[T](), typeOf[K](), opts)
	d.item = func(ctx context.Context, keys []any, fields []string, acc Access, s scope.Tenant, p *Principal) (map[string]any, map[string]error, map[string]bool, error) {
		res, err := fn(ctx, ItemRequest[K]{Keys: convertKeys[K](keys), Fields: fields, Access: acc, Scope: s, Principal: p})
		if err != nil {
			return nil, nil, nil, err
		}
		out := make(map[string]any, len(res.Values))
		for k, v := range res.Values {
			out[keyOf(k)] = v
		}
		errs := make(map[string]error, len(res.Errors))
		for k, e := range res.Errors {
			if e != nil {
				errs[keyOf(k)] = e
			}
		}
		return out, errs, partSet(res.Fetched), nil
	}
	return &ItemSource[K, T]{d}
}

// Restrict は取得元に Policy を適用する。key は値からリソースのキー（Access と比べる値）を取り出す。
// 取得関数は req.Access を守ること。gqllite は返ってきた値を検査し、Access の外の値は捨てて警告する（単件なので欠けても整合する）。
func (s *ItemSource[K, T]) Restrict(key func(T) any, p *Policy) *ItemSource[K, T] {
	s.d.policy, s.d.accessKey = p, func(v any) any { return key(v.(T)) }
	return s
}

// ListSource は親ごとのページング付き一覧を返す取得元。
type ListSource[K comparable, T any] struct{ d *sourceDef }

// NewListSource は一覧の取得元を登録する。cursor は値からカーソル（取得元が After で解釈する文字列）を作る。
// 取得元は「安定した並び順＋一意なタイブレーカー」で並べ、After の値より後ろだけを返すこと（§20.3）。
func NewListSource[K comparable, T any](r *Registry, name string, fn PageFunc[K, T], cursor func(T) string, opts ...SourceOption) *ListSource[K, T] {
	d := newSource(r, name, sourceList, typeOf[T](), typeOf[K](), opts)
	d.cursor = func(v any) string { return cursor(v.(T)) }
	d.page = func(ctx context.Context, keys []any, fields []string, first int, after string, total bool, acc Access, s scope.Tenant, p *Principal) (map[string]pageAny, error) {
		res, err := fn(ctx, PageRequest[K]{Keys: convertKeys[K](keys), Fields: fields, First: first, After: after, WantTotal: total, Access: acc, Scope: s, Principal: p})
		if err != nil {
			return nil, err
		}
		out := make(map[string]pageAny, len(res))
		for k, pg := range res {
			items := make([]any, len(pg.Items))
			for i, it := range pg.Items {
				items[i] = it
			}
			out[keyOf(k)] = pageAny{items: items, hasNext: pg.HasNext, total: pg.Total, err: pg.Err, fetched: partSet(pg.Fetched)}
		}
		return out, nil
	}
	return &ListSource[K, T]{d}
}

// Restrict は取得元に Policy を適用する。取得関数は req.Access をページングと件数の前に適用すること。
// gqllite は返ってきた値を検査し、Access の外の値が 1 つでもあれば、その一覧全体を内部エラーにする
// （後から取り除くとページが欠け、件数と合わなくなるため。取得元の実装の誤りとして扱う）。
func (s *ListSource[K, T]) Restrict(key func(T) any, p *Policy) *ListSource[K, T] {
	s.d.policy, s.d.accessKey = p, func(v any) any { return key(v.(T)) }
	return s
}

// ---- Query・リレーションへの接続 ----

// RootValue は主体から作る単一オブジェクトを Query 直下に置く（viewer など）。DB の行は要らない。
// fn は principal が nil（匿名）でも呼ばれる。エラーを返すとそのフィールドがエラーになる。
func RootValue[T any](fn func(ctx context.Context, p *Principal) (T, error)) RootBindable {
	d := &sourceDef{id: nodeSeq.Add(1), name: "RootValue(" + typeOf[T]().String() + ")", kind: sourceValue, goType: typeOf[T]()}
	d.value = func(ctx context.Context, p *Principal) (any, error) { return fn(ctx, p) }
	return &rootField{kind: rootSource, src: d}
}

// LookupFrom は引数 arg の値をキーに、ItemSource から 1 件返す（Nullable のフィールド専用）。
func LookupFrom[K comparable, T any](src *ItemSource[K, T], arg string) RootBindable {
	return &rootField{kind: rootSource, src: src.d, arg: arg}
}

// ListFrom は ListSource の一覧を Query 直下の Connection にする。
func ListFrom[T any](src *ListSource[NoKey, T]) RootBindable {
	return &rootField{kind: rootSource, src: src.d}
}

// BelongsToFrom は親の値 fk をキーに ItemSource から 1 件取る（Nullable のフィールド専用。見つからなければ null）。
func BelongsToFrom[P any, K comparable, T any](fk Value[P, K], src *ItemSource[K, T]) Bindable[P] {
	return relBinding[P]{&relation{kind: relSource, parentKey: fk.valueNode(), src: src.d}}
}

// BelongsToFromOpt は BelongsToFrom の外部キーが nil になりうる版（nil なら null）。
func BelongsToFromOpt[P any, K comparable, T any](fk Value[P, *K], src *ItemSource[K, T]) Bindable[P] {
	return relBinding[P]{&relation{kind: relSource, optional: true, parentKey: fk.valueNode(), src: src.d}}
}

// HasManyFrom は親の値 key ごとの一覧を ListSource から取り、Connection にする。
// 同じ階層の親のキーをまとめ、ページ条件（first・after）ごとに 1 回呼ぶ。
func HasManyFrom[P any, K comparable, T any](key Value[P, K], src *ListSource[K, T]) Bindable[P] {
	return relBinding[P]{&relation{kind: relSource, parentKey: key.valueNode(), src: src.d}}
}

// ---- カーソル ----

// 取得元のカーソルは、取得元の名前の署名を付けて包む（別の一覧のカーソルを渡されたら拒否する）。
func sourceSig(d *sourceDef) string {
	h := sha256.Sum256([]byte(d.name))
	return base64.RawURLEncoding.EncodeToString(h[:6])
}

func encodeSourceCursor(d *sourceDef, raw string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("s:" + sourceSig(d) + ":" + raw))
}

func decodeSourceCursor(d *sourceDef, s string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	prefix := "s:" + sourceSig(d) + ":"
	if !strings.HasPrefix(string(b), prefix) {
		return "", errors.New("cursor belongs to another list")
	}
	return strings.TrimPrefix(string(b), prefix), nil
}

// ---- 実行 ----

// sourceGroup は 1 回（キーが多ければ分割して数回）の呼び出しにまとめる集合のグループ。
type sourceGroup struct {
	src   *sourceDef
	page  *pageArgs
	total bool
	sets  []*objectSet
	keys  []any
	seen  map[string]bool

	items  map[string]any
	pages  map[string]pageAny
	errs   map[string]error // キーごとの失敗（呼び出しの失敗・Access の違反）
	listOK bool

	parts     []string // 必要な部分（グループの集合すべての和集合、並べ替え済み）
	partSeen  map[string]bool
	itemParts map[string]map[string]bool // 単件: キー → 取得済みの部分（nil は全部）
}

// setParts は集合が（推移的に）必要とする Part の名前。
func setParts(s *objectSet) []string {
	var out []string
	for n := range s.needed {
		if n.part != "" {
			out = append(out, n.part)
		}
	}
	return out
}

// prepareSources は階層内の取得元の集合をグループにまとめ、呼び出し（キーが多ければ分割）を返す。
// SQL の取得と同じ並列実行に載せる。
func (st *execState) prepareSources(sets []*objectSet) ([]*sourceGroup, []func()) {
	var groups []*sourceGroup
	var fns []func()
	index := map[string]*sourceGroup{}
	for _, s := range sets {
		state := st.states[s]
		src := s.src
		if src.kind == sourceValue {
			s, state := s, state
			fns = append(fns, func() { st.rootValue(s, state) })
			continue
		}
		switch {
		case s.parent == nil && src.kind == sourceItem:
			state.keys = []any{s.key}
		case s.parent == nil:
			state.keys = []any{NoKey{}}
		default:
			ps := st.states[s.parent]
			if ps.err != nil {
				state.err = ps.err
				continue
			}
			state.keys = parentKeys(ps, s.rel)
		}
		gk := fmt.Sprintf("%d|%s", src.id, s.page.key())
		g := index[gk]
		if g == nil {
			g = &sourceGroup{src: src, page: s.page, seen: map[string]bool{}, errs: map[string]error{}, partSeen: map[string]bool{}, itemParts: map[string]map[string]bool{}}
			index[gk] = g
			groups = append(groups, g)
		}
		g.sets = append(g.sets, s)
		// 同じ呼び出しを共有する集合の必要な部分は和集合にする（少ない部分の結果を、多く要求した集合へ渡さない）
		for _, p := range setParts(s) {
			if !g.partSeen[p] {
				g.partSeen[p] = true
				g.parts = append(g.parts, p)
			}
		}
		if s.needCount {
			g.total = true
		}
		for _, k := range state.keys {
			ks := keyOf(k)
			if !g.seen[ks] {
				g.seen[ks] = true
				g.keys = append(g.keys, k)
			}
		}
	}

	for _, g := range groups {
		g := g
		sort.Strings(g.parts)
		g.items, g.pages = map[string]any{}, map[string]pageAny{}
		var keys []any
		// 単件は、同じリクエストで取得済みのキーを再利用する（§20.5）
		for _, k := range g.keys {
			if g.src.kind == sourceItem {
				// 取得済みの部分が足りない結果は再利用しない（呼び直す）
				if m, ok := st.memoGet(g.src.id, keyOf(k)); ok && (m.err != nil || !m.ok || covers(m.parts, g.parts)) {
					st.memoHits.Add(1)
					if m.err != nil {
						g.errs[keyOf(k)] = m.err
					} else if m.ok {
						g.items[keyOf(k)] = m.v
						g.itemParts[keyOf(k)] = m.parts
					}
					continue
				}
			}
			keys = append(keys, k)
		}
		size := g.src.maxKeys
		if size <= 0 {
			size = st.e.cfg.BatchMaxKeys
		}
		for start := 0; start < len(keys); start += size {
			chunk := keys[start:min(start+size, len(keys))]
			fns = append(fns, func() { st.callSource(g, chunk) })
		}
	}
	return groups, fns
}

func (st *execState) rootValue(s *objectSet, state *setState) {
	start := time.Now()
	v, err := func() (v any, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = st.e.panicked("value", s.src.name, p)
			}
		}()
		return s.src.value(st.ctx, st.principal)
	}()
	st.hookFetch(FetchEvent{Op: "value", Table: s.src.name, Scope: st.scope.ID(), Rows: 1, Err: err, Elapsed: time.Since(start)})
	if err != nil {
		state.err = err
		return
	}
	r := state.add(nil)
	r.self = v
	state.byKey[""] = r
}

func (st *execState) callSource(g *sourceGroup, keys []any) {
	ctx := st.ctx
	if g.src.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, g.src.timeout)
		defer cancel()
	}
	acc, aerr := st.access(g.src.policy)
	start := time.Now()
	var items map[string]any
	var itemErrs map[string]error
	var fetched map[string]bool
	var pages map[string]pageAny
	err := aerr
	if err == nil && !acc.Denied() {
		err = func() (err error) {
			leave, err := g.src.limit.enter(ctx)
			if err != nil {
				return err
			}
			defer leave()
			defer func() {
				if p := recover(); p != nil {
					err = st.e.panicked("source", g.src.name, p)
				}
			}()
			if g.src.kind == sourceItem {
				items, itemErrs, fetched, err = g.src.item(ctx, keys, g.parts, acc, st.scope, st.principal)
			} else {
				pages, err = g.src.page(ctx, keys, g.parts, g.page.first, strings.TrimPrefix(g.page.afterRaw, "s:"), g.total, acc, st.scope, st.principal)
			}
			return err
		}()
		if err == nil && ctx.Err() != nil {
			err = ctx.Err() // 期限を過ぎてから返った結果は使わない
		}
	}
	rows := len(items)
	for _, pg := range pages {
		rows += len(pg.items)
	}
	if aerr == nil && !acc.Denied() { // DenyAll なら取得元を呼ばない（I/O にも数えない）
		st.hookFetch(FetchEvent{Op: "source", Table: g.src.name, Scope: st.scope.ID(), Keys: keys, Fields: g.parts, Rows: rows, Err: err, Elapsed: time.Since(start)})
	}

	requested := make(map[string]bool, len(keys))
	for _, k := range keys {
		requested[keyOf(k)] = true
	}
	st.srcMu.Lock()
	defer st.srcMu.Unlock()
	for _, k := range keys {
		ks := keyOf(k)
		if err != nil {
			g.errs[ks] = err
			if g.src.kind == sourceItem && !isCtxErr(err) {
				st.memoPutLocked(g.src.id, ks, memoEntry{err: err})
			}
		}
	}
	if err != nil {
		return
	}
	unexpected := 0
	for ks, e := range itemErrs {
		if !requested[ks] {
			unexpected++
			continue
		}
		g.errs[ks] = e
	}
	for ks, v := range items {
		if g.errs[ks] != nil {
			continue
		}
		if !requested[ks] {
			unexpected++
			continue
		}
		if g.src.accessKey != nil && !acc.Allows(g.src.accessKey(v)) {
			// 単件は捨てても整合する（見えないものは存在しないのと同じ）。取得元の実装の誤りなので警告する
			st.e.log.Warn("gqllite: source returned a resource outside the access", "source", g.src.name)
			continue
		}
		g.items[ks] = v
		g.itemParts[ks] = fetched
	}
	if g.src.kind == sourceItem {
		for _, k := range keys {
			ks := keyOf(k)
			v, ok := g.items[ks]
			// 無いキーも「無い」として覚える。値は取得した部分と一緒に覚える
			st.memoPutLocked(g.src.id, ks, memoEntry{v: v, ok: ok, err: g.errs[ks], parts: fetched})
		}
	}
	for ks, pg := range pages {
		if !requested[ks] {
			unexpected++
			continue
		}
		if pg.err != nil {
			g.errs[ks] = pg.err
			continue
		}
		if g.src.accessKey != nil {
			bad := false
			for _, it := range pg.items {
				if !acc.Allows(g.src.accessKey(it)) {
					bad = true
					break
				}
			}
			if bad {
				st.e.log.Error("gqllite: list source returned a resource outside the access (apply Access before paging)", "source", g.src.name)
				g.errs[ks] = &internalError{code: CodeForbidden, err: fmt.Errorf("%s returned a resource outside the access", g.src)}
				continue
			}
		}
		if len(pg.items) > g.page.first {
			pg.items, pg.hasNext = pg.items[:g.page.first], true
		}
		g.pages[ks] = pg
	}
	if unexpected > 0 {
		st.e.log.Warn("gqllite: source returned keys that were not requested", "source", g.src.name, "count", unexpected)
	}
}

func (st *execState) distributeSource(g *sourceGroup) {
	for _, s := range g.sets {
		state := st.states[s]
		for _, k := range state.keys {
			ks := keyOf(k)
			if err := g.errs[ks]; err != nil {
				if s.parent == nil {
					state.err = err
				} else {
					state.keyErr[ks] = err
				}
				continue
			}
			if s.src.kind == sourceItem {
				if v, ok := g.items[ks]; ok {
					r := state.add(nil)
					r.self = v
					r.parts = g.itemParts[ks]
					state.byKey[ks] = r
				}
				continue
			}
			pk := ks
			if s.parent == nil {
				pk = ""
			}
			pg := g.pages[ks]
			for _, it := range pg.items {
				r := state.add(nil)
				r.self = it
				r.parts = pg.fetched
				r.cursor = encodeSourceCursor(s.src, s.src.cursor(it))
				state.byParent[pk] = append(state.byParent[pk], r)
			}
			state.hasNext[pk] = pg.hasNext
			state.total[pk] = int64(pg.total)
		}
	}
}

// ---- 起動時の検証 ----

// resolveSource は取得元の値の型 T を BindSource のオブジェクト型に結び付ける。
func (r *Registry) resolveSource(where string, d *sourceDef, add func(string, ...any)) *objectDef {
	if d.obj != nil {
		return d.obj
	}
	for _, o := range r.objects {
		if o.source() && o.goType == d.goType {
			d.obj = o
		}
	}
	if d.obj == nil {
		add("gqllite: %s: %s returns %s, which has no BindSource", where, d, d.goType)
	}
	if d.kind == sourceList && d.cursor == nil {
		add("gqllite: %s: %s has no cursor function", where, d)
	}
	if d.maxFirst < 0 || d.defaultFirst < 0 || d.maxKeys < 0 {
		add("gqllite: %s: %s: negative size option", where, d)
	}
	if d.maxFirst > 0 && d.defaultFirst > d.maxFirst {
		add("gqllite: %s: %s: default page size %d exceeds the maximum %d", where, d, d.defaultFirst, d.maxFirst)
	}
	return d.obj
}

// checkSourceConnection は取得元の一覧の Connection を検証する（引数は first・after だけ）。
func (r *Registry) checkSourceConnection(where string, f *ast.FieldDefinition, obj *objectDef, connTypes map[string]bool, add func(string, ...any)) {
	for _, a := range f.Arguments {
		if a.Name != "first" && a.Name != "after" {
			add("gqllite: %s: argument %s is not supported on a source list (only first and after; filter inside the source or use a read model)", where, a.Name)
		}
	}
	shape, err := r.connection(f)
	if err != nil {
		add("gqllite: %s: %v", where, err)
		return
	}
	connTypes[shape.conn], connTypes[shape.edge], connTypes[shape.pageInfo] = true, true, true
	if obj != nil && shape.node != obj.gqlName {
		add("gqllite: %s: connection node type %s does not match %s", where, shape.node, obj.gqlName)
	}
}

func (r *Registry) checkRootSource(f *ast.FieldDefinition, rf *rootField, used map[*objectDef]bool, connTypes map[string]bool, add func(string, ...any)) {
	where := "Query." + f.Name
	d := rf.src
	obj := r.resolveSource(where, d, add)
	if obj != nil {
		used[obj] = true
	}
	switch d.kind {
	case sourceValue:
		if len(f.Arguments) > 0 {
			add("gqllite: %s: arguments on RootValue are not supported", where)
		}
		if obj != nil && (f.Type.Elem != nil || f.Type.Name() != obj.gqlName) {
			add("gqllite: %s: RootValue must return %s", where, obj.gqlName)
		}
	case sourceItem:
		if obj != nil && (f.Type.Elem != nil || f.Type.NonNull || f.Type.Name() != obj.gqlName) {
			add("gqllite: %s: LookupFrom must return a nullable %s (missing and forbidden items are null)", where, obj.gqlName)
		}
		if f.Arguments.ForName(rf.arg) == nil {
			add("gqllite: %s has no argument %q", where, rf.arg)
		}
		for _, a := range f.Arguments {
			if a.Name != rf.arg {
				add("gqllite: %s: argument %s is not used by LookupFrom", where, a.Name)
			}
		}
		if k := d.keyType.Kind(); k != reflect.String && k != reflect.Int64 && k != reflect.Int {
			add("gqllite: %s: lookup key type %s is not supported (string or int64)", where, d.keyType)
		}
	case sourceList:
		if d.keyType != typeOf[NoKey]() {
			add("gqllite: %s: ListFrom needs a ListSource keyed by gqllite.NoKey, got %s", where, d.keyType)
		}
		r.checkSourceConnection(where, f, obj, connTypes, add)
	}
}

func (r *Registry) checkRelSource(where string, f *ast.FieldDefinition, rel *relation, used map[*objectDef]bool, connTypes map[string]bool, add func(string, ...any)) {
	d := rel.src
	if d.kind == sourceValue {
		add("gqllite: %s: RootValue cannot be used for a relation", where)
		return
	}
	obj := r.resolveSource(where, d, add)
	if obj != nil {
		used[obj] = true
	}
	if rel.parentKey.hasArg {
		add("gqllite: %s: relation keys cannot depend on arguments", where)
	}
	pt := rel.parentKey.out
	if rel.optional && pt.Kind() == reflect.Pointer {
		pt = pt.Elem()
	}
	if !pt.ConvertibleTo(d.keyType) {
		add("gqllite: %s: parent key %s cannot be used as %s key %s", where, pt, d, d.keyType)
	}
	switch d.kind {
	case sourceItem:
		if obj != nil && (f.Type.Elem != nil || f.Type.NonNull || f.Type.Name() != obj.gqlName) {
			add("gqllite: %s: BelongsToFrom must return a nullable %s (missing and forbidden items are null)", where, obj.gqlName)
		}
		if len(f.Arguments) > 0 {
			add("gqllite: %s: arguments on BelongsToFrom are not supported", where)
		}
	case sourceList:
		if f.Type.Elem != nil {
			add("gqllite: %s: HasManyFrom must return a Connection (lists without paging are not supported)", where)
			return
		}
		r.checkSourceConnection(where, f, obj, connTypes, add)
	}
}

// ---- 計画 ----

// rootSource は Query 直下の取得元のフィールドを計画する。
func (p *planner) rootSource(n *respNode, g *fieldGroup, rf *rootField, args map[string]any) *Error {
	d := rf.src
	switch d.kind {
	case sourceValue, sourceItem:
		var key any
		if d.kind == sourceItem {
			k, err := lookupKey(d.keyType, args[rf.arg])
			if err != nil {
				return p.errAt(g, NewError(CodeBadUserInput, "argument %s: %v", rf.arg, err))
			}
			key = k
		}
		set := p.getSet(setKey{origin: originSource, src: rf, key: keyOf(key)}, d.obj, func(s *objectSet) {
			s.level, s.root, s.src, s.key = 1, rf, d, key
		})
		n.kind, n.set = respLookup, set
		children, err := p.object(set, childSets(g), 2)
		if err != nil {
			return err
		}
		n.children = children
	default:
		page, err := p.sourcePage(g, d, args)
		if err != nil {
			return err
		}
		set := p.getSet(setKey{origin: originSource, src: rf, page: page.key()}, d.obj, func(s *objectSet) {
			s.level, s.root, s.src, s.page = 1, rf, d, page
		})
		n.kind, n.set = respConnection, set
		return p.connection(n, g, set, 1)
	}
	return nil
}

// relSource は BelongsToFrom・HasManyFrom のフィールドを計画する。
func (p *planner) relSource(n *respNode, g *fieldGroup, set *objectSet, rel *relation, depth int) *Error {
	d := rel.src
	if d.kind == sourceItem {
		child := p.getSet(setKey{origin: originSource, src: rel, parent: set.id}, d.obj, func(s *objectSet) {
			s.level, s.parent, s.rel, s.src = set.level+1, set, rel, d
		})
		n.kind, n.set = respBelongsTo, child
		children, err := p.object(child, childSets(g), depth+1)
		if err != nil {
			return err
		}
		n.children = children
		return nil
	}
	page, err := p.sourcePage(g, d, p.argsOf(g.fields[0]))
	if err != nil {
		return err
	}
	child := p.getSet(setKey{origin: originSource, src: rel, parent: set.id, page: page.key()}, d.obj, func(s *objectSet) {
		s.level, s.parent, s.rel, s.src, s.page = set.level+1, set, rel, d, page
	})
	n.kind, n.set = respConnection, child
	return p.connection(n, g, child, depth)
}

// sourcePage は取得元の一覧の first・after を検証する。after は取得元のカーソル（署名を外したもの）にする。
func (p *planner) sourcePage(g *fieldGroup, d *sourceDef, args map[string]any) (*pageArgs, *Error) {
	limit := p.cfg.MaxPageSize
	if d.maxFirst > 0 && d.maxFirst < limit {
		limit = d.maxFirst
	}
	first := p.cfg.DefaultPageSize
	if d.defaultFirst > 0 {
		first = d.defaultFirst
	}
	first = min(first, limit)
	if v, ok := args["first"]; ok && v != nil {
		n, ok := intArg(v)
		if !ok || n < 0 {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "first must be a non-negative integer"))
		}
		if n > int64(limit) {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "first must be <= %d (got %d)", limit, n))
		}
		first = int(n)
	}
	page := &pageArgs{first: first}
	if v, ok := args["after"]; ok && v != nil {
		s, _ := v.(string)
		raw, err := decodeSourceCursor(d, s)
		if err != nil {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "invalid cursor"))
		}
		page.afterRaw = "s:" + raw
	}
	return page, nil
}
