package gqllite

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"

	"github.com/aq35/gqllite-lab/gqllite/scope"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// Request は GraphQL リクエスト。
type Request struct {
	Query         string         `json:"query"`
	OperationName string         `json:"operationName"`
	Variables     map[string]any `json:"variables"`
	// Extensions はリクエストの拡張（persistedQuery など）。
	Extensions map[string]any `json:"extensions,omitempty"`
}

// Response は GraphQL レスポンス。
type Response struct {
	Data   *ordered // nil かつ HasData なら "data": null
	Errors []*Error
	// HasData は実行段階まで進んだかどうか。パース・検証・計画のエラーでは data キー自体を出さない。
	HasData bool
	// Stats はログと観測用（レスポンスには出さない）。
	Stats Stats
	// Debug は ExecOptions.Debug のときだけ付く（extensions.debug）。
	Debug *Debug
}

// Stats は 1 リクエストの実行統計。
type Stats struct {
	Depth      int
	Aliases    int
	Levels     int
	Fetches    int // Store の呼び出し回数（Fetch・CountBy・Count）
	BatchCalls int // Batch 関数の呼び出し回数
	CacheHit   bool
	PlanCached bool  // 計画をキャッシュから再利用した
	PrunedRows int   // Non-Null の失敗で null になると確定したため、子を取得しなかった行の数
	Cost       int64 // 計画から見積もったコスト（Config.MaxCost と比べる値）

	// 追跡（observe.go）
	OperationHash string
	Outcome       Outcome
	QueueWait     time.Duration     // 実行の枠を待った時間
	MemoHits      int               // リクエスト内の再利用で取得しなかったキーの数（計画の再利用は PlanCached）
	Access        []AccessDecision  // Policy の判定（判定した順）
	Denied        []Denial          // フィールド認可で拒否したフィールドと規則
	Annotations   map[string]string // アプリの注釈（Annotate）
	// UntrustedDocument は PersistedTrustedReport で、許可リストに無いクエリを受け付けたこと
	UntrustedDocument bool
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
	if r.Debug != nil {
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		b, err := json.Marshal(map[string]any{"debug": r.Debug})
		if err != nil {
			return nil, err
		}
		buf.WriteString(`"extensions":`)
		buf.Write(b)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// ==== 観測用フック ====

// FetchEvent は Store の呼び出し 1 回の記録。
type FetchEvent struct {
	Level   int    // 階層（1 始まり）
	Op      string // "fetch" / "countBy" / "count"
	Table   string
	Scope   string
	Columns []string
	Fields  []string // "source": 取得元に要求した部分（ItemRequest.Fields・PageRequest.Fields）
	InCol   string
	Keys    []any
	Rows    int
	Err     error
	Start   time.Time
	Elapsed time.Duration
	// Ctx はリクエストの context（OnRequest が返したもの）。トレースの親スパンを取り出すのに使う
	Ctx context.Context
}

// BatchEvent は Batch 関数の呼び出し 1 回の記録。
type BatchEvent struct {
	Level    int  // 階層（1 始まり）
	Each     bool // LoadEach
	Name     string
	Scope    string
	Keys     []any // 渡したキー
	Returned []any // 返ってきたキー（Values と Errors。要求していないキーも含む）
	Err      error // 呼び出し全体のエラー
	Start    time.Time
	Elapsed  time.Duration // 呼び出しにかかった時間
	Ctx      context.Context
}

// RequestInfo はリクエストの始まりに分かること。
type RequestInfo struct {
	OperationName string
	Query         string // Persisted Query のハッシュだけのリクエストでは空。テレメトリには出さず OperationHash を使う
	PersistedHash string
	// OperationHash はクエリ本文の SHA-256（本文が無ければ Persisted Query のハッシュ）
	OperationHash string
	RequestID     string // ctx の WithRequestID（Handler が検証して入れる）
	TraceID       string // ctx の WithTraceID（検証済みの traceparent）
	Principal     *Principal
}

// Hooks は実行の観測点。テスト（gqltest）とメトリクスに使う。呼び出しは並行に起こりうる。
type Hooks struct {
	OnFetch func(FetchEvent)
	OnBatch func(BatchEvent)
	// OnRequest はリクエストの始まりに呼ばれる。返した context で実行し（FetchEvent.Ctx などに渡る）、
	// 終わりに done を呼ぶ（Response は Stats と Errors を含む）。トレースのスパンを張るのに使う
	OnRequest func(ctx context.Context, info RequestInfo) (context.Context, func(*Response))
}

// CombineHooks は複数のフックをまとめる（gqltest の記録と OpenTelemetry を同時に使うときなど）。呼ぶ順は引数の順。
func CombineHooks(hs ...Hooks) Hooks {
	var out Hooks
	var fetch []func(FetchEvent)
	var batch []func(BatchEvent)
	var req []func(context.Context, RequestInfo) (context.Context, func(*Response))
	for _, h := range hs {
		if h.OnFetch != nil {
			fetch = append(fetch, h.OnFetch)
		}
		if h.OnBatch != nil {
			batch = append(batch, h.OnBatch)
		}
		if h.OnRequest != nil {
			req = append(req, h.OnRequest)
		}
	}
	if len(fetch) > 0 {
		out.OnFetch = func(ev FetchEvent) {
			for _, f := range fetch {
				f(ev)
			}
		}
	}
	if len(batch) > 0 {
		out.OnBatch = func(ev BatchEvent) {
			for _, f := range batch {
				f(ev)
			}
		}
	}
	if len(req) > 0 {
		out.OnRequest = func(ctx context.Context, info RequestInfo) (context.Context, func(*Response)) {
			dones := make([]func(*Response), 0, len(req))
			for _, f := range req {
				var d func(*Response)
				ctx, d = f(ctx, info)
				if d != nil {
					dones = append(dones, d)
				}
			}
			return ctx, func(r *Response) {
				for i := len(dones) - 1; i >= 0; i-- {
					dones[i](r)
				}
			}
		}
	}
	return out
}

// Hooks は設定済みのフックを返す（CombineHooks で追加するときに使う）。
func (e *Engine) Hooks() Hooks { return e.hooks }

// ==== Engine ====

// Engine はクエリを計画して実行する。
type Engine struct {
	reg    *Registry
	store  sqlrepo.Store
	cfg    Config
	log    *slog.Logger
	cache  *lru[docEntry]
	plans  *lru[*queryPlan]
	apq    *lru[string] // APQ で登録されたクエリ（ハッシュ → 本文）
	hooks  Hooks
	errMap ErrorMapper
	admit  *admission
}

// New は Registry を検証して Engine を作る。登録とスキーマの不整合はここですべてまとめて報告する。
func New(reg *Registry, store sqlrepo.Store, cfg Config, logger *slog.Logger) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := reg.validate(); err != nil {
		return nil, err
	}
	if store == nil && len(reg.tables) > 0 {
		return nil, errors.New("gqllite: store is nil (tables are registered)")
	}
	if logger == nil {
		logger = slog.Default()
	}
	for _, b := range reg.batches {
		if b.each {
			logger.Warn("gqllite: LoadEach is called once per key (outside the N+1 guarantee)", "loader", b.name)
		}
	}
	for _, t := range reg.tables {
		if t.unscoped != "" {
			logger.Warn("gqllite: unscoped table (no tenant predicate)", "table", t.name, "reason", t.unscoped)
		}
	}
	if cfg.DebugEnabled {
		logger.Warn("gqllite: debug output is enabled (SQL and internal errors are returned to permitted requests)", "debug_role", cfg.DebugRole)
	}
	return &Engine{reg: reg, store: store, cfg: cfg, log: logger, cache: newLRU[docEntry](cfg.ASTCacheSize), plans: newLRU[*queryPlan](cfg.PlanCacheSize), apq: newLRU[string](cfg.APQCacheSize), admit: newAdmission(cfg)}, nil
}

// SetHooks は観測用フックを設定する。リクエストを処理し始める前に呼ぶこと。
func (e *Engine) SetHooks(h Hooks) { e.hooks = h }

// Config は設定を返す。
func (e *Engine) Config() Config { return e.cfg }

// Schema は公開スキーマを返す。
func (e *Engine) Schema() *ast.Schema { return e.reg.schema }

// Execute はリクエストを処理する。principal は nil でもよい（その場合 DB を引くフィールドは UNAUTHENTICATED）。
func (e *Engine) Execute(ctx context.Context, principal *Principal, req Request) *Response {
	return e.ExecuteWith(ctx, principal, req, ExecOptions{})
}

// ExecOptions は 1 リクエストだけの実行オプション。
type ExecOptions struct {
	// Debug は extensions.debug（計画・階層ごとの取得と Batch・SQL・時間）を付ける。
	// Config.DebugEnabled が false なら無視する。
	Debug bool
}

// ExecuteWith は Execute にオプションを付けたもの。
func (e *Engine) ExecuteWith(ctx context.Context, principal *Principal, req Request, opts ExecOptions) *Response {
	resp := &Response{}
	phash, _ := persistedHash(req.Extensions)
	resp.Stats.OperationHash = OperationHash(req.Query)
	if resp.Stats.OperationHash == "" {
		resp.Stats.OperationHash = phash
	}
	if h := e.hooks.OnRequest; h != nil {
		var done func(*Response)
		ctx, done = h(ctx, RequestInfo{OperationName: req.OperationName, Query: req.Query, PersistedHash: phash, OperationHash: resp.Stats.OperationHash,
			RequestID: RequestIDFrom(ctx), TraceID: TraceIDFrom(ctx), Principal: principal})
		if done != nil {
			defer func() { done(resp) }()
		}
	}
	ann := &annotations{m: map[string]string{}}
	ctx = context.WithValue(ctx, ctxAnnotations, ann)
	defer func() {
		resp.Stats.Annotations = ann.snapshot()
		resp.Stats.Outcome = Classify(resp)
	}()

	// 実行の枠（admission.go）。パースより前に取る（パースと検証も CPU を使う）
	waitStart := time.Now()
	release, reason := e.admit.acquire(ctx, principal)
	resp.Stats.QueueWait = time.Since(waitStart)
	if release == nil {
		resp.Errors = []*Error{overloaded(reason)}
		return resp
	}
	defer release()
	var dbg *debugCollector
	if opts.Debug && e.cfg.DebugEnabled && (e.cfg.DebugRole == "" || principal.HasRole(e.cfg.DebugRole)) {
		dbg = newDebugCollector()
		dbg.binds = e.cfg.DebugBindValues
		resp.Debug = dbg.out
		ctx = sqlrepo.WithTrace(ctx, dbg.sql)
		defer dbg.finish(resp)
	}

	// 0. Persisted Query（ハッシュ → 本文。許可リストの検査もここ）
	query, perr := e.resolveQuery(req)
	if perr != nil {
		resp.Errors = []*Error{perr}
		return resp
	}
	req.Query = query
	if e.cfg.PersistedQueries == PersistedTrustedReport {
		_, trusted := e.cfg.TrustedDocuments[QueryHash(query)]
		resp.Stats.UntrustedDocument = !trusted
	}

	// 1. パースと検証（結果はクエリ文字列単位でキャッシュ）
	doc, gerrs, hit := e.load(req.Query)
	dbg.mark("parse")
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

	// 3. 変数の型変換と検証
	vars, err := validator.VariableValues(e.reg.schema, op, req.Variables)
	if err != nil {
		resp.Errors = []*Error{NewError(CodeBadUserInput, "%s", err.Error())}
		return resp
	}
	if err := e.reg.coerceVariables(op, vars); err != nil {
		resp.Errors = []*Error{NewError(CodeBadUserInput, "invalid variable %s", err.Error())}
		return resp
	}

	// 4. 計画（深さ・エイリアス・ページサイズ・フィールド認可をここで確定。I/O はまだしない）
	// 計画は変数と主体（ロール）に依存するので、それらをキーにしてキャッシュする。計画は実行中に変更しない
	pkey := planKey(req.Query, op.Name, vars, principal, e.reg.granted(principal))
	plan, cached := e.plans.get(pkey)
	if !cached {
		var perr *Error
		plan, perr = buildPlan(e.reg, e.cfg, op, vars, principal)
		if perr != nil {
			dbg.mark("plan")
			resp.Errors = []*Error{perr}
			return resp
		}
		e.plans.put(pkey, plan)
	}
	resp.Stats.PlanCached = cached
	dbg.mark("plan")
	dbg.plan(plan)
	resp.Stats.Depth, resp.Stats.Aliases, resp.Stats.Levels = plan.depth, plan.aliases, len(plan.levels)
	resp.Stats.Cost = plan.cost
	resp.Stats.Denied = plan.denials

	// 5. 実行（階層 × 段）
	ctx, cancel := context.WithTimeout(ctx, e.cfg.QueryTimeout)
	defer cancel()
	st := &execState{e: e, ctx: ctx, principal: principal, plan: plan, states: map[*objectSet]*setState{}, dbg: dbg}
	if principal != nil {
		st.scope, st.scopeErr = scope.New(principal.TenantID)
	} else {
		st.scopeErr = scope.ErrNoScope
	}
	st.run()
	dbg.mark("execute")

	// 6. 組み立て（Null 伝播を含む）
	a := &assembler{st: st, mask: e.cfg.MaskInternalErrors, cfg: e.cfg}
	data, ok := a.root(plan.root)
	a.finish()
	dbg.mark("assemble")
	resp.HasData = true
	if ok {
		resp.Data = data
	}
	resp.Errors = a.errs
	resp.Stats.Fetches, resp.Stats.BatchCalls = int(st.fetches.Load()), int(st.batchCalls.Load())
	resp.Stats.PrunedRows = st.pruned
	resp.Stats.MemoHits = int(st.memoHits.Load())
	resp.Stats.Access = st.decisions
	return resp
}

func (e *Engine) load(query string) (*ast.QueryDocument, []*Error, bool) {
	if ent, ok := e.cache.get(query); ok {
		return ent.doc, ent.errs, true
	}
	var ent docEntry
	doc, err := parser.ParseQuery(&ast.Source{Input: query})
	if err != nil {
		ent.errs = parseErrors(err)
	} else if list := validator.Validate(e.reg.schema, doc); len(list) > 0 {
		ent.errs = fromGQLErrors(list, CodeValidationFailed)
	} else {
		ent.doc = doc
	}
	e.cache.put(query, ent)
	return ent.doc, ent.errs, false
}

// ==== 実行状態（ExecState）====

type result struct {
	v   any
	err error
}

// rowData は取得した 1 行と、その行について計算した値。
type rowData struct {
	raw    map[string]any
	vals   map[*node]result
	self   any             // BindSource のオブジェクトの値
	parts  map[string]bool // 取得元の行: 取得済みの部分（nil は全部）
	dead   bool            // すべての位置で null になると確定した（子は取得しない）
	cursor string          // 取得元の一覧の行のカーソル（SQL の行は並び順の列から作る）
}

// setState は objectSet 1 つ分の取得結果。
type setState struct {
	err      error
	keys     []any // この集合が要求したキー（WhereIn の値）
	rows     []*rowData
	byKey    map[string]*rowData   // Lookup・BelongsTo
	byParent map[string][]*rowData // HasMany・List（親のキー。Query 直下の List は ""）
	hasNext  map[string]bool
	total    map[string]int64
	totalErr error
	byRow    map[*rowData][]*rowData // Nested: 親の行 → 子（BindSource の値）
	keyErr   map[string]error        // 取得元: 親のキーごとの失敗（部分的な失敗）
}

func (s *setState) add(raw map[string]any) *rowData {
	r := &rowData{raw: raw, vals: map[*node]result{}}
	s.rows = append(s.rows, r)
	return r
}

type execState struct {
	e         *Engine
	ctx       context.Context
	principal *Principal
	scope     scope.Tenant
	scopeErr  error
	plan      *queryPlan
	states    map[*objectSet]*setState

	fetches    atomic.Int64
	batchCalls atomic.Int64
	memoHits   atomic.Int64
	decisions  []AccessDecision // accMu で守る
	level      int              // 実行中の階層（1 始まり。階層の切り替えは逐次なので並行に読んでよい）
	dbg        *debugCollector
	pruned     int

	srcMu    sync.Mutex
	memo     map[memoKey]memoEntry // リクエスト内の再利用（Batch・ItemSource。§20.5）
	accMu    sync.Mutex
	accesses map[*Policy]accessResult // Policy の判定（リクエストごとに 1 回）
}

func (st *execState) run() {
	for i, level := range st.plan.levels {
		st.level = i + 1
		start := time.Now()
		st.fetchLevel(level)
		st.evalLevel(level)
		pruned := 0
		if i+1 < len(st.plan.levels) {
			pruned = st.prune(level)
		}
		st.dbg.levelDone(st.level, time.Since(start), pruned)
	}
}

// prune は、Non-Null のフィールドが失敗して、レスポンス上のすべての位置で null になると確定した行に印を付ける。
// 印の付いた行のキーは次の階層の取得に使わない（どうせ捨てる子を取らない。設計書 R5）。
func (st *execState) prune(level []*objectSet) int {
	n := 0
	for _, s := range level {
		state := st.states[s]
		if state.err != nil || len(s.positions) == 0 {
			continue
		}
		for _, r := range state.rows {
			dead := true
			for _, pos := range s.positions {
				if !nullsObject(pos, r) {
					dead = false
					break
				}
			}
			if dead {
				r.dead = true
				n++
			}
		}
	}
	st.pruned += n
	return n
}

// nullsObject は、行 r をこの選択（pos）で書くと Non-Null のフィールドが失敗してオブジェクトが null になるか。
// 子の取得結果がまだ無いので、この階層で確定している値（列・計算・Batch・親のキー）の失敗だけを見る。
func nullsObject(pos []*respNode, r *rowData) bool {
	for _, n := range pos {
		if !nonNull(n.typ) {
			continue
		}
		var v *node
		switch n.kind {
		case respValue:
			v = n.value
		case respBelongsTo, respList, respConnection, respNested, respOneOf:
			v = n.rel.parentKey
		default:
			continue
		}
		if res, ok := r.vals[v]; ok && res.err != nil {
			return true
		}
	}
	return false
}

// parallel は fns を Config.DBConcurrency 個ずつ並列に実行する。
func (st *execState) parallel(fns []func()) {
	if len(fns) == 1 {
		fns[0]()
		return
	}
	sem := make(chan struct{}, st.e.cfg.DBConcurrency)
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		sem <- struct{}{}
		go func(fn func()) {
			defer func() { <-sem; wg.Done() }()
			fn()
		}(fn)
	}
	wg.Wait()
}

// ---- 取得（SQL）----

type fetchKind int

const (
	fetchByKey fetchKind = iota + 1 // Lookup・BelongsTo: WHERE key IN (...)
	fetchMany                       // HasMany（リスト）: WHERE fk IN (...) ORDER BY ...
	fetchPage                       // HasMany（Connection）: 親ごとに ROW_NUMBER で first+1 件
	fetchRoot                       // Query 直下の List: ORDER BY ... LIMIT first+1
)

// fetchGroup は 1 回の取得にまとめる集合のグループ。列とキーは和集合。
type fetchGroup struct {
	kind      fetchKind
	table     *tableDef
	col       string
	page      *pageArgs
	order     []sqlrepo.Order
	sets      []*objectSet
	cols      []string
	colSeen   map[string]bool
	keys      []any
	keySeen   map[string]bool
	needCount bool

	rows   []map[string]any
	counts map[string]int64
	total  int64
	err    error
	cntErr error
}

func (g *fetchGroup) addCols(cols ...string) {
	for _, c := range cols {
		if !g.colSeen[c] {
			g.colSeen[c] = true
			g.cols = append(g.cols, c)
		}
	}
}

func (st *execState) fetchLevel(level []*objectSet) {
	var groups []*fetchGroup
	var srcSets []*objectSet
	index := map[string]*fetchGroup{}
	for _, s := range level {
		state := &setState{byKey: map[string]*rowData{}, byParent: map[string][]*rowData{}, hasNext: map[string]bool{}, total: map[string]int64{}, keyErr: map[string]error{}}
		st.states[s] = state
		if s.origin == originSource && s.src.kind == sourceValue {
			srcSets = append(srcSets, s) // RootValue は匿名でも呼ぶ（fn が主体を見て決める）
			continue
		}
		if st.scopeErr != nil {
			state.err = st.scopeErr
			continue
		}
		if s.origin == originNested {
			st.nested(s, state)
			continue
		}
		if s.origin == originSource {
			srcSets = append(srcSets, s)
			continue
		}
		var kind fetchKind
		var col string
		var order []sqlrepo.Order
		switch s.origin {
		case originLookup:
			kind, col = fetchByKey, s.root.key.column
			state.keys = []any{s.key}
		case originList:
			kind, order = fetchRoot, s.page.order
		case originRelation:
			ps := st.states[s.parent]
			if ps.err != nil {
				state.err = ps.err
				continue
			}
			state.keys = parentKeys(ps, s.rel)
			col = s.rel.childKey.column
			switch {
			case s.rel.kind == relBelongsTo:
				kind = fetchByKey
			case s.page != nil:
				kind, order = fetchPage, s.page.order
			default:
				kind, order = fetchMany, s.rel.list.sqlOrder(s.table)
			}
		}
		gk := fmt.Sprintf("%d|%s|%s", kind, s.table.name, col)
		switch kind {
		case fetchPage:
			gk += "|" + s.page.key()
		case fetchRoot:
			gk += fmt.Sprintf("|set%d", s.id)
		case fetchMany:
			gk += "|" + (&pageArgs{order: order}).key()
		}
		g := index[gk]
		if g == nil {
			g = &fetchGroup{kind: kind, table: s.table, col: col, page: s.page, order: order, colSeen: map[string]bool{}, keySeen: map[string]bool{}}
			index[gk] = g
			groups = append(groups, g)
		}
		g.sets = append(g.sets, s)
		g.addCols(s.cols...)
		for _, o := range order {
			g.addCols(o.Column)
		}
		if s.needCount {
			g.needCount = true
		}
		for _, k := range state.keys {
			ks := sqlrepo.KeyString(k)
			if !g.keySeen[ks] {
				g.keySeen[ks] = true
				g.keys = append(g.keys, k)
			}
		}
	}

	fns := make([]func(), 0, len(groups))
	for _, g := range groups {
		if g.kind != fetchRoot && len(g.keys) == 0 {
			continue // 空の IN は発行しない
		}
		g := g
		fns = append(fns, func() { st.fetchGroup(g) })
	}
	srcGroups, srcFns := st.prepareSources(srcSets)
	fns = append(fns, srcFns...)
	if len(fns) > 0 {
		st.parallel(fns)
	}
	for _, g := range groups {
		st.distribute(g)
	}
	for _, g := range srcGroups {
		st.distributeSource(g)
	}
}

// nested は親の行の値から、BindSource のオブジェクトの行を作る（SQL は発行しない）。
// 親の値がエラーの行は子を作らない（組み立てのときに親のフィールドでエラーにする）。
func (st *execState) nested(s *objectSet, state *setState) {
	ps := st.states[s.parent]
	if ps.err != nil {
		state.err = ps.err
		return
	}
	state.byRow = map[*rowData][]*rowData{}
	for _, r := range ps.rows {
		if r.dead {
			continue
		}
		res := r.vals[s.rel.parentKey]
		if res.err != nil {
			continue
		}
		var vals []any
		switch s.rel.mode {
		case nestedOne:
			vals = []any{res.v}
		case nestedOpt:
			rv := reflect.ValueOf(res.v)
			if rv.FieldByName("OK").Bool() {
				vals = []any{rv.FieldByName("Val").Interface()}
			}
		case nestedList:
			rv := reflect.ValueOf(res.v)
			for i := 0; i < rv.Len(); i++ {
				vals = append(vals, rv.Index(i).Interface())
			}
		}
		for _, v := range vals {
			c := state.add(nil)
			c.self = v
			state.byRow[r] = append(state.byRow[r], c)
		}
	}
}

// parentKeys は親の行ごとのキーの値（重複なし・nil を除く）を返す。OneOf の分岐なら、判別値が一致する行だけ。
func parentKeys(ps *setState, rel *relation) []any {
	var keys []any
	seen := map[string]bool{}
	n := rel.parentKey
	for _, r := range ps.rows {
		if r.dead {
			continue
		}
		if rel.discr != nil && !tagMatches(r.vals[rel.discr], rel.tag) {
			continue
		}
		res := r.vals[n]
		if res.err != nil {
			continue
		}
		k, ok := plainKey(res.v)
		if !ok {
			continue
		}
		ks := sqlrepo.KeyString(k)
		if !seen[ks] {
			seen[ks] = true
			keys = append(keys, k)
		}
	}
	return keys
}

// tagMatches は判別値の結果が tag と一致するか。
func tagMatches(res result, tag string) bool {
	if res.err != nil {
		return false
	}
	k, ok := plainKey(res.v)
	return ok && sqlrepo.KeyString(k) == tag
}

// plainKey はキーの値をドライバが受け付ける基本型（string・int64・uint64・float64・bool・time.Time）にそろえる。
// nil ポインタ（BelongsToOpt の NULL）なら false。
func plainKey(v any) (any, bool) {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, false
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil, false
	}
	if rv.Type() == timeType {
		return rv.Interface(), true
	}
	switch rv.Kind() {
	case reflect.String:
		return rv.String(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint(), true
	case reflect.Float32, reflect.Float64:
		return rv.Float(), true
	case reflect.Bool:
		return rv.Bool(), true
	}
	return rv.Interface(), true
}

func (st *execState) hookFetch(ev FetchEvent) {
	st.fetches.Add(1)
	ev.Level, ev.Ctx = st.level, st.ctx
	ev.Start = time.Now().Add(-ev.Elapsed)
	st.dbg.fetch(ev)
	if h := st.e.hooks.OnFetch; h != nil {
		h(ev)
	}
}

func (st *execState) fetchGroup(g *fetchGroup) {
	repo, store := g.table.repo, st.e.store
	// リソース単位の認可（RestrictTable）: 一覧・単件・リレーション・件数のすべてに同じ条件を付ける
	acl, deny, err := st.tableCond(g.table)
	if err != nil {
		g.err = err
		return
	}
	if deny {
		g.counts = map[string]int64{} // SQL を発行しない（一覧は空、単件は null、件数は 0）
		return
	}
	spec, err := repo.Spec(st.scope, g.cols)
	if err != nil {
		g.err = err
		return
	}
	spec.Where(acl...)
	switch g.kind {
	case fetchByKey:
		spec.WhereIn(g.col, g.keys)
	case fetchMany:
		spec.WhereIn(g.col, g.keys).OrderBy(g.order...)
	case fetchPage:
		spec.WhereIn(g.col, g.keys).Where(g.page.where...).OrderBy(g.order...).After(g.page.after).PerPartition(g.col, g.page.first+1)
	case fetchRoot:
		spec.Where(g.page.where...).OrderBy(g.order...).After(g.page.after).Limit(g.page.first + 1)
	}
	start := time.Now()
	g.rows, g.err = store.Fetch(st.ctx, spec)
	st.hookFetch(FetchEvent{Op: "fetch", Table: g.table.name, Scope: st.scope.ID(), Columns: g.cols, InCol: g.col, Keys: g.keys, Rows: len(g.rows), Err: g.err, Elapsed: time.Since(start)})
	if g.err != nil || !g.needCount {
		return
	}
	cs, err := repo.Spec(st.scope, []string{g.table.pk.column})
	if err != nil {
		g.cntErr = err
		return
	}
	cs.Where(acl...).Where(g.page.where...)
	switch g.kind {
	case fetchPage:
		cs.WhereIn(g.col, g.keys)
		start = time.Now()
		g.counts, g.cntErr = store.CountBy(st.ctx, cs, g.col)
		st.hookFetch(FetchEvent{Op: "countBy", Table: g.table.name, Scope: st.scope.ID(), InCol: g.col, Keys: g.keys, Err: g.cntErr, Elapsed: time.Since(start)})
	case fetchRoot:
		start = time.Now()
		g.total, g.cntErr = store.Count(st.ctx, cs)
		st.hookFetch(FetchEvent{Op: "count", Table: g.table.name, Scope: st.scope.ID(), Err: g.cntErr, Elapsed: time.Since(start)})
	}
}

// distribute は取得した行を、グループ内の各集合に振り分ける。
func (st *execState) distribute(g *fetchGroup) {
	byCol := map[string][]map[string]any{}
	if g.kind != fetchRoot {
		for _, raw := range g.rows {
			ks := sqlrepo.KeyString(raw[g.col])
			byCol[ks] = append(byCol[ks], raw)
		}
	}
	for _, s := range g.sets {
		state := st.states[s]
		if g.err != nil {
			state.err = g.err
			continue
		}
		state.totalErr = g.cntErr
		switch g.kind {
		case fetchByKey:
			for _, k := range state.keys {
				ks := sqlrepo.KeyString(k)
				if raws := byCol[ks]; len(raws) > 0 {
					state.byKey[ks] = state.add(raws[0])
				}
			}
		case fetchMany:
			for _, k := range state.keys {
				ks := sqlrepo.KeyString(k)
				for _, raw := range byCol[ks] {
					state.byParent[ks] = append(state.byParent[ks], state.add(raw))
				}
			}
		case fetchPage:
			for _, k := range state.keys {
				ks := sqlrepo.KeyString(k)
				raws := byCol[ks]
				if len(raws) > s.page.first {
					raws, state.hasNext[ks] = raws[:s.page.first], true
				}
				for _, raw := range raws {
					state.byParent[ks] = append(state.byParent[ks], state.add(raw))
				}
				state.total[ks] = g.counts[ks]
			}
		case fetchRoot:
			raws := g.rows
			if len(raws) > s.page.first {
				raws, state.hasNext[""] = raws[:s.page.first], true
			}
			for _, raw := range raws {
				state.byParent[""] = append(state.byParent[""], state.add(raw))
			}
			state.total[""] = g.total
		}
	}
}

// ---- 値の評価（段）----

// evalLevel は階層内の値を、依存の深さ（段）の順に評価する。
// 各段では先に Batch を（Batch 定義ごとに 1 回へまとめて）呼び、その後に列の変換と純粋な計算を行う。
func (st *execState) evalLevel(level []*objectSet) {
	maxDepth := 0
	for _, s := range level {
		if s.maxDepth > maxDepth {
			maxDepth = s.maxDepth
		}
	}
	for d := 0; d <= maxDepth; d++ {
		st.runBatches(level, d)
		for _, s := range level {
			state := st.states[s]
			if state.err != nil {
				continue
			}
			for _, n := range s.eval {
				if n.depth != d || n.kind == nBatch {
					continue
				}
				for _, r := range state.rows {
					r.vals[n] = st.evalPure(n, r)
				}
			}
		}
	}
}

func (st *execState) evalPure(n *node, r *rowData) (res result) {
	switch n.kind {
	case nColumn:
		raw, ok := r.raw[n.column]
		if !ok {
			return result{err: &internalError{code: CodeInternal, err: fmt.Errorf("%s: column %s was not fetched", n, n.column)}}
		}
		v, err := n.decode(raw)
		if errors.Is(err, errUnexpectedNull) {
			return result{err: &internalError{code: CodeUnexpectedNull, err: fmt.Errorf("%s: column %s is NULL but %s cannot hold NULL (use a pointer type)", n, n.column, n.out)}}
		}
		if err != nil {
			return result{err: &internalError{code: CodeInternal, err: fmt.Errorf("%s: %w", n, err)}}
		}
		return result{v: v}
	case nConst:
		return result{v: n.constVal}
	case nSelf:
		if r.self == nil {
			return result{err: &internalError{code: CodeInternal, err: fmt.Errorf("%s: not a BindSource object", n)}}
		}
		return result{v: r.self}
	case nDerive:
		if n.part != "" && r.parts != nil && !r.parts[n.part] {
			// 取得していない部分をゼロ値で読まない
			return result{err: &internalError{code: CodeInternal, err: fmt.Errorf("%s: part %q was not fetched by the source (it returned only %v)", n, n.part, sortedKeys(r.parts))}}
		}
		args := make([]any, len(n.inputs))
		for i, in := range n.inputs {
			ir := r.vals[in]
			if ir.err != nil {
				return result{err: ir.err}
			}
			args[i] = ir.v
		}
		defer func() {
			if p := recover(); p != nil {
				res = result{err: st.e.panicked("derive", n.String(), p)}
			}
		}()
		v, err := n.fn(args)
		return result{v: v, err: err}
	}
	return result{err: fmt.Errorf("gqllite: unexpected node kind %d", n.kind)}
}

// ---- Batch ----

type batchUse struct {
	n   *node
	row *rowData
	key any
}

type batchGroup struct {
	def  *batchDef
	keys []any
	seen map[any]bool
	uses []batchUse

	mu      sync.Mutex
	vals    map[any]any
	errs    map[any]error
	callErr map[any]error
}

func (st *execState) runBatches(level []*objectSet, d int) {
	var groups []*batchGroup
	index := map[*batchDef]*batchGroup{}
	for _, s := range level {
		state := st.states[s]
		if state.err != nil {
			continue
		}
		for _, n := range s.eval {
			if n.depth != d || n.kind != nBatch {
				continue
			}
			g := index[n.batch]
			for _, r := range state.rows {
				in := r.vals[n.inputs[0]]
				if in.err != nil {
					r.vals[n] = result{err: in.err}
					continue
				}
				if g == nil {
					g = &batchGroup{def: n.batch, seen: map[any]bool{}, vals: map[any]any{}, errs: map[any]error{}, callErr: map[any]error{}}
					index[n.batch] = g
					groups = append(groups, g)
				}
				if !g.seen[in.v] {
					g.seen[in.v] = true
					g.keys = append(g.keys, in.v)
				}
				g.uses = append(g.uses, batchUse{n: n, row: r, key: in.v})
			}
		}
	}
	var fns []func()
	for _, g := range groups {
		size := g.def.maxKeys
		if size <= 0 {
			size = st.e.cfg.BatchMaxKeys
		}
		// 同じリクエストで取得済みのキーは再利用する（別の階層・別の段でも。§20.5）
		var keys []any
		for _, k := range g.keys {
			if m, ok := st.memoGet(g.def.id, keyOf(k)); ok {
				st.memoHits.Add(1)
				switch {
				case m.callErr:
					g.callErr[k] = m.err
				case m.err != nil:
					g.errs[k] = m.err
				case m.ok:
					g.vals[k] = m.v
				}
				continue
			}
			keys = append(keys, k)
		}
		for start := 0; start < len(keys); start += size {
			end := min(start+size, len(keys))
			g, chunk := g, keys[start:end]
			fns = append(fns, func() { st.callBatch(g, chunk) })
		}
	}
	if len(fns) > 0 {
		st.parallel(fns)
	}
	for _, g := range groups {
		for _, u := range g.uses {
			if err := g.callErr[u.key]; err != nil {
				u.row.vals[u.n] = result{err: err}
				continue
			}
			if err, ok := g.errs[u.key]; ok && err != nil {
				u.row.vals[u.n] = result{err: err}
				continue
			}
			v, ok := g.vals[u.key]
			u.row.vals[u.n] = result{v: g.def.wrap(v, ok)}
		}
	}
}

func (st *execState) callBatch(g *batchGroup, keys []any) {
	ctx := st.ctx
	if g.def.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, g.def.timeout)
		defer cancel()
	}
	st.batchCalls.Add(1)
	start := time.Now()
	vals, errs, err := func() (vals map[any]any, errs map[any]error, err error) {
		leave, err := g.def.limit.enter(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer leave()
		defer func() {
			if p := recover(); p != nil {
				err = st.e.panicked("batch", g.def.name, p)
			}
		}()
		return g.def.call(ctx, st.scope, st.principal, keys)
	}()
	if err == nil && ctx.Err() != nil {
		err = ctx.Err() // 期限を過ぎてから返った結果は使わない
	}
	if h := st.e.hooks.OnBatch; h != nil || st.dbg != nil {
		ev := BatchEvent{Level: st.level, Each: g.def.each, Name: g.def.name, Scope: st.scope.ID(), Keys: keys, Err: err, Start: start, Elapsed: time.Since(start), Ctx: st.ctx}
		for k := range vals {
			ev.Returned = append(ev.Returned, k)
		}
		for k := range errs {
			if _, dup := vals[k]; !dup {
				ev.Returned = append(ev.Returned, k)
			}
		}
		st.dbg.batch(ev)
		if h != nil {
			h(ev)
		}
	}
	requested := make(map[any]bool, len(keys))
	for _, k := range keys {
		requested[k] = true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st.srcMu.Lock()
	defer st.srcMu.Unlock()
	if err != nil {
		for _, k := range keys {
			g.callErr[k] = err
			if !isCtxErr(err) {
				st.memoPutLocked(g.def.id, keyOf(k), memoEntry{err: err, callErr: true})
			}
		}
		return
	}
	defer func() {
		for _, k := range keys {
			v, ok := g.vals[k]
			st.memoPutLocked(g.def.id, keyOf(k), memoEntry{v: v, ok: ok, err: g.errs[k]})
		}
	}()
	unexpected := 0
	for k, v := range vals {
		if !requested[k] {
			unexpected++
			continue
		}
		g.vals[k] = v
	}
	for k, e := range errs {
		if !requested[k] {
			unexpected++
			continue
		}
		g.errs[k] = e
	}
	if unexpected > 0 {
		// 要求していないキーの結果は捨てる（他テナントのデータが混ざる経路を作らない）
		st.e.log.Warn("gqllite: batch returned keys that were not requested", "batch", g.def.name, "count", unexpected)
	}
}

// ==== キャッシュ（LRU）====

type docEntry struct {
	doc  *ast.QueryDocument
	errs []*Error
}

// lru は文字列キーの LRU キャッシュ。size が 0 以下なら何も保持しない。
type lru[V any] struct {
	mu    sync.Mutex
	size  int
	ll    *list.List
	items map[string]*list.Element
}

type lruItem[V any] struct {
	key string
	val V
}

func newLRU[V any](size int) *lru[V] {
	return &lru[V]{size: size, ll: list.New(), items: map[string]*list.Element{}}
}

func (c *lru[V]) get(k string) (V, bool) {
	var zero V
	if c.size <= 0 {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.ll.MoveToFront(el)
		return el.Value.(*lruItem[V]).val, true
	}
	return zero, false
}

func (c *lru[V]) put(k string, v V) {
	if c.size <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		el.Value.(*lruItem[V]).val = v
		c.ll.MoveToFront(el)
		return
	}
	c.items[k] = c.ll.PushFront(&lruItem[V]{key: k, val: v})
	for c.ll.Len() > c.size {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.items, old.Value.(*lruItem[V]).key)
	}
}

// planKey は計画のキャッシュのキー。計画が依存するもの（クエリ・operation・変数・主体の有無とロール）をすべて含める。
// リソース単位の認可（Policy）は実行時に判定するので、キーに含めなくても別の利用者の結果は混ざらない。
func planKey(query, op string, vars map[string]any, p *Principal, perms []string) string {
	vb, _ := json.Marshal(vars) // マップのキーは整列される
	auth := "anon"
	if p != nil {
		roles := append([]string(nil), p.Roles...)
		sort.Strings(roles)
		auth = fmt.Sprintf("sub=%t|roles=%s|perms=%s", p.Subject != "", strings.Join(roles, ","), strings.Join(perms, ","))
	}
	return strings.Join([]string{query, op, string(vb), auth}, "\x00")
}

func parseErrors(err error) []*Error {
	var ge *gqlerror.Error
	if errors.As(err, &ge) {
		return fromGQLErrors(gqlerror.List{ge}, CodeParseFailed)
	}
	return []*Error{NewError(CodeParseFailed, "%s", err.Error())}
}
