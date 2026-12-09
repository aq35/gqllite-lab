package gqllite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

// Fuzz テスト（issue #4）。go test では種のコーパスだけを実行する。CI は短時間の -fuzz も実行する:
//
//	go test ./gqllite -run '^$' -fuzz FuzzHTTPBody -fuzztime 20s
//
// どの入力でも panic せず、内部エラー（INTERNAL_SERVER_ERROR）にならず、決まったコードのどれかで答えること。

// noInternal は内部エラーが無いこと（入力の誤りは公開エラーとして返すべき）。
func noInternal(t *testing.T, input string, r *gqllite.Response) {
	t.Helper()
	for _, e := range r.Errors {
		if e.Code() == gqllite.CodeInternal || e.Code() == "" {
			t.Fatalf("input %q produced %s: %s", input, e.Code(), e.Message)
		}
	}
}

func FuzzHTTPBody(f *testing.F) {
	for _, s := range []string{
		`{"query":"{ items { totalCount } }"}`,
		`{"query":"query($id: ID!) { item(id: $id) { id } }","variables":{"id":"a"}}`,
		`[{"query":"{ __typename }"}]`,
		`{"query":null,"extensions":{"persistedQuery":{"version":1,"sha256Hash":"00"}}}`,
		`{"query":"{ __typename }"} {}`,
		`{"query":1}`, `{}`, `null`, ``, `{"variables":[]}`,
	} {
		f.Add([]byte(s))
	}
	eng := opsEngine(&testing.T{}, gqllite.DefaultConfig(), &opsCtl{}, nil)
	h := gqllite.NewHandler(eng, func(*http.Request) (*gqllite.Principal, error) { return opsAdmin, nil }, quiet())
	f.Fuzz(func(t *testing.T, body []byte) {
		req := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out struct {
			Errors []struct {
				Extensions map[string]any `json:"extensions"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("response is not JSON (%d): %q", rec.Code, rec.Body.String())
		}
		for _, e := range out.Errors {
			if c, _ := e.Extensions["code"].(string); c == "" || c == gqllite.CodeInternal {
				t.Fatalf("body %q produced %v", body, e.Extensions)
			}
		}
	})
}

func FuzzQueryText(f *testing.F) {
	for _, s := range []string{
		`{ items { totalCount nodes { id detail } } }`,
		`query Q($a: String) { items(after: $a) { pageInfo { endCursor } } }`,
		`{ a: item(id: "a") { ...F } } fragment F on Item { id }`,
		`{ __schema { types { name } } }`,
		`{ items(first: -1) { totalCount } }`, `{`, `subscription { x }`, `{ item(id: "\u0000") { id } }`,
	} {
		f.Add(s)
	}
	eng := opsEngine(&testing.T{}, gqllite.DefaultConfig(), &opsCtl{}, nil)
	f.Fuzz(func(t *testing.T, q string) {
		noInternal(t, q, eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: q}))
	})
}

// FuzzCursor は一覧のカーソル（クライアントが自由に書ける）を壊した値で試す。
func FuzzCursor(f *testing.F) {
	eng := opsEngine(&testing.T{}, gqllite.DefaultConfig(), &opsCtl{}, nil)
	first := eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: `{ items(first: 1) { pageInfo { endCursor } } }`})
	raw, _ := json.Marshal(first)
	var page struct {
		Data struct {
			Items struct {
				PageInfo struct{ EndCursor string } `json:"pageInfo"`
			} `json:"items"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &page)
	for _, s := range []string{page.Data.Items.PageInfo.EndCursor, "", "bogus", "s:", "=====", strings.Repeat("A", 500)} {
		f.Add(s)
	}
	const q = `query($a: String) { items(first: 2, after: $a) { totalCount nodes { id } } }`
	f.Fuzz(func(t *testing.T, cursor string) {
		r := eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: q, Variables: map[string]any{"a": cursor}})
		noInternal(t, cursor, r)
		for _, e := range r.Errors {
			if e.Code() != gqllite.CodeBadUserInput {
				t.Fatalf("cursor %q: %s %s", cursor, e.Code(), e.Message)
			}
		}
	})
}

// FuzzVariables は入力の変換（スカラー・リスト・入力オブジェクト・@oneOf・カスタムスカラー）を壊した変数で試す。
func FuzzVariables(f *testing.F) {
	for _, s := range []string{
		`{"t":"2026-01-02T03:04:05Z","ids":["a"],"m":[[1,2]],"f":{"tags":["x"],"limit":3},"by":{"id":"1"},"p":"12.34"}`,
		`{"t":"nope","ids":"a","m":1,"f":{"bogus":1},"by":{"id":"1","name":"x"},"p":12}`,
		`{"t":null,"ids":null,"f":null,"by":{},"p":"1.234"}`,
		`{"m":[[2147483648]],"f":{"limit":1e100},"p":"-0.00"}`,
		`{}`,
	} {
		f.Add(s)
	}
	var calls atomic.Int64
	eng := inputEngine(&testing.T{}, &calls)
	const q = `query($t: DateTime!, $ids: [ID!]!, $m: [[Int!]], $f: Filter!, $by: By!, $p: Money!) {
	  v { at(t: $t) ids(ids: $ids) matrix(m: $m) filter(f: $f) pick(by: $by) price(p: $p) } }`
	f.Fuzz(func(t *testing.T, vars string) {
		var v map[string]any
		dec := json.NewDecoder(strings.NewReader(vars))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			return
		}
		r := eng.Execute(context.Background(), opsAdmin, gqllite.Request{Query: q, Variables: v})
		noInternal(t, vars, r)
		if !r.HasData && len(r.Errors) == 0 {
			t.Fatalf("no data and no errors for %s", vars)
		}
	})
}
