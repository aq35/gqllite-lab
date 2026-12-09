package gqllite

import (
	"fmt"
	"sort"
	"strings"
)

// Explanation は登録内容の一覧（設計書 §10.4）。
// どの列・Batch・LoadEach・引数が、どの公開フィールドに流れるかを示す。
// 機微な列が、広く公開される計算の入力として間接的に出ていないかを確認するのに使う。
type Explanation struct {
	Fields   []FieldExplain
	Tables   []TableExplain
	Warnings []string
}

// FieldExplain は公開フィールド 1 つ分。
type FieldExplain struct {
	Type, Field string
	Kind        string   // column / computed / batch / loadEach / belongsTo / hasMany / nested / lookup / list
	Role        string   // RequireRole（無ければ空）
	Permission  string   // RequirePermission（無ければ空）
	Policy      string   // 取得先に適用される Policy（RestrictTable・Restrict。無ければ空）
	Columns     []string // 推移的に入力になる列（"table.column"）
	Batches     []string // 推移的に使う Batch
	Loaders     []string // 推移的に使う LoadEach（N+1 防止の保証範囲外）
	Args        []string // 使う引数
	Target      string   // リレーション・Query の取得先テーブル
	// Filters は一覧の絞り込み・並び順の引数（"arg: table.column op"）。
	// 結果に列の値を出さなくても、絞り込みで値を推測できるので、列の流れ先として数える。
	Filters []string
}

// TableExplain はテーブル 1 つ分。
type TableExplain struct {
	Name     string
	Type     string // GraphQL の型
	PK       string
	Scope    string // スコープ列（共有テーブルなら空）
	Unscoped string // 共有テーブルにした理由
	Policy   string // RestrictTable の Policy と列（"name(column)"）
}

func policyName(p *Policy) string {
	if p == nil {
		return ""
	}
	return p.name
}

// Explain は登録内容の一覧を返す。
func (e *Engine) Explain() *Explanation {
	reg := e.reg
	ex := &Explanation{}
	tableOf := func(n *node) string {
		for _, t := range reg.tables {
			if t.goType == n.owner {
				return t.name
			}
		}
		return n.owner.Name()
	}
	collect := func(fe *FieldExplain, roots ...*node) {
		seen := map[*node]bool{}
		cols, batches, loaders, args := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		var walk func(n *node)
		walk = func(n *node) {
			if seen[n] {
				return
			}
			seen[n] = true
			switch n.kind {
			case nColumn:
				cols[tableOf(n)+"."+n.column] = true
			case nBatch:
				if n.batch.each {
					loaders[n.batch.name] = true
				} else {
					batches[n.batch.name] = true
				}
			case nArg:
				args[n.field] = true
			}
			for _, in := range n.inputs {
				walk(in)
			}
		}
		for _, r := range roots {
			walk(r)
		}
		fe.Columns, fe.Batches, fe.Loaders, fe.Args = sortedKeys(cols), sortedKeys(batches), sortedKeys(loaders), sortedKeys(args)
	}

	for _, t := range reg.tables {
		te := TableExplain{Name: t.name, PK: t.pk.column, Unscoped: t.unscoped}
		if t.policy != nil {
			te.Policy = fmt.Sprintf("%s(%s)", t.policy.name, t.policyKey.column)
		}
		if t.scope != nil {
			te.Scope = t.scope.column
		}
		if t.object != nil {
			te.Type = t.object.gqlName
		}
		ex.Tables = append(ex.Tables, te)
		if t.unscoped != "" {
			ex.Warnings = append(ex.Warnings, fmt.Sprintf("table %s has no tenant predicate (unscoped): %s", t.name, t.unscoped))
		}
	}
	sort.Slice(ex.Tables, func(i, j int) bool { return ex.Tables[i].Name < ex.Tables[j].Name })

	for _, name := range reg.rootSeq {
		rf := reg.root[name]
		fe := FieldExplain{Type: reg.schema.Query.Name, Field: name}
		if rf.table != nil {
			fe.Target, fe.Policy = rf.table.name, policyName(rf.table.policy)
		}
		switch rf.kind {
		case rootSource:
			fe.Target = "source:" + rf.src.name
			switch rf.src.kind {
			case sourceValue:
				fe.Kind = "rootValue"
			case sourceItem:
				fe.Kind, fe.Args = "lookupFrom", []string{rf.arg}
			default:
				fe.Kind = "listFrom"
			}
			fe.Policy = policyName(rf.src.policy)
		case rootLookup:
			fe.Kind = "lookup"
			collect(&fe, rf.key)
			fe.Args = []string{rf.arg}
		case rootList:
			fe.Kind = "list"
			var roots []*node
			for _, o := range rf.list.order {
				roots = append(roots, o.n)
			}
			collect(&fe, roots...)
			fe.Filters = listFilters(rf.list, rf.table)
		}
		ex.Fields = append(ex.Fields, fe)
	}

	types := make([]string, 0, len(reg.objects))
	for n := range reg.objects {
		types = append(types, n)
	}
	sort.Strings(types)
	for _, tn := range types {
		od := reg.objects[tn]
		for _, fname := range od.order {
			fd := od.fields[fname]
			fe := FieldExplain{Type: tn, Field: fname, Role: fd.role, Permission: fd.perm}
			if fd.value != nil {
				v := fd.value
				switch v.kind {
				case nColumn:
					fe.Kind = "column"
				case nBatch:
					fe.Kind = "batch"
					if v.batch.each {
						fe.Kind = "loadEach"
					}
				default:
					fe.Kind = "computed"
				}
				collect(&fe, v)
			} else {
				rel := fd.rel
				switch rel.kind {
				case relOneOf:
					var targets []string
					roots := []*node{rel.parentKey}
					for _, v := range rel.variants {
						targets = append(targets, v.tag+"="+v.child.name)
						roots = append(roots, v.parentKey)
					}
					fe.Kind, fe.Target = "oneOf", strings.Join(targets, " | ")
					collect(&fe, roots...)
					for _, l := range fe.Loaders {
						ex.Warnings = append(ex.Warnings, fmt.Sprintf("%s.%s uses LoadEach %s (called once per key; outside the N+1 guarantee)", tn, fname, l))
					}
					ex.Fields = append(ex.Fields, fe)
					continue
				case relNested:
					fe.Kind, fe.Target = "nested", "source:"+rel.childType.String()
				case relSource:
					fe.Kind, fe.Target, fe.Policy = "belongsToFrom", "source:"+rel.src.name, policyName(rel.src.policy)
					if rel.src.kind == sourceList {
						fe.Kind = "hasManyFrom"
					}
				case relHasMany:
					fe.Kind, fe.Target, fe.Policy = "hasMany", rel.child.name, policyName(rel.child.policy)
					fe.Filters = listFilters(rel.list, rel.child)
				default:
					fe.Kind, fe.Target, fe.Policy = "belongsTo", rel.child.name, policyName(rel.child.policy)
				}
				collect(&fe, rel.parentKey)
			}
			for _, l := range fe.Loaders {
				ex.Warnings = append(ex.Warnings, fmt.Sprintf("%s.%s uses LoadEach %s (called once per key; outside the N+1 guarantee)", tn, fname, l))
			}
			ex.Fields = append(ex.Fields, fe)
		}
	}
	return ex
}

func listFilters(l listOpts, t *tableDef) []string {
	var out []string
	for _, f := range l.filters {
		out = append(out, fmt.Sprintf("%s: %s.%s %s", f.arg, t.name, f.col.column, f.op))
	}
	if s := l.sort; s != nil {
		keys := make([]string, 0, len(s.options))
		for k := range s.options {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, o := range s.options[k] {
				out = append(out, fmt.Sprintf("%s=%s: %s.%s ORDER", s.arg, k, t.name, o.n.column))
			}
		}
	}
	return out
}

// ColumnFlows は列ごとに、その列が（推移的に）流れ込む公開フィールドを返す。
// RequireRole の付いたフィールドは "Type.field [ROLE]" の形になる。
func (ex *Explanation) ColumnFlows() map[string][]string {
	out := map[string][]string{}
	for _, f := range ex.Fields {
		label := f.Type + "." + f.Field
		if f.Role != "" {
			label += " [" + f.Role + "]"
		}
		seen := map[string]bool{}
		for _, flt := range f.Filters {
			// "arg: table.column op" → table.column
			c := strings.Fields(flt[strings.Index(flt, ": ")+2:])[0]
			if !seen[c] {
				seen[c] = true
				out[c] = append(out[c], label+" (filter)")
			}
		}
		if f.Kind == "list" || f.Kind == "lookup" {
			continue
		}
		for _, c := range f.Columns {
			out[c] = append(out[c], label)
		}
	}
	return out
}

// Text は人が読む形の一覧を返す。
func (ex *Explanation) Text() string {
	var b strings.Builder
	b.WriteString("# Tables\n")
	for _, t := range ex.Tables {
		scope := "scope=" + t.Scope
		if t.Unscoped != "" {
			scope = "UNSCOPED (" + t.Unscoped + ")"
		}
		if t.Policy != "" {
			scope += " policy=" + t.Policy
		}
		fmt.Fprintf(&b, "%-10s -> %-8s pk=%s %s\n", t.Name, t.Type, t.PK, scope)
	}
	b.WriteString("\n# Fields\n")
	for _, f := range ex.Fields {
		fmt.Fprintf(&b, "%s.%s  [%s]", f.Type, f.Field, f.Kind)
		if f.Role != "" {
			fmt.Fprintf(&b, "  role=%s", f.Role)
		}
		if f.Permission != "" {
			fmt.Fprintf(&b, "  permission=%s", f.Permission)
		}
		if f.Policy != "" {
			fmt.Fprintf(&b, "  policy=%s", f.Policy)
		}
		if f.Target != "" {
			fmt.Fprintf(&b, "  -> %s", f.Target)
		}
		b.WriteString("\n")
		line := func(label string, vals []string) {
			if len(vals) > 0 {
				fmt.Fprintf(&b, "    %-8s %s\n", label, strings.Join(vals, ", "))
			}
		}
		line("columns", f.Columns)
		line("batches", f.Batches)
		line("loaders", f.Loaders)
		line("args", f.Args)
		line("filters", f.Filters)
	}
	b.WriteString("\n# Column -> public fields\n")
	flows := ex.ColumnFlows()
	for _, c := range sortedKeys(toSet(flows)) {
		fmt.Fprintf(&b, "%-32s %s\n", c, strings.Join(flows[c], ", "))
	}
	if len(ex.Warnings) > 0 {
		b.WriteString("\n# Warnings\n")
		for _, w := range ex.Warnings {
			b.WriteString("- " + w + "\n")
		}
	}
	return b.String()
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func toSet(m map[string][]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}
