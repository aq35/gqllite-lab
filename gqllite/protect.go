package gqllite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime/debug"

	"github.com/aq35/gqllite-lab/gqllite/scope"
)

// ==== 情報の保護（issue #4）====
//
// 境界ごとに出してよいもの（docs/operations.md の「情報の境界」）:
//   - レスポンス: 公開エラー（*Error）のメッセージとコード。内部エラーは MaskInternalErrors で "internal error" になる
//   - ログ・トレース・監査: コード・分類（ErrorType）・名前（取得元・Batch・Policy）・件数・時間・ハッシュ。
//     エラーのメッセージ・panic の値・キーの値・SQL のバインド値・クエリ本文・認証の値（JWT・Authorization・Cookie）・
//     DSN は既定では出さない
//   - debug（extensions.debug）: 開発・ステージング向け。SQL の文は出すが、バインド値は Config.DebugBindValues のときだけ

// ErrorType はテレメトリ（ログ・トレース・メトリクス）に使う、値を含まない低カーディナリティの分類。
// 公開エラーならそのコード、期限切れは TIMEOUT、キャンセルは CANCELED、それ以外は INTERNAL_SERVER_ERROR などの内部のコード。
// エラーのメッセージ（DB のエラー・DSN・バインド値を含みうる）は使わない。
func ErrorType(err error) string {
	if err == nil {
		return ""
	}
	var ge *Error
	if errors.As(err, &ge) {
		if c := ge.Code(); c != "" {
			return c
		}
		return CodeInternal
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	case errors.Is(err, context.Canceled):
		return "CANCELED"
	case errors.Is(err, scope.ErrNoScope):
		return CodeUnauthenticated
	}
	var ie *internalError
	if errors.As(err, &ie) {
		return ie.code
	}
	return CodeInternal
}

// fingerprint は値そのものを出さずに、同じ値を突き合わせるための短いハッシュ。
func fingerprint(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// panicked は recover した値を内部エラーにする。ログには panic の型・指紋・スタックだけを出し、
// 値（文字列にした内容。秘密を含みうる）は Config.LogPanicValues のときだけ出す。
// 返すエラーのメッセージにも値を入れない（debug・トレースに渡るため）。
func (e *Engine) panicked(where, name string, p any) error {
	fp := fingerprint(fmt.Sprint(p))
	attrs := []any{"where", where, "name", name, "panic_type", fmt.Sprintf("%T", p), "fingerprint", fp, "stack", string(debug.Stack())}
	if e.cfg.LogPanicValues {
		attrs = append(attrs, "panic", fmt.Sprint(p))
	}
	e.log.Error("gqllite: panic recovered", attrs...)
	return &internalError{code: CodeInternal, err: fmt.Errorf("%s %s panicked (%T, fingerprint %s)", where, name, p, fp)}
}

// redactArgs は debug の SQL のバインド値を伏せる（件数と型だけを残す）。
func redactArgs(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = fmt.Sprintf("<%T>", a)
	}
	return out
}
