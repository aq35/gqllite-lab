package gqllite

import (
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Principal はリクエストの主体。TenantID が行スコープ認可（WHERE tenant_id = ?）に使われる。
type Principal struct {
	Subject  string
	TenantID string
	Roles    []string
}

// HasRole はロールを持っているか（nil でも安全に呼べる）。
func (p *Principal) HasRole(role string) bool {
	return p != nil && slices.Contains(p.Roles, role)
}

// Authenticator は HTTP リクエストから Principal を取り出す。
// nil, nil を返すと匿名リクエストになる（DB を引くフィールドは UNAUTHENTICATED）。
// error を返すと 401 で拒否する。
type Authenticator func(r *http.Request) (*Principal, error)

// HeaderAuthenticator はヘッダーをそのまま信用する開発用の認証。
//
//	X-Tenant-ID: t1
//	X-User-ID:   u1
//	X-Roles:     ADMIN,VIEWER
//
// 本番では JWT 検証などを行う Authenticator に差し替えること（ヘッダーはクライアントが自由に偽装できる）。
func HeaderAuthenticator() Authenticator {
	return func(r *http.Request) (*Principal, error) {
		tenant := strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
		if tenant == "" {
			return nil, nil
		}
		p := &Principal{Subject: strings.TrimSpace(r.Header.Get("X-User-ID")), TenantID: tenant}
		for _, role := range strings.Split(r.Header.Get("X-Roles"), ",") {
			if role = strings.TrimSpace(role); role != "" {
				p.Roles = append(p.Roles, role)
			}
		}
		return p, nil
	}
}

// Handler は POST /graphql と GET /playground を提供する。
type Handler struct {
	exec *Engine
	cfg  Config
	auth Authenticator
	log  *slog.Logger
	mux  *http.ServeMux
}

// NewHandler は HTTP ハンドラを作る。auth が nil なら全リクエストが匿名になる。
func NewHandler(exec *Engine, auth Authenticator, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{exec: exec, cfg: exec.cfg, auth: auth, log: logger, mux: http.NewServeMux()}
	h.mux.HandleFunc(h.cfg.EndpointPath, h.serveGraphQL)
	if h.cfg.PlaygroundEnabled {
		h.mux.HandleFunc(h.cfg.PlaygroundPath, h.servePlayground)
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func (h *Handler) cors(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	allowed := slices.Contains(h.cfg.AllowedOrigins, "*") || slices.Contains(h.cfg.AllowedOrigins, origin)
	if !allowed {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Add("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Roles")
	w.Header().Set("Access-Control-Max-Age", "600")
}

func (h *Handler) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	h.cors(w, r)
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, OPTIONS")
		writeErrors(w, http.StatusMethodNotAllowed, NewError("METHOD_NOT_ALLOWED", "use POST"))
		return
	}

	// Content-Type を application/json に限定して、単純リクエストによる CSRF を防ぐ
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		writeErrors(w, http.StatusUnsupportedMediaType, NewError("UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json"))
		return
	}

	var req Request
	body := http.MaxBytesReader(w, r.Body, h.cfg.MaxBodyBytes)
	dec := json.NewDecoder(body)
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErrors(w, http.StatusRequestEntityTooLarge, NewError("REQUEST_TOO_LARGE", "request body exceeds %d bytes", h.cfg.MaxBodyBytes))
			return
		}
		writeErrors(w, http.StatusBadRequest, NewError("BAD_REQUEST", "invalid JSON body"))
		return
	}
	if strings.TrimSpace(req.Query) == "" {
		writeErrors(w, http.StatusBadRequest, NewError("BAD_REQUEST", "query is required"))
		return
	}

	var principal *Principal
	if h.auth != nil {
		p, err := h.auth(r)
		if err != nil {
			writeErrors(w, http.StatusUnauthorized, NewError(CodeUnauthenticated, "invalid credentials"))
			return
		}
		principal = p
	}

	start := time.Now()
	resp := h.exec.Execute(r.Context(), principal, req)
	elapsed := time.Since(start)

	codes := make([]string, 0, len(resp.Errors))
	for _, e := range resp.Errors {
		codes = append(codes, e.Code())
	}
	tenant := ""
	if principal != nil {
		tenant = principal.TenantID
	}
	h.log.Info("graphql",
		"operation_name", req.OperationName,
		"tenant", tenant,
		"duration_ms", float64(elapsed.Microseconds())/1000,
		"depth", resp.Stats.Depth,
		"aliases", resp.Stats.Aliases,
		"levels", resp.Stats.Levels,
		"sql_count", resp.Stats.Fetches,
		"batch_calls", resp.Stats.BatchCalls,
		"cache_hit", resp.Stats.CacheHit,
		"error_count", len(resp.Errors),
		"error_codes", codes,
	)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

func writeErrors(w http.ResponseWriter, status int, errs ...*Error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(&Response{Errors: errs})
}

func (h *Handler) servePlayground(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = playgroundTmpl.Execute(w, map[string]string{"Endpoint": h.cfg.EndpointPath})
}

// GraphiQL（CDN 配信）。ヘッダー欄に開発用のテナント ID を入れてある。
var playgroundTmpl = template.Must(template.New("playground").Parse(`<!DOCTYPE html>
<html lang="ja">
<head>
  <meta charset="utf-8" />
  <title>gqllite playground</title>
  <style>body { margin: 0; height: 100vh; } #graphiql { height: 100vh; }</style>
  <link rel="stylesheet" href="https://unpkg.com/graphiql@3/graphiql.min.css" />
</head>
<body>
  <div id="graphiql">Loading…</div>
  <script crossorigin src="https://unpkg.com/react@18/umd/react.production.min.js"></script>
  <script crossorigin src="https://unpkg.com/react-dom@18/umd/react-dom.production.min.js"></script>
  <script crossorigin src="https://unpkg.com/graphiql@3/graphiql.min.js"></script>
  <script>
    const fetcher = GraphiQL.createFetcher({ url: {{.Endpoint}} });
    const root = ReactDOM.createRoot(document.getElementById('graphiql'));
    root.render(React.createElement(GraphiQL, {
      fetcher,
      defaultEditorToolsVisibility: true,
      defaultHeaders: JSON.stringify({ "X-Tenant-ID": "t1", "X-User-ID": "dev", "X-Roles": "ADMIN" }, null, 2),
      defaultQuery: "query {\n  carriers(first: 2) {\n    nodes { id name displayName canDispatch estimatedArrival drones(first: 2) { nodes { name } } }\n    pageInfo { hasNextPage endCursor }\n  }\n}\n",
    }));
  </script>
</body>
</html>
`))
