package gqllite

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func newTestHandler(t *testing.T, cfg Config) *Handler {
	t.Helper()
	e, _ := newFakeExecutor(t, cfg, fakeTables(), nil)
	return NewHandler(e, HeaderAuthenticator(), quietLogger())
}

func post(h http.Handler, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestHandlerExtractsTenantAndRoles(t *testing.T) {
	h := newTestHandler(t, DefaultConfig())
	body := `{"query":"query($id: ID!) { carrier(id: $id) { name } }","variables":{"id":"1"}}`

	rr := post(h, body, map[string]string{"X-Tenant-ID": "t1"})
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"name":"Alpha"`) {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	rr = post(h, body, nil)
	if !strings.Contains(rr.Body.String(), CodeUnauthenticated) {
		t.Fatalf("missing tenant header should be UNAUTHENTICATED: %s", rr.Body)
	}
}

func TestHandlerRejectsBadRequests(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBodyBytes = 64
	h := newTestHandler(t, cfg)

	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{__typename}"}`))
	req.Header.Set("Content-Type", "text/plain")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain → %d, want 415", rr.Code)
	}

	rr = post(h, `{"query":"`+strings.Repeat(" ", 100)+`{__typename}"}`, nil)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body → %d, want 413", rr.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/graphql?query={__typename}", nil)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET → %d, want 405", rr.Code)
	}
}

func TestHandlerCORS(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AllowedOrigins = []string{"http://localhost:3000"}
	h := newTestHandler(t, cfg)

	pre := func(origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodOptions, "/graphql", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "POST")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	rr := pre("http://localhost:3000")
	if rr.Code != http.StatusNoContent || rr.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Errorf("allowed origin: %d %v", rr.Code, rr.Header())
	}
	if !strings.Contains(rr.Header().Get("Access-Control-Allow-Headers"), "X-Tenant-ID") {
		t.Errorf("allow-headers = %q", rr.Header().Get("Access-Control-Allow-Headers"))
	}
	if rr := pre("https://evil.example"); rr.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("disallowed origin got CORS headers: %v", rr.Header())
	}
}

func TestPlaygroundIsEnvironmentDependent(t *testing.T) {
	get := func(h http.Handler) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/playground", nil))
		return rr
	}
	if rr := get(newTestHandler(t, DefaultConfig())); rr.Code != http.StatusNotFound {
		t.Errorf("production playground → %d, want 404", rr.Code)
	}
	rr := get(newTestHandler(t, DevelopmentConfig()))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "GraphiQL.createFetcher") || !strings.Contains(rr.Body.String(), `"/graphql"`) {
		t.Errorf("dev playground → %d %s", rr.Code, rr.Body)
	}
}

func TestIntrospectionHidesInternalDirectives(t *testing.T) {
	q, err := os.ReadFile("testdata/introspection.graphql")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"query": string(q)})

	rr := post(newTestHandler(t, DefaultConfig()), string(body), nil)
	if !strings.Contains(rr.Body.String(), CodeIntrospectionOff) {
		t.Fatalf("production introspection should be disabled: %s", rr.Body)
	}

	rr = post(newTestHandler(t, DevelopmentConfig()), string(body), nil)
	var resp struct {
		Data struct {
			Schema struct {
				QueryType  struct{ Name string }
				Directives []struct{ Name string }
				Types      []struct {
					Name   string
					Fields []struct{ Name string }
				}
			} `json:"__schema"`
		}
		Errors []any
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Errors) > 0 {
		t.Fatalf("errors: %v", resp.Errors)
	}
	s := resp.Data.Schema
	if s.QueryType.Name != "Query" {
		t.Errorf("queryType = %q", s.QueryType.Name)
	}
	for _, d := range s.Directives {
		if hiddenDirectives[d.Name] {
			t.Errorf("hidden directive @%s leaked", d.Name)
		}
	}
	found := false
	for _, ty := range s.Types {
		if ty.Name == "Carrier" {
			found = true
			for _, f := range ty.Fields {
				if strings.HasPrefix(f.Name, "__") {
					t.Errorf("meta field %s listed", f.Name)
				}
			}
		}
	}
	if !found {
		t.Error("Carrier type missing")
	}
	// DB の列名がどこにも出ていないこと
	if strings.Contains(rr.Body.String(), "mounted_drone_id") || strings.Contains(rr.Body.String(), "tenant_id") {
		t.Error("DB column names leaked through introspection")
	}
}
