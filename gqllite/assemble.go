package gqllite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// ==== 組み立て ====
//
// 取得と計算がすべて終わってから、ResponsePlan をたどってレスポンスを作る。
// フィールドのエラーはそのパスで errors に記録し、Non-Null の位置なら null を親へ伝播する（GraphQL 仕様 6.4.4）。

// ordered はキーの順序を保つ JSON オブジェクト。
type ordered struct {
	keys []string
	vals []any
}

func (o *ordered) add(k string, v any) {
	o.keys = append(o.keys, k)
	o.vals = append(o.vals, v)
}

// Get はキーの値を返す（テスト用）。
func (o *ordered) Get(k string) (any, bool) {
	for i, key := range o.keys {
		if key == k {
			return o.vals[i], true
		}
	}
	return nil, false
}

// MarshalJSON はフィールド順を保ったまま書き出す。
func (o *ordered) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		buf.Write(kb)
		buf.WriteByte(':')
		b, err := json.Marshal(o.vals[i])
		if err != nil {
			return nil, err
		}
		buf.Write(b)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

type assembler struct {
	items   int // 値のリストの要素の合計（観測用）
	st      *execState
	mask    bool
	errs    []*Error
	cfg     Config
	groups  map[string]*errGroup // 要約: コード・メッセージ・位置 → まとめたエラー
	dropped int                  // MaxErrors を超えて省いた件数
}

type errGroup struct {
	err   *Error
	count int
	paths [][]any
}

// record はエラーを 1 件記録する。同じエラーが別の path で起きたら 1 件にまとめる（設計書 R4）。
func (a *assembler) record(e *Error) {
	if a.cfg.SummarizeErrors {
		key := e.Code() + "\x00" + e.Message + "\x00" + fmt.Sprint(e.Locations)
		if g := a.groups[key]; g != nil {
			g.count++
			if len(g.paths) < a.cfg.MaxAffectedPaths {
				g.paths = append(g.paths, e.Path)
			}
			return
		}
		if a.groups == nil {
			a.groups = map[string]*errGroup{}
		}
		a.groups[key] = &errGroup{err: e, count: 1, paths: [][]any{e.Path}}
	}
	if a.cfg.MaxErrors > 0 && len(a.errs) >= a.cfg.MaxErrors {
		a.dropped++
		return
	}
	a.errs = append(a.errs, e)
}

// finish は要約した件数と path を extensions に書き、省いた件数を 1 件のエラーにする。
func (a *assembler) finish() {
	for _, g := range a.groups {
		if g.count > 1 {
			g.err.Extensions["affectedCount"] = g.count
			g.err.Extensions["affectedPaths"] = g.paths
		}
	}
	if a.dropped > 0 {
		a.errs = append(a.errs, NewError(CodeTooManyErrors, "%d more errors were omitted (Config.MaxErrors = %d)", a.dropped, a.cfg.MaxErrors))
	}
}

func extend(path []any, seg any) []any {
	out := make([]any, len(path)+1)
	copy(out, path)
	out[len(path)] = seg
	return out
}

// fail はエラーを記録し、n の位置が Nullable なら (nil, true)、Non-Null なら (nil, false)（親へ伝播）を返す。
func (a *assembler) fail(n *respNode, path []any, err error) (any, bool) {
	if err != nil {
		a.recordAt(n, path, err)
	}
	return nil, !nonNull(n.typ)
}

func nonNull(t *ast.Type) bool { return t != nil && t.NonNull }

func (a *assembler) root(nodes []*respNode) (*ordered, bool) {
	out := &ordered{}
	for _, n := range nodes {
		path := []any{n.key}
		var v any
		ok := true
		switch n.kind {
		case respTypename:
			v = n.parent
		case respIntrospection:
			v = a.st.e.introspect(n, a.st.plan.vars)
		case respLookup:
			v, ok = a.lookup(n, path)
		case respConnection:
			v, ok = a.connection(n, a.st.states[n.set], "", path)
		}
		if !ok {
			return nil, false
		}
		out.add(n.key, v)
	}
	return out, true
}

func (a *assembler) lookup(n *respNode, path []any) (any, bool) {
	state := a.st.states[n.set]
	if state.err != nil {
		return a.fail(n, path, state.err)
	}
	ks := sqlrepo.KeyString(n.set.key)
	if n.set.src != nil {
		ks = keyOf(n.set.key)
	}
	row := state.byKey[ks]
	if row == nil {
		return nil, true
	}
	return a.objectOrFail(n, row, path)
}

func (a *assembler) objectOrFail(n *respNode, row *rowData, path []any) (any, bool) {
	obj, ok := a.object(n.children, row, path)
	if !ok {
		return a.fail(n, path, nil)
	}
	return obj, true
}

// object は 1 行分のオブジェクトを組み立てる。false なら Non-Null のフィールドが null になったので、このオブジェクト自体が null。
func (a *assembler) object(nodes []*respNode, row *rowData, path []any) (*ordered, bool) {
	out := &ordered{}
	for _, n := range nodes {
		v, ok := a.field(n, row, extend(path, n.key))
		if !ok {
			return nil, false
		}
		out.add(n.key, v)
	}
	return out, true
}

func (a *assembler) field(n *respNode, row *rowData, path []any) (any, bool) {
	switch n.kind {
	case respTypename:
		return n.parent, true
	case respDenied:
		return a.fail(n, path, n.denied)
	case respValue:
		res := row.vals[n.value]
		if res.err != nil {
			return a.fail(n, path, res.err)
		}
		return a.complete(n, n.typ, res.v, path)
	case respOneOf:
		d := row.vals[n.rel.parentKey]
		if d.err != nil {
			return a.fail(n, path, d.err)
		}
		for _, b := range n.branches {
			if !tagMatches(d, b.rel.tag) {
				continue
			}
			state := a.st.states[b.set]
			if state.err != nil {
				return a.fail(n, path, state.err)
			}
			pk := row.vals[b.rel.parentKey]
			if pk.err != nil {
				return a.fail(n, path, pk.err)
			}
			k, present := plainKey(pk.v)
			var child *rowData
			if present {
				child = state.byKey[sqlrepo.KeyString(k)]
			}
			if child == nil {
				if nonNull(n.typ) {
					return a.fail(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s.%s: related %s row not found", n.parent, n.name, b.set.table.name)})
				}
				return nil, true
			}
			return a.objectOrFail(&respNode{key: n.key, typ: n.typ, locs: n.locs, children: b.children}, child, path)
		}
		if nonNull(n.typ) {
			return a.fail(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s.%s: no OneOf variant for %v", n.parent, n.name, d.v)})
		}
		return nil, true
	case respNested:
		state := a.st.states[n.set]
		if state.err != nil {
			return a.fail(n, path, state.err)
		}
		if res := row.vals[n.rel.parentKey]; res.err != nil {
			return a.fail(n, path, res.err)
		}
		rows := state.byRow[row]
		if n.rel.mode == nestedList {
			return a.list(n, n.typ, rows, path, func(r *rowData, p []any) (any, bool) {
				return a.object(n.children, r, p)
			})
		}
		if len(rows) == 0 {
			return nil, true // NestedOpt の結果なし（Nullable は起動時に検証済み）
		}
		return a.objectOrFail(n, rows[0], path)
	case respBelongsTo, respList, respConnection:
		state := a.st.states[n.set]
		if state.err != nil {
			return a.fail(n, path, state.err)
		}
		pk := row.vals[n.rel.parentKey]
		if pk.err != nil {
			return a.fail(n, path, pk.err)
		}
		k, present := plainKey(pk.v)
		if !present {
			if n.kind == respBelongsTo {
				return nil, true // BelongsToOpt の外部キーが NULL
			}
			return a.fail(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s.%s: parent key is nil", n.parent, n.name)})
		}
		ks := sqlrepo.KeyString(k)
		if err := state.keyErr[ks]; err != nil {
			return a.fail(n, path, err) // 取得元の部分的な失敗（この親のキーだけ）
		}
		switch n.kind {
		case respBelongsTo:
			child := state.byKey[ks]
			if child == nil {
				if nonNull(n.typ) {
					return a.fail(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s.%s: related %s row %s not found", n.parent, n.name, n.set.table.name, ks)})
				}
				return nil, true
			}
			return a.objectOrFail(n, child, path)
		case respList:
			return a.list(n, n.typ, state.byParent[ks], path, func(r *rowData, p []any) (any, bool) {
				obj, ok := a.object(n.children, r, p)
				return obj, ok
			})
		default:
			return a.connection(n, state, ks, path)
		}
	}
	return nil, true
}

// complete は葉の値（スカラー・列挙型と、それらのリスト）を型 t に従って完了する（GraphQL 仕様 6.4.3 CompleteValue）。
// 戻り値の false は「この位置は Non-Null なのに null になった」ことを表し、呼び出し側が null を外側へ伝播する。
// エラーは最初に失敗した位置で 1 回だけ記録する（伝播の途中では記録しない）。
func (a *assembler) complete(n *respNode, t *ast.Type, v any, path []any) (any, bool) {
	where := n.parent + "." + n.name
	if isNullValue(v) {
		if t != nil && t.NonNull {
			hint := ""
			if t.Elem != nil {
				hint = " (return an empty slice, not nil, for an empty list)"
			}
			a.recordAt(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s: non-null value resolved to null%s", where, hint)})
			return nil, false
		}
		return nil, true
	}
	if t.Elem != nil {
		rv := derefValue(reflect.ValueOf(v))
		if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
			a.recordAt(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s: %s is not a list", where, rv.Type())})
			return nil, !t.NonNull
		}
		if max := a.cfg.MaxValueListLength; max > 0 && rv.Len() > max {
			a.recordAt(n, path, NewError(CodeResponseTooLarge, "list has %d items, the limit is %d", rv.Len(), max))
			return nil, !t.NonNull
		}
		a.items += rv.Len()
		out := make([]any, rv.Len())
		for i := range out {
			ev, ok := a.complete(n, t.Elem, rv.Index(i).Interface(), extend(path, i))
			if !ok { // 要素が Non-Null で null になった: リスト全体を null にする
				return nil, !t.NonNull
			}
			out[i] = ev
		}
		return out, true
	}
	s, err := a.serialize(t, v)
	if err != nil {
		a.recordAt(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s: %w", where, err)})
		return nil, !t.NonNull
	}
	if s == nil && t.NonNull {
		a.recordAt(n, path, &internalError{code: CodeInternal, err: fmt.Errorf("%s: non-null value resolved to null", where)})
		return nil, false
	}
	return s, true
}

// recordAt は位置 path のエラーを記録する（null の伝播はしない）。
func (a *assembler) recordAt(n *respNode, path []any, err error) {
	e := toPublic(a.st.e.mapError(a.st.ctx, err), a.mask)
	e.Path, e.Locations = path, n.locs
	a.record(e)
}

// isNullValue は値が null として書かれるか（nil・nil ポインタ・nil の slice・Maybe の結果なし）。
func isNullValue(v any) bool {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return true
	}
	if _, ok := maybeElem(rv.Type()); ok {
		if !rv.FieldByName("OK").Bool() {
			return true
		}
		rv = rv.FieldByName("Val")
	}
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return true
		}
		rv = rv.Elem()
	}
	return (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Map) && rv.IsNil()
}

// derefValue は Maybe・ポインタ・interface を外す（null でないことは確認済み）。
func derefValue(rv reflect.Value) reflect.Value {
	if _, ok := maybeElem(rv.Type()); ok {
		rv = rv.FieldByName("Val")
	}
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		rv = rv.Elem()
	}
	return rv
}

// list はリストを組み立てる。要素が null になり、要素型が Non-Null なら、リスト自体を null にする。
func (a *assembler) list(n *respNode, t *ast.Type, rows []*rowData, path []any, elem func(*rowData, []any) (any, bool)) (any, bool) {
	out := make([]any, len(rows))
	elemNonNull := t != nil && t.Elem != nil && t.Elem.NonNull
	for i, r := range rows {
		v, ok := elem(r, extend(path, i))
		if !ok {
			if elemNonNull {
				return a.fail(n, path, nil)
			}
			v = nil
		}
		out[i] = v
	}
	return out, true
}

func (a *assembler) connection(n *respNode, state *setState, ks string, path []any) (any, bool) {
	if state.err != nil {
		return a.fail(n, path, state.err)
	}
	rows := state.byParent[ks]
	order := n.set.page.order
	out := &ordered{}
	for _, c := range n.children {
		cpath := extend(path, c.key)
		var v any
		ok := true
		switch c.kind {
		case respTypename:
			v = c.parent
		case respTotalCount:
			if state.totalErr != nil {
				v, ok = a.fail(c, cpath, state.totalErr)
			} else {
				v = state.total[ks]
			}
		case respNodes:
			v, ok = a.list(c, c.typ, rows, cpath, func(r *rowData, p []any) (any, bool) {
				obj, ok := a.object(c.children, r, p)
				return obj, ok
			})
		case respEdges:
			v, ok = a.list(c, c.typ, rows, cpath, func(r *rowData, p []any) (any, bool) {
				edge := &ordered{}
				for _, ec := range c.children {
					switch ec.kind {
					case respTypename:
						edge.add(ec.key, ec.parent)
					case respCursor:
						edge.add(ec.key, rowCursor(r, order))
					case respEdgeNode:
						obj, ok := a.object(ec.children, r, extend(p, ec.key))
						if !ok {
							if nonNull(ec.typ) {
								return nil, false
							}
							edge.add(ec.key, nil)
							continue
						}
						edge.add(ec.key, obj)
					}
				}
				return edge, true
			})
		case respPageInfo:
			pi := &ordered{}
			for _, pc := range c.children {
				switch pc.kind {
				case respTypename:
					pi.add(pc.key, pc.parent)
				case respHasNext:
					pi.add(pc.key, state.hasNext[ks])
				case respEndCursor:
					if len(rows) == 0 {
						pi.add(pc.key, nil)
					} else {
						pi.add(pc.key, rowCursor(rows[len(rows)-1], order))
					}
				}
			}
			v = pi
		}
		if !ok {
			return a.fail(n, path, nil)
		}
		out.add(c.key, v)
	}
	return out, true
}

// rowCursor は行のカーソル。取得元の行は取得元が作ったもの、SQL の行は並び順の列の値から作る。
func rowCursor(r *rowData, order []sqlrepo.Order) string {
	if r.cursor != "" {
		return r.cursor
	}
	return encodeCursor(r.raw, order)
}

// ==== スカラーの出力変換 ====

// serialize は Go の値を GraphQL のスカラー・列挙型の値に変換する。
// Maybe（結果なし）と nil ポインタは null になる。
func (a *assembler) serialize(t *ast.Type, v any) (any, error) {
	rv := reflect.ValueOf(v)
	if rv.IsValid() {
		if _, ok := maybeElem(rv.Type()); ok {
			if !rv.FieldByName("OK").Bool() {
				return nil, nil
			}
			rv = rv.FieldByName("Val")
		}
	}
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil, nil
	}
	name := t.Name()
	k := rv.Kind()
	switch name {
	case "String":
		if k == reflect.String {
			return rv.String(), nil
		}
	case "ID":
		switch {
		case k == reflect.String:
			return rv.String(), nil
		case k >= reflect.Int && k <= reflect.Int64:
			return strconv.FormatInt(rv.Int(), 10), nil
		}
	case "Int":
		if k >= reflect.Int && k <= reflect.Int64 {
			n := rv.Int()
			if n > math.MaxInt32 || n < math.MinInt32 {
				return nil, fmt.Errorf("Int cannot represent %d (32-bit)", n)
			}
			return n, nil
		}
	case "Float":
		if k == reflect.Float32 || k == reflect.Float64 {
			f := rv.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fmt.Errorf("Float cannot represent %v", f)
			}
			return f, nil
		}
	case "Boolean":
		if k == reflect.Bool {
			return rv.Bool(), nil
		}
	default:
		def := a.st.e.reg.schema.Types[name]
		if def != nil && def.Kind == ast.Enum {
			if k != reflect.String {
				break
			}
			s := rv.String()
			if def.EnumValues.ForName(s) == nil {
				return nil, fmt.Errorf("enum %s has no value %q", name, s)
			}
			return s, nil
		}
		if fn := a.st.e.reg.scalars[name]; fn != nil {
			return fn(rv.Interface())
		}
	}
	return nil, fmt.Errorf("%s cannot represent Go type %s", name, rv.Type())
}
