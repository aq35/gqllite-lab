package gqllite_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aq35/gqllite-lab/gqllite"
)

// 入力の型変換（仕様 3.5, 3.10, 3.11, 5.6, 6.4.1）: カスタムスカラーの入力・リスト・入力オブジェクト・
// 未指定 / null / 既定値の区別・@oneOf。不正な入力は I/O の前に拒否する。

type inV struct{}

type cents int64

type filterIn struct {
	From  *time.Time `json:"from"`
	Tags  []string   `json:"tags"`
	Limit *int       `json:"limit"`
	Note  gqllite.Optional[*string]
}

type byIn struct {
	ID   *string `graphql:"id"`
	Name *string `graphql:"name"`
}

const inputSDL = `
type Query { v: V }
scalar DateTime
scalar Money
input Filter { from: DateTime, tags: [String!], limit: Int = 10, note: String }
input By @oneOf { id: ID, name: String }
type V {
  at(t: DateTime!): String!
  maybe(t: DateTime): String!
  ids(ids: [ID!]!): String!
  matrix(m: [[Int!]]): String!
  opt(n: Int): String!
  def(n: Int = 5): Int!
  filter(f: Filter!): String!
  pick(by: By!): String!
  price(p: Money!): Int!
  prices(p: [Money!]): String!
}`

func inputEngine(t *testing.T, calls *atomic.Int64) *gqllite.Engine {
	t.Helper()
	r, err := gqllite.NewRegistry(inputSDL)
	if err != nil {
		t.Fatal(err)
	}
	gqllite.ScalarInput(r, "Money", func(v any) (cents, error) {
		s, ok := v.(string)
		if !ok {
			return 0, fmt.Errorf("Money must be a string like \"12.34\"")
		}
		whole, frac, _ := strings.Cut(s, ".")
		w, err1 := strconv.ParseInt(whole, 10, 64)
		f, err2 := strconv.ParseInt((frac + "00")[:2], 10, 64)
		if err1 != nil || err2 != nil || len(frac) > 2 {
			return 0, fmt.Errorf("Money must be a string like \"12.34\" (got %q)", s)
		}
		return cents(w*100 + f), nil
	})
	r.Scalar("Money", func(v any) (any, error) { return v, nil })
	o := gqllite.BindSource[inV](r, "V")
	str := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	o.Field("at", gqllite.Derive1(gqllite.Arg[inV, time.Time]("t"), func(t time.Time) string { return t.Format(time.RFC3339) }))
	o.Field("maybe", gqllite.Derive1(gqllite.Arg[inV, *time.Time]("t"), func(t *time.Time) string {
		if t == nil {
			return "nil"
		}
		return t.Format(time.RFC3339)
	}))
	o.Field("ids", gqllite.Derive1(gqllite.Arg[inV, []string]("ids"), func(v []string) string { return str(v) }))
	o.Field("matrix", gqllite.Derive1(gqllite.Arg[inV, [][]int]("m"), func(v [][]int) string { return str(v) }))
	o.Field("opt", gqllite.Derive1(gqllite.Arg[inV, gqllite.Optional[*int]]("n"), func(v gqllite.Optional[*int]) string {
		switch {
		case !v.Set:
			return "unset"
		case v.Value == nil:
			return "null"
		}
		return strconv.Itoa(*v.Value)
	}))
	o.Field("def", gqllite.Derive1(gqllite.Arg[inV, *int]("n"), func(v *int) int {
		if v == nil {
			return -1
		}
		return *v
	}))
	o.Field("filter", gqllite.Derive1(gqllite.Arg[inV, filterIn]("f"), func(f filterIn) string {
		note := "unset"
		if f.Note.Set {
			note = "null"
			if f.Note.Value != nil {
				note = *f.Note.Value
			}
		}
		from := "nil"
		if f.From != nil {
			from = f.From.Format(time.RFC3339)
		}
		return fmt.Sprintf("from=%s tags=%s limit=%s note=%s", from, str(f.Tags), str(f.Limit), note)
	}))
	o.Field("pick", gqllite.Derive1(gqllite.Arg[inV, byIn]("by"), func(b byIn) string {
		if b.ID != nil {
			return "id:" + *b.ID
		}
		return "name:" + *b.Name
	}))
	o.Field("price", gqllite.Derive1(gqllite.Arg[inV, cents]("p"), func(c cents) int { return int(c) }))
	o.Field("prices", gqllite.Derive1(gqllite.Arg[inV, []cents]("p"), func(c []cents) string { return str(c) }))
	r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (inV, error) {
		calls.Add(1)
		return inV{}, nil
	}))
	eng, err := gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func TestInputCoercion(t *testing.T) {
	var calls atomic.Int64
	eng := inputEngine(t, &calls)
	cases := []struct {
		name  string
		query string
		vars  string
		want  string // data（JSON）
	}{
		{"datetime literal", `{ v { at(t: "2026-01-02T03:04:05+09:00") } }`, ``, `{"v":{"at":"2026-01-01T18:04:05Z"}}`},
		{"datetime variable", `query($t: DateTime!) { v { at(t: $t) } }`, `{"t":"2026-01-02T03:04:05+09:00"}`, `{"v":{"at":"2026-01-01T18:04:05Z"}}`},
		{"nullable datetime omitted", `{ v { maybe } }`, ``, `{"v":{"maybe":"nil"}}`},
		{"nullable datetime null", `{ v { maybe(t: null) } }`, ``, `{"v":{"maybe":"nil"}}`},
		{"list literal", `{ v { ids(ids: ["a", 2]) } }`, ``, `{"v":{"ids":"[\"a\",\"2\"]"}}`},
		{"single value to list", `{ v { ids(ids: "a") } }`, ``, `{"v":{"ids":"[\"a\"]"}}`},
		{"single value in variable to list", `query($i: [ID!]!) { v { ids(ids: $i) } }`, `{"i":"x"}`, `{"v":{"ids":"[\"x\"]"}}`},
		{"list variable", `query($i: [ID!]!) { v { ids(ids: $i) } }`, `{"i":["x","y"]}`, `{"v":{"ids":"[\"x\",\"y\"]"}}`},
		{"nested list", `{ v { matrix(m: [[1,2],[3]]) } }`, ``, `{"v":{"matrix":"[[1,2],[3]]"}}`},
		{"nested list single", `{ v { matrix(m: 7) } }`, ``, `{"v":{"matrix":"[[7]]"}}`},
		{"unset", `{ v { opt } }`, ``, `{"v":{"opt":"unset"}}`},
		{"explicit null", `{ v { opt(n: null) } }`, ``, `{"v":{"opt":"null"}}`},
		{"value", `{ v { opt(n: 3) } }`, ``, `{"v":{"opt":"3"}}`},
		{"unset variable is unset", `query($n: Int) { v { opt(n: $n) } }`, `{}`, `{"v":{"opt":"unset"}}`},
		{"null variable is null", `query($n: Int) { v { opt(n: $n) } }`, `{"n":null}`, `{"v":{"opt":"null"}}`},
		{"default", `{ v { def } }`, ``, `{"v":{"def":5}}`},
		{"default overridden by null", `{ v { def(n: null) } }`, ``, `{"v":{"def":-1}}`},
		{"unset variable uses default", `query($n: Int) { v { def(n: $n) } }`, `{}`, `{"v":{"def":5}}`},
		{"input object defaults", `{ v { filter(f: {}) } }`, ``, `{"v":{"filter":"from=nil tags=null limit=10 note=unset"}}`},
		{"input object literal", `{ v { filter(f: {from: "2026-01-02T00:00:00Z", tags: "a", limit: 3, note: null}) } }`, ``, `{"v":{"filter":"from=2026-01-02T00:00:00Z tags=[\"a\"] limit=3 note=null"}}`},
		{"input object variable", `query($f: Filter!) { v { filter(f: $f) } }`, `{"f":{"from":"2026-01-02T00:00:00Z","tags":["a","b"],"note":"n"}}`, `{"v":{"filter":"from=2026-01-02T00:00:00Z tags=[\"a\",\"b\"] limit=10 note=n"}}`},
		{"variable inside object", `query($t: DateTime) { v { filter(f: {from: $t}) } }`, `{"t":"2026-01-02T00:00:00Z"}`, `{"v":{"filter":"from=2026-01-02T00:00:00Z tags=null limit=10 note=unset"}}`},
		{"unset variable inside object is unset", `query($n: String) { v { filter(f: {note: $n}) } }`, `{}`, `{"v":{"filter":"from=nil tags=null limit=10 note=unset"}}`},
		{"oneOf", `{ v { pick(by: {id: 7}) } }`, ``, `{"v":{"pick":"id:7"}}`},
		{"oneOf variable", `query($b: By!) { v { pick(by: $b) } }`, `{"b":{"name":"x"}}`, `{"v":{"pick":"name:x"}}`},
		{"custom scalar literal", `{ v { price(p: "12.34") } }`, ``, `{"v":{"price":1234}}`},
		{"custom scalar variable", `query($p: Money!) { v { price(p: $p) } }`, `{"p":"12.34"}`, `{"v":{"price":1234}}`},
		{"custom scalar list", `{ v { prices(p: ["1", "2.5"]) } }`, ``, `{"v":{"prices":"[100,250]"}}`},
		{"aliases with different args", `{ v { a: opt(n: 1) b: opt(n: 2) c: opt } }`, ``, `{"v":{"a":"1","b":"2","c":"unset"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var vars map[string]any
			if c.vars != "" {
				if err := json.Unmarshal([]byte(c.vars), &vars); err != nil {
					t.Fatal(err)
				}
			}
			resp := eng.Execute(context.Background(), nil, gqllite.Request{Query: c.query, Variables: vars})
			if len(resp.Errors) > 0 {
				t.Fatalf("errors: %v", resp.Errors[0])
			}
			got, _ := json.Marshal(resp.Data)
			if string(got) != c.want {
				t.Fatalf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// 不正な入力はリテラルでも変数でも同じ規則で拒否し、data を返さず、I/O（取得元の呼び出し）を 1 回もしない。
func TestInputRejectedBeforeIO(t *testing.T) {
	var calls atomic.Int64
	eng := inputEngine(t, &calls)
	cases := []struct {
		name, query, vars, msg string
	}{
		{"bad datetime literal", `{ v { at(t: "yesterday") } }`, ``, "RFC 3339"},
		{"bad datetime variable", `query($t: DateTime!) { v { at(t: $t) } }`, `{"t":"yesterday"}`, "RFC 3339"},
		{"bad datetime variable in skipped field", `query($t: DateTime!) { v { opt at(t: $t) @skip(if: true) } }`, `{"t":"yesterday"}`, "RFC 3339"},
		{"datetime as number", `query($t: DateTime!) { v { at(t: $t) } }`, `{"t":5}`, "RFC 3339"},
		{"int out of 32-bit range literal", `{ v { opt(n: 2147483648) } }`, ``, "32-bit"},
		{"int out of 32-bit range variable", `query($n: Int) { v { opt(n: $n) } }`, `{"n":2147483648}`, "32-bit"},
		{"null list element", `query($i: [ID!]!) { v { ids(ids: $i) } }`, `{"i":["a",null]}`, ""},
		{"unknown input field", `query($f: Filter!) { v { filter(f: $f) } }`, `{"f":{"nope":1}}`, ""},
		{"oneOf two fields", `query($b: By!) { v { pick(by: $b) } }`, `{"b":{"id":"1","name":"x"}}`, ""},
		{"oneOf null field", `query($b: By!) { v { pick(by: $b) } }`, `{"b":{"id":null}}`, ""},
		{"oneOf none", `query($b: By!) { v { pick(by: $b) } }`, `{"b":{}}`, ""},
		{"bad custom scalar literal", `{ v { price(p: "1.234") } }`, ``, "Money"},
		{"bad custom scalar variable", `query($p: Money!) { v { price(p: $p) } }`, `{"p":12}`, "Money"},
		{"bad custom scalar in list", `{ v { prices(p: ["1", "x"]) } }`, ``, "Money"},
		{"skipped field still validated", `{ v { opt price(p: "bad") @skip(if: true) } }`, ``, "Money"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			calls.Store(0)
			var vars map[string]any
			if c.vars != "" {
				if err := json.Unmarshal([]byte(c.vars), &vars); err != nil {
					t.Fatal(err)
				}
			}
			resp := eng.Execute(context.Background(), nil, gqllite.Request{Query: c.query, Variables: vars})
			if resp.HasData {
				t.Fatalf("data must be omitted for an input error: %+v", resp.Data)
			}
			if len(resp.Errors) != 1 {
				t.Fatalf("want 1 error, got %v", resp.Errors)
			}
			e := resp.Errors[0]
			if code := e.Extensions["code"]; code != gqllite.CodeBadUserInput && code != gqllite.CodeValidationFailed {
				t.Fatalf("code = %v (%s)", code, e.Message)
			}
			if c.msg != "" && !strings.Contains(e.Message, c.msg) {
				t.Fatalf("message %q does not mention %q", e.Message, c.msg)
			}
			if n := calls.Load(); n != 0 {
				t.Fatalf("I/O happened %d times for invalid input", n)
			}
		})
	}
}

func TestInputStartupValidation(t *testing.T) {
	build := func(sdl string, bind func(r *gqllite.Registry)) error {
		r, err := gqllite.NewRegistry(sdl)
		if err != nil {
			return err
		}
		bind(r)
		_, err = gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
		return err
	}
	cases := []struct {
		name, sdl string
		bind      func(r *gqllite.Registry)
		want      string
	}{
		{"output-only scalar used as input", `type Query { v(x: Money): Int } scalar Money`, func(r *gqllite.Registry) {
			r.Scalar("Money", func(v any) (any, error) { return v, nil })
			r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (int, error) { return 0, nil }))
		}, "no input coercion"},
		{"oneOf with non-null field", `type Query { v(x: By): Int } input By @oneOf { a: Int! }`, func(r *gqllite.Registry) {
			r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (int, error) { return 0, nil }))
		}, "@oneOf"},
		{"struct missing input field", `type Query { v: V } type V { f(x: In!): Int! } input In { a: Int, b: Int }`, func(r *gqllite.Registry) {
			type in struct{ A *int }
			o := gqllite.BindSource[inV](r, "V")
			o.Field("f", gqllite.Derive1(gqllite.Arg[inV, in]("x"), func(in) int { return 0 }))
			r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (inV, error) { return inV{}, nil }))
		}, "field b has no struct field"},
		{"custom scalar wrong Go type", `type Query { v: V } type V { f(x: DateTime!): Int! } scalar DateTime`, func(r *gqllite.Registry) {
			o := gqllite.BindSource[inV](r, "V")
			o.Field("f", gqllite.Derive1(gqllite.Arg[inV, string]("x"), func(string) int { return 0 }))
			r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (inV, error) { return inV{}, nil }))
		}, "cannot receive DateTime"},
		{"list arg needs slice", `type Query { v: V } type V { f(x: [Int!]!): Int! }`, func(r *gqllite.Registry) {
			o := gqllite.BindSource[inV](r, "V")
			o.Field("f", gqllite.Derive1(gqllite.Arg[inV, int]("x"), func(int) int { return 0 }))
			r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (inV, error) { return inV{}, nil }))
		}, "needs a slice"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := build(c.sdl, c.bind)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}
