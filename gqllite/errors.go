package gqllite

import (
	"context"
	"errors"
	"fmt"

	"github.com/aq35/gqllite-lab/gqllite/scope"

	"github.com/vektah/gqlparser/v2/gqlerror"
)

// エラーコード（extensions.code）
const (
	CodeParseFailed          = "GRAPHQL_PARSE_FAILED"
	CodeValidationFailed     = "GRAPHQL_VALIDATION_FAILED"
	CodeOperationUnsupported = "OPERATION_NOT_SUPPORTED"
	CodeBadUserInput         = "BAD_USER_INPUT"
	CodeQueryTooDeep         = "QUERY_TOO_DEEP"
	CodeTooManyAliases       = "TOO_MANY_ALIASES"
	CodeQueryTooCostly       = "QUERY_TOO_COSTLY"
	CodeIntrospectionOff     = "INTROSPECTION_DISABLED"
	CodeUnauthenticated      = "UNAUTHENTICATED"
	CodeForbidden            = "FORBIDDEN"
	CodeNotFound             = "NOT_FOUND"
	CodeTimeout              = "TIMEOUT"
	CodeTooManyErrors        = "TOO_MANY_ERRORS"
	CodeInternal             = "INTERNAL_SERVER_ERROR"

	// 内部扱いのコード（本番ではマスクして INTERNAL_SERVER_ERROR になる）
	CodeUnexpectedNull  = "UNEXPECTED_NULL"
	CodeUndeclaredInput = "UNDECLARED_INPUT"
)

// Location はクエリ文字列中の位置。
type Location struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

// Error は GraphQL レスポンスの errors 要素。
// NewError で作ったエラーはクライアントにそのまま見せてよいもの（公開エラー）として扱う。
type Error struct {
	Message    string         `json:"message"`
	Locations  []Location     `json:"locations,omitempty"`
	Path       []any          `json:"path,omitempty"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// Code は extensions.code を返す。
func (e *Error) Code() string {
	if e.Extensions == nil {
		return ""
	}
	c, _ := e.Extensions["code"].(string)
	return c
}

// NewError は公開エラーを作る。リゾルバからこれを返すと、マスキングされずにクライアントへ届く。
func NewError(code, format string, args ...any) *Error {
	return &Error{Message: fmt.Sprintf(format, args...), Extensions: map[string]any{"code": code}}
}

// internalError はクライアントに詳細を見せない内部エラー。mask が false のときだけ code と詳細を出す。
type internalError struct {
	code string
	err  error
}

func (e *internalError) Error() string { return e.err.Error() }
func (e *internalError) Unwrap() error { return e.err }

func withPath(e *Error, path []any) *Error {
	cp := *e
	cp.Path = path
	return &cp
}

// toPublic は任意の error を、クライアントに返してよい *Error に変換する。
// 公開エラー（*Error）以外は内部エラーとみなし、mask が true なら詳細を隠す。
func toPublic(err error, mask bool) *Error {
	var ge *Error
	if errors.As(err, &ge) {
		cp := *ge
		// 拡張は要約（affectedPaths）で書き換えるので、元のエラー（計画のキャッシュで共有される）と分ける
		if ge.Extensions != nil {
			cp.Extensions = make(map[string]any, len(ge.Extensions)+2)
			for k, v := range ge.Extensions {
				cp.Extensions[k] = v
			}
		}
		return &cp
	}
	if errors.Is(err, scope.ErrNoScope) {
		return NewError(CodeUnauthenticated, "tenant scope is required")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return NewError(CodeTimeout, "timed out")
	}
	if errors.Is(err, context.Canceled) {
		return NewError(CodeTimeout, "canceled")
	}
	var ie *internalError
	if errors.As(err, &ie) && !mask {
		return NewError(ie.code, "%s", ie.err.Error())
	}
	if mask {
		return NewError(CodeInternal, "internal error")
	}
	return NewError(CodeInternal, "%s", err.Error())
}

func fromGQLErrors(list gqlerror.List, code string) []*Error {
	out := make([]*Error, 0, len(list))
	for _, e := range list {
		ge := &Error{Message: e.Message, Extensions: map[string]any{"code": code}}
		for _, l := range e.Locations {
			ge.Locations = append(ge.Locations, Location{Line: l.Line, Column: l.Column})
		}
		out = append(out, ge)
	}
	return out
}
