package gqllite

import (
	"sort"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
)

// introspection は DB を使わないので、深さ優先でその場で解決する。
// 内部用ディレクティブ（@table など）は結果から除外する。

type introVal struct {
	typ string // __Schema / __Type / __Field / __InputValue / __EnumValue / __Directive
	val any
}

// introType は名前付き型（def）か、ラッパー型（NON_NULL / LIST）。
type introType struct {
	def  *ast.Definition
	wrap *ast.Type
}

type inputValue struct {
	name, desc string
	typ        *ast.Type
	def        *ast.Value
	dirs       ast.DirectiveList
}

type introspector struct {
	e *Executor
	p *planner
}

func (e *Executor) introspect(f *FieldPlan, vars map[string]any) (*outNode, error) {
	in := &introspector{e: e, p: &planner{cat: e.cat, vars: vars}}
	sets := make([]ast.SelectionSet, 0, len(f.AST))
	for _, fld := range f.AST {
		sets = append(sets, fld.SelectionSet)
	}
	switch f.Name {
	case "__schema":
		return in.object(introVal{typ: "__Schema", val: e.cat.Schema}, sets), nil
	case "__type":
		name, _ := f.Args["name"].(string)
		def := e.cat.Schema.Types[name]
		if def == nil {
			return nil, nil
		}
		return in.object(introVal{typ: "__Type", val: introType{def: def}}, sets), nil
	}
	return nil, nil
}

func (in *introspector) object(v introVal, sets []ast.SelectionSet) *outNode {
	schema := in.e.cat.Schema
	def := schema.Types[v.typ]
	node := &outNode{}
	for _, g := range in.p.collect(def, sets) {
		f0 := g.fields[0]
		idx := node.addKey(g.key)
		if f0.Name == "__typename" {
			node.vals[idx] = v.typ
			continue
		}
		res := in.field(v, f0.Name, f0.ArgumentMap(in.p.vars))
		node.vals[idx] = in.complete(res, childSets(g))
	}
	return node
}

func (in *introspector) complete(v any, sets []ast.SelectionSet) any {
	switch x := v.(type) {
	case introVal:
		return in.object(x, sets)
	case []introVal:
		lst := &outNode{list: true, vals: make([]any, len(x))}
		for i, it := range x {
			lst.vals[i] = in.object(it, sets)
		}
		return lst
	case []string:
		lst := &outNode{list: true, vals: make([]any, len(x))}
		for i, s := range x {
			lst.vals[i] = s
		}
		return lst
	}
	return v
}

func (in *introspector) field(v introVal, name string, args map[string]any) any {
	schema := in.e.cat.Schema
	includeDeprecated, _ := args["includeDeprecated"].(bool)

	switch obj := v.val.(type) {
	case *ast.Schema:
		switch name {
		case "description":
			return nullStr(obj.Description)
		case "queryType":
			return introVal{"__Type", introType{def: obj.Query}}
		case "mutationType", "subscriptionType":
			return nil
		case "types":
			names := make([]string, 0, len(obj.Types))
			for n := range obj.Types {
				names = append(names, n)
			}
			sort.Strings(names)
			out := make([]introVal, 0, len(names))
			for _, n := range names {
				out = append(out, introVal{"__Type", introType{def: obj.Types[n]}})
			}
			return out
		case "directives":
			names := make([]string, 0, len(obj.Directives))
			for n := range obj.Directives {
				if !hiddenDirectives[n] {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			out := make([]introVal, 0, len(names))
			for _, n := range names {
				out = append(out, introVal{"__Directive", obj.Directives[n]})
			}
			return out
		}

	case introType:
		if obj.wrap != nil {
			switch name {
			case "kind":
				if obj.wrap.NonNull {
					return "NON_NULL"
				}
				return "LIST"
			case "ofType":
				if obj.wrap.NonNull {
					inner := *obj.wrap
					inner.NonNull = false
					return introVal{"__Type", in.typeRef(&inner)}
				}
				return introVal{"__Type", in.typeRef(obj.wrap.Elem)}
			}
			return nil
		}
		def := obj.def
		switch name {
		case "kind":
			return string(def.Kind)
		case "name":
			return def.Name
		case "description":
			return nullStr(def.Description)
		case "specifiedByURL":
			if d := def.Directives.ForName("specifiedBy"); d != nil {
				return strArg(d, "url", "")
			}
			return nil
		case "fields":
			if def.Kind != ast.Object && def.Kind != ast.Interface {
				return nil
			}
			out := []introVal{}
			for _, f := range def.Fields {
				if strings.HasPrefix(f.Name, "__") {
					continue
				}
				if deprecated(f.Directives) && !includeDeprecated {
					continue
				}
				out = append(out, introVal{"__Field", f})
			}
			return out
		case "interfaces":
			if def.Kind != ast.Object && def.Kind != ast.Interface {
				return nil
			}
			out := []introVal{}
			for _, n := range def.Interfaces {
				out = append(out, introVal{"__Type", introType{def: schema.Types[n]}})
			}
			return out
		case "possibleTypes":
			if def.Kind != ast.Interface && def.Kind != ast.Union {
				return nil
			}
			out := []introVal{}
			for _, t := range schema.GetPossibleTypes(def) {
				out = append(out, introVal{"__Type", introType{def: t}})
			}
			return out
		case "enumValues":
			if def.Kind != ast.Enum {
				return nil
			}
			out := []introVal{}
			for _, ev := range def.EnumValues {
				if deprecated(ev.Directives) && !includeDeprecated {
					continue
				}
				out = append(out, introVal{"__EnumValue", ev})
			}
			return out
		case "inputFields":
			if def.Kind != ast.InputObject {
				return nil
			}
			out := []introVal{}
			for _, f := range def.Fields {
				if deprecated(f.Directives) && !includeDeprecated {
					continue
				}
				out = append(out, introVal{"__InputValue", inputValue{f.Name, f.Description, f.Type, f.DefaultValue, f.Directives}})
			}
			return out
		case "isOneOf":
			if def.Kind != ast.InputObject {
				return nil
			}
			return def.Directives.ForName("oneOf") != nil
		case "ofType":
			return nil
		}

	case *ast.FieldDefinition:
		switch name {
		case "name":
			return obj.Name
		case "description":
			return nullStr(obj.Description)
		case "args":
			return argValues(obj.Arguments, includeDeprecated)
		case "type":
			return introVal{"__Type", in.typeRef(obj.Type)}
		case "isDeprecated":
			return deprecated(obj.Directives)
		case "deprecationReason":
			return deprecationReason(obj.Directives)
		}

	case inputValue:
		switch name {
		case "name":
			return obj.name
		case "description":
			return nullStr(obj.desc)
		case "type":
			return introVal{"__Type", in.typeRef(obj.typ)}
		case "defaultValue":
			if obj.def == nil {
				return nil
			}
			return obj.def.String()
		case "isDeprecated":
			return deprecated(obj.dirs)
		case "deprecationReason":
			return deprecationReason(obj.dirs)
		}

	case *ast.EnumValueDefinition:
		switch name {
		case "name":
			return obj.Name
		case "description":
			return nullStr(obj.Description)
		case "isDeprecated":
			return deprecated(obj.Directives)
		case "deprecationReason":
			return deprecationReason(obj.Directives)
		}

	case *ast.DirectiveDefinition:
		switch name {
		case "name":
			return obj.Name
		case "description":
			return nullStr(obj.Description)
		case "isRepeatable":
			return obj.IsRepeatable
		case "locations":
			out := make([]string, len(obj.Locations))
			for i, l := range obj.Locations {
				out[i] = string(l)
			}
			return out
		case "args":
			return argValues(obj.Arguments, includeDeprecated)
		}
	}
	return nil
}

func (in *introspector) typeRef(t *ast.Type) introType {
	if t.NonNull || t.Elem != nil {
		return introType{wrap: t}
	}
	return introType{def: in.e.cat.Schema.Types[t.NamedType]}
}

func argValues(args ast.ArgumentDefinitionList, includeDeprecated bool) []introVal {
	out := []introVal{}
	for _, a := range args {
		if deprecated(a.Directives) && !includeDeprecated {
			continue
		}
		out = append(out, introVal{"__InputValue", inputValue{a.Name, a.Description, a.Type, a.DefaultValue, a.Directives}})
	}
	return out
}

func deprecated(dirs ast.DirectiveList) bool { return dirs.ForName("deprecated") != nil }

func deprecationReason(dirs ast.DirectiveList) any {
	d := dirs.ForName("deprecated")
	if d == nil {
		return nil
	}
	return strArg(d, "reason", "No longer supported")
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
