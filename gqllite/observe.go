package gqllite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
)

// ==== 追跡（issue #4）====
//
// 1 リクエストを、ログ・トレース・監査・メトリクスで同じ識別子で追えるようにする。
// 識別子と分類は低カーディナリティか、値を含まないハッシュだけにする（protect.go の境界）。

// SchemaHash は公開スキーマ（SDL）の SHA-256。デプロイしたスキーマをログ・トレースで識別する。
func (e *Engine) SchemaHash() string { return e.reg.schemaHash }

// Version は gqllite のバージョン（ログ・トレース・監査に出す。docs/operations.md のバージョンの方針）。
const Version = "0.5.0"

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxTraceID
	ctxAnnotations
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// ValidRequestID はクライアント・前段から受け取ったリクエスト ID を使ってよいか（英数字と . _ : - の 64 文字以内）。
// それ以外（改行・空白・長い値）はログの偽装や肥大化に使えるので、使わずに新しく作る。
func ValidRequestID(s string) bool { return requestIDPattern.MatchString(s) }

// WithRequestID は ctx にリクエスト ID を入れる。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxRequestID, id)
}

// RequestIDFrom は ctx のリクエスト ID（無ければ ""）。
func RequestIDFrom(ctx context.Context) string { s, _ := ctx.Value(ctxRequestID).(string); return s }

// WithTraceID は ctx に（検証済みの）トレース ID を入れる。
func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxTraceID, id)
}

// TraceIDFrom は ctx のトレース ID（無ければ ""）。
func TraceIDFrom(ctx context.Context) string { s, _ := ctx.Value(ctxTraceID).(string); return s }

// ParseTraceparent は W3C Trace Context の traceparent ヘッダーからトレース ID を取り出す。
// 形式が違う・すべて 0 の ID・version ff は使わない（ok が false）。
func ParseTraceparent(h string) (traceID string, ok bool) {
	parts := strings.Split(strings.TrimSpace(h), "-")
	if len(parts) < 4 || len(parts[0]) != 2 || len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return "", false
	}
	if parts[0] == "ff" || (parts[0] == "00" && len(parts) != 4) {
		return "", false
	}
	for _, p := range parts[:4] {
		if !isLowerHex(p) {
			return "", false
		}
	}
	if strings.Trim(parts[1], "0") == "" || strings.Trim(parts[2], "0") == "" {
		return "", false
	}
	return parts[1], true
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != ""
}

// OperationHash はクエリ本文の SHA-256（16 進）。本文の代わりにログ・トレース・監査に出す。
// APQ・Trusted Documents のハッシュと同じ値になる。
func OperationHash(query string) string {
	if query == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(query))
	return hex.EncodeToString(sum[:])
}

// Denial はフィールド認可で拒否したフィールドと規則（"role:ADMIN"・"perm:drone.maintenance:read"）。
type Denial struct {
	Field string `json:"field"` // "Type.field"
	Rule  string `json:"rule"`
}

// AccessDecision は Policy の判定 1 つ（リソース単位の認可）。キーの値は入れない。
type AccessDecision struct {
	Policy   string `json:"policy"`
	Decision string `json:"decision"` // "all" / "keys" / "none" / "error"
	Keys     int    `json:"keys"`     // "keys" のときの件数
}

func decisionOf(policy string, acc Access, err error) AccessDecision {
	d := AccessDecision{Policy: policy}
	switch {
	case err != nil:
		d.Decision = "error"
	case acc.mode == accessAll:
		d.Decision = "all"
	case acc.mode == accessNone:
		d.Decision = "none"
	default:
		d.Decision, d.Keys = "keys", len(acc.keys)
	}
	return d
}

// Outcome はリクエストの結果の分類（メトリクスのラベル・アラートに使う。値は下の 8 つだけ）。
type Outcome string

const (
	OutcomeSuccess         Outcome = "success"         // エラーなし
	OutcomePartial         Outcome = "partial"         // data とエラーの両方（HTTP 200 でも部分的な失敗。監視で数える）
	OutcomeRequestError    Outcome = "request_error"   // 構文・検証・入力・制限の超過（クライアントの誤り）
	OutcomeUnauthenticated Outcome = "unauthenticated" // 認証が要る
	OutcomeRejected        Outcome = "rejected"        // 過負荷で受け付けなかった（OVERLOADED）
	OutcomeTimeout         Outcome = "timeout"         // 期限切れ・キャンセルで data が無い
	OutcomeInternal        Outcome = "internal"        // data が無い内部エラー
	OutcomeDataNull        Outcome = "data_null"       // 実行したが data が null（Non-Null の伝播）
)

// Classify は応答を分類する。
func Classify(r *Response) Outcome {
	if len(r.Errors) == 0 {
		return OutcomeSuccess
	}
	if r.HasData && r.Data != nil {
		return OutcomePartial
	}
	codes := map[string]bool{}
	for _, e := range r.Errors {
		codes[e.Code()] = true
	}
	switch {
	case codes[CodeOverloaded]:
		return OutcomeRejected
	case codes[CodeInternal]:
		if r.HasData {
			return OutcomeDataNull
		}
		return OutcomeInternal
	case codes[CodeTimeout]:
		return OutcomeTimeout
	case codes[CodeUnauthenticated]:
		return OutcomeUnauthenticated
	case r.HasData:
		return OutcomeDataNull
	}
	return OutcomeRequestError
}

// ---- アプリの注釈 ----

const (
	maxAnnotations     = 16
	maxAnnotationValue = 64
)

type annotations struct {
	mu sync.Mutex
	m  map[string]string
}

// Annotate はリクエストに観測用の注釈（例: "snapshot.version.max"・"stale.count"）を付ける。
// 取得元・Batch・計算に渡る ctx で呼ぶ。ログ・トレース・監査に出るので、低カーディナリティで秘密を含まない値だけにすること。
// 1 リクエストあたり 16 個まで、値は 64 文字までで切る（超えた分は捨てる）。
func Annotate(ctx context.Context, key, value string) {
	a, _ := ctx.Value(ctxAnnotations).(*annotations)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.m[key]; !ok && len(a.m) >= maxAnnotations {
		return
	}
	if len(value) > maxAnnotationValue {
		value = value[:maxAnnotationValue]
	}
	a.m[key] = value
}

func (a *annotations) snapshot() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.m) == 0 {
		return nil
	}
	out := make(map[string]string, len(a.m))
	for k, v := range a.m {
		out[k] = v
	}
	return out
}
