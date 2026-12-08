package gqllite_test

import (
	"context"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

func pq(hash string) map[string]any {
	return map[string]any{"persistedQuery": map[string]any{"version": float64(1), "sha256Hash": hash}}
}

func errCode(r *gqllite.Response) string {
	if len(r.Errors) == 0 {
		return ""
	}
	return r.Errors[0].Code()
}

func TestAPQ(t *testing.T) {
	eng := itemEngine(t, func(gqllite.BatchRequest[string]) map[string]string { return nil })
	ctx := context.Background()
	q := `{ items { nodes { name } } }`
	h := gqllite.QueryHash(q)

	// 1. ハッシュだけ → 未登録
	r := eng.Execute(ctx, p1, gqllite.Request{Extensions: pq(h)})
	if errCode(r) != gqllite.CodePersistedNotFound || r.HasData {
		t.Fatalf("first: %v", r.Errors)
	}
	// 2. 本文が一致しなければ登録しない
	r = eng.Execute(ctx, p1, gqllite.Request{Query: `{ __typename }`, Extensions: pq(h)})
	if errCode(r) != gqllite.CodePersistedMismatch {
		t.Fatalf("mismatch: %v", r.Errors)
	}
	// 3. ハッシュと本文 → 実行して登録
	r = eng.Execute(ctx, p1, gqllite.Request{Query: q, Extensions: pq(h)})
	if len(r.Errors) > 0 {
		t.Fatal(r.Errors)
	}
	// 4. 以後はハッシュだけでよい
	r = eng.Execute(ctx, p1, gqllite.Request{Extensions: pq(strings.ToUpper(h))})
	if len(r.Errors) > 0 || !r.HasData {
		t.Fatalf("by hash: %v", r.Errors)
	}
	// 形が違えば BAD_USER_INPUT
	r = eng.Execute(ctx, p1, gqllite.Request{Extensions: map[string]any{"persistedQuery": map[string]any{"sha256Hash": "x"}}})
	if errCode(r) != gqllite.CodeBadUserInput {
		t.Errorf("bad hash: %v", r.Errors)
	}

	// HTTP でも query を省略できる
	hd := gqllite.NewHandler(eng, gqllite.HeaderAuthenticator(), quiet())
	w := post(hd, `{"extensions":{"persistedQuery":{"version":1,"sha256Hash":"`+h+`"}}}`, "application/json", map[string]string{"X-Tenant-ID": "t1"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"apple"`) {
		t.Errorf("http: %d %s", w.Code, w.Body)
	}
}

func TestTrustedDocuments(t *testing.T) {
	q := `{ items { nodes { name } } }`
	cfg := gqllite.DevelopmentConfig()
	cfg.PersistedQueries = gqllite.PersistedTrusted
	cfg.TrustedDocuments = map[string]string{gqllite.QueryHash(q): q}
	eng := itemEngineWith(t, cfg, func(gqllite.BatchRequest[string]) map[string]string { return nil })
	ctx := context.Background()
	for name, req := range map[string]gqllite.Request{
		"hash":       {Extensions: pq(gqllite.QueryHash(q))},
		"same query": {Query: q},
	} {
		if r := eng.Execute(ctx, p1, req); len(r.Errors) > 0 {
			t.Errorf("%s: %v", name, r.Errors)
		}
	}
	r := eng.Execute(ctx, p1, gqllite.Request{Query: `{ items { nodes { id } } }`})
	if errCode(r) != gqllite.CodePersistedNotAllowed {
		t.Errorf("untrusted: %v", r.Errors)
	}

	// 鍵が本文のハッシュでなければ起動時に拒否する
	cfg.TrustedDocuments = map[string]string{"00": q}
	if err := cfg.Validate(); err == nil {
		t.Error("expected a validation error")
	}
	cfg.TrustedDocuments = nil
	if err := cfg.Validate(); err == nil {
		t.Error("trusted mode without documents must be rejected")
	}
}

func TestParseTrustedDocuments(t *testing.T) {
	q := `{ __typename }`
	for _, in := range []string{`["{ __typename }"]`, `{"` + gqllite.QueryHash(q) + `": "{ __typename }"}`} {
		m, err := gqllite.ParseTrustedDocuments(strings.NewReader(in))
		if err != nil || m[gqllite.QueryHash(q)] != q || len(m) != 1 {
			t.Errorf("%s: %v %v", in, m, err)
		}
	}
	if _, err := gqllite.ParseTrustedDocuments(strings.NewReader(`{"00": "{ __typename }"}`)); err == nil {
		t.Error("expected a hash mismatch")
	}
}
