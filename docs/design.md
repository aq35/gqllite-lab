# gqllite 設計書

> Query 専用・gqlgen 非依存の GraphQL 実行エンジン（Go / MySQL 8.0）
> 公開スキーマは純粋な API 契約。フィールドの依存関係（DAG）から不変の取得計画を組み立て、必要最小限の I/O と純粋な業務処理を実行する。

| 項目 | 内容 |
|---|---|
| ステータス | Draft v0.3。v0.1〜v0.3 の機能と Vue 製 Playground を実装済み（§18 の実装メモ） |
| 対象 | Go 1.25+ / MySQL 8.0・PostgreSQL 13+ / sqlx |
| 最終更新 | 2026-12-08 |

### 改訂履歴

| 版 | 内容 |
|---|---|
| v0.1 | スキーマにディレクティブ（`@table` `@dbColumn` `@batchLoader` `@requires` など）を埋め込む方式。PR #1 のプロトタイプ（`internal/gqllite`）はこの方式で実装されている |
| **v0.2** | **方式を転換**。公開スキーマにはマッピングを書かない。マッピング・依存・計算・バッチは Go コードで宣言的に登録する。業務処理は値だけを受け取る純粋関数にする。取得計画とレスポンス計画を分離する。v0.1 の ADR-2 / ADR-6 / ADR-7 と §5（ディレクティブ仕様）・§6（ジェネレータ）は廃止（§2 で明示） |
| v0.3 | 方式は v0.2 のまま機能を追加: Union / Interface（`OneOf`）、フィルタ・並び順の引数、Go の値を取得元とするオブジェクト型（`BindSource`）、コスト分析、Persisted Query、OpenTelemetry、PostgreSQL、JWT 認証、計画のキャッシュ、要約エラー（R4）、null になる行の子の取得の省略（R5）。詳細は §18 の v0.3 の実装メモ |

---

## 目次

0. [概要・ゴール・非ゴール](#0-概要ゴール非ゴール)
1. [設計原則](#1-設計原則)
2. [設計判断（ADR）](#2-設計判断adr)
3. [レイヤー構成と依存方向](#3-レイヤー構成と依存方向)
4. [公開スキーマ（契約）](#4-公開スキーマ契約)
5. [Go による宣言的登録 API](#5-go-による宣言的登録-api)
6. [依存データと部分取得の安全性](#6-依存データと部分取得の安全性)
7. [取得計画（FetchPlan）とレスポンス計画（ResponsePlan）](#7-取得計画fetchplanとレスポンス計画responseplan)
8. [バッチ実行](#8-バッチ実行)
9. [SQL リポジトリ（sqlrepo）](#9-sql-リポジトリsqlrepo)
10. [認可](#10-認可)
11. [エラーと null 伝播](#11-エラーと-null-伝播)
12. [具体例：Carrier](#12-具体例carrier)
13. [変更影響シナリオ](#13-変更影響シナリオ)
14. [保証の分類](#14-保証の分類)
15. [未対応の機能と拒否する条件](#15-未対応の機能と拒否する条件)
16. [負荷制限・HTTP・Introspection・Playground・Config](#16-負荷制限httpintrospectionplaygroundconfig)
17. [テスト方針](#17-テスト方針)
18. [ロードマップ](#18-ロードマップ)
19. [自己レビューと未解決事項](#19-自己レビューと未解決事項)

---

## 0. 概要・ゴール・非ゴール

### 0.1 目的

読み取り専用の API（BFF・管理画面・ダッシュボード）を、次の性質を保ったまま提供する。

- **契約と実装の分離**: 公開スキーマ・業務ロジック・DB マッピング・マイグレーションを、互いに影響させずに変更できる
- **N+1 が構造的に起きない**: I/O の回数は、データ件数ではなくクエリの形で決まる
- **部分取得による誤判定が起きない**: 業務ロジックは、宣言した入力値だけを受け取る
- **行スコープ（テナント）の付け忘れが起きない**: 自動 SQL は、スコープが無いと組み立てられない

gqllite の中心は「フィールドの依存関係を解決し、必要なデータ取得と業務処理を実行する仕組み」である。自動 SQL 生成は、その仕組みに接続する**標準の取得方法の 1 つ**にすぎない。

### 0.2 ゴール

| # | ゴール | 測定可能な基準 |
|---|---|---|
| G1 | 公開スキーマが純粋な契約である | `.graphqls` に gqllite 独自のディレクティブが 1 つも無い |
| G2 | 層ごとに独立して変更できる | §13 の 4 シナリオで、修正箇所が想定した層に閉じる |
| G3 | N+1 なし | 1 リクエストの I/O 回数 ≤ Σ(階層ごとの「取得ソース数 × 依存の段数」)。件数を変えても I/O 回数が変わらないことをテストで確認する |
| G4 | 部分取得の安全性 | 業務関数は部分的に埋まった構造体を受け取らない。宣言していない入力は、コンパイル時（`DeriveN`）か実行時（`Row[T]`）に必ず拒否される |
| G5 | 行スコープの強制 | 自動 SQL は、lookup・一覧・リレーション・COUNT・ページングのすべてに `tenant_id = ?` が入る。スコープが無ければ I/O を 1 回も行わない |
| G6 | 本番で安全な既定値 | Introspection・Playground・詳細エラーは既定で OFF |

### 0.3 非ゴール

- Mutation / Subscription / Federation
- DDL の実行、マイグレーションの管理（形式・履歴に一切依存しない）
- 業務条件を書くための独自の式言語・ディレクティブ
- 任意の Go コードや直接 SQL の安全性の保証（§10.4）
- `@defer` / `@stream`

---

## 1. 設計原則

| # | 原則 | 帰結 |
|---|---|---|
| P1 | **公開スキーマは契約** | `.graphqls` には型・フィールド・引数・Null 許容性・説明・`@deprecated` だけを書く。DB 名・依存関係・権限を書かない |
| P2 | **登録は Go コードで、型付きで** | マッピング・依存・計算・バッチ・権限は Go の登録 API で宣言する。スキーマとの対応（フィールド名・型）は起動時に検証し、同じ情報を二箇所に必ず書く形にはしない |
| P3 | **業務ロジックは値を受け取る純粋関数** | `func CanDispatch(status Status, battery int) bool` のように書く。gqllite も DB も import しない。部分的に埋まった `*Carrier` は渡さない |
| P4 | **I/O 層は GraphQL を知らない** | SQL リポジトリは「テーブル・列のリスト・条件・スコープ」で行を引くだけ。外部サービスは「キーの集合 → 結果の map」を返すだけ |
| P5 | **計画は不変、実行状態は分離** | 1 リクエストにつき不変の FetchPlan / ResponsePlan を作り、実行時の値は別の ExecState に置く。I/O は「要求の登録 → 一括実行 → 結果の補完」の順で、明示的に進める |
| P6 | **最小の抽象** | 新しい概念は §12 の具体例を安全に実現するのに必要なものだけにする：`Value[T,V]`（列・計算・バッチ取得の共通表現）、`Table[T]`、`Object[T]`（スキーマ型との対応）、リレーション、`Row[T]` |

---

## 2. 設計判断（ADR）

v0.1 からの変更点を含めて、すべての判断をここにまとめる。「廃止」は v0.2 では採用しないもの。

| ID | 状態 | 判断 | 理由 |
|---|---|---|---|
| ADR-1 | **維持（改訂）** | 階層ごとの幅優先実行。各階層で「要求の登録 → 一括実行 → 結果の補完」を明示的に回す。タイマーも goroutine の待機状態の監視（v0.1 §7.3 の「アイドル検知」）も使わない | 決定的でテストしやすい。業務コードからローダーを動的に呼ばせないので、待機状態を検知する必要がない |
| ADR-2 | **廃止 → ADR-9 で置換** | ~~生成設定はスキーマのディレクティブと CLI フラグのみ~~ | ディレクティブを使うと公開契約に DB の都合が混ざり、introspection からの漏洩対策も必要になる |
| ADR-3 | 維持 | パースと検証は `vektah/gqlparser/v2` | 仕様に準拠した実装を流用する |
| ADR-4 | **改訂** | コード生成は**任意の拡張**（v0.2 以降）。リゾルバの雛形は生成しない。登録コードは人が書く | 生成なしでも、`DeriveN` の型パラメータでコンパイル時の安全性を得られる（§6.2） |
| ADR-5 | **改訂** | 分割は「公開スキーマ / Go 登録 / 業務ロジック / I/O（リポジトリ・サービス）/ Config」 | §3 |
| ADR-6 | **廃止** | ~~`go/parser` で `@goModel` の参照先を解析~~ | 起動時に `db` タグをリフレクションで読む方式に置き換える（§6.4） |
| ADR-7 | **廃止** | ~~内部ディレクティブを introspection から除外~~ | 内部ディレクティブそのものが無くなった。実行エンジンが対応していない `@defer` だけを隠す |
| ADR-8 | 維持（移動） | フィールド認可（ロール制限）を付けられるのは Nullable なフィールドだけ。起動時に検証する | 拒否時の null が親に伝播して、親ごと消える事故を防ぐ |
| ADR-9 | **新規** | マッピング・依存・計算・バッチ・フィールド認可は **Go の宣言的登録 API** で行う。スキーマへの内部ディレクティブの埋め込みは原則として行わない | P1・P2。型付きの Go コードなら、コンパイラと IDE の補完が効く |
| ADR-10 | **新規** | 業務ロジックは値だけを受け取る純粋関数。DB テーブルの構造体（部分取得されたもの）を業務ロジックに渡すことを禁止する | ゼロ値による誤判定（未取得の `Battery` が 0 に見える）を防ぐ |
| ADR-11 | **新規** | DB の列名はドメイン構造体の `db` タグを**唯一の情報源**とする。起動時に許可リスト（ホワイトリスト）を作り、SQL に使える列をそこに限定する | 列名を二重に管理しない。識別子の注入を防ぐ |
| ADR-12 | **新規** | SQL リポジトリ（`gqllite/sqlrepo`）は sqlx だけに依存し、gqllite 本体・GraphQL の概念を import しない | P4。リポジトリを GraphQL 以外からも使える |
| ADR-13 | **新規** | 取得計画（FetchPlan）とレスポンス計画（ResponsePlan）を分ける。計画は不変、実行状態（ExecState）は別。レスポンスは全階層の取得が終わってから組み立てる | 取得の共有と、エイリアス・path・null 伝播の独立性を両立する（§7） |
| ADR-14 | **新規** | 行スコープの値は、有効なスコープが無いと SQL の仕様（QuerySpec）を作れない型で渡す。スコープが異なる要求はバッチを共有しない | G5 |
| ADR-15 | **新規** | カスタム取得は `func(ctx, BatchRequest[K]) (BatchResult[K,V], error)` の一括 API に限る。単一対象の処理は v0.1 では提供しない | 保証範囲を単純にする（§8.7） |
| ADR-16 | **新規（v0.1 の記述を訂正）** | v0.1 の対象 DB は **MySQL 8.0 のみ**。v0.1 設計書の「PostgreSQL が第一対象」は撤回する | 実際の運用先とプロトタイプに合わせる |

---

## 3. レイヤー構成と依存方向

### 3.1 パッケージと import の規則

```
アプリケーション側                                     gqllite 側
──────────────────────────────────                 ─────────────────────────────
schema/*.graphqls   公開スキーマ（契約）
                                                    gqllite/scope     Tenant 型のみ（依存なし）
domain/             構造体（db タグ）+ 純粋関数          gqllite/sqlrepo   sqlx + scope（GraphQL を知らない）
  └ import: 標準ライブラリのみ                          gqllite           実行エンジン（gqlparser, sqlrepo, scope）
eta/ telemetry/     外部サービスのクライアント            gqllite/gqltest   テスト用ヘルパ
  └ import: 標準ライブラリ, HTTP クライアント
graph/              登録コード（唯一の接着層）
  └ import: gqllite, domain, eta, ...
cmd/server/         起動処理
```

| パッケージ | 知っていること | 知らないこと（import 禁止） |
|---|---|---|
| `domain` | 業務上の型と規則、`db` タグ | gqllite, sqlx, GraphQL |
| `eta` などのサービスクライアント | 外部 API | gqllite, GraphQL |
| `gqllite/sqlrepo` | テーブル名・列名・条件・スコープ、MySQL 8.0 の SQL | GraphQL, gqllite 本体, ドメイン型 |
| `gqllite` | スキーマ、登録、計画、実行 | DDL、マイグレーション |
| `graph` | 上記すべての対応関係 | — |

`domain` と `sqlrepo` が gqllite 本体を import しないことは、CI で `go list -deps` を使って検査する（§17）。

### 3.2 誰が何を所有するか

| 情報 | 唯一の置き場所 | 参照する側 |
|---|---|---|
| 公開フィールド名・型・Null 許容性・引数 | `.graphqls` | 登録コード（名前の文字列だけ。型は起動時に照合） |
| DB の列名 | `domain` の構造体の `db` タグ | `Col` トークン（Go のフィールドを経由して参照） |
| テーブル名・主キー・スコープ列 | 登録コード（`NewTable`） | sqlrepo |
| 計算・業務ルール | `domain` の純粋関数 | 登録コード（`DeriveN`） |
| 依存関係 | 登録コード（`DeriveN` / `Batch` の引数） | 計画器 |
| 閾値・環境差分 | Config | 実行エンジン |
| DB の構造 | マイグレーションツール（gqllite の外） | — |

---

## 4. 公開スキーマ（契約）

- 書くもの: `type Query`, Object, Enum, Scalar, Input, 説明文、`@deprecated`、Connection 型
- 書かないもの: テーブル名・列名・依存関係・権限・ローダー名（gqllite 独自のディレクティブは**定義しない**）
- Connection 型（`XxxConnection` / `XxxEdge` / `PageInfo`）は**手書きする**。v0.1 の「`@paginate` から自動生成」は廃止する（公開契約を、生成された型ではなく人が書いた形で固定するため）
- `Mutation` / `Subscription` があれば起動時にエラー

説明文には DB の列名や内部サービス名を書かない（introspection で公開されるため。PR #1 のテストで実際に見つかった漏洩）。

---

## 5. Go による宣言的登録 API

### 5.1 中心となる概念は `Value[T, V]`

`Value[T, V]` は「型 `T` のオブジェクト 1 件につき、型 `V` の値が 1 つ決まる」ことを表す。取得方法の違い（列・計算・外部取得）を同じ型で扱うのが要点で、これにより取得方法を差し替えても、それを使う計算や公開フィールドに影響が出ない（§13 シナリオ 4）。

| 作り方 | 意味 | 解決方法のパターン |
|---|---|---|
| `Col(sel)` | DB の列 | ① DB の値をそのまま返す |
| `Derive1..4(inputs..., fn)` / `Derive1E..4E` | 純粋関数による計算（E 版は error も返せる） | ② 複数の値から計算、③ 業務ルールで判定 |
| `DeriveRow(requires, fn)` | 入力が 5 個以上の計算（実行時に検査） | ②③ |
| `Batch(name, key, fn)` | 外部サービス・集計 SQL などの一括取得 | ④ 外部 API・複数テーブルの集計 |
| `Must(v)` | `Maybe[V]`（結果が無いことがある値）を、無ければエラーにする | ④ の結果を ②③ の入力にするとき |

公開フィールドとの結び付けは `Object[T].Field(name, value)` で行う。**値（Value）と公開フィールドは別のもの**で、1 つの値を複数のフィールドに公開することも（名前変更の移行期間など）、公開せずに計算の入力にだけ使うこともできる。

### 5.2 API の骨格（v0.1）

```go
package gqllite

// ---- 値 ----
type Value[T, V any] interface{ Bindable[T]; /* 非公開メソッド */ }

type Column[T, V any] struct{ /* 列名（db タグから解決）、変換関数 */ }

// Col は構造体フィールドのセレクタから列トークンを作る。列名は db タグから読む。
// 例: Col(func(c *domain.Carrier) *int { return &c.Battery })
func Col[T, V any](sel func(*T) *V) Column[T, V]

func Derive1[T, A, R any](a Value[T, A], fn func(A) R) Value[T, R]
func Derive2[T, A, B, R any](a Value[T, A], b Value[T, B], fn func(A, B) R) Value[T, R]
func Derive3[T, A, B, C, R any](a Value[T, A], b Value[T, B], c Value[T, C], fn func(A, B, C) R) Value[T, R]
func Derive4[...]
func Derive2E[T, A, B, R any](a Value[T, A], b Value[T, B], fn func(A, B) (R, error)) Value[T, R] // 1E〜4E も同様

func DeriveRow[T, R any](requires []Input[T], fn func(Row[T]) (R, error)) Value[T, R]
func Get[T, V any](r Row[T], v Value[T, V]) (V, error) // 宣言していない入力ならエラー

type Maybe[V any] struct{ Val V; OK bool }

func Batch[T any, K comparable, V any](
    name string, key Value[T, K],
    fn func(ctx context.Context, req BatchRequest[K]) (BatchResult[K, V], error),
    opts ...BatchOption, // Timeout(d), MaxKeys(n)
) Value[T, Maybe[V]]

func Must[T, V any](v Value[T, Maybe[V]]) Value[T, V] // 結果が無ければ NOT_FOUND エラー

// ---- テーブルとオブジェクト ----
func NewTable[T any, K comparable](r *Registry, name string, pk Column[T, K], scope Column[T, string]) *Table[T]
func Bind[T any](r *Registry, graphqlType string, t *Table[T]) *Object[T]
func (o *Object[T]) Field(name string, v Bindable[T], opts ...FieldOption)

// ---- リレーション（オブジェクトを返すフィールド）----
func BelongsTo[T, C any, K comparable](fk Value[T, K], child *Table[C], key Column[C, K]) Bindable[T]
func BelongsToOpt[T, C any, K comparable](fk Value[T, *K], child *Table[C], key Column[C, K]) Bindable[T]
func HasMany[T, C any, K comparable](parentKey Value[T, K], child *Table[C], fk Column[C, K], opts ...ListOption) Bindable[T]

// ---- Query 直下 ----
func (r *Registry) Query() *Root
func Lookup[T any, K comparable](t *Table[T], key Column[T, K], arg string) RootBindable
func List[T any](t *Table[T], opts ...ListOption) RootBindable

// ListOption: OrderBy(col.Desc(), ...), MaxFirst(n), DefaultFirst(n)
// FieldOption: RequireRole("ADMIN")
```

Go のメソッドは型パラメータを持てないため、型を変換する操作（`DeriveN`・`Batch`・リレーション）はトップレベルの関数にしている。`Object[T].Field` が受け取るのは `Bindable[T]` なので、**別のテーブル型の値を誤って結び付けるとコンパイルエラー**になる。

### 5.3 解決方法の 4 パターンと登録例

```go
// ① DB の値
c.Field("name", carrierName)

// ② 複数の値から計算（純粋関数）
c.Field("displayName", gqllite.Derive2(carrierName, carrierCode, domain.DisplayName))

// ③ 業務ルールで判定（純粋関数）
c.Field("canDispatch", gqllite.Derive2(carrierStatus, carrierBattery, domain.CanDispatch))

// ④ 外部サービスから一括取得
c.Field("estimatedArrival", gqllite.Batch("eta.Estimate", etaQuery, etaAdapter(etaClient)))
```

複数テーブルの集計（例: 直近 30 日の飛行回数）も ④ として扱う。集計 SQL はアプリ側のリポジトリに書き、`Batch` の関数から呼ぶ。この場合、行スコープを守るのは利用者の責任になる（§10.4）。

### 5.4 ディレクティブ方式との使い分け

| 方式 | v0.2 の扱い | 理由 |
|---|---|---|
| Go 登録 | **唯一の方式** | 型検査、IDE 補完、リファクタリングが効く。公開契約を汚さない |
| スキーマのディレクティブ | **使わない**（標準の `@deprecated` / `@specifiedBy` のみ） | 公開契約に DB の都合が混ざる。式言語を作らない方針（§0.3）にも反する |

**二重管理の回避**: スキーマと Go の両方に書くのは「フィールド名の文字列」だけで、型・Null 許容性・引数は Go 側に書かない（起動時にスキーマと照合する）。フィールド名の文字列のずれは起動時に検出する（§14）。v0.2 では、スキーマからフィールド名の定数を生成し、名前のずれもコンパイル時に検出できるようにする予定（§18）。

---

## 6. 依存データと部分取得の安全性

### 6.1 原則

- 部分取得された `domain.Carrier` を業務ロジックに渡さない。gqllite は内部で `map[列名]値` を持つだけで、ドメイン構造体を実体化しない
- 計算に必要な入力は、`DeriveN` の引数か `DeriveRow` の `requires` で宣言する。宣言から **SELECT する列**と**計算の順序**が決まる
- クライアントが `status` や `battery` を選択していなくても、`canDispatch` が選択されていれば取得する。`canDispatch` 自体は DB の列として扱わない

### 6.2 コンパイル時の安全性：`DeriveN`（v0.1）

`Derive2(carrierStatus, carrierBattery, domain.CanDispatch)` の型は次のように決まる。

```
carrierStatus  : Column[Carrier, domain.Status]
carrierBattery : Column[Carrier, int]
CanDispatch    : func(domain.Status, int) bool
→ Value[Carrier, bool]
```

- 業務関数は**宣言した値しか引数として受け取れない**ので、未宣言の入力に触れる手段が無い（コンパイル時に保証）
- 入力の型や順序が合わなければコンパイルエラー
- 入力を追加すると関数のシグネチャが変わるので、登録コードの修正漏れはコンパイルエラーになる

コード生成なしで v0.1 からコンパイル時の安全性が得られることが、`DeriveN` を中心に据える理由である。引数は 4 個まで用意する。

### 6.3 実行時の安全性：`Row[T]`（v0.1）

入力が 5 個以上ある場合や、入力が条件によって変わる場合は `DeriveRow` を使う。

```go
gqllite.DeriveRow([]gqllite.Input[domain.Carrier]{carrierStatus, carrierBattery, carrierMaintDue},
    func(r gqllite.Row[domain.Carrier]) (bool, error) {
        st, err := gqllite.Get(r, carrierStatus) // 宣言済みなので値が返る
        ...
        _, err = gqllite.Get(r, carrierLat)      // 未宣言なので ErrUndeclaredInput
    })
```

- `Row[T]` は宣言した入力の値だけを持つ。未宣言の入力を `Get` すると、**その場で `ErrUndeclaredInput` を返す**（値を推測しない・ゼロ値を返さない）
- そのフィールドは INTERNAL エラーになり、開発モードではエラーメッセージに未宣言の入力名を含める
- この種の宣言漏れは「フィールドを単独で選択した結果と、全フィールドを選択した結果が一致するか」を比べる自動テストで検出する（§17.2）

### 6.4 型変換（MySQL ドライバ由来の型の吸収）

列トークンは、作られた時点で **V の型に応じた変換関数**を持つ。sqlx の `MapScan` が返す値（`[]byte`・`int64`・`time.Time`・`nil`）はここで V に変換し、業務ロジックには届かせない。

| V | 受け付ける DB の値 | NULL のとき |
|---|---|---|
| `string` や string を基にした型（`domain.Status` など） | `[]byte`, `string` | エラー（`UNEXPECTED_NULL`） |
| `int`, `int32`, `int64` | `int64`, `[]byte`（数字） | エラー |
| `float64` | `float64`, `[]byte` | エラー |
| `bool` | `int64`（0/1）, `[]byte` | エラー |
| `time.Time` | `time.Time`（DSN に `parseTime=true` が必須） | エラー |
| `*X`（上記いずれか） | 同上 | `nil` |

NULL になりうる列は `*X` で宣言する。NULL を受け付けない V で NULL を読むとエラーにし、ゼロ値を代わりに使うことはしない（ADR-10）。

### 6.5 起動時の検証

| 検証 | 内容 |
|---|---|
| 列の実在 | `Col` のセレクタが指すフィールドを、ゼロ値の `*T` に対してセレクタを呼んで返ってきたポインタの位置から特定する。そのフィールドに `db` タグがあり、`-` でないこと |
| 許可リスト | テーブルごとに、`db` タグから「使ってよい列」の一覧を作り、sqlrepo に渡す。SQL に入る識別子はこの一覧に限られる |
| 型の照合 | 公開フィールドの GraphQL の型と V が対応すること（§11.4）。Non-Null のフィールドに `Maybe[V]` や `*X` を結び付けたらエラー |
| 依存グラフ | すべての Value をたどってトポロジカルソートし、循環があれば拒否する。`DeriveN` は生成済みの値しか引数に取れないので、通常の使い方では循環は**作れない**。この検査は、将来の前方参照（`Lazy`）やコード生成に備えた防御 |
| 未登録・二重登録 | スキーマの全フィールドがちょうど 1 回ずつ結び付けられていること |
| DB との照合（任意） | `VerifySchemaOnStartup: true` のとき、`information_schema.COLUMNS` を**読むだけ**で、列の実在と NULL 許容性を照合する（NOT NULL でない列を `*X` 以外で宣言していたら警告）。DDL は実行しない |

### 6.6 依存先の種類

依存先は DB の列に限らない。

- 列 → 計算（`displayName`）
- 計算 → 計算（`canDispatch` が `isLowBattery` という計算に依存、など）
- 一括取得 → 計算（`Must(telemetryBattery)` → `canDispatch`）
- 計算 → 一括取得のキー（`etaQuery` は id・lat・lng から作る複合キー）
- 一括取得 → リレーションのキー（外部サービスが返したドック ID で `docks` を引く）

これらはすべて同じ DAG に載り、計画器が段（ステージ）に分ける（§7.4）。

---

## 7. 取得計画（FetchPlan）とレスポンス計画（ResponsePlan）

### 7.1 3 つの構造

```
QueryPlan（不変、リクエストごとに作る）
├── ResponsePlan : 何をどこに書くか
│     ResponseNode { responseKey, fieldName, path の部品, nullable, list,
│                    source: (ObjectSetID, ValueID) または子 ObjectSet,
│                    children[...] }
└── FetchPlan    : 何をどう取るか
      ObjectSet { ID, Table, Origin, Columns[], Stages[], Children[] }
      Origin    = Lookup(key 列, 引数の値) | List(ページ条件) | Relation(親 ObjectSet, キー Value, ページ条件)
      Stage     = 純粋計算の集合 | Batch 要求の集合（GroupKey 付き）

ExecState（可変、実行中だけ存在）
      ObjectSet ごとの行、行 × ValueID ごとの Result{値 | エラー | 結果なし}
```

- **FetchPlan は、レスポンス上の位置を知らない**。行と値を作るだけ
- **ResponsePlan は、取得方法を知らない**。どの ObjectSet のどの Value を、どのキーで書くかだけを持つ
- 計画は実行中に変更しない。エラーや null 伝播の状態は ExecState とレスポンス組み立て側にだけ置く

### 7.2 計画の組み立て

1. フィールドを収集する（フラグメントの展開、`@skip` / `@include` の評価、同じレスポンスキーの統合）
2. 選択された各フィールドについて、結び付けられた Value を求め、その Value が依存するものを DAG から**推移的に**集める
3. ObjectSet ごとに、必要な列を和集合にする：
   `主キー ∪ 公開する列 ∪ 計算の入力の列 ∪ Batch キーの入力の列 ∪ リレーションのキー列 ∪ 並び順の列`
   （スコープ列は WHERE 句にだけ使い、SELECT には含めない）
4. 必要な Value を DAG の深さで**段（Stage）**に分ける：純粋計算は入力がそろった段で行い、Batch は「キーがそろった段」に置く
5. 制限の検査（深さ・エイリアス・`first` の上限）とフィールド認可の判定。違反があれば I/O を 1 回も行わずにエラーを返す

### 7.3 共有してよい条件・してはいけない条件

**ObjectSet（行の集合）を共有する条件**: 次のすべてが一致すること。

| 項目 | 例 |
|---|---|
| テーブル | `carriers` |
| Origin の種類と親 | 同じ親 ObjectSet からの同じリレーション、または Query 直下の同じ lookup / list |
| キーの値 | lookup の引数（型変換後の値で比較） |
| ページ条件 | `first`・`after`（デコード後の値）・並び順 |
| スコープ | リクエスト内で一定。ただし GroupKey には明示的に含める（§8.1） |

共有したときは、必要な列を和集合にする。**列の違いは共有を妨げない**が、上の条件が 1 つでも違えば必ず別の ObjectSet にする。

**レスポンスで別々に管理するもの**: 共有された ObjectSet を参照していても、ResponseNode ごとにエイリアス・返却位置・エラーの path・null 伝播を持つ。

```graphql
{
  a: carrier(id: "1") { name }
  b: carrier(id: "1") { canDispatch }
  c: carrier(id: "1") { drones(first: 1) { nodes { name } } }
  d: carrier(id: "1") { drones(first: 2) { nodes { name } } }
}
```

| ObjectSet | 共有する ResponseNode | 列 |
|---|---|---|
| S1: carriers lookup id=1 | a, b, c, d | id, name, status, battery_pct |
| S2: drones relation(S1, first=1) | c.drones | id, carrier_id, created_at, name |
| S3: drones relation(S1, first=2) | d.drones | 同上（S2 と**別**：ページ条件が違う） |

`b.canDispatch` が失敗しても、エラーの path は `["b","canDispatch"]` だけで、`a` には影響しない。

### 7.4 多段解決（取得後に分かるキー）

キーが別の取得結果から決まる場合は、段を分けて解決する。

```
Stage 0: SQL      carriers（id, lat, lng, ...）
Stage 1: 純粋計算 etaQuery = (id, lat, lng)
Stage 2: Batch    eta.Estimate(keys = 全行の etaQuery)
Stage 3: 純粋計算 lateness = Derive2(Must(eta), slaDeadline, ...)
次の階層: Relation docks（キー = Batch の結果）→ 次の階層の Stage 0 で SQL
```

段の数は登録内容から静的に決まる（データ件数には依存しない）。

**実行時に型が決まるもの（Union / Interface）**は v0.1 では対応しない。v0.3 では「判別用の Value → 具体的な型ごとの子 ObjectSet」を次の段で作る形にし、ResponsePlan は具体的な型ごとに子ノードを持つ。この拡張は現在の構造（ObjectSet の Origin に「判別による分岐」を足す）で受け入れられる。

### 7.5 実行の順序

```
for 階層 L = 1, 2, ...:
    1. SQL     : この階層の ObjectSet を GroupKey でまとめて取得（並列、上限 DBConcurrency）
    2. 段ごとに :
         純粋計算 → 全行について実行（I/O なし）
         Batch    → 全 ObjectSet・全行からキーを集めて重複を除き、GroupKey ごとに 1 回呼ぶ
    3. 子のリレーションのキーを集め、次の階層の ObjectSet を作る
すべての階層が終わったら:
    4. ResponsePlan をたどって JSON を組み立て、null 伝播とエラー path を適用する
```

- 4 をまとめて最後に行うので、取得とレスポンスの関心が混ざらない
- 代わりに、null 伝播で消える枝の下も取得してしまう（エラー時だけの無駄。§19 R5）

---

## 8. バッチ実行

### 8.1 同じバッチにまとめる条件（GroupKey）

GroupKey は、文字列を連結して作るのではなく、**比較可能な構造体**として作る（誤った共有を防ぐため）。

| 種類 | GroupKey の要素 |
|---|---|
| SQL（lookup / BelongsTo / HasMany） | テーブル、キー列、Origin の種類、並び順、ページ条件（`first`・`after`）、スコープ |
| SQL（Query 直下の一覧） | テーブル、並び順、ページ条件、スコープ |
| SQL（COUNT） | テーブル、キー列、スコープ（カーソル条件は含めない） |
| Batch | Batch の定義そのもの（登録時の同一性）、スコープ |

- 同じ GroupKey の要求は、**キーを重複除去して和集合**にし、SQL の場合は**列も和集合**にする
- エイリアス・親・レスポンス上の位置は GroupKey に含めない（共有してよいので）
- 同じサービス関数を別々の `Batch` で登録した場合は別のグループになる（関数の比較はしない）

### 8.2 キーと結果の対応

```go
type BatchRequest[K comparable] struct {
    Keys      []K          // 重複除去済み。順序は保証しない
    Scope     scope.Tenant // 行スコープ。サービスは必ず検索条件に使う
    Principal *Principal   // 主体（サービス側で追加の判定に使う）
}

type BatchResult[K comparable, V any] struct {
    Values map[K]V     // 結果があったキー
    Errors map[K]error // キーごとの失敗
}
```

- 結果は**キーで対応付ける**。配列の位置には依存しない
- 要求していないキーが返ってきたら無視し、警告ログを出す（開発モードではエラーにする）

### 8.3 結果なし・キーごとの失敗・全体の失敗

| 状況 | 判定 | 値 | Nullable の公開フィールド | Non-Null の公開フィールド（`Must`） |
|---|---|---|---|---|
| 結果なし | `Values` にも `Errors` にも無い | `Maybe{OK:false}` | `null`（エラーなし） | `NOT_FOUND` エラー → null 伝播 |
| キーごとの失敗 | `Errors[k]` がある | エラー | `null` + エラー | エラー → null 伝播 |
| 全体の失敗 | 関数が `error` を返す | 全キーがエラー | 行ごとに `null` + エラー | 行ごとにエラー → null 伝播 |
| panic | recover する | 全キーがエラー（INTERNAL） | 同上 | 同上 |
| タイムアウト | ctx の期限切れ | 全キーが `TIMEOUT` | 同上 | 同上 |

失敗した値に依存する計算は実行しない（入力がそろわないため）。その計算を公開しているフィールドには、**元のエラーのコード**で、そのフィールドの path を付けたエラーを記録する。

### 8.4 MySQL 8.0 固有の制約

| 制約 | 対策 |
|---|---|
| `IN ()` は構文エラー | キーが 0 件なら SQL を発行せず、空の結果を返す |
| プレースホルダの上限（65,535） | `BatchSize`（既定 500）ごとに分割する。分割しても `ROW_NUMBER()` の区切り（親）は 1 つの SQL に収まるので、結果は変わらない |
| 親ごとのページング | `ROW_NUMBER() OVER (PARTITION BY fk ORDER BY ...)` で各親の `first+1` 件を 1 本の SQL で取る |
| 並び順の一意性 | 並び順の最後に主キーを必ず補う（`created_at DESC, id DESC`） |
| カーソル | 並び順の列の値（主キーを含む）を JSON にして Base64URL でエンコードする。`after` は、昇順・降順が混在しても正しくなるよう `(a < ?) OR (a = ? AND id < ?)` の形に展開する |
| 日時 | DSN に `parseTime=true&loc=UTC`。カーソルの日時は `YYYY-MM-DD HH:MM:SS.ffffff`（UTC） |
| JSON の組み立て | `JSON_ARRAYAGG` などは使わない。単純な SELECT と Go 側での対応付けのみ |

### 8.5 タイムアウトとキャンセル

- リクエスト全体: `QueryTimeout` 付きの `context.Context` を、すべての SQL と Batch に渡す
- Batch ごと: `gqllite.Timeout(d)` を指定すると、その呼び出しだけ `context.WithTimeout` を重ねる
- 期限切れになったら、その Batch のキーはすべて `TIMEOUT` になる。**ほかの取得の結果は捨てずに部分成功として返す**
- クライアントが切断したら ctx がキャンセルされ、以降の段は実行しない
- サービス側の責任: ctx を守ること（期限切れの後に結果を返しても、gqllite は使わない）

### 8.6 スコープによる分離

- GroupKey にスコープを含めるので、**スコープが違う要求は同じバッチに入らない**
- v0.1 のバッチは 1 リクエストの中だけで作る（リクエストをまたいだ共有・キャッシュはしない）。将来リクエストをまたいで共有する場合も、スコープが GroupKey に入っていれば混ざらない
- スコープが無いリクエストでは、Batch も SQL も実行せず、それらに依存するフィールドを `UNAUTHENTICATED` にする

### 8.7 単一対象の処理（v0.1 では提供しない）

v0.2 で `LoadEach(fn func(ctx, K) (V, error))` を検討する。提供する場合でも、次のものは **N+1 防止の保証範囲外**であることを明記する。

- `LoadEach` で登録したフィールド（親の行数だけ呼ばれる。同時実行数は `DBConcurrency` で制限）
- `Batch` の関数の中で、キーごとにループして I/O を行うもの
- `Batch` の関数の中で、ほかのサービスを個別に呼ぶもの

`LoadEach` を使う場合は、起動時に警告を出し、`gqllite explain`（v0.2）で一覧できるようにする。

---

## 9. SQL リポジトリ（sqlrepo）

### 9.1 API

```go
package sqlrepo // 依存: sqlx, gqllite/scope のみ

// Table は許可リスト付きのテーブル定義（gqllite が起動時に db タグから作って渡す）。
func NewTable(name, pk, scopeCol string, allowed []string) (*Table, error)

// QuerySpec は検証済みの取得条件。フィールドは非公開で、Table.Spec 経由でしか作れない。
// スコープが無効、または許可リストに無い列を含むとエラーになる。
func (t *Table) Spec(s scope.Tenant, columns []string) (*QuerySpec, error)
func (q *QuerySpec) Columns() []string
func (q *QuerySpec) WhereIn(col string, keys []any) *QuerySpec
func (q *QuerySpec) OrderBy(o ...Order) *QuerySpec
func (q *QuerySpec) After(vals []any) *QuerySpec
func (q *QuerySpec) Limit(n int) *QuerySpec
func (q *QuerySpec) PerPartition(col string, n int) *QuerySpec // ROW_NUMBER

type Repo struct{ db *sqlx.DB; batchSize int }
func (r *Repo) Fetch(ctx context.Context, q *QuerySpec) ([]map[string]any, error)        // 0 件ガード・分割・MapScan
func (r *Repo) CountBy(ctx context.Context, q *QuerySpec, col string) (map[string]int64, error)
func (r *Repo) Count(ctx context.Context, q *QuerySpec) (int64, error)
```

- GraphQL・フィールド・レスポンス・ドメイン型を一切知らない
- 列名は文字列で受け取るが、許可リストで検証済みのものしか通らない。識別子はバッククォートで囲む
- アプリケーションが自分で書くリポジトリ（集計など）は、この API を使っても使わなくてもよい。使わない場合、スコープの適用は利用者の責任になる（§10.4）

### 9.2 生成する SQL

```sql
-- lookup / BelongsTo
SELECT `id`, `name` FROM `carriers` WHERE `tenant_id` = ? AND `id` IN (?, ?)

-- HasMany（ページングなし）
SELECT ... FROM `pilots` WHERE `tenant_id` = ? AND `carrier_id` IN (...) ORDER BY `carrier_id`, `id`

-- HasMany（親ごとのページング）
SELECT `__t`.`id`, `__t`.`carrier_id`, `__t`.`created_at`, `__t`.`name` FROM (
  SELECT `id`, `carrier_id`, `created_at`, `name`,
         ROW_NUMBER() OVER (PARTITION BY `carrier_id` ORDER BY `created_at` DESC, `id` DESC) AS `__rn`
  FROM `drones` WHERE `tenant_id` = ? AND `carrier_id` IN (...) [AND (カーソル条件)]
) AS `__t` WHERE `__t`.`__rn` <= ? ORDER BY `__t`.`carrier_id`, `__t`.`__rn`

-- Query 直下の一覧
SELECT ... FROM `carriers` WHERE `tenant_id` = ? [AND (カーソル条件)] ORDER BY `created_at` DESC, `id` DESC LIMIT ?

-- COUNT（totalCount）
SELECT `carrier_id` AS `__key`, COUNT(*) AS `__count` FROM `drones`
WHERE `tenant_id` = ? AND `carrier_id` IN (...) GROUP BY `carrier_id`
```

PR #1 のプロトタイプ（`internal/gqllite/sqlbuilder.go`）の SQL 組み立てとテストは、この API の内部実装として流用する。

---

## 10. 認可

### 10.1 3 つの責任

| 層 | 問い | 誰が判定するか | 失敗したとき |
|---|---|---|---|
| フィールド認可 | このフィールドを使ってよいか | gqllite（登録時の `RequireRole`）、**計画時**に判定 | `FORBIDDEN` / `UNAUTHENTICATED` + null。そのフィールドだけが必要とする値・列は計画から外す |
| 行スコープ認可 | どの行・リソースを取得してよいか | 自動 SQL は gqllite + sqlrepo（型で強制）。カスタム取得はサービス（契約で要求） | 該当行が見えない（結果なし）。スコープが無ければ `UNAUTHENTICATED` |
| 業務判断 | 取得した情報から何を判断するか | 業務の純粋関数（`CanDispatch` など） | 判断の結果として値を返す（認可エラーではない） |

`canDispatch` は**業務判断**であり、アクセス制御ではない。「出動指示を出してよいか」の権限は、Mutation を扱う別のシステムの責任である。

### 10.2 自動 SQL の行スコープ

- `NewTable` の第 4 引数にスコープ列が必須。スコープ列の無いテーブルは登録できない（共有マスタ用の `Unscoped` は v0.2 で検討。§19 R8）
- `sqlrepo.Table.Spec` は有効な `scope.Tenant` が無いと QuerySpec を作れない。lookup・一覧・リレーション・COUNT・ページングは、すべて QuerySpec を通る
- 子テーブルにも、親とは独立にスコープ条件を付ける（親を経由した間接的な絞り込みに頼らない）

### 10.3 カスタム取得に渡すものと、サービスの契約

gqllite が渡すもの: `BatchRequest.Scope`（テナント）、`BatchRequest.Principal`（主体・ロール）、期限付きの ctx。

サービス（`Batch` の関数）が守る契約:

1. **スコープで絞り込む**: `Scope` に属さないキーは、結果なしとして扱う（エラーで存在を漏らさない）
2. **キーで返す**: 要求したキーについてだけ、`Values` か `Errors` を返す
3. **ctx を守る**: キャンセルされたら速やかに戻る
4. **キーごとに I/O しない**: 一括で取得する（守らなければ N+1 になる。§8.7）
5. **エラーの公開範囲**: クライアントに見せてよいエラーだけを `gqllite.NewError(code, msg)` で返す。それ以外はマスクされる

### 10.4 フレームワークが保護できないもの

gqllite が行スコープを**保証**するのは、`sqlrepo` を通る自動 SQL だけである。次のものは保証しない（利用者の責任）。

- `Batch` の関数の中で実行される任意の Go コード・直接 SQL・外部 API 呼び出し
- 計算の結果が、機微な入力を間接的に公開してしまうこと（例: ADMIN 限定の列を、全員に公開される `displayName` の計算に使う）。フィールド認可は**公開するフィールド**に対する判定で、計算の入力として列を読むことは止めない
- 業務関数が本当に純粋かどうか（グローバル状態や I/O を使っていないか）

### 10.5 内部用の値と公開する値の分離

- ExecState には、計算のために取得した値（`status`・`battery_pct` など）も入るが、レスポンスに書くのは **ResponsePlan にあるフィールドだけ**。行を丸ごと直列化する経路は無い
- テストでは「レスポンスのキーの集合が、選択したフィールドの集合と完全に一致する」ことを確認する（§17.1）

---

## 11. エラーと null 伝播

### 11.1 値のエラーから公開フィールドへ

```
値のエラー（列の NULL・計算のエラー・Batch の失敗）
  → その値に（推移的に）依存する値はすべて「入力なし」で失敗
  → その値を公開している ResponseNode ごとに 1 件のエラー（その path・元のエラーコード）
  → Nullable なら null。Non-Null なら、Nullable な祖先まで null を伝播
```

同じ失敗した値が複数のフィールドで公開されていれば、エラーは path ごとに 1 件ずつ記録する。

### 11.2 null 伝播の規則

- GraphQL の仕様どおり、Non-Null のフィールドが null になったら親を null にし、親も Non-Null ならさらに上へ伝播する。root まで届いたら `"data": null`
- 伝播は ResponseNode ごとに独立している。共有された ObjectSet の失敗でも、伝播はそれぞれのレスポンス位置で計算する（§7.3 の例）
- 兄弟フィールドの解決は続ける

### 11.3 エラーコード

v0.1 の §12 から引き継ぎ、次を追加する。

| code | 意味 |
|---|---|
| `UNEXPECTED_NULL` | NULL を受け付けない V の列が NULL だった（マスクされる。内部扱い） |
| `NOT_FOUND` | `Must` / BelongsTo（Non-Null）の参照先が無い |
| `UNDECLARED_INPUT` | `Row[T]` で未宣言の入力を読んだ（マスクされる。開発モードでは入力名を表示） |
| `TIMEOUT` | 期限切れ |
| `UNAUTHENTICATED` / `FORBIDDEN` | 認可 |
| `INTERNAL_SERVER_ERROR` | それ以外（本番ではメッセージをマスク） |

### 11.4 GraphQL の型と V の対応（起動時に検証）

| GraphQL | 許可する V |
|---|---|
| `String` | string を基にした型 |
| `Int` | `int`, `int32`, `int64`（範囲は実行時に検査） |
| `Float` | `float32`, `float64` |
| `Boolean` | `bool` |
| `ID` | string を基にした型, `int64` |
| Enum | string を基にした型（値の妥当性は実行時に検査） |
| `DateTime`（カスタムスカラー） | `time.Time`（スカラーの変換関数を `r.Scalar("DateTime", ...)` で登録） |
| Nullable な型 | 上記、またはそのポインタ、または `Maybe[上記]` |
| Non-Null な型 | 上記のみ（ポインタ・`Maybe` は起動時エラー） |

---

## 12. 具体例：Carrier

### 12.1 公開スキーマ

```graphql
scalar DateTime

type Query {
  carrier(id: ID!): Carrier
  carriers(first: Int, after: String): CarrierConnection!
}

type Carrier {
  id: ID!
  name: String!
  "表示名（名前とコード）"
  displayName: String!
  "出動可能か（稼働中かつバッテリー 30% 以上）"
  canDispatch: Boolean!
  "到着予定時刻。予測できない場合は null"
  estimatedArrival: DateTime
}

type CarrierConnection { edges: [CarrierEdge!]! nodes: [Carrier!]! pageInfo: PageInfo! totalCount: Int! }
type CarrierEdge { cursor: String! node: Carrier! }
type PageInfo { hasNextPage: Boolean! endCursor: String }
```

DB の列名・依存関係・権限はどこにも書かれていない。

### 12.2 ドメイン（純粋関数）と DB の列

```go
package domain // import: 標準ライブラリのみ

type Status string

const StatusActive Status = "ACTIVE"

// Carrier は DB の行の形（db タグが列名の唯一の情報源）。業務関数には渡さない。
type Carrier struct {
    ID        int64     `db:"id"`
    TenantID  string    `db:"tenant_id"`
    Name      string    `db:"name"`
    Code      string    `db:"code"`
    Status    Status    `db:"status"`
    Battery   int       `db:"battery_pct"`
    Lat       float64   `db:"lat"`
    Lng       float64   `db:"lng"`
    CreatedAt time.Time `db:"created_at"`
}

func DisplayName(name, code string) string { return name + " (" + code + ")" }

func CanDispatch(status Status, battery int) bool {
    return status == StatusActive && battery >= 30
}
```

### 12.3 外部サービス（GraphQL を知らない）

```go
package eta

type Query struct { // 比較可能（map のキーにできる）
    CarrierID int64
    Lat, Lng  float64
}

type Client interface {
    // EstimateBatch はテナント内のキャリアについてだけ到着予定を返す。
    EstimateBatch(ctx context.Context, tenantID string, qs []Query) (map[Query]time.Time, map[Query]error, error)
}
```

### 12.4 登録（唯一の接着層）

```go
package graph

var (
    carrierID        = gqllite.Col(func(c *domain.Carrier) *int64 { return &c.ID })
    carrierTenant    = gqllite.Col(func(c *domain.Carrier) *string { return &c.TenantID })
    carrierName      = gqllite.Col(func(c *domain.Carrier) *string { return &c.Name })
    carrierCode      = gqllite.Col(func(c *domain.Carrier) *string { return &c.Code })
    carrierStatus    = gqllite.Col(func(c *domain.Carrier) *domain.Status { return &c.Status })
    carrierBattery   = gqllite.Col(func(c *domain.Carrier) *int { return &c.Battery })
    carrierLat       = gqllite.Col(func(c *domain.Carrier) *float64 { return &c.Lat })
    carrierLng       = gqllite.Col(func(c *domain.Carrier) *float64 { return &c.Lng })
    carrierCreatedAt = gqllite.Col(func(c *domain.Carrier) *time.Time { return &c.CreatedAt })
)

func Register(r *gqllite.Registry, etaClient eta.Client) {
    carriers := gqllite.NewTable(r, "carriers", carrierID, carrierTenant)

    displayName := gqllite.Derive2(carrierName, carrierCode, domain.DisplayName)
    canDispatch := gqllite.Derive2(carrierStatus, carrierBattery, domain.CanDispatch)

    etaQuery := gqllite.Derive3(carrierID, carrierLat, carrierLng,
        func(id int64, lat, lng float64) eta.Query { return eta.Query{CarrierID: id, Lat: lat, Lng: lng} })
    arrival := gqllite.Batch("eta.EstimateBatch", etaQuery,
        func(ctx context.Context, req gqllite.BatchRequest[eta.Query]) (gqllite.BatchResult[eta.Query, time.Time], error) {
            vals, errs, err := etaClient.EstimateBatch(ctx, req.Scope.ID(), req.Keys)
            return gqllite.BatchResult[eta.Query, time.Time]{Values: vals, Errors: errs}, err
        },
        gqllite.Timeout(300*time.Millisecond))

    c := gqllite.Bind(r, "Carrier", carriers)
    c.Field("id", carrierID)
    c.Field("name", carrierName)
    c.Field("displayName", displayName)
    c.Field("canDispatch", canDispatch)
    c.Field("estimatedArrival", arrival) // Maybe[time.Time] → Nullable の DateTime

    q := r.Query()
    q.Field("carrier", gqllite.Lookup(carriers, carrierID, "id"))
    q.Field("carriers", gqllite.List(carriers, gqllite.OrderBy(carrierCreatedAt.Desc()), gqllite.MaxFirst(50)))
}
```

### 12.5 クエリと取得計画

```graphql
query Board {
  carriers(first: 20) {
    nodes { name displayName canDispatch estimatedArrival }
  }
}
```

**FetchPlan**

```
ObjectSet S1  Table=carriers  Origin=List(first=20, order=created_at DESC, id DESC)
  Columns : id, created_at, name, code, status, battery_pct, lat, lng
            └ id: 主キー・カーソル・etaQuery の入力   created_at: 並び順
              name: 公開 + displayName の入力         code: displayName の入力（非公開）
              status, battery_pct: canDispatch の入力（非公開）  lat, lng: etaQuery の入力（非公開）
  Stage 1 (純粋計算): displayName, canDispatch, etaQuery
  Stage 2 (Batch)  : estimatedArrival ← GroupKey{Batch=eta.EstimateBatch, Scope=t1}
```

**ResponsePlan**

```
carriers (CarrierConnection!, S1)
└ nodes ([Carrier!]!, S1 の各行)
   ├ name             → S1.carrierName      String!
   ├ displayName      → S1.displayName      String!
   ├ canDispatch      → S1.canDispatch      Boolean!
   └ estimatedArrival → S1.arrival          DateTime（Nullable）
```

`status`・`battery_pct`・`code`・`lat`・`lng` は取得するが、ResponsePlan に無いのでレスポンスには出ない。

### 12.6 実行の順序

| 段 | 処理 | I/O |
|---|---|---|
| 階層 1・SQL | `SELECT id, created_at, name, code, status, battery_pct, lat, lng FROM carriers WHERE tenant_id = ? ORDER BY created_at DESC, id DESC LIMIT 21` | SQL 1 本 |
| 階層 1・Stage 1 | 20 行それぞれについて `DisplayName`・`CanDispatch`・`etaQuery` を計算 | なし |
| 階層 1・Stage 2 | `etaQuery` 20 個を重複除去して `EstimateBatch(ctx(300ms), "t1", keys)` | API 1 回 |
| 組み立て | ResponsePlan をたどって JSON を書く（21 件目は `hasNextPage` の判定だけに使う） | なし |

20 件でも 50 件でも、I/O は **SQL 1 本 + API 1 回**で変わらない。

### 12.7 エラー時の動作

| 状況 | 結果 |
|---|---|
| ETA サービスが 1 件だけ失敗（`Errors[k]`） | その行の `estimatedArrival` だけが null + エラー（path `["carriers","nodes",i,"estimatedArrival"]`）。ほかの行・ほかのフィールドは正常 |
| ETA サービスに該当キーが無い | その行の `estimatedArrival` が null。**エラーは出さない**（「予測できない」は正常な状態として契約に書いてあるため） |
| ETA サービス全体がダウン、または 300ms でタイムアウト | 全行の `estimatedArrival` が null + 行ごとのエラー（`INTERNAL_SERVER_ERROR` / `TIMEOUT`）。`name`・`canDispatch` は正常に返る |
| `battery_pct` が NULL（DB の不整合） | `int` で宣言しているので `UNEXPECTED_NULL` → `canDispatch`（Boolean!）が失敗 → その Carrier（`[Carrier!]!` の要素）が null → リスト全体が null → … → `carriers`（Non-Null）→ `"data": null`。ゼロ値で「出動不可」と誤判定することはしない。§6.5 の DB 照合でこの不整合を起動時に警告できる |
| `CanDispatch` が panic | recover して INTERNAL。null 伝播は上の行と同じ |
| `X-Tenant-ID` が無い | SQL も API も実行しない。`carriers` に `UNAUTHENTICATED` → `"data": null` |

---

## 13. 変更影響シナリオ

| # | 変更 | 修正する箇所 | 修正しない層 | 検出の仕組み |
|---|---|---|---|---|
| 1 | DB の列名 `battery_pct` → `battery_level` | `domain.Carrier.Battery` の `db` タグを 1 か所（とマイグレーション。gqllite の外） | 公開スキーマ、業務関数、登録コード（`Col` は Go のフィールドを指しているため）、sqlrepo | マイグレーションの適用漏れは `VerifySchemaOnStartup` で起動時に検出。照合を無効にしている場合は、最初の SQL 実行時にエラー |
| 2 | 公開フィールド名 `canDispatch` → `isDispatchable` | `.graphqls` と、登録コードの `c.Field("isDispatchable", canDispatch)` の文字列 | 業務関数、DB、sqlrepo、ドメイン構造体 | 片方だけ直すと起動時エラー（「スキーマのフィールドに結び付けが無い」/「結び付け先がスキーマに無い」）。移行期間は旧名に `@deprecated` を付け、同じ `canDispatch` の値を 2 つのフィールドに結び付ける（計算は 1 回だけ） |
| 3 | `canDispatch` に入力「整備期限 `next_maintenance_at`」を追加 | `domain.CanDispatch` のシグネチャと中身（業務の変更そのもの）、`domain.Carrier` に列のフィールド（`db` タグ）を追加、登録を `Derive2` → `Derive3` に変更 | 公開スキーマ、sqlrepo（列は動的に渡すため） | シグネチャを変えると登録コードがコンパイルエラーになるので、修正漏れが起きない。新しい列は計画が自動で SELECT に足す |
| 4 | `battery` を DB から外部のテレメトリサービスに置き換え | 登録コード: `carrierBattery` を `gqllite.Must(gqllite.Batch("telemetry.Battery", carrierID, telemetryAdapter))` に変え、アダプタを追加 | 公開スキーマ、業務関数（`CanDispatch` は `int` を受け取るまま）、sqlrepo | 型は `Value[Carrier, int]` のままなのでコンパイルが通る。計画は自動で変わる：SELECT から `battery_pct` が消え、Stage が「SQL → telemetry と etaQuery → canDispatch と ETA」の順になる |

シナリオ 4 の計画の変化:

```
変更前: SQL(..., battery_pct) → Stage1{displayName, canDispatch, etaQuery} → Stage2{ETA}
変更後: SQL(battery_pct なし) → Stage1{displayName, etaQuery}
                              → Stage2{telemetry.Battery, ETA}（同じ段で並列）
                              → Stage3{canDispatch}
```

---

## 14. 保証の分類

| 保証 | 起動時の検証 | コンパイル時 | 実行時 | 利用側の責任 |
|---|---|---|---|---|
| スキーマの全フィールドに解決方法がある | ○（未登録・二重登録・存在しない名前） | v0.2 でフィールド名の定数を生成すれば ○ | — | — |
| フィールドとテーブル型の取り違え | — | ○（`Bindable[T]`） | — | — |
| GraphQL の型と V の対応 | ○（§11.4） | — | Int の範囲、Enum の値 | — |
| 列が実在する | ○（`db` タグ。任意で `information_schema` との照合） | フィールドの存在と型（`Col` のセレクタ） | SQL のエラー（照合を無効にした場合） | マイグレーションの適用 |
| 計算の入力の宣言 | — | ○（`DeriveN`） | ○（`Row[T]` の `ErrUndeclaredInput`） | `DeriveRow` では正しく宣言すること |
| 依存の循環が無い | ○（トポロジカルソート） | 通常は構造上作れない | — | — |
| 行スコープ（自動 SQL） | ○（スコープ列の無いテーブルは登録不可） | ○（`Spec` は `scope.Tenant` を要求） | ○（無効なスコープで `ErrNoScope`、I/O 0 回） | — |
| 行スコープ（カスタム取得） | — | `BatchRequest.Scope` を必ず受け取る | GroupKey によるスコープ分離 | **サービスが絞り込むこと**（§10.3） |
| フィールド認可 | ○（Nullable のフィールドだけ） | — | ○（計画時に判定。拒否したフィールド専用の列は取得しない） | 機微な列を計算に使う設計の判断 |
| N+1 防止 | — | — | ○（SQL・Batch は階層・段ごとに 1 回） | Batch の関数内でキーごとに I/O しないこと |
| バッチを誤って共有しない | — | GroupKey は比較可能な構造体 | ○ | — |
| ゼロ値による誤判定をしない | — | `*X` / `Maybe[V]` で NULL・結果なしを型で区別 | ○（`UNEXPECTED_NULL`） | NULL になりうる列を `*X` で宣言すること |
| SQL インジェクション | ○（識別子は許可リスト） | — | 値はすべてプレースホルダ | 自分で書く SQL |
| 負荷制限 | ○（Config の値の範囲） | — | ○（深さ・エイリアス・`first`。I/O の前に判定） | — |
| 業務関数が純粋である | — | — | panic の recover のみ | ○ |
| DDL を実行しない | — | sqlrepo は SELECT しか組み立てない | — | — |

---

## 15. 未対応の機能と拒否する条件

### 15.1 起動時に拒否する

- スキーマに `Mutation` / `Subscription` がある
- スキーマのフィールドに結び付けが無い、結び付けが二重にある、結び付け先がスキーマに無い
- GraphQL の型と V が対応しない（Non-Null に `*X` / `Maybe` を結び付けた場合を含む）
- `Col` のセレクタが構造体のフィールドを指していない、またはそのフィールドに `db` タグが無い／`db:"-"`
- `NewTable` にスコープ列が無い
- `RequireRole` を Non-Null のフィールドに付けた
- 依存グラフに循環がある
- オブジェクト型のフィールドを、リレーション以外（`Col` / `Derive` / `Batch`）に結び付けた
- Connection 型の形が §4 と違う（`edges` / `nodes` / `pageInfo` / `totalCount` 以外のフィールドがある）
- Lookup の引数の型を K に変換できない（v0.1 は `string` と `int64` のみ）

### 15.2 リクエスト時に拒否する（I/O の前）

- パース・検証のエラー、Mutation / Subscription の operation
- 深さ・エイリアス数・`first` の上限を超えた、カーソルが不正（並び順が違うカーソルを含む）
- 見積もったコストが `Config.MaxCost` を超えた（`QUERY_TOO_COSTLY`。§18 v0.3）
- フィルタの引数が不正（`IN` の件数が多すぎるなど）
- Persisted Query: 未登録のハッシュ（APQ）、許可リストに無いクエリ（trusted）、本文とハッシュの不一致
- Introspection が無効なときの `__schema` / `__type`
- 本文のサイズ超過、`application/json` 以外の Content-Type

### 15.3 v0.1 で未対応だった機能（将来の拡張）

| 機能 | 予定 |
|---|---|
| Union / Interface（実行時に型が決まるもの） | **v0.3 で実装**（`OneOf`） |
| ページング以外の引数（計算フィールドの引数） | **v0.2 で実装**（`gqllite.Arg`） |
| フィルタ・並び順を指定する引数 | **v0.3 で実装**（`Filter`・`SortBy`） |
| 単一対象の取得（`LoadEach`） | **v0.2 で実装**（保証範囲外であることを起動時に警告） |
| 外部サービスを取得元とするオブジェクト型（リレーションの取得元をカスタムにする） | **v0.3 で実装**（`BindSource`・`Nested`） |
| フィールド名定数のコード生成、型付きの入力 | **v0.2 で実装**（`gqllite gen`、`DeriveStruct`） |
| スコープの無い共有マスタテーブル（`Unscoped`） | **v0.2 で実装**（`NewUnscopedTable`） |
| リクエストをまたいだキャッシュ・共有 | 未定 |
| コスト分析、Persisted Query、OpenTelemetry | **v0.3 で実装** |
| Vue 製 Playground（v0.1 設計書 §16） | **前倒しで実装**（§18 の実装メモ） |
| PostgreSQL | **v0.3 で実装**（`sqlrepo.Postgres`） |
| `@defer` / `@stream` | 対応しない（introspection からも隠す） |

---

## 16. 負荷制限・HTTP・Introspection・Playground・Config

v0.1 設計書の §11・§12・§13・§14・§15・§17 を、次の点だけ変えて引き継ぐ。

| 項目 | v0.2 での扱い |
|---|---|
| 負荷制限 | 深さ・エイリアス数・`first` の上限（`min(MaxFirst, Config.MaxPageSize)`）を計画時に検証する。コスト分析は v0.3 で、ディレクティブを使わずに計画から見積もる形で実装した（§18 v0.3） |
| HTTP | `POST /graphql`（`application/json` のみ）、CORS、本文サイズの上限。開発用の `HeaderAuthenticator`（`X-Tenant-ID` / `X-User-ID` / `X-Roles` をそのまま信用する）と、本番用に差し替える `Authenticator` を用意する |
| Introspection | スキーマに内部用の情報が無いので、そのまま返す。隠すのは `@defer` だけ。本番では無効 |
| Playground | v0.1 は GraphiQL（CDN）。v0.2 で Vue 製（`go:embed` で同梱、CDN なし）に置き換えた |
| エラー | §11.3 のコードを追加。本番では内部エラーをマスクする |

### Config（v0.1）

```yaml
mode: production                 # development | production
limits:
  max_depth: 10
  max_aliases: 15
  max_page_size: 100
  default_page_size: 20
  query_timeout: 10s
mysql:
  batch_size: 500                # IN 句 1 回あたりのキー数
  db_concurrency: 4              # 1 階層内で並列に発行する SQL の数
  verify_schema_on_startup: false  # information_schema との照合（読み取りのみ）
batch:
  default_timeout: 0             # 0 ならリクエスト全体の期限だけ
  max_keys: 1000                 # Batch 1 回あたりのキー数（超えたら分割）
server:
  endpoint_path: /graphql
  playground_enabled: false
  introspection_enabled: false
  mask_internal_errors: true
  max_body_bytes: 1048576
  allowed_origins: []
```

---

## 17. テスト方針

`gqllite/gqltest` に、I/O の記録（SQL と Batch の呼び出し）、I/O 回数のアサート、フィクスチャから組み立てる偽の Batch、を用意する。

### 17.1 認可漏れ

| テスト | 方法 |
|---|---|
| 自動 SQL の行スコープ | I/O 記録のフックで、**発行された全 SQL** に `tenant_id = ?` が含まれ、最初の引数がリクエストのテナントであることを確認する（全結合テストの後処理として常に実行） |
| スコープが無いリクエスト | I/O が 0 回で、該当フィールドが `UNAUTHENTICATED` になる |
| テナント分離 | 2 テナントのフィクスチャで、lookup・一覧・リレーション・COUNT・ページングの各経路について、他テナントの行が出ないこと |
| カスタム取得の契約 | `gqltest.BatchContract(fn)`：他テナントのキーを混ぜて呼び、結果なしとして扱われることを確認するヘルパ（利用者が自分のサービスに対して実行する） |
| フィールド認可 | ロールが無いと `FORBIDDEN` + null になり、そのフィールドだけが必要とする列が SELECT に入らない |
| 内部用の値が漏れない | レスポンスのキーの集合が、選択したフィールドの集合と完全に一致する |
| `domain` と `sqlrepo` の独立性 | `go list -deps ./domain/... ./gqllite/sqlrepo` に gqllite 本体・gqlparser が含まれないこと（CI） |

### 17.2 依存不足

| テスト | 方法 |
|---|---|
| 単独選択と全選択の一致（自動） | `gqltest.CheckIsolation(registry, fixtures)`：各フィールドを**単独で**選択した結果と、全フィールドを選択した結果のそのフィールドの値が一致することを、全オブジェクト型について確認する。`DeriveRow` の宣言漏れや、偶然 SELECT されていた列への依存を検出する |
| `Row[T]` の未宣言アクセス | `ErrUndeclaredInput` になり、ゼロ値が返らないこと |
| 起動時の検証 | `db` タグの無いフィールド、循環（`Lazy` を使ったテスト用の登録）、型の不一致、Non-Null への `Maybe` の結び付け、がそれぞれ起動時エラーになること |

### 17.3 カラム最適化漏れ

| テスト | 方法 |
|---|---|
| SELECT 列の完全一致 | 代表的なクエリについて、SELECT 列の集合を期待値と比較する（多すぎても少なすぎても失敗）。例：`{ carriers { nodes { name } } }` → `{id, created_at, name}` |
| 推移的な依存 | `canDispatch` だけを選択すると `status, battery_pct` が入り、`name` が入らない |
| `SELECT *` が無い | 発行された全 SQL を検査する |
| 取得方法の差し替え | §13 シナリオ 4 の登録で、`battery_pct` が SELECT から消えること |

### 17.4 バッチの誤共有

| テスト | 方法 |
|---|---|
| GroupKey の性質 | GroupKey の各要素（テーブル・キー列・`first`・`after`・並び順・スコープ・Batch の定義）を 1 つずつ変えると、必ず別のグループになる（表駆動テスト） |
| エイリアスの共有 | §7.3 の例で、SQL が 3 本（S1・S2・S3）、S1 の列が和集合になること |
| キーでの対応付け | 偽の Batch が、結果を**キーの順序を入れ替えて**返しても正しく対応付けられる。要求していないキーは無視される |
| チャンク分割 | `BatchSize=2` で、分割されても結果が同じであること |

### 17.5 null 伝播

表駆動テストで、次の組み合わせを網羅する。

- **値の種類**: Col / Derive / DeriveRow / Batch / Must / BelongsTo / HasMany
- **失敗の種類**: NULL / 結果なし / キーごとの失敗 / 全体の失敗 / timeout / panic / 認可拒否
- **Null 許容性**: Nullable / Non-Null / リストの要素が Non-Null

確認すること:

- `data` の形
- エラーの path（エイリアス、リストの添字を含む）
- エラーが path ごとに 1 件ずつであること
- 兄弟フィールドが残ること
- 共有された ObjectSet の失敗が、それぞれのレスポンス位置で独立に伝播すること

### 17.6 N+1 の回帰

- 件数（`first` = 1 / 20 / 100）を変えても、SQL の本数と Batch の呼び出し回数が変わらない
- §12 の例で SQL 1 本 + API 1 回

---

## 18. ロードマップ

### v0.1（最小実装）

§12 の例が §12.7 のエラー動作と §17 のテストを含めて動くこと、を完了条件にする。

- スキーマの読み込み（gqlparser）と起動時の検証（§6.5・§15.1）
- 登録 API: `Col`、`Derive1..4`（`E` 版を含む）、`DeriveRow` / `Row[T]` / `Get`、`Batch` / `Maybe` / `Must`、`NewTable`、`Bind`、`BelongsTo(Opt)`、`HasMany`（ページング付き）、`Lookup`、`List`、`RequireRole`
- `gqllite/scope`、`gqllite/sqlrepo`（sqlx・MySQL 8.0）
- FetchPlan / ResponsePlan / ExecState、階層 × 段の実行、組み立ての最後に null 伝播
- 負荷制限、エラーとマスキング、introspection、HTTP、GraphiQL、構造化ログ
- `gqllite/gqltest`: I/O の記録、`CheckIsolation`、`BatchContract`
- MySQL の結合テストを動かす CI

### v0.1 の実装メモ（設計との差分）

v0.1 は `gqllite/`・`example/carrier/` に実装した。設計からの差分と、実装して決めた細部は次のとおり。

| 項目 | 実装 |
|---|---|
| エンジンの作成 | `gqllite.New(reg, store, cfg, logger)`。`reg` の検証（§6.5・§15.1）はここでまとめて行い、問題をすべて列挙して返す |
| DB との照合（§6.5） | `Config` の `VerifySchemaOnStartup` ではなく、明示的に呼ぶ `Engine.VerifyDatabase(ctx, inspector)` にした（`*sqlrepo.Repo` が `information_schema.COLUMNS` を読む）。照合するのは**計画に入りうる列**（公開フィールド・計算の入力・キー・並び順）だけで、`DeriveRow` で宣言していない列は対象外（そもそも取得しない）。サンプルサーバーは起動時に呼び、列が無ければ起動しない |
| 観測（§16） | `Hooks{OnFetch, OnBatch}`。`gqltest.Record` がこれを使う。ログの `sql_count` は Store の呼び出し回数（`Fetch`・`CountBy`・`Count`） |
| 取得のまとめ方 | 同じ階層で「種類（キー検索・リスト・親ごとのページ・Query 直下の一覧）× テーブル × キー列 × 並び順・ページ条件」が同じ集合を 1 回の取得にまとめる（列とキーは和集合）。たとえば `carrier(id: "1")` と `carrier(id: "2")` は 1 つの `IN` になる |
| `first: 0` | 行は返さず、`totalCount` と `hasNextPage`（1 件だけ取得して判定）は返す |
| Batch の結果 | 要求していないキーの結果は捨てて警告ログを出す。期限を過ぎてから返った結果は使わない（`TIMEOUT`） |
| 外部サービスの例 | `graph.ETABatch(client)` として公開し、`gqltest.BatchContract` で単体検証できるようにした |
| サンプル | §12 の Carrier に、`status`（enum）・`battery`・`mountedDrone`（`BelongsToOpt`）・`drones`（Connection）・`pilots`（リスト）・`internalSecretCode`（`RequireRole`）・`Drone.batteryLevel`・`Query.drone` を加えた |
| 未実装（v0.1 の範囲外のまま） | コード生成、引数付きの計算フィールド、`LoadEach`、`Unscoped`、`gqllite explain`、要約エラー（R4）、null 伝播で消える枝の取得の省略（R5） |

### v0.2

- コード生成（任意）: スキーマからフィールド名の定数、`DeriveRow` 用の専用入力型（例：`CarrierCanDispatchInput`）を生成し、未宣言の入力へのアクセスをコンパイル時に防ぐ
- 引数付きの計算フィールド（引数を Value の入力として扱い、GroupKey に正規化した引数を入れる）
- `LoadEach`（保証範囲外であることを明示）、カスタムの取得元を持つオブジェクト型、`Unscoped` テーブル
- `gqllite explain`: どの列・Batch がどの公開フィールドに流れるかの一覧（機微な列の間接公開の確認用。§10.4）

### v0.2 の実装メモ（設計との差分）

| 項目 | 実装 |
|---|---|
| `Unscoped` テーブル | `gqllite.NewUnscopedTable(r, name, pk, reason)`。理由は必須で、起動時に警告ログへ出す。テナントの条件は付けないが、**有効なスコープ（認証済み）は引き続き必要**。サンプルは全テナント共通の機種マスタ `models` と `Carrier.model` |
| 引数付きの計算フィールド | `gqllite.Arg[T, V](name)` を `DeriveN` などの入力に使う。起動時に、スキーマの引数との対応（使わない引数・存在しない引数）と型（Nullable ならポインタ）を検証する。計画時に「ノード × 正規化した引数」ごとに依存の部分グラフを複製し、引数の値を定数ノードにする。**列と Batch 定義は複製しない**ので、引数の違うエイリアスも取得は 1 回、Batch 呼び出しも 1 回にまとまる（キーに引数が入る）。リレーションのキーは引数に依存できない。サンプルは `distanceKm(lat, lng)`・`etaTo(lat, lng)` |
| `LoadEach` | `maxKeys=1` の Batch として実装した（GroupKey・タイムアウト・エラーの扱いは Batch と同じ）。キーの数だけ呼ばれるので起動時に警告し、並列数は `DBConcurrency` で抑える。サンプルは `Pilot.licenseStatus`（`licensing` サービス） |
| `gqllite explain` | `Engine.Explain()` と `cmd/server -explain`。公開フィールドごとに、流れ込む列・Batch・LoadEach・引数・必要なロールと、列から公開フィールドへの逆引き（R6）を出す。サンプルの結果は golden ファイル（`example/carrier/graph/testdata/explain.golden`）で固定し、機微な列が ADMIN 向けのフィールドにしか流れないことをテストする |
| コード生成 | `gqllite gen -schema ... -pkg ... -o ...`（`gqllite/gen`）で型名・フィールド名の定数を生成する（R1）。`DeriveRow` 用の専用入力型の生成はやめ、**`DeriveStruct[T, In, R]`** にした。入力を Go の構造体で受け取り、フィールドの数・型・名前（列の Go フィールド名か `gqllite:"Name"` タグ）を起動時に照合する。コード生成なしで 5 個以上の入力を型付きで扱える（R7） |
| デバッグ表示 | `Config.DebugEnabled`（開発用の設定でのみ有効）のとき、`X-Gqllite-Debug: 1` のリクエストに `extensions.debug` を付ける。段階ごとの時間（parse・plan・execute・assemble）、階層ごとの取得と Batch、発行した SQL と所要時間（`sqlrepo.WithTrace`。`Memory` は同じ意味の SQL を表示）、計画の ObjectSet、警告（同じ階層で LoadEach が何度も呼ばれたなど） |
| Vue 製 Playground | `playground/`（Vue 3・Vite・CodeMirror 6・cm6-graphql）。ビルド結果を `gqllite/playground/dist` にコミットし、`go:embed` で同梱する。`{PlaygroundPath}/config.json` がエンドポイント・上限・初期ヘッダーを返す。CSP で外部スクリプトを禁止。機能: タブ、コレクション（フォルダ）、履歴、環境と `{{変数}}` の置換（秘密の値はエクスポートしない）、スキーマ補完、Explorer、Docs、検索できるレスポンスツリー、前回との差分、深さ・エイリアス数とサーバー上限の比較、cURL / fetch の出力、インポート／エクスポート（gqllite 形式と Postman v2.1）、Debug タブ |
| v0.1 設計書 §16 との差分 | 状態の保存は Pinia / Dexie ではなく `localStorage`（レスポンス本文は保存しない）。TypeScript 型の生成プレビューは作っていない。CI で `npm ci && npm run build` を実行し、コミット済みの dist と一致することを確かめる |
| 未実装 | カスタムの取得元を持つオブジェクト型（v0.3 へ）、要約エラー（R4）、null 伝播で消える枝の取得の省略（R5） |

### v0.3 の実装メモ

| 項目 | 実装 |
|---|---|
| 計画のキャッシュ（R10） | 計画は実行中に変更しないので、リクエストをまたいで共有できる。キーは「クエリ・operation 名・変数（正規化した JSON）・主体の状態（認証済みか・並べ替えたロール）」。フィールド認可はロールで決まるのでテナントや主体の ID は入れない。`Config.PlanCacheSize`（既定 1000、0 で無効）。`Stats.PlanCached` |
| 要約エラー（R4） | `Config.SummarizeErrors`（既定 true）なら、コード・メッセージ・位置が同じエラーを 1 件にまとめ、最初の path を `path` に、件数を `extensions.affectedCount` に、ほかの path を `extensions.affectedPaths`（最大 `MaxAffectedPaths` 件）に入れる。`MaxErrors`（既定 100）を超えた分は 1 件の `TOO_MANY_ERRORS` にまとめる。Batch 全体の失敗で 20 行が null になっても、エラーは 1 件 |
| 子の取得の省略（R5） | 各階層を取得した後、「この行を書くすべての位置で、Non-Null の値かリレーションのキーが失敗している」行に印を付け、その行からは子のキーを集めない（`Stats.PrunedRows`、debug の `pruned`）。計画は変えず、ExecState だけで判定する |
| debug の制限 | `DebugEnabled` と `MaskInternalErrors` の組み合わせ（本番の設定に debug を足したもの）は起動時に拒否する。ステージングで使うときは `DebugRole` でロールを限定する。有効なら起動時に警告ログを出す |
| フィルタと並び順 | `List` / `HasMany` の `ListOption` に `Filter(arg, Eq(col))`（`Gte`・`Lte`・`Gt`・`Lt`・`In`・`Contains` も）と `SortBy(arg, map[enum値][]Order)` を書く。引数の型と列の型は起動時に照合する。条件は `sqlrepo.Cond` の許可リスト（演算子は固定、列は登録済みのもの）で SQL にし、値は必ずプレースホルダーで渡す。`Contains` の `%` と `_` はエスケープし、大文字・小文字は区別しない。条件はページの取得と `totalCount` の両方に入る。カーソルに並び順の署名を入れ、別の並び順のカーソルを拒否する |
| Go の値を取得元とするオブジェクト型 | `BindSource[T](r, "Weather")` でテーブルの無いオブジェクト型を登録し、フィールドは `Prop(func(T) V)`（値の一部）や `DeriveN` で書く。親から `Nested(v)`・`NestedOpt(v)`・`NestedList(v)` で入る（`v` は Batch の結果など、親の行の値）。子の集合は親の行の値から SQL なしで作る。値の中のキーから `BelongsTo` などでテーブルへ戻れる。サンプルは `Carrier.weather`（天気サービスを地点でまとめて 1 回呼ぶ）。どの `Nested` からも使われない `BindSource` は起動時に拒否する |
| Union / Interface | `OneOf(判別値, When(tag, fk, table, key)...)`（外部キーが NULL になりうるなら `WhenOpt`）。判別値で行ごとに参照先のテーブルを選び、分岐ごとに 1 回の取得にまとめる。`__typename` と型条件付きのフラグメントは選ばれた型で解決する。フィールドの型が Union / Interface であること、分岐の型がその実装・メンバーであること、判別値の重複を起動時に検証する。どの分岐にも当たらない行は null。サンプルは `interface Machine` と `Pilot.assignedTo` |
| コスト分析 | 計画の各集合の行数を見積もる（Lookup は 1、一覧・Connection は 親 × `first`、ページングの無いリストは 親 × `CostListEstimate`（既定 10）、BelongsTo・OneOf の分岐・Nested は 親と同じ）。コストは「SQL を発行する集合ごとに 1 + 推定行数（件数の取得は +1）+ Batch 1 回ごとに 1 + LoadEach は推定行数」。`Config.MaxCost`（既定 20000、0 で無制限）を超えたら I/O の前に `QUERY_TOO_COSTLY`（`extensions.cost`・`maxCost`）。同じ引数のエイリアスは 1 つの集合にまとまるのでコストも 1 回分。`Stats.Cost`、debug の `cost` と集合ごとの `estRows`、ログの `cost`、Playground の `config.json` の `maxCost` |
| Persisted Query | `Request.Extensions.persistedQuery.sha256Hash`（Apollo 互換）。`Config.PersistedQueries` が `apq` なら、ハッシュだけのリクエストを LRU（`APQCacheSize`）から引き、無ければ `PERSISTED_QUERY_NOT_FOUND`。本文とハッシュが来たら一致を確かめて登録する。`trusted` なら `Config.TrustedDocuments`（ハッシュ → 本文。起動時にハッシュを検証）にあるクエリだけを実行し、それ以外は `PERSISTED_QUERY_NOT_ALLOWED`。開発用の設定は `apq`、本番の既定は無効。サンプルサーバーは `GQLLITE_PERSISTED` と `GQLLITE_TRUSTED_DOCUMENTS`（クエリの配列かハッシュ → 本文の JSON） |
| OpenTelemetry | 本体は OpenTelemetry に依存しない。`Hooks.OnRequest`（リクエストの context を差し替え、終わりに Response を受け取る）を追加し、`FetchEvent`・`BatchEvent` に context と開始時刻を持たせた。`gqllite/otelgqllite.Hooks(tp)` がリクエストのスパン（operation 名・コスト・取得回数・エラーコード・テナント）と、その子の取得・Batch のスパンを作る。クエリ本文は既定では記録しない（`WithQuery()` で記録）。`CombineHooks` で `gqltest.Record` と併用できる |
| PostgreSQL | `sqlrepo` は MySQL の形（`` `識別子` `` と `?`）で SQL を組み立て、`Repo` が実行前に方言（`sqlrepo.Postgres`）に合わせて書き換える（`"識別子"`・`$n`・`Contains` は `ILIKE`・NULL の並び順を MySQL と揃える `NULLS FIRST/LAST`）。生成する SQL に文字列リテラルが無く、識別子は許可リストの文字だけなので、字句の置換で正しい。`VerifyDatabase` は `information_schema` を `current_schema()` で読む。ドライバは pgx（`stdlib`）。テストは `GQLLITE_TEST_PG_DSN` で同じ結合テストを PostgreSQL でも流し、CI に `postgres:16` を加えた。DDL は `example/carrier/db/schema_postgres.sql`（seed はそのまま使える） |
| JWT 認証 | `gqllite/jwtauth.New(Config)` が `Authenticator` を返す。HMAC（32 バイト以上）・固定の公開鍵・JWKS（定期的に取り直し、知らない `kid` では取り直す。ただし 30 秒に 1 回まで）。`exp` は必須、`iss`・`aud` は必須、アルゴリズムは鍵の種類に固定（`none` と、公開鍵を HMAC の鍵に使わせる攻撃を拒否）。テナントはクレーム（既定 `tenant_id`）からだけ取る。サンプルサーバーは `GQLLITE_JWT_*` があれば使い、`GQLLITE_ENV=production` でヘッダー認証のまま起動することを拒否する |
| Playground | Types タブ（現在の operation の結果と変数の TypeScript 型。Union / Interface は `__typename` で絞り込める判別可能 Union）、前回の実行のコストと上限、APQ で送るスイッチ（サーバーが `apq` のとき）、要約エラーの一覧（件数と path）、Debug にコストと推定行数 |

### v0.4 以降

- Mutation（別の設計が必要。トランザクションと認可の扱い）
- リクエストをまたいだデータのキャッシュ
- コストの重みをフィールドごとに指定する（今は行数だけ）

### PR #1 のプロトタイプからの移行

| プロトタイプの部品 | v0.1 での扱い |
|---|---|
| `schema.graphqls`（内部ディレクティブ付き） | **廃止**。§12.1 の形に書き直し、マッピングは `graph/` の登録コードへ移す |
| `catalog.go`（ディレクティブの解釈） | **廃止** → 登録 API（§5）で置き換える |
| `plan.go`（SELECT 列の和集合、制限、フィールド認可） | FetchPlan / ResponsePlan に分割して作り直す。制限の判定とフィールド収集は流用する |
| `sqlbuilder.go`（スコープ必須、0 件ガード、分割、`ROW_NUMBER()`、カーソル） | `gqllite/sqlrepo` の内部実装として流用する。`database/sql` から sqlx へ移行する |
| `executor.go`（幅優先、null 伝播） | 「階層 × 段」の実行と「最後に組み立て」に作り直す。null 伝播の規則とテストは流用する |
| `introspection.go`, `handler.go`, エラー・Config | ほぼ流用する（内部ディレクティブを隠す処理だけ削る） |
| `RequiredRow` | `Row[T]` と `DeriveN` に置き換える |
| `db/*.sql` | テスト用のフィクスチャとして残す（gqllite 本体は DDL を実行しない） |

---

## 19. 自己レビューと未解決事項

### 19.1 要求との対応

| 要求 | 対応する章 |
|---|---|
| 公開スキーマを純粋な契約にし、内部ディレクティブを埋め込まない | §4、ADR-2 廃止、ADR-9 |
| API・業務処理・DB マッピング・マイグレーションを独立に変更できる | §3、§13 |
| DDL を実行せず、マイグレーションに依存しない | §0.3、§6.5（照合は読み取りのみ） |
| 解決方法の 4 パターン | §5.3 |
| 依存の宣言から取得計画と入力を決め、不足を検出する | §6、§7.2 |
| 循環の拒否 | §6.5 |
| カスタム取得のバッチ化とその契約 | §8、§10.3 |
| 認可の 3 層の分離 | §10 |
| 取得計画とレスポンス計画の分離、多段解決 | §7 |
| Carrier の例と 4 つの変更シナリオ | §12、§13 |
| 保証の分類、拒否する条件、最小実装の範囲、テスト方針 | §14、§15、§18、§17 |

### 19.2 未解決事項とリスク

| # | 論点 | 現状の判断と、残るリスク |
|---|---|---|
| R1 | フィールド名の文字列（`c.Field("canDispatch", ...)`）は起動時にしか検査できない | **v0.2 で対応**: `gqllite gen` が定数を生成する（`schema.Carrier.CanDispatch`）。それまでは起動時エラーで検出する（本番に出る前に CI の起動テストで止まる） |
| R2 | `Col` のセレクタからフィールドを特定する方法 | ゼロ値の `*T` に対してセレクタを呼び、返ってきたポインタを `reflect` のフィールドのアドレスと比べる（`unsafe` は不要）。設計時に試作プログラムで、埋め込み構造体の探索と、フィールド以外を指すセレクタの拒否を確認した。埋め込み構造体とその先頭フィールドは同じアドレスになるため、**アドレスに加えて型も一致すること**を条件にする必要がある。セレクタが毎回同じフィールドを返すこと（条件分岐しないこと）は前提とし、検証はしない |
| R3 | `db` タグを持つ構造体を `domain` に置くと、ドメインが DB の列名を知ることになる | 指示どおり `db` タグを唯一の情報源にした。ドメインと DB の列名を切り離したい場合は、列定義だけを持つ `store` パッケージに構造体を分けてもよい（gqllite 側の変更は不要）。どちらにするかはアプリケーションの判断 |
| R4 | Batch 全体が失敗すると、行の数だけエラーが出る（20 行なら 20 件） | **v0.3 で対応**: 同じエラーを 1 件にまとめ、`extensions.affectedCount`・`affectedPaths` を付ける。件数の上限（`MaxErrors`）を超えた分は `TOO_MANY_ERRORS` 1 件にする。path ごとのエラーが必要なら `SummarizeErrors: false` |
| R5 | レスポンスを最後に組み立てるので、null 伝播で消える枝の下も取得する | **v0.3 で対応**: 各階層の後で、すべての位置で null になると確定した行の子のキーを集めない（ExecState だけで判定し、計画は変えない） |
| R6 | 機微な列を、広く公開される計算の入力に使うと間接的に漏れる | フレームワークでは防げない（§10.4）。**v0.2 で対応**: `gqllite explain` の逆引きで確認し、golden ファイルで変更をレビューに出す |
| R7 | `DeriveN` の上限が 4 個 | 5 個以上は `DeriveRow`（実行時の検査）か、**v0.2 の `DeriveStruct`**（起動時に構造体と照合）を使う |
| R8 | スコープの無い共有マスタ（国コードなど） | **v0.2 で対応**: `NewUnscopedTable(..., reason)`。理由を起動ログに出し、`explain` にも表示する |
| R9 | `Lookup` の引数（ID は文字列）から K への変換 | v0.1 は `string` / `int64` のみ。`"01"` と `1` のように、MySQL では同じ値として比較されるが Go のキーとしては違うものの扱いは、変換後の K で比較することで解消する |
| R10 | 計画のキャッシュ | **v0.3 で対応**: キーを「クエリ・operation・変数・認証の有無とロール」にしてキャッシュする。計画は実行中に変更しない（実行の状態は ExecState だけに持つ）ことをテストで確かめている |
| R11 | 業務関数の純粋性はフレームワークでは検査できない | 規約とレビューで担保する。panic だけは recover する |
| R12 | `estimatedArrival` のように、外部サービスが遅いとリクエスト全体が遅くなる | Batch ごとのタイムアウト（§8.5）で上限を決め、超えたら null + `TIMEOUT` で部分成功を返す |
