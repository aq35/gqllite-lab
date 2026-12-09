package gqllite_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

// GraphQL over HTTP（draft）の契約: Accept の交渉とステータス、本文の型の検証、末尾の JSON・バッチの拒否、POST だけ。
// APQ・Trusted Documents の経路も同じ契約に従う。

const (
	mGQL  = "application/graphql-response+json"
	mJSON = "application/json"
)

func TestHTTPAcceptNegotiation(t *testing.T) {
	h := newHandler(t)
	with := func(accept string) map[string]string {
		m := map[string]string{"X-Tenant-ID": "t1"}
		if accept != "" {
			m["Accept"] = accept
		}
		return m
	}
	ok := `{"query":"{ items { nodes { name } } }"}`
	invalid := `{"query":"{ items { nope } }"}`
	cases := []struct {
		name, body, accept string
		status             int
		media              string
	}{
		{"no Accept is application/json", ok, "", 200, mJSON},
		{"graphql-response+json success", ok, mGQL, 200, mGQL},
		{"application/json success", ok, mJSON, 200, mJSON},
		{"wildcard prefers graphql-response+json", ok, "*/*", 200, mGQL},
		{"q-values are honoured", ok, mGQL + ";q=0.5, " + mJSON, 200, mJSON},
		{"tie prefers graphql-response+json", ok, mJSON + ", " + mGQL, 200, mGQL},
		{"unsupported Accept", ok, "text/html", 406, mJSON},
		// 検証エラー（data なし）: graphql-response+json は 422、application/json は 200
		{"validation error, graphql-response+json", invalid, mGQL, 422, mGQL},
		{"validation error, application/json", invalid, mJSON, 200, mJSON},
		{"parse error, graphql-response+json", `{"query":"{"}`, mGQL, 400, mGQL},
		{"unknown operation, graphql-response+json", `{"query":"query A { __typename }","operationName":"B"}`, mGQL, 422, mGQL},
		{"bad variable, graphql-response+json", `{"query":"query($n: Int) { items(first: $n) { nodes { name } } }","variables":{"n":"x"}}`, mGQL, 422, mGQL},
		{"bad argument literal, graphql-response+json", `{"query":"{ items(first: 2147483648) { nodes { name } } }"}`, mGQL, 422, mGQL},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := post(h, c.body, "application/json", with(c.accept))
			if w.Code != c.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.status, w.Body)
			}
			if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, c.media) {
				t.Fatalf("Content-Type = %q, want %s", got, c.media)
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not JSON: %s", w.Body)
			}
		})
	}
	// data があってエラーもある（data が null でも）なら graphql-response+json は 294（部分的な成功）、application/json は 200
	if w := post(h, `{"query":"{ items { nodes { name } } }"}`, "application/json", map[string]string{"Accept": mJSON}); w.Code != 200 {
		t.Fatalf("data null (json): %d %s", w.Code, w.Body)
	}
	w := post(h, `{"query":"{ items { nodes { name } } }"}`, "application/json", map[string]string{"Accept": mGQL})
	if w.Code != gqllite.StatusPartialSuccess || !strings.Contains(w.Body.String(), `"data":null`) || !strings.Contains(w.Body.String(), "UNAUTHENTICATED") {
		t.Fatalf("data null: %d %s", w.Code, w.Body)
	}
}

func TestHTTPRequestBody(t *testing.T) {
	h := newHandler(t)
	hdr := map[string]string{"X-Tenant-ID": "t1", "Accept": mGQL}
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"trailing whitespace is allowed", "{\"query\":\"{ __typename }\"}\n \t\r\n", 200, ""},
		{"leading whitespace is allowed", " \n{\"query\":\"{ __typename }\"}", 200, ""},
		{"null optional fields", `{"query":"{ __typename }","operationName":null,"variables":null,"extensions":null}`, 200, ""},
		{"unknown keys are ignored", `{"query":"{ __typename }","foo":1}`, 200, ""},
		{"trailing JSON", `{"query":"{ __typename }"}{"query":"{ __typename }"}`, 400, gqllite.CodeBadRequest},
		{"trailing garbage", `{"query":"{ __typename }"} x`, 400, gqllite.CodeBadRequest},
		{"batch", `[{"query":"{ __typename }"}]`, 400, gqllite.CodeBatchingNotSupported},
		{"batch after whitespace", ` [{"query":"{ __typename }"}]`, 400, gqllite.CodeBatchingNotSupported},
		{"query must be a string", `{"query":1}`, 400, gqllite.CodeBadRequest},
		{"operationName must be a string", `{"query":"{ __typename }","operationName":["A"]}`, 400, gqllite.CodeBadRequest},
		{"variables must be an object", `{"query":"{ __typename }","variables":"{}"}`, 400, gqllite.CodeBadRequest},
		{"variables must not be a list", `{"query":"{ __typename }","variables":[]}`, 400, gqllite.CodeBadRequest},
		{"extensions must be an object", `{"query":"{ __typename }","extensions":1}`, 400, gqllite.CodeBadRequest},
		{"body must be an object", `"{ __typename }"`, 400, gqllite.CodeBadRequest},
		{"null body", `null`, 400, gqllite.CodeBadRequest},
		{"missing query", `{}`, 400, gqllite.CodeBadRequest},
		{"empty body", ``, 400, gqllite.CodeBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := post(h, c.body, "application/json", hdr)
			if w.Code != c.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.status, w.Body)
			}
			if c.code != "" && !strings.Contains(w.Body.String(), `"code":"`+c.code+`"`) {
				t.Fatalf("want code %s: %s", c.code, w.Body)
			}
		})
	}
}

func TestHTTPMethods(t *testing.T) {
	h := newHandler(t)
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req := httptest.NewRequest(m, "/graphql?query={__typename}", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST, OPTIONS" {
			t.Errorf("%s: %d Allow=%q", m, w.Code, w.Header().Get("Allow"))
		}
		if !strings.Contains(w.Body.String(), gqllite.CodeMethodNotAllowed) {
			t.Errorf("%s: %s", m, w.Body)
		}
	}
}

// APQ・Trusted Documents の経路も同じステータスの規則に従う。
func TestHTTPPersistedContract(t *testing.T) {
	q := `{ items { nodes { name } } }`
	hash := gqllite.QueryHash(q)
	ext := func(h string) string {
		return `"extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + h + `"}}`
	}
	hdr := func(accept string) map[string]string {
		return map[string]string{"X-Tenant-ID": "t1", "Accept": accept}
	}

	apq := gqllite.NewHandler(itemEngine(t, func(gqllite.BatchRequest[string]) map[string]string { return nil }), gqllite.HeaderAuthenticator(), quiet())
	// 未登録のハッシュ: data なし → graphql-response+json は 400、application/json は 200
	if w := post(apq, `{`+ext(hash)+`}`, "application/json", hdr(mGQL)); w.Code != 400 || !strings.Contains(w.Body.String(), "PersistedQueryNotFound") {
		t.Errorf("APQ miss: %d %s", w.Code, w.Body)
	}
	if w := post(apq, `{`+ext(hash)+`}`, "application/json", hdr(mJSON)); w.Code != 200 {
		t.Errorf("APQ miss (json): %d %s", w.Code, w.Body)
	}
	// 登録してから、ハッシュだけで実行できる
	if w := post(apq, `{"query":"`+q+`",`+ext(hash)+`}`, "application/json", hdr(mGQL)); w.Code != 200 {
		t.Errorf("APQ register: %d %s", w.Code, w.Body)
	}
	if w := post(apq, `{`+ext(hash)+`}`, "application/json", hdr(mGQL)); w.Code != 200 || !strings.Contains(w.Body.String(), "apple") {
		t.Errorf("APQ hit: %d %s", w.Code, w.Body)
	}
	// 本文の検証（末尾の JSON・型）は APQ でも同じ
	if w := post(apq, `{`+ext(hash)+`} {}`, "application/json", hdr(mGQL)); w.Code != 400 {
		t.Errorf("APQ trailing: %d %s", w.Code, w.Body)
	}
	if w := post(apq, `{"extensions":"x"}`, "application/json", hdr(mGQL)); w.Code != 400 {
		t.Errorf("APQ bad extensions: %d %s", w.Code, w.Body)
	}

	cfg := gqllite.DevelopmentConfig()
	cfg.PersistedQueries = gqllite.PersistedTrusted
	cfg.TrustedDocuments = map[string]string{hash: q}
	trusted := gqllite.NewHandler(itemEngineWith(t, cfg, func(gqllite.BatchRequest[string]) map[string]string { return nil }), gqllite.HeaderAuthenticator(), quiet())
	if w := post(trusted, `{"query":"{ __typename }"}`, "application/json", hdr(mGQL)); w.Code != 400 || !strings.Contains(w.Body.String(), gqllite.CodePersistedNotAllowed) {
		t.Errorf("untrusted: %d %s", w.Code, w.Body)
	}
	if w := post(trusted, `{"query":"{ __typename }"}`, "application/json", hdr(mJSON)); w.Code != 200 {
		t.Errorf("untrusted (json): %d %s", w.Code, w.Body)
	}
	if w := post(trusted, `{`+ext(hash)+`}`, "application/json", hdr(mGQL)); w.Code != 200 || !strings.Contains(w.Body.String(), "apple") {
		t.Errorf("trusted: %d %s", w.Code, w.Body)
	}
}

// 応答を JSON にできなければ、途中まで書かずに 500 と安全なエラーを返す。
func TestHTTPEncodeFailure(t *testing.T) {
	r, err := gqllite.NewRegistry(`type Query { v: V } type V { w: Weird } scalar Weird`)
	if err != nil {
		t.Fatal(err)
	}
	r.Scalar("Weird", func(v any) (any, error) { return make(chan int), nil }) // JSON にできない値
	o := gqllite.BindSource[lists](r, "V")
	o.Field("w", gqllite.Prop(func(lists) string { return "x" }))
	r.Query().Field("v", gqllite.RootValue(func(context.Context, *gqllite.Principal) (lists, error) { return lists{}, nil }))
	eng, err := gqllite.New(r, nil, gqllite.DevelopmentConfig(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	h := gqllite.NewHandler(eng, nil, quiet())
	w := post(h, `{"query":"{ v { w } }"}`, "application/json", nil)
	if w.Code != 500 || !strings.Contains(w.Body.String(), gqllite.CodeInternal) || strings.Contains(w.Body.String(), "chan") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", w.Body)
	}
}
