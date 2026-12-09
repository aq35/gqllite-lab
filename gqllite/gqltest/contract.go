package gqltest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aq35/gqllite-lab/gqllite"
)

// ==== 取得元の契約テスト（issue #3）====
//
// SourceContract は、サービス由来の取得元（ItemSource・ListSource・Batch）とそのアダプターが守るべき安全性を、
// 公開の GraphQL の結果と I/O の記録だけで確かめる。アダプターの実装（メモリ・DB・外部 API）に依存しないので、
// 同じ契約を複数の実装に対して実行できる。
//
// 何を確かめるかは、宣言した項目（ポインタが nil の項目は実行しない）で選ぶ。アダプターに不要な能力を実装させない。
//
// 役割の分担:
//   - この補助が保証する: 認可の結果がテナント・主体をまたがない、一覧と単件と件数の認可が一致する、
//     ページの境界（大きさを変えても同じ並び、空のページ、最後のページ）、同条件のエイリアスの共有と異条件の非共有、
//     キーの重複の除去、分割の回数、キャンセル、部分取得の要求、スナップショットの共有・更新・指定版の取得不能
//   - 利用者が用意する: 業務仕様から書いた期待値（主体ごとに見えるべき ID とその並び。同順位の並びを含む）、
//     失敗を起こす手段、版を進める手段。2 つの実装の結果を比べるだけでは正しさの証明にならないので、
//     期待値は実装を動かして作らずに仕様から書くこと
//   - gqllite のエンジンが保証する（ここでは確かめない。gqllite のテスト）: 要求していないキー・Access の外の値を
//     返したときの破棄、取得していない部分を読んだときのエラー、部分の足りない結果を再利用しないこと
type SourceContract struct {
	// Engine は固定データを入れた新しい Engine を作る。各確認の前に呼ぶ（記録と状態を分ける）。
	Engine func(t *testing.T) *gqllite.Engine

	// List は一覧の取得元の確認。Item・Isolation の期待値にも使う。
	List *ListContract
	// Item は単件の取得元の確認。
	Item *ItemContract
	// Anonymous は主体が無いときの期待（ErrorCode が空なら、一覧が空でエラーが無いこと）。
	Anonymous *AnonymousContract
	// Split は 1 回の呼び出しのキーの上限と、超えたときの分割の確認。
	Split *SplitContract
	// Cancel は ctx のキャンセルを守ることの確認。
	Cancel bool
	// PartialFailure はキーごとの部分的な失敗の確認。
	PartialFailure *FailureContract
	// Parts は部分取得の要求（Fields）の確認。
	Parts *PartsContract
	// Snapshot はスナップショットの共有・更新・指定版の取得不能の確認。
	Snapshot *SnapshotContract
}

// Visible は主体 1 人と、その主体に見えるべき ID（並び順どおり）。
type Visible struct {
	Name      string
	Principal *gqllite.Principal
	IDs       []string
}

// ListContract は一覧の確認。
type ListContract struct {
	Source string // ListSource の名前（I/O の記録に使う）
	// Query は $first: Int と $after: String を受け取り、Path の位置の Connection で
	// totalCount・nodes { id }・pageInfo { hasNextPage endCursor } を選ぶクエリ。
	Query string
	Path  []string
	// Expect は主体ごとの期待値。テナント違い・担当外・権限なし・未知の主体を含めること。
	Expect []Visible
}

// ItemContract は単件の確認。
type ItemContract struct {
	Source string
	// Query は $id: ID! を受け取り、Path の位置で { id } を選ぶクエリ。
	Query string
	Path  []string
	// Unknown はどのテナントにも存在しない ID。
	Unknown string
}

// AnonymousContract は主体が無いときの期待。
type AnonymousContract struct {
	ErrorCode string // 期待するエラーのコード（空ならエラー無しで空の一覧）
}

// SplitContract は分割の確認。Query は Source に Keys 個の異なるキーを要求するクエリ。
type SplitContract struct {
	Source    string
	Query     string
	Principal *gqllite.Principal
	Keys      int
	MaxKeys   int
	Batch     bool // Source が Batch の名前なら true（ItemSource・ListSource なら false）
}

// FailureContract は部分的な失敗の確認。Inject で FailID の取得を失敗させ、Query（$ids は使わない）を実行すると、
// FailPath の位置だけがエラー（ErrorCode）になり、OKPaths の位置は値を持つこと。
type FailureContract struct {
	Inject    func(t *testing.T, eng *gqllite.Engine)
	Query     string
	Principal *gqllite.Principal
	FailPath  string  // "a.b.0.c" の形
	ErrorCode string  // 空なら問わない
	OKPaths   [][]any // 値が null でないこと
}

// PartsContract は部分取得の要求の確認。
type PartsContract struct {
	Source    string
	Principal *gqllite.Principal
	Cases     []PartsCase
}

// PartsCase はクエリと、取得元に伝わるべき部分（並べ替え済み）。
type PartsCase struct {
	Query  string
	Fields []string
}

// SnapshotContract はスナップショットの確認。
type SnapshotContract struct {
	Principal *gqllite.Principal
	// Query は同じ対象のスナップショットの版を複数の位置（エイリアス・別の階層）で選ぶクエリ。VersionPaths はその位置。
	Query        string
	VersionPaths [][]any
	// AdvanceDuring は取得の途中で版を進める（次に Engine で実行するリクエストの、最初の取得の直後に 1 回だけ）。
	AdvanceDuring func(t *testing.T)
	// Detail は版を指定して取る詳細の確認（nil なら行わない）。
	Detail *PinnedDetail
}

// PinnedDetail は版を指定した詳細の確認。
type PinnedDetail struct {
	// Query は版（VersionPath）と、その版の詳細の版（DetailVersionPath）を選ぶクエリ。
	Query             string
	VersionPath       []any
	DetailVersionPath []any
	DetailPath        string // 詳細の位置（"a.b" の形）。取得不能のときのエラーの path
	// DropPinned は、次のリクエストの取得の途中で、そのリクエストが読む版の詳細を取得できなくする。
	DropPinned      func(t *testing.T)
	UnavailableCode string
}

// Run は宣言した確認を実行する。
func (c SourceContract) Run(t *testing.T) {
	t.Helper()
	if c.List != nil {
		t.Run("list/visibility-order-count", c.listVisibility)
		t.Run("list/page-boundaries", c.listPages)
		t.Run("list/alias-sharing", c.listAliases)
	}
	if c.Item != nil {
		t.Run("item/cross-principal", c.itemCross)
		t.Run("item/missing-and-duplicate-keys", c.itemKeys)
	}
	if c.Anonymous != nil && c.List != nil {
		t.Run("anonymous", c.anonymous)
	}
	if c.Split != nil {
		t.Run("split", c.split)
	}
	if c.Cancel && c.List != nil {
		t.Run("cancel", c.cancel)
	}
	if c.PartialFailure != nil {
		t.Run("partial-failure", c.partialFailure)
	}
	if c.Parts != nil {
		t.Run("parts", c.parts)
	}
	if c.Snapshot != nil {
		t.Run("snapshot", c.snapshot)
	}
}

// ---- 一覧 ----

type connPage struct {
	Total    *int
	IDs      []string
	HasNext  bool
	End      *string
	Errors   []ResultError
	HasField bool
}

func (c SourceContract) page(t *testing.T, eng *gqllite.Engine, p *gqllite.Principal, first int, after *string) connPage {
	t.Helper()
	vars := map[string]any{"first": first}
	if after != nil {
		vars["after"] = *after
	}
	r := Do(t, eng, p, c.List.Query, vars)
	path := make([]any, len(c.List.Path))
	for i, s := range c.List.Path {
		path[i] = s
	}
	conn, _ := r.At(path...).(map[string]any)
	out := connPage{Errors: r.Errors, HasField: conn != nil}
	if conn == nil {
		return out
	}
	if n, ok := conn["totalCount"].(float64); ok {
		v := int(n)
		out.Total = &v
	}
	for _, n := range asList(conn["nodes"]) {
		if m, ok := n.(map[string]any); ok {
			out.IDs = append(out.IDs, fmt.Sprint(m["id"]))
		}
	}
	if pi, ok := conn["pageInfo"].(map[string]any); ok {
		out.HasNext, _ = pi["hasNextPage"].(bool)
		if s, ok := pi["endCursor"].(string); ok {
			out.End = &s
		}
	}
	return out
}

func asList(v any) []any { l, _ := v.([]any); return l }

// walkPages は first 件ずつ最後までたどる。
func (c SourceContract) walkPages(t *testing.T, eng *gqllite.Engine, p *gqllite.Principal, first int) ([]string, []connPage) {
	t.Helper()
	var ids []string
	var pages []connPage
	var after *string
	for i := 0; i < 1000; i++ {
		pg := c.page(t, eng, p, first, after)
		pages = append(pages, pg)
		if len(pg.Errors) > 0 {
			t.Fatalf("first=%d: errors %v", first, pg.Errors)
		}
		ids = append(ids, pg.IDs...)
		if !pg.HasNext {
			break
		}
		if pg.End == nil {
			t.Fatalf("first=%d: hasNextPage without endCursor", first)
		}
		after = pg.End
	}
	return ids, pages
}

func (c SourceContract) listVisibility(t *testing.T) {
	eng := c.Engine(t)
	for _, v := range c.List.Expect {
		t.Run(v.Name, func(t *testing.T) {
			n := max(len(v.IDs), 1)
			pg := c.page(t, eng, v.Principal, n, nil)
			if len(pg.Errors) > 0 {
				t.Fatalf("errors: %v", pg.Errors)
			}
			if !pg.HasField && len(v.IDs) == 0 {
				return // 一覧の親そのものが見えない（null）
			}
			if !slices.Equal(pg.IDs, v.IDs) && !(len(pg.IDs) == 0 && len(v.IDs) == 0) {
				t.Errorf("ids = %v, want %v", pg.IDs, v.IDs)
			}
			// 件数と一覧に同じ認可が適用されている
			if pg.Total == nil || *pg.Total != len(v.IDs) {
				t.Errorf("totalCount = %v, want %d", pg.Total, len(v.IDs))
			}
			if pg.HasNext {
				t.Errorf("hasNextPage on a page that holds everything")
			}
		})
	}
}

func (c SourceContract) listPages(t *testing.T) {
	eng := c.Engine(t)
	for _, v := range c.List.Expect {
		t.Run(v.Name, func(t *testing.T) {
			if len(v.IDs) == 0 {
				if pg := c.page(t, eng, v.Principal, 1, nil); len(pg.IDs) > 0 || pg.HasNext || len(pg.Errors) > 0 {
					t.Errorf("empty: ids=%v hasNext=%v errors=%v", pg.IDs, pg.HasNext, pg.Errors)
				}
				return
			}
			sizes := []int{1, 2, 3, len(v.IDs), len(v.IDs) + 1}
			for _, first := range sizes {
				if first <= 0 {
					continue
				}
				ids, pages := c.walkPages(t, eng, v.Principal, first)
				if !slices.Equal(ids, v.IDs) && !(len(ids) == 0 && len(v.IDs) == 0) {
					t.Errorf("first=%d: ids = %v, want %v (order, ties and boundaries must not depend on the page size)", first, ids, v.IDs)
				}
				for i, pg := range pages {
					if len(pg.IDs) > first {
						t.Errorf("first=%d: page %d has %d items", first, i, len(pg.IDs))
					}
					if pg.Total == nil || *pg.Total != len(v.IDs) {
						t.Errorf("first=%d: page %d totalCount = %v, want %d", first, i, pg.Total, len(v.IDs))
					}
				}
				// 最後の要素のカーソルの後ろは空のページ
				last := pages[len(pages)-1]
				if last.End != nil {
					empty := c.page(t, eng, v.Principal, first, last.End)
					if len(empty.IDs) != 0 || empty.HasNext || len(empty.Errors) > 0 {
						t.Errorf("first=%d: after the last cursor: ids=%v hasNext=%v errors=%v", first, empty.IDs, empty.HasNext, empty.Errors)
					}
				}
			}
			// first: 0 は空のページ（件数は変わらない）
			zero := c.page(t, eng, v.Principal, 0, nil)
			if len(zero.IDs) != 0 || len(zero.Errors) > 0 || zero.Total == nil || *zero.Total != len(v.IDs) {
				t.Errorf("first=0: ids=%v total=%v errors=%v", zero.IDs, zero.Total, zero.Errors)
			}
		})
	}
}

// aliased は Path の先頭のフィールドに 2 つのエイリアスを付けたクエリを作る（$first を a と b で別にできる）。
func aliased(query, field string) string {
	i := strings.Index(query, field)
	j := strings.LastIndex(query, "}")
	if i < 0 || j < 0 {
		return ""
	}
	body := query[i:j]
	head := query[:strings.Index(query, "{")+1]
	b := strings.Replace(body, "$first", "$firstB", 1)
	head = strings.Replace(head, "$first: Int", "$first: Int, $firstB: Int", 1)
	return head + " a: " + body + " b: " + b + "}"
}

func (c SourceContract) listAliases(t *testing.T) {
	if len(c.List.Path) != 1 {
		t.Skip("alias sharing is checked for a root list only")
	}
	q := aliased(c.List.Query, c.List.Path[0])
	if q == "" {
		t.Skip("cannot build the aliased query")
	}
	v := c.List.Expect[0]
	eng := c.Engine(t)
	rec := Record(eng)
	r := Do(t, eng, v.Principal, q, map[string]any{"first": 2, "firstB": 2})
	if len(r.Errors) > 0 {
		t.Fatalf("errors: %s", r.Raw)
	}
	if n := rec.SourceCount(c.List.Source); n != 1 {
		t.Errorf("same arguments on two aliases: %d calls, want 1 (shared)", n)
	}
	rec.Reset()
	r = Do(t, eng, v.Principal, q, map[string]any{"first": 1, "firstB": 2})
	if len(r.Errors) > 0 {
		t.Fatalf("errors: %s", r.Raw)
	}
	if n := rec.SourceCount(c.List.Source); n != 2 {
		t.Errorf("different arguments on two aliases: %d calls, want 2 (not shared)", n)
	}
	a, _ := r.At("a").(map[string]any)
	b, _ := r.At("b").(map[string]any)
	if len(asList(a["nodes"])) > 1 || (len(v.IDs) >= 2 && len(asList(b["nodes"])) != 2) {
		t.Errorf("aliases mixed their arguments: %s", r.Raw)
	}
}

// ---- 単件 ----

func (c SourceContract) item(t *testing.T, eng *gqllite.Engine, p *gqllite.Principal, id string) (*string, []ResultError) {
	t.Helper()
	r := Do(t, eng, p, c.Item.Query, map[string]any{"id": id})
	path := make([]any, len(c.Item.Path))
	for i, s := range c.Item.Path {
		path[i] = s
	}
	m, _ := r.At(path...).(map[string]any)
	if m == nil {
		return nil, r.Errors
	}
	s := fmt.Sprint(m["id"])
	return &s, r.Errors
}

func (c SourceContract) itemCross(t *testing.T) {
	if c.List == nil {
		t.Skip("needs List.Expect")
	}
	eng := c.Engine(t)
	all := map[string]bool{}
	for _, v := range c.List.Expect {
		for _, id := range v.IDs {
			all[id] = true
		}
	}
	for _, v := range c.List.Expect {
		t.Run(v.Name, func(t *testing.T) {
			for id := range all {
				got, errs := c.item(t, eng, v.Principal, id)
				visible := slices.Contains(v.IDs, id)
				if len(errs) > 0 {
					t.Errorf("%s: errors %v (a resource that is not visible must be null without an error)", id, errs)
				}
				switch {
				case visible && (got == nil || *got != id):
					t.Errorf("%s: visible in the list but the item is %v", id, got)
				case !visible && got != nil:
					t.Errorf("%s: not visible in the list but the item was returned", id)
				}
			}
		})
	}
}

func (c SourceContract) itemKeys(t *testing.T) {
	if c.List == nil || len(c.List.Expect) == 0 || len(c.List.Expect[0].IDs) == 0 {
		t.Skip("needs a principal with a visible resource")
	}
	v := c.List.Expect[0]
	eng := c.Engine(t)
	rec := Record(eng)
	got, errs := c.item(t, eng, v.Principal, c.Item.Unknown)
	if got != nil || len(errs) > 0 {
		t.Errorf("unknown id: %v %v (want null without an error)", got, errs)
	}
	// 同じキーを 2 つの位置で要求しても、取得元には 1 回・1 キー
	if len(c.Item.Path) == 1 {
		q := c.Item.Query
		field := c.Item.Path[0]
		i := strings.Index(q, field)
		j := strings.LastIndex(q, "}")
		if i >= 0 && j > i {
			body := q[i:j]
			q2 := q[:i] + "a: " + body + " b: " + body + "}"
			rec.Reset()
			r := Do(t, eng, v.Principal, q2, map[string]any{"id": v.IDs[0]})
			if len(r.Errors) > 0 {
				t.Fatalf("errors: %s", r.Raw)
			}
			if n, k := rec.SourceCount(c.Item.Source), rec.SourceKeys(c.Item.Source); n != 1 || k != 1 {
				t.Errorf("duplicate key: %d calls with %d keys, want 1 call with 1 key", n, k)
			}
		}
	}
}

func (c SourceContract) anonymous(t *testing.T) {
	eng := c.Engine(t)
	pg := c.page(t, eng, nil, 10, nil)
	if c.Anonymous.ErrorCode == "" {
		if len(pg.Errors) > 0 || len(pg.IDs) > 0 {
			t.Errorf("anonymous: ids=%v errors=%v", pg.IDs, pg.Errors)
		}
		return
	}
	if len(pg.IDs) > 0 {
		t.Errorf("anonymous saw %v", pg.IDs)
	}
	found := false
	for _, e := range pg.Errors {
		found = found || e.Code() == c.Anonymous.ErrorCode
	}
	if !found {
		t.Errorf("anonymous: want %s, got %v", c.Anonymous.ErrorCode, pg.Errors)
	}
}

// ---- 分割 ----

func (c SourceContract) split(t *testing.T) {
	s := c.Split
	eng := c.Engine(t)
	rec := Record(eng)
	r := Do(t, eng, s.Principal, s.Query, nil)
	if len(r.Errors) > 0 {
		t.Fatalf("errors: %s", r.Raw)
	}
	want := int(math.Ceil(float64(s.Keys) / float64(s.MaxKeys)))
	calls, keys, maxSeen := 0, 0, 0
	if s.Batch {
		for _, b := range rec.Batches() {
			if b.Name == s.Source {
				calls++
				keys += len(b.Keys)
				maxSeen = max(maxSeen, len(b.Keys))
			}
		}
	} else {
		for _, f := range rec.Fetches() {
			if f.Op == "source" && f.Table == s.Source {
				calls++
				keys += len(f.Keys)
				maxSeen = max(maxSeen, len(f.Keys))
			}
		}
	}
	if calls != want || keys != s.Keys || maxSeen > s.MaxKeys {
		t.Errorf("%d keys with max %d: %d calls, %d keys, largest call %d; want %d calls", s.Keys, s.MaxKeys, calls, keys, maxSeen, want)
	}
}

// ---- キャンセル ----

func (c SourceContract) cancel(t *testing.T) {
	eng := c.Engine(t)
	v := c.List.Expect[0]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan *gqllite.Response, 1)
	go func() {
		done <- eng.Execute(ctx, v.Principal, gqllite.Request{Query: c.List.Query, Variables: map[string]any{"first": 10}})
	}()
	select {
	case resp := <-done:
		raw, _ := json.Marshal(resp)
		if len(resp.Errors) == 0 {
			t.Errorf("a canceled request returned without errors: %s", raw)
		}
		for _, id := range v.IDs {
			if strings.Contains(string(raw), `"`+id+`"`) {
				t.Errorf("a canceled request returned data: %s", raw)
				break
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled request did not return")
	}
}

// ---- 部分的な失敗 ----

func (c SourceContract) partialFailure(t *testing.T) {
	f := c.PartialFailure
	eng := c.Engine(t)
	f.Inject(t, eng)
	r := Do(t, eng, f.Principal, f.Query, nil)
	var hit bool
	for _, e := range r.Errors {
		if e.PathString() == f.FailPath {
			hit = true
			if f.ErrorCode != "" && e.Code() != f.ErrorCode {
				t.Errorf("code = %s, want %s", e.Code(), f.ErrorCode)
			}
		} else {
			t.Errorf("unexpected error at %s: %s", e.PathString(), e.Message)
		}
	}
	if !hit {
		t.Errorf("no error at %s: %s", f.FailPath, r.Raw)
	}
	for _, p := range f.OKPaths {
		if r.At(p...) == nil {
			t.Errorf("%v is null; other keys must not fail with one key", p)
		}
	}
}

// ---- 部分取得 ----

func (c SourceContract) parts(t *testing.T) {
	eng := c.Engine(t)
	rec := Record(eng)
	for _, pc := range c.Parts.Cases {
		rec.Reset()
		r := Do(t, eng, c.Parts.Principal, pc.Query, nil)
		if len(r.Errors) > 0 {
			t.Errorf("%s: errors %s", pc.Query, r.Raw)
			continue
		}
		calls := rec.SourceFields(c.Parts.Source)
		if len(calls) == 0 {
			t.Errorf("%s: %s was not called", pc.Query, c.Parts.Source)
		}
		for _, got := range calls {
			if !slices.Equal(got, pc.Fields) && !(len(got) == 0 && len(pc.Fields) == 0) {
				t.Errorf("%s: fields = %v, want %v", pc.Query, got, pc.Fields)
			}
		}
	}
}

// ---- スナップショット ----

func num(v any) (float64, bool) { f, ok := v.(float64); return f, ok }

func (c SourceContract) snapshot(t *testing.T) {
	s := c.Snapshot
	t.Run("shared-within-request", func(t *testing.T) {
		eng := c.Engine(t)
		s.AdvanceDuring(t)
		r := Do(t, eng, s.Principal, s.Query, nil)
		if len(r.Errors) > 0 {
			t.Fatalf("errors: %s", r.Raw)
		}
		var first float64
		for i, p := range s.VersionPaths {
			v, ok := num(r.At(p...))
			if !ok {
				t.Fatalf("no version at %v: %s", p, r.Raw)
			}
			if i == 0 {
				first = v
			} else if v != first {
				t.Errorf("version at %v is %v, want %v (one version per request)", p, v, first)
			}
		}
		// 次のリクエストは進んだ版を見る
		r2 := Do(t, eng, s.Principal, s.Query, nil)
		v2, _ := num(r2.At(s.VersionPaths[0]...))
		if v2 <= first {
			t.Errorf("next request saw version %v, want > %v", v2, first)
		}
	})
	if d := s.Detail; d != nil {
		t.Run("detail-pinned-to-version", func(t *testing.T) {
			eng := c.Engine(t)
			s.AdvanceDuring(t)
			r := Do(t, eng, s.Principal, d.Query, nil)
			if len(r.Errors) > 0 {
				t.Fatalf("errors: %s", r.Raw)
			}
			v, _ := num(r.At(d.VersionPath...))
			dv, _ := num(r.At(d.DetailVersionPath...))
			if v == 0 || v != dv {
				t.Errorf("detail version %v != snapshot version %v", dv, v)
			}
		})
		t.Run("detail-version-unavailable", func(t *testing.T) {
			eng := c.Engine(t)
			d.DropPinned(t)
			r := Do(t, eng, s.Principal, d.Query, nil)
			if r.At(d.DetailVersionPath...) != nil {
				t.Errorf("an unavailable version was replaced: %s", r.Raw)
			}
			ok := false
			for _, e := range r.Errors {
				ok = ok || (e.PathString() == d.DetailPath && e.Code() == d.UnavailableCode)
			}
			if !ok {
				t.Errorf("want %s at %s: %s", d.UnavailableCode, d.DetailPath, r.Raw)
			}
		})
	}
}
