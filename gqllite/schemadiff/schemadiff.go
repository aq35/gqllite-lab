// Package schemadiff は公開スキーマ（SDL）の 2 つの版を比べ、クライアントへの影響で分類した変更を返す（issue #4）。
//
//	BREAKING  既存のクエリが失敗する・結果の型が変わる（型・フィールド・引数・列挙値の削除、Null 許容への変更、必須の引数の追加など）
//	DANGEROUS 既存のクエリは通るが、クライアントの解釈が変わりうる（列挙値・Union の型の追加、引数の既定値の変更など）
//	SAFE      影響しない追加（フィールド・型・任意の引数の追加、Non-Null への強化など）
//
// 説明文の変更は無視する。結果は種類・位置の順に並べる（安定した出力。golden に使える）。
package schemadiff

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// Level は変更の重さ。
type Level string

const (
	Breaking  Level = "BREAKING"
	Dangerous Level = "DANGEROUS"
	Safe      Level = "SAFE"
)

// Change は変更 1 つ。
type Change struct {
	Level   Level
	Path    string // "Type"・"Type.field"・"Type.field(arg)"・"Enum.VALUE"
	Message string
}

func (c Change) String() string { return fmt.Sprintf("%-9s %s: %s", c.Level, c.Path, c.Message) }

// Diff は old から new への変更を返す。
func Diff(oldSDL, newSDL string) ([]Change, error) {
	o, err := gqlparser.LoadSchema(&ast.Source{Name: "old.graphqls", Input: oldSDL})
	if err != nil {
		return nil, fmt.Errorf("old schema: %w", err)
	}
	n, err := gqlparser.LoadSchema(&ast.Source{Name: "new.graphqls", Input: newSDL})
	if err != nil {
		return nil, fmt.Errorf("new schema: %w", err)
	}
	var out []Change
	add := func(l Level, path, format string, args ...any) {
		out = append(out, Change{l, path, fmt.Sprintf(format, args...)})
	}
	for name, ot := range o.Types {
		if ot.BuiltIn {
			continue
		}
		nt := n.Types[name]
		if nt == nil {
			add(Breaking, name, "type removed")
			continue
		}
		if ot.Kind != nt.Kind {
			add(Breaking, name, "kind changed from %s to %s", ot.Kind, nt.Kind)
			continue
		}
		switch ot.Kind {
		case ast.Object, ast.Interface:
			outputFields(add, ot, nt)
			for _, i := range ot.Interfaces {
				if !slices.Contains(nt.Interfaces, i) {
					add(Breaking, name, "no longer implements %s", i)
				}
			}
			for _, i := range nt.Interfaces {
				if !slices.Contains(ot.Interfaces, i) {
					add(Dangerous, name, "now implements %s", i)
				}
			}
		case ast.InputObject:
			inputFields(add, ot, nt)
		case ast.Enum:
			for _, v := range ot.EnumValues {
				if nt.EnumValues.ForName(v.Name) == nil {
					add(Breaking, name+"."+v.Name, "enum value removed")
				}
			}
			for _, v := range nt.EnumValues {
				if ot.EnumValues.ForName(v.Name) == nil {
					add(Dangerous, name+"."+v.Name, "enum value added (exhaustive switches in clients see an unknown value)")
				}
			}
		case ast.Union:
			for _, m := range ot.Types {
				if !slices.Contains(nt.Types, m) {
					add(Breaking, name, "union member %s removed", m)
				}
			}
			for _, m := range nt.Types {
				if !slices.Contains(ot.Types, m) {
					add(Dangerous, name, "union member %s added", m)
				}
			}
		}
	}
	for name, nt := range n.Types {
		if !nt.BuiltIn && o.Types[name] == nil {
			add(Safe, name, "type added")
		}
	}
	order := map[Level]int{Breaking: 0, Dangerous: 1, Safe: 2}
	slices.SortFunc(out, func(a, b Change) int {
		return cmp.Or(cmp.Compare(order[a.Level], order[b.Level]), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Message, b.Message))
	})
	return out, nil
}

// HasBreaking は BREAKING の変更があるか。
func HasBreaking(cs []Change) bool {
	return slices.ContainsFunc(cs, func(c Change) bool { return c.Level == Breaking })
}

type addFn func(l Level, path, format string, args ...any)

func outputFields(add addFn, ot, nt *ast.Definition) {
	for _, of := range ot.Fields {
		if len(of.Name) > 1 && of.Name[:2] == "__" {
			continue
		}
		path := ot.Name + "." + of.Name
		nf := nt.Fields.ForName(of.Name)
		if nf == nil {
			add(Breaking, path, "field removed")
			continue
		}
		switch outputCompat(of.Type, nf.Type) {
		case Breaking:
			add(Breaking, path, "type changed from %s to %s", of.Type, nf.Type)
		case Safe:
			if of.Type.String() != nf.Type.String() {
				add(Safe, path, "type narrowed from %s to %s", of.Type, nf.Type)
			}
		}
		if dep(of.Directives) == "" && dep(nf.Directives) != "" {
			add(Safe, path, "deprecated: %s", dep(nf.Directives))
		}
		for _, oa := range of.Arguments {
			ap := path + "(" + oa.Name + ")"
			na := nf.Arguments.ForName(oa.Name)
			if na == nil {
				add(Breaking, ap, "argument removed")
				continue
			}
			argCompat(add, ap, oa.Type, na.Type, oa.DefaultValue, na.DefaultValue)
		}
		for _, na := range nf.Arguments {
			if of.Arguments.ForName(na.Name) == nil {
				if na.Type.NonNull && na.DefaultValue == nil {
					add(Breaking, path+"("+na.Name+")", "required argument added")
				} else {
					add(Safe, path+"("+na.Name+")", "optional argument added")
				}
			}
		}
	}
	for _, nf := range nt.Fields {
		if ot.Fields.ForName(nf.Name) == nil && (len(nf.Name) < 2 || nf.Name[:2] != "__") {
			add(Safe, nt.Name+"."+nf.Name, "field added")
		}
	}
}

func inputFields(add addFn, ot, nt *ast.Definition) {
	for _, of := range ot.Fields {
		path := ot.Name + "." + of.Name
		nf := nt.Fields.ForName(of.Name)
		if nf == nil {
			add(Breaking, path, "input field removed")
			continue
		}
		argCompat(add, path, of.Type, nf.Type, of.DefaultValue, nf.DefaultValue)
	}
	for _, nf := range nt.Fields {
		if ot.Fields.ForName(nf.Name) == nil {
			if nf.Type.NonNull && nf.DefaultValue == nil {
				add(Breaking, nt.Name+"."+nf.Name, "required input field added")
			} else {
				add(Safe, nt.Name+"."+nf.Name, "optional input field added")
			}
		}
	}
}

func argCompat(add addFn, path string, o, n *ast.Type, od, nd *ast.Value) {
	switch inputCompat(o, n) {
	case Breaking:
		add(Breaking, path, "type changed from %s to %s", o, n)
	case Safe:
		if o.String() != n.String() {
			add(Safe, path, "type widened from %s to %s", o, n)
		}
	}
	ov, nv := valueString(od), valueString(nd)
	if ov != nv {
		add(Dangerous, path, "default changed from %s to %s", ov, nv)
	}
}

func valueString(v *ast.Value) string {
	if v == nil {
		return "(none)"
	}
	return v.String()
}

// outputCompat: 結果の型は、Null 許容から Non-Null への強化は安全、逆は破壊的。
func outputCompat(o, n *ast.Type) Level {
	if n.NonNull && !o.NonNull {
		cp := *n
		cp.NonNull = false
		return outputCompat(o, &cp)
	}
	if o.NonNull != n.NonNull {
		return Breaking
	}
	if (o.Elem == nil) != (n.Elem == nil) {
		return Breaking
	}
	if o.Elem != nil {
		return outputCompat(o.Elem, n.Elem)
	}
	if o.NamedType != n.NamedType {
		return Breaking
	}
	return Safe
}

// inputCompat: 入力の型は、Non-Null から Null 許容への緩和は安全、逆は破壊的。
func inputCompat(o, n *ast.Type) Level {
	if o.NonNull && !n.NonNull {
		cp := *o
		cp.NonNull = false
		return inputCompat(&cp, n)
	}
	if o.NonNull != n.NonNull {
		return Breaking
	}
	if (o.Elem == nil) != (n.Elem == nil) {
		return Breaking
	}
	if o.Elem != nil {
		return inputCompat(o.Elem, n.Elem)
	}
	if o.NamedType != n.NamedType {
		return Breaking
	}
	return Safe
}

func dep(ds ast.DirectiveList) string {
	d := ds.ForName("deprecated")
	if d == nil {
		return ""
	}
	if a := d.Arguments.ForName("reason"); a != nil && a.Value != nil {
		return a.Value.Raw
	}
	return "No longer supported"
}
