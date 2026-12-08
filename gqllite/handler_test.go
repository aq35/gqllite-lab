package gqllite_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

func newHandler(t *testing.T) http.Handler {
	eng := itemEngine(t, func(gqllite.BatchRequest[string]) map[string]string { return nil })
	return gqllite.NewHandler(eng, gqllite.HeaderAuthenticator(), quiet())
}

func post(h http.Handler, body, contentType string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHandler(t *testing.T) {
	h := newHandler(t)
	w := post(h, `{"query":"{ items { nodes { name } } }"}`, "application/json", map[string]string{"X-Tenant-ID": "t1"})
	if w.Code != 200 || w.Body.String() != `{"data":{"items":{"nodes":[{"name":"apple"},{"name":"pear"}]}}}`+"\n" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	// テナントなし → UNAUTHENTICATED（HTTP は 200、GraphQL のエラー）
	w = post(h, `{"query":"{ items { nodes { name } } }"}`, "application/json", nil)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != 200 || resp["data"] != nil || !strings.Contains(w.Body.String(), "UNAUTHENTICATED") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := post(h, `{"query":"{ __typename }"}`, "text/plain", nil); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: %d", w.Code)
	}
	if w := post(h, `{"query":"`+strings.Repeat("x", 2<<20)+`"}`, "application/json", nil); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", w.Code)
	}
	if w := post(h, `{`, "application/json", nil); w.Code != http.StatusBadRequest {
		t.Errorf("bad json: %d", w.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/graphql?query={__typename}", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/playground", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "graphiql") {
		t.Errorf("playground: %d", w.Code)
	}
}
