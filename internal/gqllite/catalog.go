package gqllite

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// hiddenDirectives は introspection から隠すディレクティブ。
// スキーマのメタ情報用（DB の列名やロール名が漏れないように）と、実行エンジンが対応していない @defer。
var hiddenDirectives = map[string]bool{
	"table": true, "dbColumn": true, "batchLoader": true, "requires": true,
	"paginate": true, "auth": true, "lookup": true,
	"defer": true,
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// RelationKind はリレーションの向き。
type RelationKind int

const (
	BelongsTo RelationKind = iota + 1 // 自テーブルに FK がある
	HasMany                           // 相手テーブルに FK がある
)

// FieldKind はフィールドの解決方法。
type FieldKind int

const (
	KindColumn         FieldKind = iota + 1 // DB の列をそのまま返す
	KindRelation                            // @batchLoader
	KindResolver                            // @requires 付きカスタムリゾルバ
	KindLookup                              // Query 直下の @lookup
	KindRootConnection                      // Query 直下の @paginate
)

// OrderCol は ORDER BY の 1 列。
type OrderCol struct {
	Column string
	Desc   bool
}

func (o OrderCol) String() string {
	if o.Desc {
		return o.Column + " DESC"
	}
	return o.Column + " ASC"
}

// TableMeta は @table 付きオブジェクト型のメタ情報。
type TableMeta struct {
	TypeName     string
	Table        string
	PK           string
	TenantColumn string
	Fields       map[string]*FieldMeta
}

// RelationMeta は @batchLoader の解釈結果。
type RelationMeta struct {
	Kind       RelationKind
	ForeignKey string // BelongsTo: 自テーブルの列 / HasMany: 相手テーブルの列
	References string // BelongsTo: 相手テーブルの列 / HasMany: 自テーブルの列
	Target     *TableMeta
}

// ParentColumn は親の行から取り出すキー列。
func (r *RelationMeta) ParentColumn() string {
	if r.Kind == BelongsTo {
		return r.ForeignKey
	}
	return r.References
}

// TargetColumn は子テーブル側で IN 句に使う列。
func (r *RelationMeta) TargetColumn() string {
	if r.Kind == BelongsTo {
		return r.References
	}
	return r.ForeignKey
}

// PaginateMeta は @paginate の解釈結果。
type PaginateMeta struct {
	MaxFirst       int // 0 は Config に従う
	DefaultFirst   int // 0 は Config に従う
	OrderBy        []OrderCol
	ConnectionType string
	EdgeType       string
}

// FieldMeta はフィールドごとの解決方法。
type FieldMeta struct {
	Name     string
	Kind     FieldKind
	Column   string
	Relation *RelationMeta
	Requires []string
	Paginate *PaginateMeta
	AuthRole string
	Lookup   string     // KindLookup: 検索する列
	Target   *TableMeta // KindLookup / KindRootConnection の対象
}

// ResolverFunc は @requires 付きフィールドのカスタムリゾルバ。
// row には @requires で宣言した列しか入っていない。戻り値はスカラーか Enum の値にする。
type ResolverFunc func(ctx context.Context, row RequiredRow, args map[string]any) (any, error)

// Catalog はスキーマとディレクティブから組み立てた、実行用のメタ情報。起動時に 1 回だけ作る。
type Catalog struct {
	Schema    *ast.Schema
	Tables    map[string]*TableMeta
	Root      map[string]*FieldMeta
	Resolvers map[string]ResolverFunc // キーは "Type.field"
}

// LoadCatalog は SDL を読み込み、ディレクティブを検証して Catalog を作る。
// @requires 付きフィールドのリゾルバが resolvers に揃っていなければエラーになる。
func LoadCatalog(sdl string, resolvers map[string]ResolverFunc) (*Catalog, error) {
	schema, err := gqlparser.LoadSchema(&ast.Source{Name: "schema.graphqls", Input: sdl})
	if err != nil {
		return nil, fmt.Errorf("gqllite: load schema: %w", err)
	}
	return NewCatalog(schema, resolvers)
}

// NewCatalog は読み込み済みのスキーマから Catalog を作る。
func NewCatalog(schema *ast.Schema, resolvers map[string]ResolverFunc) (*Catalog, error) {
	if schema.Mutation != nil || schema.Subscription != nil {
		return nil, fmt.Errorf("gqllite: Mutation/Subscription are not supported (Query only)")
	}
	if schema.Query == nil {
		return nil, fmt.Errorf("gqllite: schema has no Query type")
	}
	c := &Catalog{
		Schema:    schema,
		Tables:    map[string]*TableMeta{},
		Root:      map[string]*FieldMeta{},
		Resolvers: map[string]ResolverFunc{},
	}
	for k, v := range resolvers {
		c.Resolvers[k] = v
	}

	// 1. @table を持つ型を登録する（リレーション解決の前に全テーブルが必要）
	names := make([]string, 0, len(schema.Types))
	for name := range schema.Types {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		def := schema.Types[name]
		d := def.Directives.ForName("table")
		if d == nil {
			continue
		}
		if def.Kind != ast.Object {
			return nil, fmt.Errorf("gqllite: @table is only allowed on object types (%s)", name)
		}
		t := &TableMeta{
			TypeName:     name,
			Table:        strArg(d, "name", ""),
			PK:           strArg(d, "primaryKey", "id"),
			TenantColumn: strArg(d, "tenantColumn", "tenant_id"),
			Fields:       map[string]*FieldMeta{},
		}
		for _, id := range []string{t.Table, t.PK, t.TenantColumn} {
			if !identRe.MatchString(id) {
				return nil, fmt.Errorf("gqllite: %s: invalid identifier %q in @table", name, id)
			}
		}
		c.Tables[name] = t
	}

	// 2. 各テーブル型のフィールド
	usedResolvers := map[string]bool{}
	for _, name := range names {
		t, ok := c.Tables[name]
		if !ok {
			continue
		}
		for _, f := range schema.Types[name].Fields {
			if strings.HasPrefix(f.Name, "__") {
				continue
			}
			fm, err := c.buildTableField(t, f)
			if err != nil {
				return nil, fmt.Errorf("gqllite: %s.%s: %w", name, f.Name, err)
			}
			if fm.Kind == KindResolver {
				usedResolvers[name+"."+f.Name] = true
			}
			t.Fields[f.Name] = fm
		}
	}

	// 3. Query 直下
	for _, f := range schema.Query.Fields {
		if strings.HasPrefix(f.Name, "__") {
			continue
		}
		fm, err := c.buildRootField(f)
		if err != nil {
			return nil, fmt.Errorf("gqllite: Query.%s: %w", f.Name, err)
		}
		c.Root[f.Name] = fm
	}

	for k := range c.Resolvers {
		if !usedResolvers[k] {
			return nil, fmt.Errorf("gqllite: resolver %q is registered but no field declares @requires for it", k)
		}
	}
	return c, nil
}

func (c *Catalog) buildTableField(t *TableMeta, f *ast.FieldDefinition) (*FieldMeta, error) {
	fm := &FieldMeta{Name: f.Name}
	if d := f.Directives.ForName("auth"); d != nil {
		fm.AuthRole = strArg(d, "role", "")
		if fm.AuthRole == "" {
			return nil, fmt.Errorf("@auth requires a role")
		}
		if f.Type.NonNull {
			return nil, fmt.Errorf("@auth can only be used on nullable fields (a denied non-null field would null out its parent)")
		}
	}

	bl := f.Directives.ForName("batchLoader")
	rq := f.Directives.ForName("requires")
	pg := f.Directives.ForName("paginate")
	if bl != nil && rq != nil {
		return nil, fmt.Errorf("@batchLoader and @requires cannot be combined")
	}

	switch {
	case bl != nil:
		rel := &RelationMeta{
			ForeignKey: strArg(bl, "foreignKey", ""),
			References: strArg(bl, "references", "id"),
		}
		switch strArg(bl, "kind", "") {
		case "belongsTo":
			rel.Kind = BelongsTo
		case "hasMany":
			rel.Kind = HasMany
		default:
			return nil, fmt.Errorf(`@batchLoader kind must be "belongsTo" or "hasMany"`)
		}
		for _, id := range []string{rel.ForeignKey, rel.References} {
			if !identRe.MatchString(id) {
				return nil, fmt.Errorf("invalid identifier %q in @batchLoader", id)
			}
		}
		fm.Kind = KindRelation
		fm.Relation = rel

		if pg != nil {
			if rel.Kind != HasMany {
				return nil, fmt.Errorf("@paginate can only be combined with hasMany")
			}
			target, p, err := c.connectionMeta(f, pg)
			if err != nil {
				return nil, err
			}
			rel.Target, fm.Paginate = target, p
		} else {
			if f.Type.Elem != nil && f.Type.Elem.Elem != nil {
				return nil, fmt.Errorf("nested lists are not supported")
			}
			isList := f.Type.Elem != nil
			if rel.Kind == BelongsTo && isList {
				return nil, fmt.Errorf("belongsTo must return a single object")
			}
			if rel.Kind == HasMany && !isList {
				return nil, fmt.Errorf("hasMany must return a list or a Connection with @paginate")
			}
			target, ok := c.Tables[f.Type.Name()]
			if !ok {
				return nil, fmt.Errorf("target type %s has no @table", f.Type.Name())
			}
			rel.Target = target
		}
		if len(f.Arguments) > 0 && pg == nil {
			return nil, fmt.Errorf("arguments on relations are only supported with @paginate")
		}

	case rq != nil:
		if pg != nil {
			return nil, fmt.Errorf("@paginate cannot be used with @requires")
		}
		if !c.isLeaf(f.Type) {
			return nil, fmt.Errorf("@requires fields must return a scalar or enum")
		}
		cols, err := listArg(rq, "columns")
		if err != nil {
			return nil, err
		}
		for _, col := range cols {
			if !identRe.MatchString(col) {
				return nil, fmt.Errorf("invalid column %q in @requires", col)
			}
		}
		key := t.TypeName + "." + f.Name
		if c.Resolvers[key] == nil {
			return nil, fmt.Errorf("@requires field needs a resolver registered as %q", key)
		}
		fm.Kind = KindResolver
		fm.Requires = dedupe(cols)

	default:
		if pg != nil {
			return nil, fmt.Errorf("@paginate needs @batchLoader(kind: \"hasMany\") on object fields")
		}
		if !c.isLeaf(f.Type) {
			return nil, fmt.Errorf("object field without @batchLoader (add @batchLoader, or @requires for a computed scalar)")
		}
		if len(f.Arguments) > 0 {
			return nil, fmt.Errorf("arguments on column fields are not supported")
		}
		fm.Kind = KindColumn
		fm.Column = snakeCase(f.Name)
		if d := f.Directives.ForName("dbColumn"); d != nil {
			fm.Column = strArg(d, "name", "")
		}
		if !identRe.MatchString(fm.Column) {
			return nil, fmt.Errorf("invalid column name %q", fm.Column)
		}
	}
	return fm, nil
}

func (c *Catalog) buildRootField(f *ast.FieldDefinition) (*FieldMeta, error) {
	fm := &FieldMeta{Name: f.Name}
	if f.Directives.ForName("auth") != nil {
		return nil, fmt.Errorf("@auth on Query fields is not supported yet")
	}
	if d := f.Directives.ForName("lookup"); d != nil {
		target, ok := c.Tables[f.Type.Name()]
		if !ok || f.Type.Elem != nil {
			return nil, fmt.Errorf("@lookup must return a single @table type")
		}
		if f.Type.NonNull {
			return nil, fmt.Errorf("@lookup must be nullable (the row may not exist)")
		}
		if len(f.Arguments) != 1 {
			return nil, fmt.Errorf("@lookup needs exactly one argument")
		}
		fm.Kind = KindLookup
		fm.Lookup = strArg(d, "column", "id")
		fm.Target = target
		if !identRe.MatchString(fm.Lookup) {
			return nil, fmt.Errorf("invalid column %q in @lookup", fm.Lookup)
		}
		return fm, nil
	}
	if d := f.Directives.ForName("paginate"); d != nil {
		target, p, err := c.connectionMeta(f, d)
		if err != nil {
			return nil, err
		}
		fm.Kind = KindRootConnection
		fm.Paginate = p
		fm.Target = target
		return fm, nil
	}
	return nil, fmt.Errorf("Query fields need @lookup or @paginate")
}

// connectionMeta は Connection 型の形と @paginate の引数を検証する。
func (c *Catalog) connectionMeta(f *ast.FieldDefinition, d *ast.Directive) (*TableMeta, *PaginateMeta, error) {
	connName := f.Type.Name()
	conn := c.Schema.Types[connName]
	if conn == nil || conn.Kind != ast.Object || f.Type.Elem != nil {
		return nil, nil, fmt.Errorf("@paginate must return a Connection object type")
	}
	if a := f.Arguments.ForName("first"); a == nil || a.Type.Name() != "Int" {
		return nil, nil, fmt.Errorf("@paginate field needs a `first: Int` argument")
	}
	if a := f.Arguments.ForName("after"); a == nil || a.Type.Name() != "String" {
		return nil, nil, fmt.Errorf("@paginate field needs an `after: String` argument")
	}

	var nodeType, edgeType string
	for _, cf := range conn.Fields {
		switch cf.Name {
		case "__typename":
		case "edges":
			edgeType = cf.Type.Name()
			edge := c.Schema.Types[edgeType]
			if edge == nil || cf.Type.Elem == nil {
				return nil, nil, fmt.Errorf("%s.edges must be a list of edges", connName)
			}
			for _, ef := range edge.Fields {
				switch ef.Name {
				case "__typename":
				case "cursor":
					if ef.Type.Name() != "String" {
						return nil, nil, fmt.Errorf("%s.cursor must be String", edgeType)
					}
				case "node":
					if nodeType != "" && nodeType != ef.Type.Name() {
						return nil, nil, fmt.Errorf("%s: node types of edges and nodes differ", connName)
					}
					nodeType = ef.Type.Name()
				default:
					return nil, nil, fmt.Errorf("unsupported edge field %s.%s", edgeType, ef.Name)
				}
			}
		case "nodes":
			if cf.Type.Elem == nil {
				return nil, nil, fmt.Errorf("%s.nodes must be a list", connName)
			}
			if nodeType != "" && nodeType != cf.Type.Name() {
				return nil, nil, fmt.Errorf("%s: node types of edges and nodes differ", connName)
			}
			nodeType = cf.Type.Name()
		case "pageInfo":
			pi := c.Schema.Types[cf.Type.Name()]
			for _, pf := range pi.Fields {
				switch pf.Name {
				case "__typename", "hasNextPage", "endCursor":
				default:
					return nil, nil, fmt.Errorf("unsupported PageInfo field %s", pf.Name)
				}
			}
		case "totalCount":
			if cf.Type.Name() != "Int" {
				return nil, nil, fmt.Errorf("%s.totalCount must be Int", connName)
			}
		default:
			return nil, nil, fmt.Errorf("unsupported Connection field %s.%s", connName, cf.Name)
		}
	}
	target, ok := c.Tables[nodeType]
	if !ok {
		return nil, nil, fmt.Errorf("Connection node type %q has no @table", nodeType)
	}

	p := &PaginateMeta{
		MaxFirst:       intArg(d, "maxFirst", 0),
		DefaultFirst:   intArg(d, "defaultFirst", 0),
		ConnectionType: connName,
		EdgeType:       edgeType,
	}
	orders, err := listArg(d, "orderBy")
	if err != nil {
		return nil, nil, err
	}
	if len(orders) == 0 {
		orders = []string{target.PK + " DESC"}
	}
	hasPK := false
	for _, o := range orders {
		parts := strings.Fields(o)
		if len(parts) == 0 || len(parts) > 2 || !identRe.MatchString(parts[0]) {
			return nil, nil, fmt.Errorf("invalid orderBy %q", o)
		}
		oc := OrderCol{Column: parts[0]}
		if len(parts) == 2 {
			switch strings.ToUpper(parts[1]) {
			case "ASC":
			case "DESC":
				oc.Desc = true
			default:
				return nil, nil, fmt.Errorf("invalid orderBy direction %q", o)
			}
		}
		if oc.Column == target.PK {
			hasPK = true
		}
		p.OrderBy = append(p.OrderBy, oc)
	}
	// 並び順を一意にするため、主キーを補う（直前の列と同じ向き）
	if !hasPK {
		p.OrderBy = append(p.OrderBy, OrderCol{Column: target.PK, Desc: p.OrderBy[len(p.OrderBy)-1].Desc})
	}
	return target, p, nil
}

func (c *Catalog) isLeaf(t *ast.Type) bool {
	if t.Elem != nil {
		return false
	}
	def := c.Schema.Types[t.Name()]
	return def != nil && def.IsLeafType()
}

// ---- ディレクティブ引数のヘルパ ----

func strArg(d *ast.Directive, name, def string) string {
	if a := d.Arguments.ForName(name); a != nil && a.Value != nil {
		return a.Value.Raw
	}
	if dd := d.Definition; dd != nil {
		if ad := dd.Arguments.ForName(name); ad != nil && ad.DefaultValue != nil {
			return ad.DefaultValue.Raw
		}
	}
	return def
}

func intArg(d *ast.Directive, name string, def int) int {
	v, ok := d.ArgumentMap(nil)[name]
	if !ok || v == nil {
		return def
	}
	if n, ok := v.(int64); ok {
		return int(n)
	}
	return def
}

func listArg(d *ast.Directive, name string) ([]string, error) {
	v, ok := d.ArgumentMap(nil)[name]
	if !ok || v == nil {
		return nil, nil
	}
	raw, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("@%s(%s) must be a list of strings", d.Name, name)
	}
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		s, ok := x.(string)
		if !ok {
			return nil, fmt.Errorf("@%s(%s) must be a list of strings", d.Name, name)
		}
		out = append(out, s)
	}
	return out, nil
}

func snakeCase(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
