package gqllite

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// ==== 取得計画（FetchPlan）====
//
// objectSet は「同じ取得元・同じ条件で取る行の集合」。レスポンス上の位置は知らない。
// エイリアスや位置が違っても、取得条件（origin・親・キー・ページ条件）が同じなら 1 つにまとまり、必要な列と値は和集合になる。

type originKind int

const (
	originLookup originKind = iota + 1
	originList
	originRelation
	originNested // 親の行の値（Go の値）から作る。SQL は発行しない
	originSource // 取得元（RootValue・ItemSource・ListSource）から取る。SQL は発行しない
)

type objectSet struct {
	id     int
	level  int
	obj    *objectDef
	table  *tableDef
	origin originKind
	parent *objectSet
	rel    *relation
	root   *rootField
	key    any // originLookup・LookupFrom: 型変換済みのキー
	page   *pageArgs
	src    *sourceDef // originSource

	needCount bool
	cols      []string
	colSeen   map[string]bool
	needed    map[*node]bool
	eval      []*node // 必要な値をトポロジカル順に並べたもの（Batch を含む）
	maxDepth  int
	// positions はこの集合の行をオブジェクトとして書くレスポンス上の位置（それぞれの子の respNode）。
	// すべての位置で null になると確定した行の子は取得しない（設計書 R5）。
	positions [][]*respNode
}

func (s *objectSet) addCol(cols ...string) {
	for _, c := range cols {
		if !s.colSeen[c] {
			s.colSeen[c] = true
			s.cols = append(s.cols, c)
		}
	}
}

// require は値 n と、その推移的な依存をこの集合で必要なものとして登録する。
func (s *objectSet) require(n *node) {
	if s.needed[n] {
		return
	}
	s.needed[n] = true
	if n.kind == nColumn {
		s.addCol(n.column)
	}
	for _, in := range n.inputs {
		s.require(in)
	}
}

type setKey struct {
	origin originKind
	src    any // *relation または *rootField（並び順などの静的な条件を含む）
	parent int
	key    string
	page   string
}

type pageArgs struct {
	first    int
	after    []any
	afterRaw string
	order    []sqlrepo.Order
	where    []sqlrepo.Cond // Filter の引数から作った絞り込み
}

func (p *pageArgs) key() string {
	if p == nil {
		return ""
	}
	conds := make([]string, len(p.where))
	for i, c := range p.where {
		conds[i] = c.String()
	}
	return fmt.Sprintf("first=%d|after=%s|order=%s|where=%s", p.first, p.afterRaw, orderKey(p.order), strings.Join(conds, " AND "))
}

func orderKey(order []sqlrepo.Order) string {
	parts := make([]string, len(order))
	for i, o := range order {
		parts[i] = o.String()
	}
	return strings.Join(parts, ",")
}

// ==== レスポンス計画（ResponsePlan）====
//
// respNode はレスポンスの 1 キー。取得方法は知らず、どの objectSet のどの値を書くかだけを持つ。
// エイリアス・path・Null 許容性はノードごとに独立している。

type respKind int

const (
	respTypename respKind = iota + 1
	respValue
	respDenied
	respIntrospection
	respLookup     // Query 直下の Lookup
	respBelongsTo  // オブジェクト 1 件
	respList       // HasMany（リスト）
	respConnection // HasMany / List（Connection）
	respNested     // Nested / NestedOpt / NestedList
	respOneOf      // OneOf（Union / Interface）

	// Connection の内部
	respEdges
	respNodes
	respPageInfo
	respTotalCount
	respCursor
	respEdgeNode
	respHasNext
	respEndCursor
)

type respNode struct {
	key      string
	name     string
	typ      *ast.Type
	parent   string // 親の GraphQL 型名（__typename 用）
	kind     respKind
	value    *node
	rel      *relation
	set      *objectSet // 子オブジェクトの集合（オブジェクトを返すフィールド）
	children []*respNode
	denied   *Error
	branches []*oneOfBranch // respOneOf
	ast      []*ast.Field
	args     map[string]any
	locs     []Location
}

// oneOfBranch は OneOf の分岐 1 つ分の計画。
type oneOfBranch struct {
	rel      *relation
	set      *objectSet
	children []*respNode
}

type queryPlan struct {
	root    []*respNode
	sets    []*objectSet
	levels  [][]*objectSet
	depth   int
	aliases int
	vars    map[string]any
	cost    int64
	rows    map[*objectSet]int64 // 集合ごとの推定行数
	denials []Denial             // フィールド認可で拒否したフィールドと規則（観測用。並べ替え済み・重複なし）
}

// ==== 計画の組み立て ====

type fieldGroup struct {
	key    string
	fields []*ast.Field
}

type planner struct {
	reg       *Registry
	cfg       Config
	vars      map[string]any
	principal *Principal
	perms     map[string]bool // 主体が持つ権限（RequirePermission）
	aliases   int
	depth     int
	sets      []*objectSet
	setIndex  map[setKey]*objectSet
	clones    map[cloneKey]*node
	denials   map[Denial]bool
	args      map[*ast.Field]map[string]any // 変換済みの引数（coerceOperation）
}

// argsOf は変換済みの引数を返す。
func (p *planner) argsOf(f *ast.Field) map[string]any {
	if a, ok := p.args[f]; ok {
		return a
	}
	return map[string]any{}
}

// cloneKey は「引数に依存する値」と「引数の値」の組。同じ組なら（エイリアスが違っても）同じ値を共有する。
type cloneKey struct {
	n    *node
	args string
}

func buildPlan(reg *Registry, cfg Config, op *ast.OperationDefinition, vars map[string]any, principal *Principal) (*queryPlan, *Error) {
	if op.Operation != ast.Query {
		return nil, NewError(CodeOperationUnsupported, "only query operations are supported (got %s)", op.Operation)
	}
	p := &planner{reg: reg, cfg: cfg, vars: vars, principal: principal, perms: map[string]bool{}, setIndex: map[setKey]*objectSet{}, clones: map[cloneKey]*node{}}
	for _, perm := range reg.granted(principal) {
		p.perms[perm] = true
	}
	// 引数を変換・検証する。失敗したら I/O の前に要求エラーにする
	args, aerr := reg.coerceOperation(op, vars)
	if aerr != nil {
		return nil, aerr
	}
	p.args = args
	root, err := p.query([]ast.SelectionSet{op.SelectionSet})
	if err != nil {
		return nil, err
	}
	if p.aliases > cfg.MaxAliases {
		return nil, NewError(CodeTooManyAliases, "query uses %d aliases, the limit is %d", p.aliases, cfg.MaxAliases)
	}
	plan := &queryPlan{root: root, sets: p.sets, depth: p.depth, aliases: p.aliases, vars: vars}
	for d := range p.denials {
		plan.denials = append(plan.denials, d)
	}
	slices.SortFunc(plan.denials, func(a, b Denial) int { return cmp.Or(cmp.Compare(a.Field, b.Field), cmp.Compare(a.Rule, b.Rule)) })
	for _, s := range p.sets {
		s.eval, s.maxDepth = evalOrder(s.needed)
		for len(plan.levels) < s.level {
			plan.levels = append(plan.levels, nil)
		}
		plan.levels[s.level-1] = append(plan.levels[s.level-1], s)
	}
	plan.cost, plan.rows = estimateCost(plan, cfg)
	if cfg.MaxCost > 0 && plan.cost > int64(cfg.MaxCost) {
		e := NewError(CodeQueryTooCostly, "query cost %d exceeds the limit %d (reduce first or nesting)", plan.cost, cfg.MaxCost)
		e.Extensions["cost"], e.Extensions["maxCost"] = plan.cost, cfg.MaxCost
		return nil, e
	}
	return plan, nil
}

// evalOrder は必要な値をトポロジカル順（入力が先）に並べる。順序は node.id で決定的にする。
func evalOrder(needed map[*node]bool) ([]*node, int) {
	roots := make([]*node, 0, len(needed))
	for n := range needed {
		roots = append(roots, n)
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].id < roots[j].id })
	var out []*node
	done := map[*node]bool{}
	var visit func(n *node)
	visit = func(n *node) {
		if done[n] {
			return
		}
		done[n] = true
		for _, in := range n.inputs {
			visit(in)
		}
		out = append(out, n)
	}
	maxDepth := 0
	for _, n := range roots {
		visit(n)
		if n.depth > maxDepth {
			maxDepth = n.depth
		}
	}
	return out, maxDepth
}

func (p *planner) getSet(k setKey, obj *objectDef, init func(*objectSet)) *objectSet {
	if s := p.setIndex[k]; s != nil {
		return s
	}
	s := &objectSet{id: len(p.sets) + 1, obj: obj, table: obj.table, origin: k.origin, colSeen: map[string]bool{}, needed: map[*node]bool{}}
	init(s)
	if s.table != nil {
		s.addCol(s.table.pk.column)
	}
	p.sets = append(p.sets, s)
	p.setIndex[k] = s
	return s
}

func (p *planner) collect(def *ast.Definition, sets []ast.SelectionSet) []*fieldGroup {
	var groups []*fieldGroup
	index := map[string]*fieldGroup{}
	var walk func(set ast.SelectionSet, visited map[string]bool)
	walk = func(set ast.SelectionSet, visited map[string]bool) {
		for _, sel := range set {
			switch s := sel.(type) {
			case *ast.Field:
				if p.skipped(s.Directives) {
					continue
				}
				if s.Alias != "" && s.Alias != s.Name {
					p.aliases++
				}
				key := s.Alias
				if key == "" {
					key = s.Name
				}
				g := index[key]
				if g == nil {
					g = &fieldGroup{key: key}
					index[key] = g
					groups = append(groups, g)
				}
				g.fields = append(g.fields, s)
			case *ast.InlineFragment:
				if p.skipped(s.Directives) || !p.applies(s.TypeCondition, def) {
					continue
				}
				walk(s.SelectionSet, visited)
			case *ast.FragmentSpread:
				if p.skipped(s.Directives) || visited[s.Name] || s.Definition == nil || !p.applies(s.Definition.TypeCondition, def) {
					continue
				}
				visited[s.Name] = true
				walk(s.Definition.SelectionSet, visited)
			}
		}
	}
	for _, set := range sets {
		walk(set, map[string]bool{})
	}
	return groups
}

func (p *planner) skipped(dirs ast.DirectiveList) bool {
	for _, d := range dirs {
		switch d.Name {
		case "skip":
			if v, _ := d.ArgumentMap(p.vars)["if"].(bool); v {
				return true
			}
		case "include":
			if v, _ := d.ArgumentMap(p.vars)["if"].(bool); !v {
				return true
			}
		}
	}
	return false
}

func (p *planner) applies(cond string, def *ast.Definition) bool {
	if cond == "" || cond == def.Name {
		return true
	}
	condDef := p.reg.schema.Types[cond]
	if condDef == nil {
		return false
	}
	for _, t := range p.reg.schema.GetPossibleTypes(condDef) {
		if t.Name == def.Name {
			return true
		}
	}
	return false
}

func childSets(g *fieldGroup) []ast.SelectionSet {
	out := make([]ast.SelectionSet, 0, len(g.fields))
	for _, f := range g.fields {
		out = append(out, f.SelectionSet)
	}
	return out
}

func locations(g *fieldGroup) []Location {
	var out []Location
	for _, f := range g.fields {
		if f.Position != nil {
			out = append(out, Location{Line: f.Position.Line, Column: f.Position.Column})
		}
	}
	return out
}

func (p *planner) errAt(g *fieldGroup, e *Error) *Error {
	e.Locations = locations(g)
	return e
}

func (p *planner) enter(depth int, g *fieldGroup) *Error {
	if depth > p.depth {
		p.depth = depth
	}
	if depth > p.cfg.MaxDepth {
		return p.errAt(g, NewError(CodeQueryTooDeep, "query depth exceeds the limit of %d", p.cfg.MaxDepth))
	}
	return nil
}

func newResp(g *fieldGroup, parent string) *respNode {
	f0 := g.fields[0]
	n := &respNode{key: g.key, name: f0.Name, parent: parent, locs: locations(g)}
	if f0.Definition != nil {
		n.typ = f0.Definition.Type
	}
	return n
}

func (p *planner) query(sels []ast.SelectionSet) ([]*respNode, *Error) {
	qdef := p.reg.schema.Query
	var out []*respNode
	for _, g := range p.collect(qdef, sels) {
		n := newResp(g, qdef.Name)
		out = append(out, n)
		f0 := g.fields[0]
		switch f0.Name {
		case "__typename":
			n.kind = respTypename
			continue
		case "__schema", "__type":
			if !p.cfg.IntrospectionEnabled {
				return nil, p.errAt(g, NewError(CodeIntrospectionOff, "introspection is disabled"))
			}
			n.kind, n.ast, n.args = respIntrospection, g.fields, p.argsOf(f0)
			continue
		}
		if err := p.enter(1, g); err != nil {
			return nil, err
		}
		rf := p.reg.root[f0.Name]
		args := p.argsOf(f0)
		if rf.kind == rootSource {
			if err := p.rootSource(n, g, rf, args); err != nil {
				return nil, err
			}
			continue
		}
		switch rf.kind {
		case rootLookup:
			key, err := lookupKey(rf.key.out, args[rf.arg])
			if err != nil {
				return nil, p.errAt(g, NewError(CodeBadUserInput, "argument %s: %v", rf.arg, err))
			}
			set := p.getSet(setKey{origin: originLookup, src: rf, key: sqlrepo.KeyString(key)}, rf.table.object, func(s *objectSet) {
				s.level, s.root, s.key = 1, rf, key
				s.addCol(rf.key.column)
			})
			n.kind, n.set = respLookup, set
			children, err2 := p.object(set, childSets(g), 2)
			if err2 != nil {
				return nil, err2
			}
			n.children = children
		case rootList:
			page, err := p.pageArgs(g, rf.list, rf.table, args)
			if err != nil {
				return nil, err
			}
			set := p.getSet(setKey{origin: originList, src: rf, page: page.key()}, rf.table.object, func(s *objectSet) {
				s.level, s.root, s.page = 1, rf, page
				for _, o := range page.order {
					s.addCol(o.Column)
				}
			})
			n.kind, n.set = respConnection, set
			if err := p.connection(n, g, set, 1); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// object はオブジェクト型の選択を計画する。set はこのオブジェクトの行の集合。
func (p *planner) object(set *objectSet, sels []ast.SelectionSet, depth int) ([]*respNode, *Error) {
	obj := set.obj
	def := p.reg.schema.Types[obj.gqlName]
	var out []*respNode
	for _, g := range p.collect(def, sels) {
		n := newResp(g, obj.gqlName)
		out = append(out, n)
		f0 := g.fields[0]
		if f0.Name == "__typename" {
			n.kind = respTypename
			continue
		}
		// Interface 経由で選択したフィールドも、型（Null 許容性）は実際のオブジェクト型の定義に従う
		if fdef := def.Fields.ForName(f0.Name); fdef != nil {
			n.typ = fdef.Type
		}
		if err := p.enter(depth, g); err != nil {
			return nil, err
		}
		fd := obj.fields[f0.Name]
		if (fd.role != "" && !p.principal.HasRole(fd.role)) || (fd.perm != "" && !p.perms[fd.perm]) {
			// フィールド認可：拒否したフィールドの値は計画に入れない（そのフィールドだけが必要とする列は取得しない）
			n.kind = respDenied
			rule := "perm:" + fd.perm
			if fd.role != "" && !p.principal.HasRole(fd.role) {
				rule = "role:" + fd.role
			}
			if p.denials == nil {
				p.denials = map[Denial]bool{}
			}
			p.denials[Denial{Field: obj.gqlName + "." + f0.Name, Rule: rule}] = true
			if p.principal == nil || p.principal.Subject == "" {
				n.denied = NewError(CodeUnauthenticated, "authentication required")
			} else {
				n.denied = NewError(CodeForbidden, "forbidden")
			}
			continue
		}
		if fd.value != nil {
			v := fd.value
			if v.hasArg {
				args := p.argsOf(f0)
				key, err := json.Marshal(args)
				if err != nil {
					key = []byte(fmt.Sprintf("%#v", args)) // fmt はマップのキーを並べ替えて出力する
				}
				if v, err = p.instantiate(v, args, string(key)); err != nil {
					return nil, p.errAt(g, NewError(CodeBadUserInput, "%v", err))
				}
			}
			n.kind, n.value = respValue, v
			set.require(v)
			continue
		}
		rel := fd.rel
		n.rel = rel
		set.require(rel.parentKey)
		childObj := rel.childObject()
		switch {
		case rel.kind == relSource:
			if err := p.relSource(n, g, set, rel, depth); err != nil {
				return nil, err
			}
		case rel.kind == relOneOf:
			n.kind = respOneOf
			for _, v := range rel.variants {
				set.require(v.parentKey)
				child := p.getSet(setKey{origin: originRelation, src: v, parent: set.id}, v.child.object, func(s *objectSet) {
					s.level, s.parent, s.rel = set.level+1, set, v
					s.addCol(v.childKey.column)
				})
				children, err := p.object(child, childSets(g), depth+1)
				if err != nil {
					return nil, err
				}
				n.branches = append(n.branches, &oneOfBranch{rel: v, set: child, children: children})
			}
		case rel.kind == relNested:
			child := p.getSet(setKey{origin: originNested, src: rel, parent: set.id}, childObj, func(s *objectSet) {
				s.level, s.parent, s.rel = set.level+1, set, rel
			})
			n.kind, n.set = respNested, child
			children, err := p.object(child, childSets(g), depth+1)
			if err != nil {
				return nil, err
			}
			n.children = children
		case rel.kind == relBelongsTo:
			child := p.getSet(setKey{origin: originRelation, src: rel, parent: set.id}, childObj, func(s *objectSet) {
				s.level, s.parent, s.rel = set.level+1, set, rel
				s.addCol(rel.childKey.column)
			})
			n.kind, n.set = respBelongsTo, child
			children, err := p.object(child, childSets(g), depth+1)
			if err != nil {
				return nil, err
			}
			n.children = children
		case n.typ.Elem != nil:
			child := p.getSet(setKey{origin: originRelation, src: rel, parent: set.id}, childObj, func(s *objectSet) {
				s.level, s.parent, s.rel = set.level+1, set, rel
				s.addCol(rel.childKey.column)
			})
			n.kind, n.set = respList, child
			children, err := p.object(child, childSets(g), depth+1)
			if err != nil {
				return nil, err
			}
			n.children = children
		default:
			page, err := p.pageArgs(g, rel.list, rel.child, p.argsOf(f0))
			if err != nil {
				return nil, err
			}
			child := p.getSet(setKey{origin: originRelation, src: rel, parent: set.id, page: page.key()}, childObj, func(s *objectSet) {
				s.level, s.parent, s.rel, s.page = set.level+1, set, rel, page
				s.addCol(rel.childKey.column)
				for _, o := range page.order {
					s.addCol(o.Column)
				}
			})
			n.kind, n.set = respConnection, child
			if err := p.connection(n, g, child, depth); err != nil {
				return nil, err
			}
		}
	}
	set.positions = append(set.positions, out)
	return out, nil
}

// instantiate は引数に依存する値の部分グラフを複製し、Arg を引数の値の定数に置き換える。
// 引数に依存しない入力（列など）は複製せずに共有するので、取得する列や Batch のまとめ方は変わらない。
func (p *planner) instantiate(n *node, args map[string]any, key string) (*node, error) {
	if !n.hasArg {
		return n, nil
	}
	ck := cloneKey{n: n, args: key}
	if c := p.clones[ck]; c != nil {
		return c, nil
	}
	c := *n
	c.id = nodeSeq.Add(1)
	c.hasArg = false
	if n.kind == nArg {
		raw, set := args[n.field]
		if !set {
			raw = unsetInput
		}
		v, err := n.decode(raw)
		if errors.Is(err, errUnexpectedNull) {
			return nil, fmt.Errorf("argument %s must not be null", n.field)
		}
		if err != nil {
			return nil, fmt.Errorf("argument %s: %v", n.field, err)
		}
		c.kind, c.constVal, c.inputs = nConst, v, nil
	} else {
		c.inputs = make([]*node, len(n.inputs))
		for i, in := range n.inputs {
			ci, err := p.instantiate(in, args, key)
			if err != nil {
				return nil, err
			}
			c.inputs[i] = ci
		}
	}
	p.clones[ck] = &c
	return &c, nil
}

// connection は Connection / Edge / PageInfo の選択を計画する。depth は Connection を返すフィールドの深さ。
func (p *planner) connection(n *respNode, g *fieldGroup, set *objectSet, depth int) *Error {
	schema := p.reg.schema
	connDef := schema.Types[n.typ.Name()]
	for _, cg := range p.collect(connDef, childSets(g)) {
		c := newResp(cg, connDef.Name)
		n.children = append(n.children, c)
		switch c.name {
		case "__typename":
			c.kind = respTypename
		case "totalCount":
			c.kind = respTotalCount
			set.needCount = true
			if err := p.enter(depth+1, cg); err != nil {
				return err
			}
		case "nodes":
			c.kind = respNodes
			if err := p.enter(depth+1, cg); err != nil {
				return err
			}
			children, err := p.object(set, childSets(cg), depth+2)
			if err != nil {
				return err
			}
			c.children = children
		case "pageInfo":
			c.kind = respPageInfo
			if err := p.enter(depth+1, cg); err != nil {
				return err
			}
			piDef := schema.Types[c.typ.Name()]
			for _, pg := range p.collect(piDef, childSets(cg)) {
				pn := newResp(pg, piDef.Name)
				switch pn.name {
				case "__typename":
					pn.kind = respTypename
				case "hasNextPage":
					pn.kind = respHasNext
				case "endCursor":
					pn.kind = respEndCursor
				}
				c.children = append(c.children, pn)
			}
		case "edges":
			c.kind = respEdges
			if err := p.enter(depth+1, cg); err != nil {
				return err
			}
			edgeDef := schema.Types[c.typ.Name()]
			for _, eg := range p.collect(edgeDef, childSets(cg)) {
				en := newResp(eg, edgeDef.Name)
				switch en.name {
				case "__typename":
					en.kind = respTypename
				case "cursor":
					en.kind = respCursor
				case "node":
					en.kind = respEdgeNode
					if err := p.enter(depth+2, eg); err != nil {
						return err
					}
					children, err := p.object(set, childSets(eg), depth+3)
					if err != nil {
						return err
					}
					en.children = children
				}
				c.children = append(c.children, en)
			}
		}
	}
	return nil
}

func (p *planner) pageArgs(g *fieldGroup, l listOpts, t *tableDef, args map[string]any) (*pageArgs, *Error) {
	limit := p.cfg.MaxPageSize
	if l.maxFirst > 0 && l.maxFirst < limit {
		limit = l.maxFirst
	}
	first := p.cfg.DefaultPageSize
	if l.defaultFirst > 0 {
		first = l.defaultFirst
	}
	if first > limit {
		first = limit
	}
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
	order := l.order
	if s := l.sort; s != nil {
		if v, ok := args[s.arg].(string); ok {
			order = s.options[v] // 列挙型の値は検証済み
		}
	}
	page := &pageArgs{first: first, order: sqlOrder(order, t)}
	for _, f := range l.filters {
		v, ok := args[f.arg]
		if !ok || v == nil {
			continue // 省略・null なら絞り込まない
		}
		c, err := filterCond(f, v)
		if err != nil {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "argument %s: %v", f.arg, err))
		}
		page.where = append(page.where, c)
	}
	if v, ok := args["after"]; ok && v != nil {
		s, _ := v.(string)
		vals, err := decodeCursor(s, page.order)
		if err != nil {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "invalid cursor"))
		}
		page.after, page.afterRaw = vals, s
	}
	return page, nil
}

// filterCond は引数の値を列の Go の型に変換して、絞り込み条件を作る。
func filterCond(f filterDef, v any) (sqlrepo.Cond, error) {
	conv := func(x any) (any, error) {
		d, err := f.col.decode(x)
		if err != nil {
			return nil, err
		}
		k, ok := plainKey(d)
		if !ok {
			return nil, fmt.Errorf("is null")
		}
		return k, nil
	}
	c := sqlrepo.Cond{Column: f.col.column, Op: f.op}
	if f.op == sqlrepo.OpIn {
		list, _ := v.([]any)
		for _, x := range list {
			k, err := conv(x)
			if err != nil {
				return c, err
			}
			c.Values = append(c.Values, k)
		}
		return c, nil
	}
	if f.op == sqlrepo.OpContains {
		s, ok := v.(string)
		if !ok {
			return c, fmt.Errorf("must be a string")
		}
		c.Value = s
		return c, nil
	}
	k, err := conv(v)
	if err != nil {
		return c, err
	}
	c.Value = k
	return c, nil
}

// lookupKey は引数の値を、検索する列の Go の型（string 系か int 系）に変換する。
func lookupKey(rt reflect.Type, v any) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("is null")
	}
	switch rt.Kind() {
	case reflect.String:
		s, ok := v.(string)
		if !ok {
			s = fmt.Sprint(v)
		}
		return reflect.ValueOf(s).Convert(rt).Interface(), nil
	case reflect.Int, reflect.Int64:
		var n int64
		switch x := v.(type) {
		case string:
			i, err := strconv.ParseInt(x, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%q is not an integer id", x)
			}
			n = i
		default:
			i, ok := intArg(v)
			if !ok {
				return nil, fmt.Errorf("%v is not an integer id", v)
			}
			n = i
		}
		return reflect.ValueOf(n).Convert(rt).Interface(), nil
	}
	return nil, fmt.Errorf("unsupported key type %s", rt)
}

func intArg(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		if n != math.Trunc(n) {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

// ==== カーソル ====
//
// カーソルは [並び順の指紋, 並び順の列の値...] を JSON にして base64url にしたもの。
// 並び順（SortBy）が違うカーソルを渡されたら BAD_USER_INPUT にする（別の並び順の位置で続きを取ると結果が壊れる）。

func orderSig(order []sqlrepo.Order) string {
	h := fnv.New32a()
	h.Write([]byte(orderKey(order)))
	return strconv.FormatUint(uint64(h.Sum32()), 36)
}

func encodeCursor(row map[string]any, order []sqlrepo.Order) string {
	vals := make([]any, len(order)+1)
	vals[0] = orderSig(order)
	for i, o := range order {
		i := i + 1
		switch x := row[o.Column].(type) {
		case time.Time:
			vals[i] = x.UTC().Format(sqlrepo.TimeLayout)
		case []byte:
			vals[i] = string(x)
		default:
			vals[i] = x
		}
	}
	b, _ := json.Marshal(vals)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string, order []sqlrepo.Order) ([]any, error) {
	n := len(order) + 1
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
	if sig, _ := vals[0].(string); sig != orderSig(order) {
		return nil, fmt.Errorf("cursor belongs to another order")
	}
	vals = vals[1:]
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
