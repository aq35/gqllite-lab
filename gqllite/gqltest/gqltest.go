// Package gqltest は gqllite を使うアプリのテスト補助。
//
//   - Recorder: SQL（Store）と Batch の呼び出しを記録し、N+1 や I/O 回数を検証する
//   - CheckIsolation: フィールドの値が「一緒に選択した他のフィールド」に左右されないことを検証する
//   - BatchContract: Batch 関数がスコープ外のキーや要求していないキーを返さないことを検証する
package gqltest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/scope"
)

// Recorder は Engine の I/O を記録する。
type Recorder struct {
	mu      sync.Mutex
	fetches []gqllite.FetchEvent
	batches []gqllite.BatchEvent
}

// Record は eng にフックを設定し、記録を始める（既存のフックは置き換える）。
func Record(eng *gqllite.Engine) *Recorder {
	r := &Recorder{}
	eng.SetHooks(gqllite.Hooks{
		OnFetch: func(e gqllite.FetchEvent) { r.mu.Lock(); r.fetches = append(r.fetches, e); r.mu.Unlock() },
		OnBatch: func(e gqllite.BatchEvent) { r.mu.Lock(); r.batches = append(r.batches, e); r.mu.Unlock() },
	})
	return r
}

// Reset は記録を消す。
func (r *Recorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetches, r.batches = nil, nil
}

// Fetches は記録した Store の呼び出しを返す。
func (r *Recorder) Fetches() []gqllite.FetchEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gqllite.FetchEvent(nil), r.fetches...)
}

// Batches は記録した Batch の呼び出しを返す。
func (r *Recorder) Batches() []gqllite.BatchEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gqllite.BatchEvent(nil), r.batches...)
}

// FetchCount は op（"fetch" など。空ならすべて）と table（空ならすべて）に一致する呼び出しの数を返す。
func (r *Recorder) FetchCount(op, table string) int {
	n := 0
	for _, f := range r.Fetches() {
		if (op == "" || f.Op == op) && (table == "" || f.Table == table) {
			n++
		}
	}
	return n
}

// SourceCount は取得元 name（NewItemSource・NewListSource の名前）の呼び出し回数を返す。
// キーが SourceMaxKeys を超えて分割された呼び出しも 1 回ずつ数える（分割を除いた回数は SourceGroups）。
func (r *Recorder) SourceCount(name string) int { return r.FetchCount("source", name) }

// SourceFields は取得元 name への呼び出しごとに要求した部分（ItemRequest.Fields・PageRequest.Fields）。
func (r *Recorder) SourceFields(name string) [][]string {
	var out [][]string
	for _, f := range r.Fetches() {
		if f.Op == "source" && f.Table == name {
			out = append(out, append([]string{}, f.Fields...))
		}
	}
	return out
}

// SourceGroups は取得元 name の呼び出しを、階層ごとに 1 つと数えた回数（キーの分割を除いた論理的な回数）。
func (r *Recorder) SourceGroups(name string) int {
	levels := map[int]bool{}
	for _, f := range r.Fetches() {
		if f.Op == "source" && f.Table == name {
			levels[f.Level] = true
		}
	}
	return len(levels)
}

// SourceKeys は取得元 name に渡したキーの数の合計を返す。
func (r *Recorder) SourceKeys(name string) int {
	n := 0
	for _, f := range r.Fetches() {
		if f.Op == "source" && f.Table == name {
			n += len(f.Keys)
		}
	}
	return n
}

// BatchCount は name の Batch の呼び出し回数を返す。
func (r *Recorder) BatchCount(name string) int {
	n := 0
	for _, b := range r.Batches() {
		if b.Name == name {
			n++
		}
	}
	return n
}

// Result はレスポンスを JSON として読み直したもの。
type Result struct {
	Data   map[string]any
	Errors []ResultError
	Raw    []byte
}

// ResultError は errors の要素。
type ResultError struct {
	Message    string         `json:"message"`
	Path       []any          `json:"path"`
	Extensions map[string]any `json:"extensions"`
}

// Code は extensions.code を返す。
func (e ResultError) Code() string { s, _ := e.Extensions["code"].(string); return s }

// PathString は path を "a.b.0.c" の形にする。
func (e ResultError) PathString() string {
	parts := make([]string, len(e.Path))
	for i, p := range e.Path {
		parts[i] = fmt.Sprint(p)
	}
	return strings.Join(parts, ".")
}

// Do はクエリを実行し、JSON として読み直した結果を返す。
func Do(t testing.TB, eng *gqllite.Engine, p *gqllite.Principal, query string, vars map[string]any) *Result {
	t.Helper()
	resp := eng.Execute(context.Background(), p, gqllite.Request{Query: query, Variables: vars})
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var out struct {
		Data   map[string]any `json:"data"`
		Errors []ResultError  `json:"errors"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal response: %v\n%s", err, raw)
	}
	return &Result{Data: out.Data, Errors: out.Errors, Raw: raw}
}

// At は data から path（キーかリストの添字）の値を取り出す。
func (r *Result) At(path ...any) any {
	var cur any = r.Data
	for _, p := range path {
		switch c := cur.(type) {
		case map[string]any:
			cur = c[fmt.Sprint(p)]
		case []any:
			i, ok := p.(int)
			if !ok || i < 0 || i >= len(c) {
				return nil
			}
			cur = c[i]
		default:
			return nil
		}
	}
	return cur
}

// CheckIsolation は typeName の引数なしのスカラー・列挙型フィールドそれぞれについて、
// 「そのフィールドだけを選択した結果」と「すべてを一緒に選択した結果」が同じになることを検証する。
//
// queryFmt はフィールドの選択を入れる位置に %s を 1 つ含むクエリ、listPath はそのオブジェクトのリストへの data 内のパス。
//
//	gqltest.CheckIsolation(t, eng, p, `{ carriers(first: 50) { nodes { id %s } } }`, []any{"carriers", "nodes"}, "Carrier")
//
// 列の和集合・計算の入力・Batch のまとめ方に誤りがあると、選択の組み合わせで値が変わるのでここで検出できる。
func CheckIsolation(t testing.TB, eng *gqllite.Engine, p *gqllite.Principal, queryFmt string, listPath []any, typeName string) {
	t.Helper()
	def := eng.Schema().Types[typeName]
	if def == nil {
		t.Fatalf("CheckIsolation: no type %s", typeName)
	}
	var fields []string
	for _, f := range def.Fields {
		if strings.HasPrefix(f.Name, "__") || len(f.Arguments) > 0 {
			continue
		}
		if td := eng.Schema().Types[f.Type.Name()]; td != nil && (td.Kind == ast.Scalar || td.Kind == ast.Enum) {
			fields = append(fields, f.Name)
		}
	}
	all := Do(t, eng, p, fmt.Sprintf(queryFmt, strings.Join(fields, " ")), nil)
	allList, ok := all.At(listPath...).([]any)
	if !ok {
		t.Fatalf("CheckIsolation: %v is not a list in %s", listPath, all.Raw)
	}
	if len(allList) == 0 {
		t.Fatalf("CheckIsolation: %v is empty; seed some rows", listPath)
	}
	allErrs := errorFields(all.Errors, len(listPath))
	for _, f := range fields {
		one := Do(t, eng, p, fmt.Sprintf(queryFmt, f), nil)
		oneList, _ := one.At(listPath...).([]any)
		if len(oneList) != len(allList) {
			t.Errorf("CheckIsolation %s.%s: %d rows alone, %d with all fields", typeName, f, len(oneList), len(allList))
			continue
		}
		for i := range allList {
			a, _ := allList[i].(map[string]any)
			o, _ := oneList[i].(map[string]any)
			if !reflect.DeepEqual(a[f], o[f]) {
				t.Errorf("CheckIsolation %s.%s row %d: %v alone, %v with all fields", typeName, f, i, o[f], a[f])
			}
		}
		oneErrs := errorFields(one.Errors, len(listPath))
		for k, code := range oneErrs {
			if allErrs[k] != code {
				t.Errorf("CheckIsolation %s.%s: error %s at %s alone, %q with all fields", typeName, f, code, k, allErrs[k])
			}
		}
		for k, code := range allErrs {
			if strings.HasSuffix(k, "."+f) && oneErrs[k] != code {
				t.Errorf("CheckIsolation %s.%s: error %s at %s with all fields, %q alone", typeName, f, code, k, oneErrs[k])
			}
		}
	}
}

func errorFields(errs []ResultError, depth int) map[string]string {
	out := map[string]string{}
	for _, e := range errs {
		if len(e.Path) >= depth+2 {
			out[e.PathString()] = e.Code()
		}
	}
	return out
}

// BatchContract は Batch 関数 fn の契約を検証する。
//
//   - own と foreign をまとめて要求しても、foreign（別テナントのキー）には値もエラーも返さない
//   - 要求していないキーを返さない
//   - キーが 0 件でもエラーにならない
//
// foreign には、別のテナントに実在するキーを渡すこと（存在しないキーでは分離を確かめられない）。
func BatchContract[K comparable, V any](
	t testing.TB, tenant string,
	fn func(context.Context, gqllite.BatchRequest[K]) (gqllite.BatchResult[K, V], error),
	own, foreign []K,
) {
	t.Helper()
	s, err := scope.New(tenant)
	if err != nil {
		t.Fatalf("BatchContract: %v", err)
	}
	ctx := context.Background()
	if _, err := fn(ctx, gqllite.BatchRequest[K]{Scope: s}); err != nil {
		t.Errorf("BatchContract: empty request failed: %v", err)
	}
	keys := append(append([]K(nil), own...), foreign...)
	res, err := fn(ctx, gqllite.BatchRequest[K]{Keys: keys, Scope: s})
	if err != nil {
		t.Fatalf("BatchContract: request failed: %v", err)
	}
	requested := map[K]bool{}
	for _, k := range keys {
		requested[k] = true
	}
	isForeign := map[K]bool{}
	for _, k := range foreign {
		isForeign[k] = true
	}
	check := func(k K, what string) {
		if !requested[k] {
			t.Errorf("BatchContract: returned %s for a key that was not requested: %v", what, k)
		}
		if isForeign[k] {
			t.Errorf("BatchContract: returned %s for a key outside tenant %s: %v", what, tenant, k)
		}
	}
	for k := range res.Values {
		check(k, "a value")
	}
	for k := range res.Errors {
		check(k, "an error")
	}
	got := 0
	for _, k := range own {
		if _, ok := res.Values[k]; ok {
			got++
		}
	}
	if len(own) > 0 && got == 0 {
		t.Errorf("BatchContract: no values for any of the %d own keys; the check proves nothing", len(own))
	}
}
