package gqllite

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
)

// Playground の静的ファイル。playground/（Vue）を npm run build すると ./playground/dist に出力される。
// CDN を使わないので、オフラインや社内ネットワークでも動く。
//
//go:embed all:playground/dist
var playgroundFiles embed.FS

// Version は Playground に表示するバージョン。
const Version = "0.3.0"

// playgroundCSP はスクリプトを自分自身のオリジンに限る。connect-src はほかの環境のエンドポイントも叩けるように開けておく。
const playgroundCSP = "default-src 'self'; script-src 'self'; connect-src *; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

type playgroundConfig struct {
	Endpoint       string            `json:"endpoint"`
	DebugAvailable bool              `json:"debugAvailable"`
	Introspection  bool              `json:"introspection"`
	Version        string            `json:"version"`
	Limits         playgroundLimits  `json:"limits"`
	Persisted      string            `json:"persisted"` // "" / "apq" / "trusted"
	DefaultHeaders map[string]string `json:"defaultHeaders"`
	DefaultQuery   string            `json:"defaultQuery"`
}

type playgroundLimits struct {
	MaxDepth    int `json:"maxDepth"`
	MaxAliases  int `json:"maxAliases"`
	MaxPageSize int `json:"maxPageSize"`
	MaxCost     int `json:"maxCost"`
}

func (h *Handler) mountPlayground() {
	base := strings.TrimSuffix(h.cfg.PlaygroundPath, "/")
	dist, err := fs.Sub(playgroundFiles, "playground/dist")
	if err != nil {
		panic(err) // embed のパスが間違っているときだけ（ビルド時に決まる）
	}
	files := http.StripPrefix(base+"/", http.FileServerFS(dist))

	h.mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, base+"/", http.StatusMovedPermanently)
	})
	h.mux.HandleFunc("GET "+base+"/config.json", h.servePlaygroundConfig)
	h.mux.HandleFunc("GET "+base+"/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", playgroundCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.URL.Path == base+"/" || r.URL.Path == base+"/index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}

func (h *Handler) servePlaygroundConfig(w http.ResponseWriter, _ *http.Request) {
	query := h.cfg.PlaygroundQuery
	if query == "" {
		query = "query {\n  __typename\n}\n"
	}
	headers := h.cfg.PlaygroundHeaders
	if headers == nil {
		headers = map[string]string{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(playgroundConfig{
		Endpoint:       h.cfg.EndpointPath,
		DebugAvailable: h.cfg.DebugEnabled,
		Introspection:  h.cfg.IntrospectionEnabled,
		Version:        Version,
		Limits:         playgroundLimits{h.cfg.MaxDepth, h.cfg.MaxAliases, h.cfg.MaxPageSize, h.cfg.MaxCost},
		Persisted:      string(h.cfg.PersistedQueries),
		DefaultHeaders: headers,
		DefaultQuery:   query,
	})
}
