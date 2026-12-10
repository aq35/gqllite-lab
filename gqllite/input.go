package gqllite

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
)

// ==== 入力の型変換（引数・変数）====
//
// クエリを計画する前に、引数と変数を GraphQL の型に従って変換・検証する（仕様 5.6, 6.1.2, 6.4.1）。
// リテラルと変数は同じ規則で変換する。変換に失敗した入力は要求エラー（data を返さない）になり、
// SQL・Batch・取得元の呼び出しは 1 回も起きない。
//
// 変換後の値の表現:
//
//	Int → int64（32 ビットの範囲）, Float → float64（有限）, String・ID・enum → string, Boolean → bool,
//	カスタムスカラー → ScalarInput の parse が返した値（DateTime は time.Time）,
//	リスト → []any（単一の値はリストに包む）, 入力オブジェクト → map[string]any（既定値を補う）。
//
// 未指定（既定値なし）は map にキーが無い。明示的な null はキーがあり値が nil。

// scalarInput はカスタムスカラーの入力変換。
type scalarInput struct {
	typ   reflect.Type
	parse func(any) (any, error)
}

// ScalarInput はカスタムスカラー name の入力変換を登録する（DateTime は RFC 3339 の文字列 → time.Time が組み込み済み）。
//
// parse はリテラルと変数のどちらの値にも同じように呼ばれる。受け取る値は string, int64, float64, bool,
// []any, map[string]any のいずれか（JSON の値に相当）。エラーを返すと BAD_USER_INPUT で要求を拒否する。
// Arg で受け取る Go の型は V（Nullable なら *V）でなければならない。
//
// 入力の位置（引数・入力オブジェクトのフィールド）で使われるカスタムスカラーに入力変換が無いと、起動時（gqllite.New）にエラーになる。
func ScalarInput[V any](r *Registry, name string, parse func(v any) (V, error)) {
	if r.inputs == nil {
		r.inputs = map[string]scalarInput{}
	}
	r.inputs[name] = scalarInput{typ: reflect.TypeFor[V](), parse: func(v any) (any, error) { return parse(v) }}
}

func parseDateTimeInput(v any) (time.Time, error) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("DateTime must be an RFC 3339 string")
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("DateTime must be an RFC 3339 string (got %q)", s)
	}
	return t.UTC(), nil
}

// Optional は引数（または入力オブジェクトのフィールド）が「未指定」か「指定された（null を含む）」かを区別して受け取る型。
//
//	gqllite.Arg[domain.Drone, gqllite.Optional[*int]]("limit")
//
// Set が false なら未指定（既定値も無い）。Set が true で Value が nil なら明示的な null。
// 既定値のある引数を省略した場合は、既定値が「指定された」ものとして Set は true になる（仕様 6.4.1）。
type Optional[V any] struct {
	Set   bool
	Value V
}

func (Optional[V]) inputWrapper() {}

type inputWrapper interface{ inputWrapper() }

var inputWrapperType = reflect.TypeFor[inputWrapper]()

// unsetInput は「値が無い」ことを表す番兵（Optional 以外の型では nil と同じに扱う）。
type unsetInputT struct{}

var unsetInput = unsetInputT{}

// ---- 変換 ----

type inputError struct {
	path []string
	msg  string
}

func (e *inputError) Error() string {
	if len(e.path) == 0 {
		return e.msg
	}
	return strings.Join(e.path, ".") + ": " + e.msg
}

type coercer struct {
	r    *Registry
	vars map[string]any
}

func (c *coercer) fail(path []string, format string, args ...any) error {
	return &inputError{path: append([]string(nil), path...), msg: fmt.Sprintf(format, args...)}
}

// coerceVariables は operation のすべての変数を、宣言した型で変換・検証する（使われていない変数も検証する）。
func (r *Registry) coerceVariables(op *ast.OperationDefinition, vars map[string]any) error {
	c := &coercer{r: r, vars: vars}
	for _, d := range op.VariableDefinitions {
		v, ok := vars[d.Variable]
		if !ok {
			continue
		}
		if _, err := c.value(d.Type, v, []string{"$" + d.Variable}); err != nil {
			return err
		}
	}
	return nil
}

// coerceArgs はフィールドの引数を変換する。未指定で既定値の無い引数は結果に含めない。
func (r *Registry) coerceArgs(defs ast.ArgumentDefinitionList, args ast.ArgumentList, vars map[string]any) (map[string]any, error) {
	c := &coercer{r: r, vars: vars}
	out := map[string]any{}
	for _, d := range defs {
		var raw any = unsetInput
		set := false
		if a := args.ForName(d.Name); a != nil {
			var x any
			if x, set = c.raw(a.Value); set {
				raw = x
			}
		}
		if !set && d.DefaultValue != nil {
			raw, set = c.raw(d.DefaultValue)
		}
		path := []string{d.Name}
		if !set {
			if d.Type.NonNull {
				return nil, c.fail(path, "required argument is missing")
			}
			continue
		}
		v, err := c.value(d.Type, raw, path)
		if err != nil {
			return nil, err
		}
		out[d.Name] = v
	}
	return out, nil
}

// raw はリテラルを JSON に相当する値にする。変数は値に置き換え、値の無い変数は「無い」（false）を返す。
func (c *coercer) raw(v *ast.Value) (any, bool) {
	switch v.Kind {
	case ast.Variable:
		x, ok := c.vars[v.Raw]
		return x, ok
	case ast.IntValue:
		n, err := strconv.ParseInt(v.Raw, 10, 64)
		if err != nil {
			return json.Number(v.Raw), true // 範囲外: value で拒否する
		}
		return n, true
	case ast.FloatValue:
		f, err := strconv.ParseFloat(v.Raw, 64)
		if err != nil {
			return json.Number(v.Raw), true
		}
		return f, true
	case ast.StringValue, ast.BlockValue, ast.EnumValue:
		return v.Raw, true
	case ast.BooleanValue:
		return v.Raw == "true", true
	case ast.NullValue:
		return nil, true
	case ast.ListValue:
		out := make([]any, 0, len(v.Children))
		for _, ch := range v.Children {
			x, ok := c.raw(ch.Value)
			if !ok {
				x = nil // リストの要素の値の無い変数は null（仕様 5.6.4）
			}
			out = append(out, x)
		}
		return out, true
	case ast.ObjectValue:
		out := map[string]any{}
		for _, ch := range v.Children {
			if x, ok := c.raw(ch.Value); ok {
				out[ch.Name] = x
			}
		}
		return out, true
	}
	return nil, false
}

// value は JSON に相当する値 v を、型 t で変換する。
func (c *coercer) value(t *ast.Type, v any, path []string) (any, error) {
	if v == nil || v == unsetInput {
		if t.NonNull {
			return nil, c.fail(path, "must not be null")
		}
		return nil, nil
	}
	if v = normalizeJSON(v); v == nil {
		return c.value(t, nil, path)
	}
	if t.Elem != nil {
		list, ok := v.([]any)
		if !ok {
			// 単一の値はリストに包む（仕様 3.11 Input Coercion）
			x, err := c.value(t.Elem, v, path)
			if err != nil {
				return nil, err
			}
			return []any{x}, nil
		}
		out := make([]any, len(list))
		for i, e := range list {
			x, err := c.value(t.Elem, e, append(path, strconv.Itoa(i)))
			if err != nil {
				return nil, err
			}
			out[i] = x
		}
		return out, nil
	}
	def := c.r.schema.Types[t.NamedType]
	if def == nil {
		return nil, c.fail(path, "unknown type %s", t.NamedType)
	}
	switch def.Kind {
	case ast.Enum:
		s, ok := v.(string)
		if !ok || def.EnumValues.ForName(s) == nil {
			return nil, c.fail(path, "%s is not a valid %s", describe(v), def.Name)
		}
		return s, nil
	case ast.InputObject:
		return c.object(def, v, path)
	case ast.Scalar:
		return c.scalar(def.Name, v, path)
	}
	return nil, c.fail(path, "%s is not an input type", def.Name)
}

func (c *coercer) object(def *ast.Definition, v any, path []string) (any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, c.fail(path, "%s must be an object", def.Name)
	}
	for k := range m {
		if def.Fields.ForName(k) == nil {
			return nil, c.fail(append(path, k), "unknown field of %s", def.Name)
		}
	}
	out := map[string]any{}
	for _, f := range def.Fields {
		fp := append(path, f.Name)
		x, set := m[f.Name]
		if !set && f.DefaultValue != nil {
			x, set = c.raw(f.DefaultValue)
		}
		if !set {
			if f.Type.NonNull {
				return nil, c.fail(fp, "required field is missing")
			}
			continue
		}
		y, err := c.value(f.Type, x, fp)
		if err != nil {
			return nil, err
		}
		out[f.Name] = y
	}
	if def.Directives.ForName("oneOf") != nil {
		// @oneOf: ちょうど 1 つのフィールドが指定され、それが null でない（仕様 3.10.1）
		n := 0
		for _, x := range out {
			if x == nil {
				return nil, c.fail(path, "@oneOf input %s must not have a null field", def.Name)
			}
			n++
		}
		if n != 1 {
			return nil, c.fail(path, "@oneOf input %s must specify exactly one field (got %d)", def.Name, n)
		}
	}
	return out, nil
}

func (c *coercer) scalar(name string, v any, path []string) (any, error) {
	if n, ok := v.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			v = i
		} else if f, err := n.Float64(); err == nil {
			v = f
		} else {
			return nil, c.fail(path, "%s is not a valid number", n)
		}
	}
	switch name {
	case "Int":
		n, ok := wholeNumber(v)
		if !ok {
			return nil, c.fail(path, "Int cannot represent %s", describe(v))
		}
		if n < math.MinInt32 || n > math.MaxInt32 {
			return nil, c.fail(path, "Int cannot represent non 32-bit signed integer value %d", n)
		}
		return n, nil
	case "Float":
		var f float64
		switch x := v.(type) {
		case float64:
			f = x
		case float32:
			f = float64(x)
		default:
			n, ok := wholeNumber(v)
			if !ok {
				return nil, c.fail(path, "Float cannot represent %s", describe(v))
			}
			f = float64(n)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, c.fail(path, "Float cannot represent a non-finite value")
		}
		return f, nil
	case "String":
		s, ok := v.(string)
		if !ok {
			return nil, c.fail(path, "String cannot represent %s", describe(v))
		}
		return s, nil
	case "Boolean":
		b, ok := v.(bool)
		if !ok {
			return nil, c.fail(path, "Boolean cannot represent %s", describe(v))
		}
		return b, nil
	case "ID":
		if s, ok := v.(string); ok {
			return s, nil
		}
		if n, ok := wholeNumber(v); ok {
			return strconv.FormatInt(n, 10), nil
		}
		return nil, c.fail(path, "ID cannot represent %s", describe(v))
	}
	in, ok := c.r.inputs[name]
	if !ok {
		return nil, c.fail(path, "custom scalar %s cannot be used as input", name)
	}
	x, err := in.parse(v)
	if err != nil {
		return nil, c.fail(path, "%v", err)
	}
	return x, nil
}

// normalizeJSON は gqlparser が返す型付きのスライス・マップを []any・map[string]any にする（1 段だけ。要素は value が再帰で正規化する）。
func normalizeJSON(v any) any {
	switch v.(type) {
	case []any, map[string]any, string, bool, int64, float64, json.Number:
		return v
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return v
		}
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = rv.Index(i).Interface()
		}
		return out
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return v
		}
		out := make(map[string]any, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			out[it.Key().String()] = it.Value().Interface()
		}
		return out
	case reflect.Pointer:
		if rv.IsNil() {
			return nil
		}
		return normalizeJSON(rv.Elem().Interface())
	}
	return v
}

// wholeNumber は整数（または小数部の無い float）を int64 にする。
func wholeNumber(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case int32:
		return int64(x), true
	case float64:
		if x == math.Trunc(x) && math.Abs(x) <= 1<<53 {
			return int64(x), true
		}
	}
	return 0, false
}

func describe(v any) string {
	switch x := v.(type) {
	case string:
		return strconv.Quote(x)
	case []any:
		return "a list"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%v", v)
}

// ---- 起動時の検証 ----

// checkInputTypes は入力の位置で使われるカスタムスカラーに入力変換があること、@oneOf の形を検証する。
func (r *Registry) checkInputTypes(add func(string, ...any)) {
	s := r.schema
	seen := map[string]bool{}
	var check func(where string, t *ast.Type)
	check = func(where string, t *ast.Type) {
		name := t.Name()
		def := s.Types[name]
		if def == nil || def.BuiltIn {
			return
		}
		switch def.Kind {
		case ast.Scalar:
			if _, ok := r.inputs[name]; !ok && !seen["scalar:"+name] {
				seen["scalar:"+name] = true
				add("gqllite: %s: custom scalar %s is used as input but has no input coercion (gqllite.ScalarInput)", where, name)
			}
		case ast.InputObject:
			if seen[name] {
				return
			}
			seen[name] = true
			oneOf := def.Directives.ForName("oneOf") != nil
			for _, f := range def.Fields {
				if oneOf && (f.Type.NonNull || f.DefaultValue != nil) {
					add("gqllite: %s.%s: fields of a @oneOf input must be nullable without a default", name, f.Name)
				}
				check(name+"."+f.Name, f.Type)
			}
		}
	}
	names := make([]string, 0, len(s.Types))
	for n := range s.Types {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		def := s.Types[n]
		if def.BuiltIn || (def.Kind != ast.Object && def.Kind != ast.Interface) {
			continue
		}
		for _, f := range def.Fields {
			for _, a := range f.Arguments {
				check(n+"."+f.Name+"("+a.Name+")", a.Type)
			}
		}
	}
}

// ---- 変換後の値 → Arg の Go の型 ----

// inputCompatible は引数（入力の位置）の GraphQL の型と、Arg の Go の型 rt の対応を検証する。
func (r *Registry) inputCompatible(t *ast.Type, rt reflect.Type) error {
	if rt.Implements(inputWrapperType) {
		rt = rt.Field(1).Type
	}
	if !t.NonNull {
		switch {
		case rt.Kind() == reflect.Pointer:
			rt = rt.Elem()
		case t.Elem != nil && rt.Kind() == reflect.Slice:
			// Nullable なリストはスライスでも受け取れる（nil が null）
		default:
			return fmt.Errorf("the argument is nullable, so use a pointer type instead of %s", rt)
		}
	} else if rt.Kind() == reflect.Pointer {
		return fmt.Errorf("the argument is non-null; use %s instead of %s", rt.Elem(), rt)
	}
	if t.Elem != nil {
		if rt.Kind() != reflect.Slice || rt.Elem().Kind() == reflect.Uint8 {
			return fmt.Errorf("list %s needs a slice type, not %s", t, rt)
		}
		if err := r.inputCompatible(t.Elem, rt.Elem()); err != nil {
			return fmt.Errorf("list element: %w", err)
		}
		return nil
	}
	k := rt.Kind()
	ok := false
	switch t.Name() {
	case "Int":
		ok = k >= reflect.Int && k <= reflect.Int64
	case "Float":
		ok = k == reflect.Float32 || k == reflect.Float64
	case "String":
		ok = k == reflect.String
	case "ID":
		ok = k == reflect.String || (k >= reflect.Int && k <= reflect.Int64)
	case "Boolean":
		ok = k == reflect.Bool
	default:
		def := r.schema.Types[t.Name()]
		switch {
		case def == nil:
			return fmt.Errorf("unknown type %s", t.Name())
		case def.Kind == ast.Enum:
			ok = k == reflect.String
		case def.Kind == ast.Scalar:
			in, has := r.inputs[t.Name()]
			if !has {
				return fmt.Errorf("custom scalar %s has no input coercion (gqllite.ScalarInput)", t.Name())
			}
			ok = rt == in.typ
		case def.Kind == ast.InputObject:
			return r.inputObjectCompatible(def, rt)
		default:
			return fmt.Errorf("%s is not an input type", t.Name())
		}
	}
	if !ok {
		return fmt.Errorf("Go type %s cannot receive %s", rt, t.Name())
	}
	return nil
}

// inputObjectCompatible は入力オブジェクトと Go の構造体の対応を検証する。
// 構造体のフィールド名は graphql タグ、無ければ json タグ、無ければ先頭を小文字にした名前で対応付ける。
func (r *Registry) inputObjectCompatible(def *ast.Definition, rt reflect.Type) error {
	if rt.Kind() != reflect.Struct {
		return fmt.Errorf("input %s needs a struct type, not %s", def.Name, rt)
	}
	fields := structInputFields(rt)
	for _, f := range def.Fields {
		sf, ok := fields[f.Name]
		if !ok {
			return fmt.Errorf("input %s: field %s has no struct field in %s", def.Name, f.Name, rt)
		}
		if err := r.inputCompatible(f.Type, rt.Field(sf).Type); err != nil {
			return fmt.Errorf("input %s.%s: %w", def.Name, f.Name, err)
		}
	}
	for name := range fields {
		if def.Fields.ForName(name) == nil {
			return fmt.Errorf("struct %s has field %q which is not in input %s", rt, name, def.Name)
		}
	}
	return nil
}

// structInputFields は構造体の公開フィールドの GraphQL 名 → フィールドの番号。
func structInputFields(rt reflect.Type) map[string]int {
	out := map[string]int{}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		name := f.Tag.Get("graphql")
		if name == "" {
			name, _, _ = strings.Cut(f.Tag.Get("json"), ",")
		}
		if name == "-" {
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name[:1]) + f.Name[1:]
		}
		out[name] = i
	}
	return out
}

// inputDecoderFor は変換後の入力値を Go の型 rt にする関数を作る。unsetInput は「値が無い」。
func inputDecoderFor(rt reflect.Type) (func(any) (any, error), error) {
	if rt.Implements(inputWrapperType) {
		inner, err := inputDecoderFor(rt.Field(1).Type)
		if err != nil {
			return nil, err
		}
		return func(v any) (any, error) {
			out := reflect.New(rt).Elem()
			if v == unsetInput {
				return out.Interface(), nil
			}
			x, err := inner(v)
			if err != nil {
				return nil, err
			}
			out.Field(0).SetBool(true)
			if x != nil {
				out.Field(1).Set(reflect.ValueOf(x))
			}
			return out.Interface(), nil
		}, nil
	}
	if rt.Kind() == reflect.Pointer {
		inner, err := inputDecoderFor(rt.Elem())
		if err != nil {
			return nil, err
		}
		return func(v any) (any, error) {
			if v == nil || v == unsetInput {
				return reflect.Zero(rt).Interface(), nil
			}
			x, err := inner(v)
			if err != nil {
				return nil, err
			}
			p := reflect.New(rt.Elem())
			p.Elem().Set(reflect.ValueOf(x))
			return p.Interface(), nil
		}, nil
	}
	if rt.Kind() == reflect.Slice && rt.Elem().Kind() != reflect.Uint8 {
		elem, err := inputDecoderFor(rt.Elem())
		if err != nil {
			return nil, err
		}
		return func(v any) (any, error) {
			if v == nil || v == unsetInput {
				return reflect.Zero(rt).Interface(), nil
			}
			list, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("cannot convert %T to %s", v, rt)
			}
			out := reflect.MakeSlice(rt, len(list), len(list))
			for i, e := range list {
				x, err := elem(e)
				if err != nil {
					return nil, err
				}
				if x != nil {
					out.Index(i).Set(reflect.ValueOf(x))
				}
			}
			return out.Interface(), nil
		}, nil
	}
	if rt.Kind() == reflect.Struct && rt != timeType {
		fields := structInputFields(rt)
		decs := map[string]func(any) (any, error){}
		for name, i := range fields {
			d, err := inputDecoderFor(rt.Field(i).Type)
			if err != nil {
				// カスタムスカラーの型など、変換済みの値をそのまま受け取る
				d = passthrough(rt.Field(i).Type)
			}
			decs[name] = d
		}
		return func(v any) (any, error) {
			if v == nil || v == unsetInput {
				return nil, errUnexpectedNull
			}
			m, ok := v.(map[string]any)
			if !ok {
				return passthrough(rt)(v)
			}
			out := reflect.New(rt).Elem()
			for name, i := range fields {
				x, set := m[name]
				if !set {
					x = unsetInput
				}
				y, err := decs[name](x)
				if errors.Is(err, errUnexpectedNull) && !set {
					continue
				}
				if err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
				if y != nil {
					out.Field(i).Set(reflect.ValueOf(y))
				}
			}
			return out.Interface(), nil
		}, nil
	}
	base, err := decoderFor(rt)
	if err != nil {
		return passthrough(rt), nil
	}
	return func(v any) (any, error) {
		if v == unsetInput {
			v = nil
		}
		if v != nil && reflect.TypeOf(v) == rt {
			return v, nil
		}
		return base(v)
	}, nil
}

// passthrough は変換済みの値（カスタムスカラー）をそのまま受け取る。
func passthrough(rt reflect.Type) func(any) (any, error) {
	return func(v any) (any, error) {
		if v == nil || v == unsetInput {
			if rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Interface || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Map {
				return reflect.Zero(rt).Interface(), nil
			}
			return nil, errUnexpectedNull
		}
		if reflect.TypeOf(v).AssignableTo(rt) {
			return v, nil
		}
		if rt.Kind() == reflect.Pointer && reflect.TypeOf(v).AssignableTo(rt.Elem()) {
			p := reflect.New(rt.Elem())
			p.Elem().Set(reflect.ValueOf(v))
			return p.Interface(), nil
		}
		return nil, fmt.Errorf("cannot convert %T to %s", v, rt)
	}
}

// ---- 計画の前の一括変換 ----

// coerceOperation は operation の中のすべてのフィールドの引数を変換する（@skip・@include で外れるフィールドも検証する）。
func (r *Registry) coerceOperation(op *ast.OperationDefinition, vars map[string]any) (map[*ast.Field]map[string]any, *Error) {
	out := map[*ast.Field]map[string]any{}
	seenFrag := map[string]bool{}
	var walk func(ss ast.SelectionSet) *Error
	walk = func(ss ast.SelectionSet) *Error {
		for _, sel := range ss {
			switch s := sel.(type) {
			case *ast.Field:
				if s.Definition != nil && len(s.Definition.Arguments) > 0 {
					args, err := r.coerceArgs(s.Definition.Arguments, s.Arguments, vars)
					if err != nil {
						e := NewError(CodeBadUserInput, "invalid argument %s.%s", s.Name, err.Error())
						e.Locations = []Location{{Line: s.Position.Line, Column: s.Position.Column}}
						return e
					}
					out[s] = args
				}
				if err := walk(s.SelectionSet); err != nil {
					return err
				}
			case *ast.InlineFragment:
				if err := walk(s.SelectionSet); err != nil {
					return err
				}
			case *ast.FragmentSpread:
				if s.Definition != nil && !seenFrag[s.Name] {
					seenFrag[s.Name] = true
					if err := walk(s.Definition.SelectionSet); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := walk(op.SelectionSet); err != nil {
		return nil, err
	}
	return out, nil
}
