package gqllite

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
)

// fieldRole は実行エンジンがフィールドをどう扱うか。
type fieldRole int

const (
	roleTypename fieldRole = iota + 1
	roleColumn
	roleResolver
	roleRelation       // @batchLoader（Paginate があれば Connection を返す）
	roleLookup         // Query 直下の @lookup
	roleRootConnection // Query 直下の @paginate
	roleIntrospection  // __schema / __type
	roleDenied         // @auth で拒否（SQL を引かずに null + エラー）

	// Connection 型の内部
	roleConnEdges
	roleConnNodes
	roleConnPageInfo
	roleConnTotalCount
	roleEdgeCursor
	roleEdgeNode
	rolePageHasNext
	rolePageEndCursor
)

// QueryPlan は実行前に確定させた取得計画。SQL はすべてこれだけを見て組み立てる。
type QueryPlan struct {
	Root      *SelectionPlan
	Depth     int // introspection を除く最大ネスト深さ
	Aliases   int
	Variables map[string]any
}

// SelectionPlan はあるオブジェクト型に対する選択（フラグメント展開・@skip/@include 適用済み）。
type SelectionPlan struct {
	TypeName string
	Table    *TableMeta // @table 型のときだけ
	Fields   []*FieldPlan
	// Columns は SELECT する列（重複なし）。
	// 要求された列 ∪ 主キー ∪ @requires の列 ∪ リレーションのキー列 ∪ 親から要求された列（ソート・パーティション列）
	Columns []string
}

// FieldPlan はレスポンスの 1 キーに対応する計画。同じレスポンスキーのフィールドは 1 つにまとめてある。
type FieldPlan struct {
	ResponseKey string
	Name        string
	Type        *ast.Type
	Role        fieldRole
	Meta        *FieldMeta
	Args        map[string]any
	Page        *PageArgs
	Child       *SelectionPlan // 子オブジェクト（Connection のときは Connection 型の選択）
	Conn        *ConnPlan
	Denied      *Error
	AST         []*ast.Field // introspection 用に元の AST を残す
	Locations   []Location
}

// ConnPlan は Connection を返すフィールドの取得条件。
type ConnPlan struct {
	Target    *TableMeta
	Columns   []string // edges.node と nodes の選択列の和集合
	NeedCount bool     // totalCount が選ばれている
}

// PageArgs は正規化済みのページング条件。
type PageArgs struct {
	First    int
	After    []any // デコード済みカーソル（OrderBy と同じ長さ）
	AfterRaw string
	OrderBy  []OrderCol
}

// key はバッチ共有の判定に使う正規化済みの文字列。
func (p *PageArgs) key() string {
	if p == nil {
		return ""
	}
	parts := make([]string, len(p.OrderBy))
	for i, o := range p.OrderBy {
		parts[i] = o.String()
	}
	return fmt.Sprintf("first=%d|after=%s|order=%s", p.First, p.AfterRaw, strings.Join(parts, ","))
}

type fieldGroup struct {
	key    string
	fields []*ast.Field
}

type planner struct {
	cat       *Catalog
	cfg       Config
	vars      map[string]any
	principal *Principal
	aliases   int
	depth     int
}

// BuildPlan は検証済みの operation から QueryPlan を作る。
// 深さ・エイリアス数・ページサイズ・認可はここで判定し、違反があれば SQL を 1 本も発行せずにエラーを返す。
func BuildPlan(cat *Catalog, cfg Config, op *ast.OperationDefinition, vars map[string]any, principal *Principal) (*QueryPlan, *Error) {
	if op.Operation != ast.Query {
		return nil, NewError(CodeOperationUnsupported, "only query operations are supported (got %s)", op.Operation)
	}
	p := &planner{cat: cat, cfg: cfg, vars: vars, principal: principal}
	root, err := p.buildSelection(cat.Schema.Query, []ast.SelectionSet{op.SelectionSet}, 1, nil)
	if err != nil {
		return nil, err
	}
	if p.aliases > cfg.MaxAliases {
		return nil, NewError(CodeTooManyAliases, "query uses %d aliases, the limit is %d", p.aliases, cfg.MaxAliases)
	}
	return &QueryPlan{Root: root, Depth: p.depth, Aliases: p.aliases, Variables: vars}, nil
}

// ---- フィールド収集（CollectFields 相当） ----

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
				if p.skipped(s.Directives) || visited[s.Name] || s.Definition == nil {
					continue
				}
				if !p.applies(s.Definition.TypeCondition, def) {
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
	condDef := p.cat.Schema.Types[cond]
	if condDef == nil {
		return false
	}
	for _, t := range p.cat.Schema.GetPossibleTypes(condDef) {
		if t.Name == def.Name {
			return true
		}
	}
	return false
}

func childSets(g *fieldGroup) []ast.SelectionSet {
	sets := make([]ast.SelectionSet, 0, len(g.fields))
	for _, f := range g.fields {
		sets = append(sets, f.SelectionSet)
	}
	return sets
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

// ---- 選択の計画 ----

func (p *planner) enter(depth int, g *fieldGroup) *Error {
	if depth > p.depth {
		p.depth = depth
	}
	if depth > p.cfg.MaxDepth {
		return p.errAt(g, NewError(CodeQueryTooDeep, "query depth exceeds the limit of %d", p.cfg.MaxDepth))
	}
	return nil
}

func (p *planner) buildSelection(def *ast.Definition, sets []ast.SelectionSet, depth int, extraCols []string) (*SelectionPlan, *Error) {
	sp := &SelectionPlan{TypeName: def.Name, Table: p.cat.Tables[def.Name]}
	isQuery := def == p.cat.Schema.Query
	cols := newColSet()
	if sp.Table != nil {
		cols.add(sp.Table.PK)
	}
	for _, g := range p.collect(def, sets) {
		f0 := g.fields[0]
		fp := &FieldPlan{ResponseKey: g.key, Name: f0.Name, Locations: locations(g)}
		if f0.Definition != nil {
			fp.Type = f0.Definition.Type
		}
		sp.Fields = append(sp.Fields, fp)

		if f0.Name == "__typename" {
			fp.Role = roleTypename
			continue
		}
		if isQuery && (f0.Name == "__schema" || f0.Name == "__type") {
			if !p.cfg.IntrospectionEnabled {
				return nil, p.errAt(g, NewError(CodeIntrospectionOff, "introspection is disabled"))
			}
			fp.Role = roleIntrospection
			fp.AST = g.fields
			fp.Args = f0.ArgumentMap(p.vars)
			continue
		}
		if err := p.enter(depth, g); err != nil {
			return nil, err
		}

		if isQuery {
			if err := p.buildRootField(fp, g, depth); err != nil {
				return nil, err
			}
			continue
		}
		if sp.Table == nil {
			return nil, p.errAt(g, NewError(CodeValidationFailed, "unsupported field %s.%s", def.Name, f0.Name))
		}
		meta := sp.Table.Fields[f0.Name]
		fp.Meta = meta
		if meta.AuthRole != "" && !p.principal.HasRole(meta.AuthRole) {
			fp.Role = roleDenied
			if p.principal == nil || p.principal.Subject == "" {
				fp.Denied = NewError(CodeUnauthenticated, "authentication required")
			} else {
				fp.Denied = NewError(CodeForbidden, "forbidden")
			}
			continue // 拒否した列は SELECT にも含めない
		}
		switch meta.Kind {
		case KindColumn:
			fp.Role = roleColumn
			cols.add(meta.Column)
		case KindResolver:
			fp.Role = roleResolver
			fp.Args = f0.ArgumentMap(p.vars)
			cols.add(meta.Requires...)
		case KindRelation:
			fp.Role = roleRelation
			rel := meta.Relation
			cols.add(rel.ParentColumn()) // 子を引くためのキー列
			targetDef := p.cat.Schema.Types[rel.Target.TypeName]
			if meta.Paginate != nil {
				page, err := p.pageArgs(g, meta.Paginate, f0.ArgumentMap(p.vars))
				if err != nil {
					return nil, err
				}
				fp.Page = page
				extra := append([]string{rel.TargetColumn()}, orderColumns(page.OrderBy)...)
				child, conn, err := p.buildConnection(g, meta.Paginate, rel.Target, depth, extra)
				if err != nil {
					return nil, err
				}
				fp.Child, fp.Conn = child, conn
			} else {
				child, err := p.buildSelection(targetDef, childSets(g), depth+1, []string{rel.TargetColumn()})
				if err != nil {
					return nil, err
				}
				fp.Child = child
			}
		}
	}
	if sp.Table != nil {
		cols.add(extraCols...)
		sp.Columns = cols.list()
	}
	return sp, nil
}

func (p *planner) buildRootField(fp *FieldPlan, g *fieldGroup, depth int) *Error {
	meta := p.cat.Root[fp.Name]
	if meta == nil {
		return p.errAt(g, NewError(CodeValidationFailed, "unsupported field Query.%s", fp.Name))
	}
	fp.Meta = meta
	fp.Args = g.fields[0].ArgumentMap(p.vars)
	targetDef := p.cat.Schema.Types[meta.Target.TypeName]
	switch meta.Kind {
	case KindLookup:
		fp.Role = roleLookup
		child, err := p.buildSelection(targetDef, childSets(g), depth+1, []string{meta.Lookup})
		if err != nil {
			return err
		}
		fp.Child = child
	case KindRootConnection:
		fp.Role = roleRootConnection
		page, err := p.pageArgs(g, meta.Paginate, fp.Args)
		if err != nil {
			return err
		}
		fp.Page = page
		child, conn, err := p.buildConnection(g, meta.Paginate, meta.Target, depth, orderColumns(page.OrderBy))
		if err != nil {
			return err
		}
		fp.Child, fp.Conn = child, conn
	}
	return nil
}

// buildConnection は Connection / Edge / PageInfo の選択を計画する。
// depth は Connection を返すフィールド自身の深さ。
func (p *planner) buildConnection(g *fieldGroup, meta *PaginateMeta, target *TableMeta, depth int, extra []string) (*SelectionPlan, *ConnPlan, *Error) {
	schema := p.cat.Schema
	connDef := schema.Types[meta.ConnectionType]
	targetDef := schema.Types[target.TypeName]
	conn := &ConnPlan{Target: target}
	cols := newColSet()
	cols.add(target.PK)
	cols.add(extra...)

	nodePlan := func(sg *fieldGroup, d int) (*SelectionPlan, *Error) {
		if err := p.enter(d, sg); err != nil {
			return nil, err
		}
		sp, err := p.buildSelection(targetDef, childSets(sg), d+1, extra)
		if err != nil {
			return nil, err
		}
		cols.add(sp.Columns...)
		return sp, nil
	}

	sp := &SelectionPlan{TypeName: connDef.Name}
	for _, cg := range p.collect(connDef, childSets(g)) {
		f0 := cg.fields[0]
		fp := &FieldPlan{ResponseKey: cg.key, Name: f0.Name, Locations: locations(cg)}
		if f0.Definition != nil {
			fp.Type = f0.Definition.Type
		}
		sp.Fields = append(sp.Fields, fp)
		switch f0.Name {
		case "__typename":
			fp.Role = roleTypename
		case "totalCount":
			fp.Role = roleConnTotalCount
			conn.NeedCount = true
			if err := p.enter(depth+1, cg); err != nil {
				return nil, nil, err
			}
		case "nodes":
			fp.Role = roleConnNodes
			child, err := nodePlan(cg, depth+1)
			if err != nil {
				return nil, nil, err
			}
			fp.Child = child
		case "pageInfo":
			fp.Role = roleConnPageInfo
			if err := p.enter(depth+1, cg); err != nil {
				return nil, nil, err
			}
			piDef := schema.Types[f0.Definition.Type.Name()]
			pi := &SelectionPlan{TypeName: piDef.Name}
			for _, pg := range p.collect(piDef, childSets(cg)) {
				pfp := &FieldPlan{ResponseKey: pg.key, Name: pg.fields[0].Name, Locations: locations(pg)}
				if pg.fields[0].Definition != nil {
					pfp.Type = pg.fields[0].Definition.Type
				}
				switch pfp.Name {
				case "__typename":
					pfp.Role = roleTypename
				case "hasNextPage":
					pfp.Role = rolePageHasNext
				case "endCursor":
					pfp.Role = rolePageEndCursor
				}
				pi.Fields = append(pi.Fields, pfp)
			}
			fp.Child = pi
		case "edges":
			fp.Role = roleConnEdges
			if err := p.enter(depth+1, cg); err != nil {
				return nil, nil, err
			}
			edgeDef := schema.Types[f0.Definition.Type.Name()]
			ep := &SelectionPlan{TypeName: edgeDef.Name}
			for _, eg := range p.collect(edgeDef, childSets(cg)) {
				efp := &FieldPlan{ResponseKey: eg.key, Name: eg.fields[0].Name, Locations: locations(eg)}
				if eg.fields[0].Definition != nil {
					efp.Type = eg.fields[0].Definition.Type
				}
				switch efp.Name {
				case "__typename":
					efp.Role = roleTypename
				case "cursor":
					efp.Role = roleEdgeCursor
				case "node":
					efp.Role = roleEdgeNode
					child, err := nodePlan(eg, depth+2)
					if err != nil {
						return nil, nil, err
					}
					efp.Child = child
				}
				ep.Fields = append(ep.Fields, efp)
			}
			fp.Child = ep
		}
	}
	conn.Columns = cols.list()
	return sp, conn, nil
}

func (p *planner) pageArgs(g *fieldGroup, meta *PaginateMeta, args map[string]any) (*PageArgs, *Error) {
	limit := p.cfg.MaxPageSize
	if meta.MaxFirst > 0 && meta.MaxFirst < limit {
		limit = meta.MaxFirst
	}
	first := p.cfg.DefaultPageSize
	if meta.DefaultFirst > 0 {
		first = meta.DefaultFirst
	}
	if first > limit {
		first = limit
	}
	if v, ok := args["first"]; ok && v != nil {
		n, ok := toInt(v)
		if !ok || n < 0 {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "first must be a non-negative integer"))
		}
		if n > int64(limit) {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "first must be <= %d (got %d)", limit, n))
		}
		first = int(n)
	}
	page := &PageArgs{First: first, OrderBy: meta.OrderBy}
	if v, ok := args["after"]; ok && v != nil {
		s, _ := v.(string)
		vals, err := decodeCursor(s, len(meta.OrderBy))
		if err != nil {
			return nil, p.errAt(g, NewError(CodeBadUserInput, "invalid cursor"))
		}
		page.After, page.AfterRaw = vals, s
	}
	return page, nil
}

func orderColumns(order []OrderCol) []string {
	out := make([]string, len(order))
	for i, o := range order {
		out[i] = o.Column
	}
	return out
}

func toInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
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

// colSet は挿入順を保つ重複なし集合。
type colSet struct {
	seen  map[string]bool
	order []string
}

func newColSet() *colSet { return &colSet{seen: map[string]bool{}} }

func (c *colSet) add(cols ...string) {
	for _, col := range cols {
		if col != "" && !c.seen[col] {
			c.seen[col] = true
			c.order = append(c.order, col)
		}
	}
}

func (c *colSet) list() []string { return append([]string(nil), c.order...) }
