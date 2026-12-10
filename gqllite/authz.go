package gqllite

// リソース単位の認可（設計書 §20.4）。
//
// テナント分離（scope）とフィールド認可（RequireRole・RequirePermission）に加えて、
// 「この主体はどのリソース（機体など）を見てよいか」を Policy として 1 か所に登録し、
// テーブル（RestrictTable）と取得元（ItemSource / ListSource の Restrict）に適用する。
//
// Policy の判定（Access）はリクエストごとに 1 回だけ計算し、一覧・単件・リレーション・件数のすべてに同じものを使う。
// 判定は実行時に行い、計画には入れないので、計画のキャッシュを共有しても別の利用者の判定が混ざらない。

import (
	"context"
	"errors"
	"fmt"

	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

type accessMode int

const (
	accessAll accessMode = iota
	accessKeys
	accessNone
)

// Access は Policy の判定。AllowAll・AllowKeys・DenyAll のどれか。ゼロ値は AllowAll。
type Access struct {
	mode accessMode
	keys []any
	set  map[string]bool
}

// AllowAll はすべてのリソースを許可する（テナントの中で）。
func AllowAll() Access { return Access{mode: accessAll} }

// DenyAll はどのリソースも許可しない（一覧は空、単件は null、件数は 0）。知らないロールなどに使う。
func DenyAll() Access { return Access{mode: accessNone} }

// AllowKeys は列挙したキーのリソースだけを許可する（担当機体など）。キーが 0 個なら DenyAll と同じ。
func AllowKeys(keys ...any) Access {
	a := Access{mode: accessKeys, set: map[string]bool{}}
	for _, k := range keys {
		ks := keyOf(k)
		if !a.set[ks] {
			a.set[ks] = true
			a.keys = append(a.keys, k)
		}
	}
	if len(a.keys) == 0 {
		return DenyAll()
	}
	return a
}

// All はすべて許可か。
func (a Access) All() bool { return a.mode == accessAll }

// Denied は何も許可しないか。
func (a Access) Denied() bool { return a.mode == accessNone }

// Keys は AllowKeys のキー（All・Denied なら nil）。取得元はこれで絞り込む（SQL なら IN、サービスなら ID の集合）。
func (a Access) Keys() []any { return append([]any(nil), a.keys...) }

// Allows はキー k のリソースを許可するか。
func (a Access) Allows(k any) bool {
	switch a.mode {
	case accessAll:
		return true
	case accessKeys:
		return a.set[keyOf(k)]
	}
	return false
}

// AccessKeys は Access を取得元に渡す形にする。all が true なら絞り込まない。
// all が false なら keys のリソースだけを返す（keys が空なら何も返さない）。
//
//	ids, all := gqllite.AccessKeys[DroneID](req.Access)
func AccessKeys[K comparable](a Access) (keys []K, all bool) {
	if a.mode == accessAll {
		return nil, true
	}
	return convertKeys[K](a.keys), false
}

func (a Access) String() string {
	switch a.mode {
	case accessAll:
		return "all"
	case accessNone:
		return "none"
	}
	return fmt.Sprintf("keys%v", a.keys)
}

// Policy は主体から Access を決める関数。アプリの既存の認可（Guard など）に委譲して書く。
// 主体（Principal.Data を含む）だけから決め、クライアントの入力（引数・ヘッダー）は使わないこと。
type Policy struct {
	name string
	fn   func(ctx context.Context, p *Principal) (Access, error)
}

// NewPolicy は Policy を作る。name はログ・debug・explain に出す。
func NewPolicy(name string, fn func(ctx context.Context, p *Principal) (Access, error)) *Policy {
	return &Policy{name: name, fn: fn}
}

// Name は Policy の名前。
func (p *Policy) Name() string { return p.name }

// Evaluate は判定を 1 回計算する（テスト用。実行中は Engine がリクエストごとに 1 回だけ呼ぶ）。
// 匿名（nil）の主体は DenyAll。
func (p *Policy) Evaluate(ctx context.Context, principal *Principal) (Access, error) {
	if principal == nil {
		return DenyAll(), nil
	}
	return p.fn(ctx, principal)
}

// RestrictTable はテーブル t に Policy を適用する。key 列の値が Access で許可されたものだけを取得する。
// 一覧・単件・リレーション・totalCount のすべての SQL に `key IN (...)` が付く（DenyAll なら SQL を発行しない）。
func RestrictTable[T any, K comparable](t *Table[T], key Column[T, K], p *Policy) {
	t.d.policy, t.d.policyKey = p, key.n
}

// access は Policy の判定を返す（リクエストごとに 1 回だけ計算する）。p が nil なら AllowAll。
func (st *execState) access(p *Policy) (Access, error) {
	if p == nil {
		return AllowAll(), nil
	}
	st.accMu.Lock()
	defer st.accMu.Unlock()
	if r, ok := st.accesses[p]; ok {
		return r.acc, r.err
	}
	acc, err := func() (acc Access, err error) {
		defer func() {
			if v := recover(); v != nil {
				err = st.e.panicked("policy", p.name, v)
			}
		}()
		if st.principal == nil {
			return DenyAll(), nil // 匿名の主体にはリソースを見せない
		}
		return p.fn(st.ctx, st.principal)
	}()
	if st.accesses == nil {
		st.accesses = map[*Policy]accessResult{}
	}
	st.accesses[p] = accessResult{acc, err}
	st.decisions = append(st.decisions, decisionOf(p.name, acc, err))
	st.dbg.access(p.name, acc, err)
	return acc, err
}

type accessResult struct {
	acc Access
	err error
}

// tableCond は Policy の判定を SQL の条件にする。deny なら SQL を発行しない。
func (st *execState) tableCond(t *tableDef) (conds []sqlrepo.Cond, deny bool, err error) {
	if t.policy == nil {
		return nil, false, nil
	}
	acc, err := st.access(t.policy)
	if err != nil {
		return nil, false, err
	}
	switch {
	case acc.Denied():
		return nil, true, nil
	case acc.All():
		return nil, false, nil
	}
	vals := make([]any, 0, len(acc.keys))
	for _, k := range acc.keys {
		if p, ok := plainKey(k); ok {
			vals = append(vals, p)
		}
	}
	return []sqlrepo.Cond{{Column: t.policyKey.column, Op: sqlrepo.OpIn, Values: vals}}, false, nil
}

// ---- フィールドの権限 ----

// RequirePermission はフィールドを使える権限を制限する（Nullable のフィールドだけ）。
// 権限の有無は Registry.Permissions で登録した関数（アプリの権限体系）で決める。
func RequirePermission(perm string) FieldOption { return func(f *fieldDef) { f.perm = perm } }

// Permissions は「主体がその権限を持つか」を決める関数を登録する。RequirePermission を使うなら必須。
// 結果は計画（拒否したフィールドは取得しない）と計画のキャッシュのキーに入るので、
// 主体と権限名だけから決まる（呼ぶたびに同じ結果になる）こと。リソースごとの判断は Policy に書く。
func (r *Registry) Permissions(fn func(p *Principal, perm string) bool) { r.permFn = fn }

// granted は主体が持つ権限（登録されたものだけ。並べ替え済み）。
func (r *Registry) granted(p *Principal) []string {
	if r.permFn == nil || len(r.perms) == 0 || p == nil {
		return nil
	}
	var out []string
	for _, perm := range r.perms {
		if r.permFn(p, perm) {
			out = append(out, perm)
		}
	}
	return out
}

// ---- リクエスト内の再利用（§20.5）----

type memoKey struct {
	def int64 // Batch・ItemSource の id
	key string
}

// memoEntry はキー 1 つ分の結果。ok は値があるか（無ければ null・Maybe{OK: false}）。
type memoEntry struct {
	v       any
	ok      bool
	err     error           // キーごとのエラー
	callErr bool            // 呼び出し全体の失敗
	parts   map[string]bool // 取得元: v に含まれる部分（nil は全部）
}

func isCtxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (st *execState) memoGet(def int64, ks string) (memoEntry, bool) {
	st.srcMu.Lock()
	defer st.srcMu.Unlock()
	r, ok := st.memo[memoKey{def, ks}]
	return r, ok
}

func (st *execState) memoPutLocked(def int64, ks string, r memoEntry) {
	if st.memo == nil {
		st.memo = map[memoKey]memoEntry{}
	}
	st.memo[memoKey{def, ks}] = r
}
