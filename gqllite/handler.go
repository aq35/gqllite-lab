package gqllite

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Principal はリクエストの主体。TenantID が行スコープ認可（WHERE tenant_id = ?）に使われる。
type Principal struct {
	Subject  string
	TenantID string
	Roles    []string
	// Data はアプリの主体（Cognito のクレームから作った値など）。gqllite は読まず、Policy・Permissions・
	// RootValue・取得元（req.Principal.Data）にそのまま渡す。計画のキャッシュのキーには入らないので、
	// フィールドの可否（計画）に影響する情報は Roles か Permissions に出すこと。
	Data any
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

// Handler は POST /graphql と GET /playground/ を提供する。
type Handler struct {
	exec *Engine
	cfg  Config
	auth Authenticator
	log  *slog.Logger
	mux  *http.ServeMux

	draining atomic.Bool
	checksMu sync.Mutex
	checks   []readyCheck
}

type readyCheck struct {
	name string
	fn   func(ctx context.Context) error
}

// NewHandler は HTTP ハンドラを作る。auth が nil なら全リクエストが匿名になる。
func NewHandler(exec *Engine, auth Authenticator, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{exec: exec, cfg: exec.cfg, auth: auth, log: logger, mux: http.NewServeMux()}
	h.mux.HandleFunc(h.cfg.EndpointPath, h.serveGraphQL)
	if h.cfg.LivenessPath != "" {
		h.mux.HandleFunc(h.cfg.LivenessPath, h.serveLive)
	}
	if h.cfg.ReadinessPath != "" {
		h.mux.HandleFunc(h.cfg.ReadinessPath, h.serveReady)
	}
	if h.cfg.PlaygroundEnabled {
		h.mountPlayground()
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
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Roles, X-Gqllite-Debug, X-Request-ID, traceparent")
	w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, Retry-After")
	w.Header().Set("Access-Control-Max-Age", "600")
}

// GraphQL over HTTP（draft）のメディアタイプ。
const (
	mediaGraphQLResponse = "application/graphql-response+json"
	mediaJSON            = "application/json"
)

// negotiate は Accept から応答のメディアタイプを選ぶ。Accept が無ければ application/json として扱う。
// どちらも受け付けないなら "" を返す（406）。同じ品質なら application/graphql-response+json を優先する。
func negotiate(accept string) string {
	if strings.TrimSpace(accept) == "" {
		return mediaJSON
	}
	best, bestQ := "", 0.0
	for _, part := range strings.Split(accept, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		q := 1.0
		if v, ok := params["q"]; ok {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				q = f
			}
		}
		if q <= 0 {
			continue
		}
		var cand string
		switch mt {
		case mediaGraphQLResponse, "application/*", "*/*":
			cand = mediaGraphQLResponse
		case mediaJSON:
			cand = mediaJSON
		default:
			continue
		}
		if q > bestQ || (q == bestQ && cand == mediaGraphQLResponse) {
			best, bestQ = cand, q
		}
	}
	return best
}

// parseRequest は本文を GraphQL over HTTP のリクエストとして厳密に読む。
// query・operationName は文字列か null、variables・extensions はオブジェクトか null。
// 配列（バッチ）・末尾の余分な JSON は拒否する（末尾の空白は許す）。知らないキーは無視する。
func parseRequest(body io.Reader) (Request, *Error) {
	var req Request
	br := bufio.NewReader(body)
	for {
		b, err := br.Peek(1)
		if err != nil {
			return req, NewError(CodeBadRequest, "invalid JSON body")
		}
		if b[0] == ' ' || b[0] == '\t' || b[0] == '\n' || b[0] == '\r' {
			_, _ = br.ReadByte()
			continue
		}
		if b[0] == '[' {
			return req, NewError(CodeBatchingNotSupported, "batched requests (a JSON array) are not supported; send one operation per request")
		}
		break
	}
	dec := json.NewDecoder(br)
	dec.UseNumber()
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return req, NewError(CodeRequestTooLarge, "request body exceeds the limit")
		}
		return req, NewError(CodeBadRequest, "invalid JSON body")
	}
	if raw == nil {
		return req, NewError(CodeBadRequest, "the body must be a JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return req, NewError(CodeRequestTooLarge, "request body exceeds the limit")
		}
		return req, NewError(CodeBadRequest, "unexpected data after the JSON object")
	}
	str := func(name string, dst *string) *Error {
		v, ok := raw[name]
		if !ok || string(v) == "null" {
			return nil
		}
		if err := json.Unmarshal(v, dst); err != nil {
			return NewError(CodeBadRequest, "%s must be a string", name)
		}
		return nil
	}
	obj := func(name string, dst *map[string]any) *Error {
		v, ok := raw[name]
		if !ok || string(v) == "null" {
			return nil
		}
		if len(v) == 0 || v[0] != '{' {
			return NewError(CodeBadRequest, "%s must be an object", name)
		}
		d := json.NewDecoder(bytes.NewReader(v))
		d.UseNumber()
		if err := d.Decode(dst); err != nil {
			return NewError(CodeBadRequest, "%s must be an object", name)
		}
		return nil
	}
	for _, e := range []*Error{str("query", &req.Query), str("operationName", &req.OperationName), obj("variables", &req.Variables), obj("extensions", &req.Extensions)} {
		if e != nil {
			return req, e
		}
	}
	if strings.TrimSpace(req.Query) == "" && !req.HasPersistedQuery() {
		return req, NewError(CodeBadRequest, "query is required")
	}
	return req, nil
}

// requestIDs は検証したリクエスト ID とトレース ID を ctx に入れ、応答の X-Request-ID に返す。
// 前段（ミドルウェア）が ctx に入れた ID があればそれを使う。ヘッダーの値は検証してから使い、使えなければ新しく作る。
func requestIDs(w http.ResponseWriter, r *http.Request) *http.Request {
	ctx := r.Context()
	id := RequestIDFrom(ctx)
	if id == "" {
		if v := r.Header.Get("X-Request-ID"); ValidRequestID(v) {
			id = v
		} else {
			id = newRequestID()
		}
		ctx = WithRequestID(ctx, id)
	}
	if TraceIDFrom(ctx) == "" {
		if tid, ok := ParseTraceparent(r.Header.Get("traceparent")); ok {
			ctx = WithTraceID(ctx, tid)
		}
	}
	w.Header().Set("X-Request-ID", id)
	return r.WithContext(ctx)
}

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (h *Handler) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	r = requestIDs(w, r)
	h.cors(w, r)
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		// GET は受け付けない（Query でも POST だけ）
		w.Header().Set("Allow", "POST, OPTIONS")
		writeErrors(w, mediaJSON, http.StatusMethodNotAllowed, NewError(CodeMethodNotAllowed, "use POST"))
		return
	}

	media := negotiate(r.Header.Get("Accept"))
	if media == "" {
		writeErrors(w, mediaJSON, http.StatusNotAcceptable, NewError(CodeNotAcceptable, "Accept must allow %s or %s", mediaGraphQLResponse, mediaJSON))
		return
	}
	w.Header().Add("Vary", "Accept")

	// Content-Type を application/json に限定して、単純リクエストによる CSRF を防ぐ
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != mediaJSON {
		writeErrors(w, media, http.StatusUnsupportedMediaType, NewError(CodeUnsupportedMediaType, "Content-Type must be application/json"))
		return
	}

	req, perr := parseRequest(http.MaxBytesReader(w, r.Body, h.cfg.MaxBodyBytes))
	if perr != nil {
		status := http.StatusBadRequest
		if perr.Code() == CodeRequestTooLarge {
			status = http.StatusRequestEntityTooLarge
		}
		writeErrors(w, media, status, perr)
		return
	}

	var principal *Principal
	if h.auth != nil {
		p, err := h.auth(r)
		if err != nil {
			writeErrors(w, media, http.StatusUnauthorized, NewError(CodeUnauthenticated, "invalid credentials"))
			return
		}
		principal = p
	}

	start := time.Now()
	resp := h.exec.ExecuteWith(r.Context(), principal, req, ExecOptions{Debug: r.Header.Get("X-Gqllite-Debug") == "1"})

	body, err := json.Marshal(resp)
	encodeFailed := err != nil
	switch {
	case encodeFailed:
		resp = &Response{Errors: []*Error{NewError(CodeInternal, "internal error: the response could not be encoded")}, Stats: resp.Stats}
		resp.Stats.Outcome = OutcomeInternal
		body, _ = json.Marshal(resp)
	case h.cfg.MaxResponseBytes > 0 && len(body) > h.cfg.MaxResponseBytes:
		// 大きすぎる応答は途中まで返さない（data を捨てて理由だけを返す）
		resp = &Response{Errors: []*Error{NewError(CodeResponseTooLarge, "the response exceeds %d bytes; select fewer fields or a smaller page", h.cfg.MaxResponseBytes)}, Stats: resp.Stats}
		resp.Stats.Outcome = OutcomeRequestError
		body, _ = json.Marshal(resp)
	}

	// application/json では GraphQL の応答は常に 200（過負荷の拒否だけは 503）。
	// application/graphql-response+json（GraphQL over HTTP draft 5.4）: data が無い（要求エラー）なら 4xx/5xx、
	// data があってエラーも有る（部分的な成功・data が null を含む）なら 294、エラーが無ければ 200。
	status := http.StatusOK
	if media == mediaGraphQLResponse {
		switch {
		case !resp.HasData:
			status = requestErrorStatus(resp.Errors)
		case len(resp.Errors) > 0:
			status = StatusPartialSuccess
		}
	}
	switch {
	case encodeFailed:
		status = http.StatusInternalServerError
	case resp.Stats.Outcome == OutcomeRejected:
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "1")
	}
	h.logRequest(r, req, principal, resp, status, time.Since(start))
	w.Header().Set("Content-Type", media+"; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// logRequest はリクエスト 1 件のログ（protect.go の境界: 本文・変数・エラーのメッセージ・認証の値は出さない）。
func (h *Handler) logRequest(r *http.Request, req Request, principal *Principal, resp *Response, status int, elapsed time.Duration) {
	codes := make([]string, 0, len(resp.Errors))
	for _, e := range resp.Errors {
		codes = append(codes, e.Code())
	}
	tenant := ""
	if principal != nil {
		tenant = principal.TenantID
	}
	access := make([]string, 0, len(resp.Stats.Access))
	for _, a := range resp.Stats.Access {
		access = append(access, a.Policy+"="+a.Decision)
	}
	denied := make([]string, 0, len(resp.Stats.Denied))
	for _, d := range resp.Stats.Denied {
		denied = append(denied, d.Field+" "+d.Rule)
	}
	attrs := []any{
		"request_id", RequestIDFrom(r.Context()),
		"operation_name", req.OperationName,
		"operation_hash", resp.Stats.OperationHash,
		"tenant", tenant,
		"outcome", string(resp.Stats.Outcome),
		"status", status,
		"duration_ms", float64(elapsed.Microseconds()) / 1000,
		"queue_wait_ms", float64(resp.Stats.QueueWait.Microseconds()) / 1000,
		"depth", resp.Stats.Depth,
		"aliases", resp.Stats.Aliases,
		"levels", resp.Stats.Levels,
		"cost", resp.Stats.Cost,
		"sql_count", resp.Stats.Fetches,
		"batch_calls", resp.Stats.BatchCalls,
		"cache_hit", resp.Stats.CacheHit,
		"plan_cached", resp.Stats.PlanCached,
		"memo_hits", resp.Stats.MemoHits,
		"access", access,
		"denied", denied,
		"error_count", len(resp.Errors),
		"error_codes", codes,
		"has_data", resp.HasData,
		"gqllite_version", Version,
		"schema_hash", h.exec.SchemaHash(),
	}
	if resp.Stats.UntrustedDocument {
		attrs = append(attrs, "untrusted_document", true)
	}
	if tid := TraceIDFrom(r.Context()); tid != "" {
		attrs = append(attrs, "trace_id", tid)
	}
	if h.cfg.ServiceVersion != "" {
		attrs = append(attrs, "service_version", h.cfg.ServiceVersion)
	}
	for k, v := range resp.Stats.Annotations {
		attrs = append(attrs, "app."+k, v)
	}
	level := slog.LevelInfo
	if resp.Stats.Outcome != OutcomeSuccess || resp.Stats.UntrustedDocument {
		level = slog.LevelWarn // 部分的な失敗（HTTP 200 でも）を含めて、成功以外は警告にする
	}
	h.log.Log(r.Context(), level, "graphql", attrs...)
}

// ---- 稼働の確認と停止 ----

// AddReadyCheck は readiness の確認を足す（DB の Ping など）。fn は 2 秒で打ち切る。
// 失敗したときは確認の名前だけを返し、エラーの内容（DSN を含みうる）は応答に出さない。
func (h *Handler) AddReadyCheck(name string, fn func(ctx context.Context) error) {
	h.checksMu.Lock()
	defer h.checksMu.Unlock()
	h.checks = append(h.checks, readyCheck{name, fn})
}

// Drain は停止の準備に入る。readiness が 503 になり、ロードバランサーが新しいリクエストを送らなくなる。
// GraphQL のリクエストはそのまま処理する（届いたものは捨てない）。この後に http.Server.Shutdown を呼ぶ（docs/operations.md）。
func (h *Handler) Drain() { h.draining.Store(true) }

func (h *Handler) serveLive(w http.ResponseWriter, r *http.Request) {
	writeHealth(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (h *Handler) serveReady(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() {
		writeHealth(w, http.StatusServiceUnavailable, map[string]any{"status": "draining"})
		return
	}
	h.checksMu.Lock()
	checks := slices.Clone(h.checks)
	h.checksMu.Unlock()
	var failed []string
	for _, c := range checks {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		err := c.fn(ctx)
		cancel()
		if err != nil {
			failed = append(failed, c.name)
			h.log.Warn("gqllite: readiness check failed", "check", c.name, "error_type", ErrorType(err))
		}
	}
	if len(failed) > 0 {
		writeHealth(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "failed": failed})
		return
	}
	writeHealth(w, http.StatusOK, map[string]any{"status": "ok", "gqlliteVersion": Version, "serviceVersion": h.cfg.ServiceVersion, "schemaHash": h.exec.SchemaHash()})
}

func writeHealth(w http.ResponseWriter, status int, v map[string]any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

// StatusPartialSuccess は GraphQL over HTTP draft の「部分的な成功」（data とエラーの両方がある応答）。
const StatusPartialSuccess = 294

// requestErrorStatus は data を返さない応答の HTTP ステータス（application/graphql-response+json）。
// 構文エラー・本文の誤り・Persisted Query の誤りは 400、検証・operation の選択・変数や引数の変換・制限の超過は 422。
func requestErrorStatus(errs []*Error) int {
	for _, e := range errs {
		switch e.Code() {
		case CodeUnauthenticated:
			return http.StatusUnauthorized
		case CodeInternal:
			return http.StatusInternalServerError
		case CodeParseFailed, CodeBadRequest, CodePersistedNotFound, CodePersistedMismatch, CodePersistedNotAllowed, CodePersistedOff:
			return http.StatusBadRequest
		}
	}
	return http.StatusUnprocessableEntity
}

// writeJSON は先に全体を JSON にしてから書く。変換に失敗したら（途中まで書かずに）500 と安全なエラーを返す。
func writeJSON(w http.ResponseWriter, media string, status int, resp *Response) {
	b, err := json.Marshal(resp)
	if err != nil {
		b, _ = json.Marshal(&Response{Errors: []*Error{NewError(CodeInternal, "internal error: the response could not be encoded")}})
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", media+"; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func writeErrors(w http.ResponseWriter, media string, status int, errs ...*Error) {
	writeJSON(w, media, status, &Response{Errors: errs})
}
