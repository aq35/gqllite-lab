// Package scope は行スコープ認可（テナント）の値だけを定義する。依存パッケージは無い。
//
// Tenant のフィールドは非公開で、New 以外では有効な値を作れない。
// ゼロ値は「スコープなし」で、sqlrepo はゼロ値からは SQL を組み立てない。
package scope

import (
	"errors"
	"strings"
)

// ErrNoScope はスコープが無い（無効な）ときのエラー。
var ErrNoScope = errors.New("tenant scope is required")

// Tenant はテナント ID によるスコープ。
type Tenant struct {
	id string
}

// New はテナント ID からスコープを作る。空白だけの ID は受け付けない。
func New(id string) (Tenant, error) {
	if strings.TrimSpace(id) == "" {
		return Tenant{}, ErrNoScope
	}
	return Tenant{id: id}, nil
}

// Valid はスコープが設定済みかどうか。
func (t Tenant) Valid() bool { return t.id != "" }

// ID はテナント ID を返す。カスタム取得の実装が検索条件に使う。
func (t Tenant) ID() string { return t.id }
