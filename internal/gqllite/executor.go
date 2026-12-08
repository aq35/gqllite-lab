package gqllite

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
)

// Request は GraphQL リクエスト。
type Request struct {
	Query         string         `json:"query"`
	OperationName string         `json:"operationName"`
	Variables     map[string]any `json:"variables"`
}

// Response は GraphQL レスポンス。
type Response struct {
	Data   *outNode // nil かつ HasData なら "data": null
	Errors []*Error
	// HasData は実行段階まで進んだかどうか。パース・検証・計画のエラーでは data キー自体を出さない。
	HasData bool
	// Stats はログと観測用（レスポンスには出さない）。
	Stats Stats
}

// Stats は 1 リクエストの実行統計。
type Stats struct {
	Depth    int
	Aliases  int
	Levels   int
	SQLCount int
	CacheHit bool
}

// MarshalJSON は仕様どおりの形（data → errors の順）で書き出す。
func (r *Response) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	if r.HasData {
		buf.WriteString(`"data":`)
		if r.Data == nil {
			buf.WriteString("null")
		} else {
			b, err := json.Marshal(r.Data)
			if err != nil {
				return nil, err
			}
			buf.Write(b)
		}
	}
	if len(r.Errors) > 0 {
		if r.HasData {
			buf.WriteByte(',')
		}
		buf.WriteString(`"errors":`)
		b, err := json.Marshal(r.Errors)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// Executor は QueryPlan を幅優先（階層ごと）に実行する。
type Executor struct {
	cat   *Catalog
	db    DB
	cfg   Config
	log   *slog.Logger
	cache *docCache
	onSQL func(SQL) // テスト・観測用フック
}

// NewExecutor は実行エンジンを作る。
func NewExecutor(cat *Catalog, db DB, cfg Config, logger *slog.Logger) (*Executor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Executor{cat: cat, db: db, cfg: cfg, log: logger, cache: newDocCache(cfg.ASTCacheSize)}, nil
}

// OnSQL は SQL 発行ごとに呼ばれるフックを設定する（N+1 の検知テストなどに使う）。
func (e *Executor) OnSQL(fn func(SQL)) { e.onSQL = fn }

// Execute はリクエストを処理する。principal は nil でもよい（その場合 DB を引くフィールドはエラーになる）。
func (e *Executor) Execute(ctx context.Context, principal *Principal, req Request) *Response {
	resp := &Response{}

	// 1. パースと検証（結果はクエリ文字列単位でキャッシュ）
	doc, gerrs, hit := e.load(req.Query)
	resp.Stats.CacheHit = hit
	if gerrs != nil {
		resp.Errors = gerrs
		return resp
	}

	// 2. operation の選択
	op := doc.Operations.ForName(req.OperationName)
	if op == nil {
		resp.Errors = []*Error{NewError(CodeValidationFailed, "operation %q not found", req.OperationName)}
		return resp
	}
	if op.Operation != ast.Query {
		resp.Errors = []*Error{NewError(CodeOperationUnsupported, "only query operations are supported (got %s)", op.Operation)}
		return resp
	}

	// 3. 変数の型変換と検証
	vars, err := validator.VariableValues(e.cat.Schema, op, req.Variables)
	if err != nil {
		resp.Errors = []*Error{NewError(CodeBadUserInput, "%s", err.Error())}
		return resp
	}

	// 4. 取得計画（深さ・エイリアス・ページサイズ・認可をここで確定）
	plan, perr := BuildPlan(e.cat, e.cfg, op, vars, principal)
	if perr != nil {
		resp.Errors = []*Error{perr}
		return resp
	}
	resp.Stats.Depth, resp.Stats.Aliases = plan.Depth, plan.Aliases

	// 5. 実行
	ctx, cancel := context.WithTimeout(ctx, e.cfg.QueryTimeout)
	defer cancel()
	st := &execState{e: e, ctx: ctx, principal: principal, plan: plan}
	if principal != nil {
		if scope, err := NewScope(principal.TenantID); err == nil {
			st.builder, _ = NewBuilder(scope, e.cfg.BatchSize)
		}
	}
	data := st.run()
	resp.HasData = true
	if !st.dataNull {
		resp.Data = data
	}
	resp.Errors = st.errors
	resp.Stats.Levels, resp.Stats.SQLCount = st.levels, st.sqlCount
	return resp
}

func (e *Executor) load(query string) (*ast.QueryDocument, []*Error, bool) {
	if ent, ok := e.cache.get(query); ok {
		return ent.doc, ent.errs, true
	}
	var ent docEntry
	doc, err := parser.ParseQuery(&ast.Source{Input: query})
	if err != nil {
		ent.errs = parseErrors(err)
	} else if list := validator.Validate(e.cat.Schema, doc); len(list) > 0 {
		ent.errs = fromGQLErrors(list, CodeValidationFailed)
	} else {
		ent.doc = doc
	}
	e.cache.put(query, ent)
	return ent.doc, ent.errs, false
}

// ---- レスポンスツリー ----

// outNode はレスポンス中のオブジェクトかリスト。親へのリンクを持ち、null 伝播に使う。
type outNode struct {
	list    bool
	keys    []string
	vals    []any
	parent  *outNode
	idx     int  // 親の vals 内での位置
	nonNull bool // 親の中でこのノードが入っている場所が Non-Null か
	seg     any  // パス要素（レスポンスキーかリストの添字）
	dead    bool // null で置き換えられた
}

func newObject(parent *outNode, idx int, nonNull bool, seg any) *outNode {
	n := &outNode{parent: parent, idx: idx, nonNull: nonNull, seg: seg}
	if parent != nil {
		parent.vals[idx] = n
	}
	return n
}

func newList(parent *outNode, idx int, nonNull bool, seg any, size int) *outNode {
	n := &outNode{list: true, vals: make([]any, size), parent: parent, idx: idx, nonNull: nonNull, seg: seg}
	parent.vals[idx] = n
	return n
}

func (n *outNode) addKey(k string) int {
	n.keys = append(n.keys, k)
	n.vals = append(n.vals, nil)
	return len(n.vals) - 1
}

func (n *outNode) alive() bool {
	for c := n; c != nil; c = c.parent {
		if c.dead {
			return false
		}
	}
	return true
}

func (n *outNode) path() []any {
	var segs []any
	for c := n; c != nil && c.parent != nil; c = c.parent {
		segs = append(segs, c.seg)
	}
	for i, j := 0, len(segs)-1; i < j; i, j = i+1, j-1 {
		segs[i], segs[j] = segs[j], segs[i]
	}
	return segs
}

func (n *outNode) childPath(seg any) []any { return append(n.path(), seg) }

// MarshalJSON はフィールド順を保ったまま書き出す。
func (n *outNode) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := n.write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (n *outNode) write(buf *bytes.Buffer) error {
	if n.list {
		buf.WriteByte('[')
	} else {
		buf.WriteByte('{')
	}
	for i, v := range n.vals {
		if i > 0 {
			buf.WriteByte(',')
		}
		if !n.list {
			kb, _ := json.Marshal(n.keys[i])
			buf.Write(kb)
			buf.WriteByte(':')
		}
		switch x := v.(type) {
		case *outNode:
			if err := x.write(buf); err != nil {
				return err
			}
		default:
			b, err := json.Marshal(x)
			if err != nil {
				return err
			}
			buf.Write(b)
		}
	}
	if n.list {
		buf.WriteByte(']')
	} else {
		buf.WriteByte('}')
	}
	return nil
}

// ---- 実行状態 ----

type task struct {
	node *outNode
	plan *SelectionPlan
	row  Row
}

type execState struct {
	e         *Executor
	ctx       context.Context
	principal *Principal
	plan      *QueryPlan
	builder   *Builder // スコープが無ければ nil（DB を引くと ErrNoScope）

	errors   []*Error
	dataNull bool
	levels   int
	sqlCount int
	mu       sync.Mutex
}

func (st *execState) run() *outNode {
	root := newObject(nil, 0, true, nil)
	level := []task{{node: root, plan: st.plan.Root}}
	for len(level) > 0 {
		st.levels++
		batches := newBatchSet()
		for _, t := range level {
			if !t.node.alive() {
				continue // 親が null 伝播で消えていれば、その下は解決しない
			}
			for _, f := range t.plan.Fields {
				idx := t.node.addKey(f.ResponseKey)
				st.resolveField(t, f, idx, batches)
			}
		}
		level = st.runBatches(batches)
	}
	return root
}

// fieldError はフィールドのエラーを記録し、null 伝播を行う。
func (st *execState) fieldError(obj *outNode, idx int, nonNull bool, path []any, err error) {
	ge := withPath(toPublic(err, st.e.cfg.MaskInternalErrors), path)
	if ge.Code() == CodeInternal {
		st.e.log.Error("gqllite: field error", "path", fmt.Sprint(path), "err", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		ge = withPath(NewError(CodeTimeout, "query timed out"), path)
	}
	st.errors = append(st.errors, ge)
	st.setNull(obj, idx, nonNull)
}

// setNull は obj.vals[idx] を null にする。Non-Null の場所なら、Nullable な祖先まで null を伝播する。
func (st *execState) setNull(obj *outNode, idx int, nonNull bool) {
	obj.vals[idx] = nil
	if !nonNull {
		return
	}
	n := obj
	for {
		n.dead = true
		if n.parent == nil {
			st.dataNull = true
			return
		}
		n.parent.vals[n.idx] = nil
		if !n.nonNull {
			return
		}
		n = n.parent
	}
}

func isNonNull(t *ast.Type) bool { return t != nil && t.NonNull }

func elemNonNull(t *ast.Type) bool { return t != nil && t.Elem != nil && t.Elem.NonNull }

func (st *execState) resolveField(t task, f *FieldPlan, idx int, batches *batchSet) {
	obj := t.node
	nonNull := isNonNull(f.Type)
	path := func() []any { return obj.childPath(f.ResponseKey) }

	switch f.Role {
	case roleTypename:
		obj.vals[idx] = t.plan.TypeName

	case roleIntrospection:
		v, err := st.e.introspect(f, st.plan.Variables)
		if err != nil {
			st.fieldError(obj, idx, nonNull, path(), err)
			return
		}
		if v == nil {
			obj.vals[idx] = nil
			return
		}
		v.parent, v.idx, v.seg, v.nonNull = obj, idx, f.ResponseKey, nonNull
		obj.vals[idx] = v

	case roleDenied:
		st.fieldError(obj, idx, nonNull, path(), f.Denied)

	case roleColumn:
		v, err := st.e.coerceLeaf(f.Type, t.row[f.Meta.Column])
		if err != nil {
			st.fieldError(obj, idx, nonNull, path(), err)
			return
		}
		if v == nil && nonNull {
			st.fieldError(obj, idx, nonNull, path(), fmt.Errorf("column %q is NULL for non-null field", f.Meta.Column))
			return
		}
		obj.vals[idx] = v

	case roleResolver:
		key := t.plan.TypeName + "." + f.Name
		fn := st.e.cat.Resolvers[key]
		v, err := st.callResolver(fn, newRequiredRow(key, f.Meta.Requires, t.row), f.Args)
		if err == nil {
			v, err = st.e.coerceLeaf(f.Type, v)
		}
		if err == nil && v == nil && nonNull {
			err = fmt.Errorf("resolver %s returned null for a non-null field", key)
		}
		if err != nil {
			st.fieldError(obj, idx, nonNull, path(), err)
			return
		}
		obj.vals[idx] = v

	case roleRelation:
		rel := f.Meta.Relation
		key := t.row[rel.ParentColumn()]
		if key == nil {
			// FK が NULL → 子は存在しない
			switch {
			case f.Conn != nil:
				st.buildConnection(obj, idx, f, nil, false, 0, true)
			case rel.Kind == HasMany:
				newList(obj, idx, nonNull, f.ResponseKey, 0)
			case nonNull:
				st.fieldError(obj, idx, nonNull, path(), NewError(CodeNotFound, "%s not found", rel.Target.TypeName))
			}
			return
		}
		switch {
		case f.Conn != nil:
			batches.add(batchPartitioned, rel.Target, rel.TargetColumn(), f.Page, f.Conn.Columns, f.Conn.NeedCount,
				waiter{obj: obj, idx: idx, f: f, key: key})
		case rel.Kind == HasMany:
			batches.add(batchHasMany, rel.Target, rel.TargetColumn(), nil, f.Child.Columns, false,
				waiter{obj: obj, idx: idx, f: f, key: key})
		default:
			batches.add(batchByKey, rel.Target, rel.TargetColumn(), nil, f.Child.Columns, false,
				waiter{obj: obj, idx: idx, f: f, key: key})
		}

	case roleLookup:
		var key any
		for _, v := range f.Args {
			key = v
		}
		batches.add(batchByKey, f.Meta.Target, f.Meta.Lookup, nil, f.Child.Columns, false,
			waiter{obj: obj, idx: idx, f: f, key: key})

	case roleRootConnection:
		batches.add(batchRootPage, f.Meta.Target, "", f.Page, f.Conn.Columns, f.Conn.NeedCount,
			waiter{obj: obj, idx: idx, f: f})
	}
}

func (st *execState) callResolver(fn ResolverFunc, row RequiredRow, args map[string]any) (v any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("resolver panic: %v", r)
		}
	}()
	return fn(st.ctx, row, args)
}

// ---- バッチ ----

type batchKind int

const (
	batchByKey       batchKind = iota + 1 // IN 句で 1 対 1 対応（@lookup / belongsTo）
	batchHasMany                          // IN 句で 1 対多（ページングなし）
	batchPartitioned                      // ROW_NUMBER() による親ごとのページング
	batchRootPage                         // Query 直下の一覧
)

type waiter struct {
	obj *outNode
	idx int
	f   *FieldPlan
	key any
}

// batch は「取得条件が同じ要求」の集まり。エイリアスや親が違っても、条件が同じなら 1 つにまとまる。
type batch struct {
	kind      batchKind
	table     *TableMeta
	keyCol    string
	page      *PageArgs
	cols      *colSet
	needCount bool
	keys      []any
	seen      map[string]bool
	waiters   []waiter

	// 実行結果
	rows   []Row
	byKey  map[string][]Row // キー列の値ごとの行（取得順を保持）
	counts map[string]int
	total  int
	err    error
}

type batchSet struct {
	order []*batch
	index map[string]*batch
}

func newBatchSet() *batchSet { return &batchSet{index: map[string]*batch{}} }

func (bs *batchSet) add(kind batchKind, t *TableMeta, keyCol string, page *PageArgs, cols []string, needCount bool, w waiter) {
	// バッチキー = 種類・テーブル・キー列・正規化したページ条件（認可スコープはリクエスト内で一定）
	k := fmt.Sprintf("%d|%s|%s|%s", kind, t.Table, keyCol, page.key())
	b := bs.index[k]
	if b == nil {
		b = &batch{kind: kind, table: t, keyCol: keyCol, page: page, cols: newColSet(), seen: map[string]bool{}}
		bs.index[k] = b
		bs.order = append(bs.order, b)
	}
	b.cols.add(cols...)
	b.needCount = b.needCount || needCount
	if kind != batchRootPage {
		ks := keyString(w.key)
		if !b.seen[ks] {
			b.seen[ks] = true
			b.keys = append(b.keys, w.key)
		}
	}
	b.waiters = append(b.waiters, w)
}

// runBatches はこの階層のバッチをまとめて（並列に）実行し、結果を配って次の階層のタスクを返す。
func (st *execState) runBatches(bs *batchSet) []task {
	if len(bs.order) == 0 {
		return nil
	}
	sem := make(chan struct{}, st.e.cfg.DBConcurrency)
	var wg sync.WaitGroup
	for _, b := range bs.order {
		wg.Add(1)
		sem <- struct{}{}
		go func(b *batch) {
			defer wg.Done()
			defer func() { <-sem }()
			b.err = st.fetch(b)
		}(b)
	}
	wg.Wait()

	var next []task
	for _, b := range bs.order {
		for _, w := range b.waiters {
			if !w.obj.alive() {
				continue
			}
			if b.err != nil {
				st.fieldError(w.obj, w.idx, isNonNull(w.f.Type), w.obj.childPath(w.f.ResponseKey), b.err)
				continue
			}
			next = st.distribute(b, w, next)
		}
	}
	return next
}

func (st *execState) query(s SQL) ([]Row, error) {
	st.mu.Lock()
	st.sqlCount++
	st.mu.Unlock()
	if st.e.onSQL != nil {
		st.e.onSQL(s)
	}
	return st.e.db.Query(st.ctx, s.Text, s.Args...)
}

func (st *execState) fetch(b *batch) error {
	if st.builder == nil {
		return ErrNoScope // スコープ未設定なら無条件取得はしない
	}
	cols := b.cols.list()
	var sqls []SQL
	var err error
	switch b.kind {
	case batchByKey:
		sqls, err = st.builder.SelectByKeys(b.table, cols, b.keyCol, b.keys, nil)
	case batchHasMany:
		sqls, err = st.builder.SelectByKeys(b.table, cols, b.keyCol, b.keys, []OrderCol{{Column: b.table.PK}})
	case batchPartitioned:
		sqls, err = st.builder.SelectPartitioned(b.table, cols, b.keyCol, b.keys, b.page)
	case batchRootPage:
		var s SQL
		s, err = st.builder.SelectPage(b.table, cols, b.page)
		sqls = []SQL{s}
	}
	if err != nil {
		return err
	}
	for _, s := range sqls {
		rows, err := st.query(s)
		if err != nil {
			return err
		}
		b.rows = append(b.rows, rows...)
	}
	if b.kind != batchRootPage {
		b.byKey = make(map[string][]Row, len(b.keys))
		for _, r := range b.rows {
			k := keyString(r[b.keyCol])
			b.byKey[k] = append(b.byKey[k], r)
		}
	}

	if !b.needCount {
		return nil
	}
	if b.kind == batchRootPage {
		s, err := st.builder.Count(b.table)
		if err != nil {
			return err
		}
		rows, err := st.query(s)
		if err != nil {
			return err
		}
		if len(rows) == 1 {
			n, err := toInt64(rows[0]["__count"])
			if err != nil {
				return err
			}
			b.total = int(n)
		}
		return nil
	}
	sqls, err = st.builder.CountByKeys(b.table, b.keyCol, b.keys)
	if err != nil {
		return err
	}
	b.counts = map[string]int{}
	for _, s := range sqls {
		rows, err := st.query(s)
		if err != nil {
			return err
		}
		for _, r := range rows {
			n, err := toInt64(r["__count"])
			if err != nil {
				return err
			}
			b.counts[keyString(r["__key"])] = int(n)
		}
	}
	return nil
}

// distribute はバッチの結果を 1 つの要求者に渡し、子オブジェクトを次の階層のタスクにする。
func (st *execState) distribute(b *batch, w waiter, next []task) []task {
	f := w.f
	nonNull := isNonNull(f.Type)
	ks := keyString(w.key)
	switch b.kind {
	case batchByKey:
		var found Row
		if rows := b.byKey[ks]; len(rows) > 0 {
			found = rows[0]
		}
		if found == nil {
			if nonNull {
				st.fieldError(w.obj, w.idx, true, w.obj.childPath(f.ResponseKey), NewError(CodeNotFound, "%s not found", b.table.TypeName))
			} else {
				w.obj.vals[w.idx] = nil
			}
			return next
		}
		child := newObject(w.obj, w.idx, nonNull, f.ResponseKey)
		return append(next, task{node: child, plan: f.Child, row: found})

	case batchHasMany:
		rows := b.byKey[ks]
		lst := newList(w.obj, w.idx, nonNull, f.ResponseKey, len(rows))
		for i, r := range rows {
			child := newObject(lst, i, elemNonNull(f.Type), i)
			next = append(next, task{node: child, plan: f.Child, row: r})
		}
		return next

	case batchPartitioned:
		rows := b.byKey[ks]
		hasNext := len(rows) > b.page.First
		if hasNext {
			rows = rows[:b.page.First]
		}
		total, ok := b.counts[ks]
		return st.buildConnectionInto(w.obj, w.idx, f, rows, hasNext, total, ok || !b.needCount, next)

	case batchRootPage:
		rows := b.rows
		hasNext := len(rows) > b.page.First
		if hasNext {
			rows = rows[:b.page.First]
		}
		return st.buildConnectionInto(w.obj, w.idx, f, rows, hasNext, b.total, true, next)
	}
	return next
}

// buildConnection は子の行が 0 件と分かっている Connection を作る（FK が NULL のときなど）。
func (st *execState) buildConnection(obj *outNode, idx int, f *FieldPlan, rows []Row, hasNext bool, total int, totalOK bool) {
	_ = st.buildConnectionInto(obj, idx, f, rows, hasNext, total, totalOK, nil)
}

// buildConnectionInto は Connection / Edge / PageInfo をその場で組み立て、ノードだけを次の階層へ回す。
func (st *execState) buildConnectionInto(obj *outNode, idx int, f *FieldPlan, rows []Row, hasNext bool, total int, totalOK bool, next []task) []task {
	conn := newObject(obj, idx, isNonNull(f.Type), f.ResponseKey)
	order := f.Page.OrderBy
	for _, cf := range f.Child.Fields {
		ci := conn.addKey(cf.ResponseKey)
		switch cf.Role {
		case roleTypename:
			conn.vals[ci] = f.Child.TypeName
		case roleConnTotalCount:
			if !totalOK {
				total = 0
			}
			conn.vals[ci] = total
		case roleConnPageInfo:
			pi := newObject(conn, ci, isNonNull(cf.Type), cf.ResponseKey)
			for _, pf := range cf.Child.Fields {
				pidx := pi.addKey(pf.ResponseKey)
				switch pf.Role {
				case roleTypename:
					pi.vals[pidx] = cf.Child.TypeName
				case rolePageHasNext:
					pi.vals[pidx] = hasNext
				case rolePageEndCursor:
					if len(rows) > 0 {
						pi.vals[pidx] = encodeCursor(rows[len(rows)-1], order)
					}
				}
			}
		case roleConnNodes:
			lst := newList(conn, ci, isNonNull(cf.Type), cf.ResponseKey, len(rows))
			for i, r := range rows {
				n := newObject(lst, i, elemNonNull(cf.Type), i)
				next = append(next, task{node: n, plan: cf.Child, row: r})
			}
		case roleConnEdges:
			lst := newList(conn, ci, isNonNull(cf.Type), cf.ResponseKey, len(rows))
			for i, r := range rows {
				edge := newObject(lst, i, elemNonNull(cf.Type), i)
				for _, ef := range cf.Child.Fields {
					ei := edge.addKey(ef.ResponseKey)
					switch ef.Role {
					case roleTypename:
						edge.vals[ei] = cf.Child.TypeName
					case roleEdgeCursor:
						edge.vals[ei] = encodeCursor(r, order)
					case roleEdgeNode:
						n := newObject(edge, ei, isNonNull(ef.Type), ef.ResponseKey)
						next = append(next, task{node: n, plan: ef.Child, row: r})
					}
				}
			}
		}
	}
	return next
}

// ---- スカラーの出力変換 ----

func (e *Executor) coerceLeaf(t *ast.Type, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	name := t.Name()
	switch name {
	case "ID", "String":
		if tm, ok := v.(time.Time); ok {
			return tm.UTC().Format(time.RFC3339Nano), nil
		}
		return keyString(v), nil
	case "Int":
		n, err := toInt64(v)
		if err != nil {
			return nil, err
		}
		if n > 1<<31-1 || n < -1<<31 {
			return nil, fmt.Errorf("Int cannot represent %d", n)
		}
		return n, nil
	case "Float":
		return toFloat(v)
	case "Boolean":
		switch x := v.(type) {
		case bool:
			return x, nil
		default:
			n, err := toInt64(v)
			if err != nil {
				return nil, err
			}
			return n != 0, nil
		}
	case "DateTime":
		switch x := v.(type) {
		case time.Time:
			return x.UTC().Format(time.RFC3339Nano), nil
		case string:
			return x, nil
		}
		return nil, fmt.Errorf("DateTime cannot represent %T", v)
	}
	def := e.cat.Schema.Types[name]
	if def != nil && def.Kind == ast.Enum {
		s := keyString(v)
		if def.EnumValues.ForName(s) == nil {
			return nil, fmt.Errorf("enum %s has no value %q", name, s)
		}
		return s, nil
	}
	// その他のカスタムスカラーは文字列化して返す
	if tm, ok := v.(time.Time); ok {
		return tm.UTC().Format(time.RFC3339Nano), nil
	}
	if b, ok := v.([]byte); ok {
		return string(b), nil
	}
	return v, nil
}

// ---- AST キャッシュ（LRU） ----

type docEntry struct {
	doc  *ast.QueryDocument
	errs []*Error
}

type docCache struct {
	mu    sync.Mutex
	size  int
	ll    *list.List
	items map[string]*list.Element
}

type cacheItem struct {
	key string
	val docEntry
}

func newDocCache(size int) *docCache {
	return &docCache{size: size, ll: list.New(), items: map[string]*list.Element{}}
}

func (c *docCache) get(k string) (docEntry, bool) {
	if c.size <= 0 {
		return docEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.ll.MoveToFront(el)
		return el.Value.(*cacheItem).val, true
	}
	return docEntry{}, false
}

func (c *docCache) put(k string, v docEntry) {
	if c.size <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		el.Value.(*cacheItem).val = v
		c.ll.MoveToFront(el)
		return
	}
	c.items[k] = c.ll.PushFront(&cacheItem{key: k, val: v})
	for c.ll.Len() > c.size {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.items, old.Value.(*cacheItem).key)
	}
}

func parseErrors(err error) []*Error {
	var ge *gqlerror.Error
	if errors.As(err, &ge) {
		return fromGQLErrors(gqlerror.List{ge}, CodeParseFailed)
	}
	return []*Error{NewError(CodeParseFailed, "%s", err.Error())}
}
