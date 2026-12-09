// Package apperr はアプリのエラー（サンプル）。Kind はクライアントに見せてよい分類、Cause は見せない原因。
package apperr

import (
	"context"
	"errors"
	"fmt"
)

// Kind はエラーの分類。
type Kind string

const (
	Unauthenticated   Kind = "UNAUTHENTICATED"
	Forbidden         Kind = "FORBIDDEN"
	InvalidInput      Kind = "INVALID_INPUT"
	NotFound          Kind = "NOT_FOUND"
	InvalidTransition Kind = "INVALID_TRANSITION"
	SafetyViolation   Kind = "SAFETY_VIOLATION"
	NotSupported      Kind = "NOT_SUPPORTED"
	// VersionUnavailable は指定した版の詳細を取得できない（最新の値で置き換えない）
	VersionUnavailable Kind = "VERSION_UNAVAILABLE"
	Internal           Kind = "INTERNAL"
)

// Error はアプリのエラー。Message と Params はクライアントに見せてよい。Cause は見せない。
type Error struct {
	Kind    Kind
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Kind, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// New はエラーを作る。
func New(kind Kind, msg string, params map[string]string, cause error) *Error {
	return &Error{Kind: kind, Message: msg, Params: params, Cause: cause}
}

// As は err の中の *Error を取り出す。
func As(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

type requestIDKey struct{}

// WithRequestID はリクエスト ID を context に入れる（HTTP のミドルウェアで呼ぶ）。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID は context のリクエスト ID。
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}
