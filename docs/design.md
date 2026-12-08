# gqllite 設計書

> Query 専用・gqlgen 非依存の GraphQL サーバーフレームワーク（Go）＋スキーマ駆動ジェネレータ＋Vue 製 Playground

| 項目 | 内容 |
|---|---|
| ステータス | Draft v0.1 |
| 対象 | Go 1.23+ / PostgreSQL（第一対象）, MySQL 8, SQLite 3.25+ |
| 最終更新 | 2026-12-08 |

---

## 目次

0. [概要・ゴール・非ゴール](#0-概要ゴール非ゴール)
1. [設計判断（ADR）](#1-設計判断adr)
2. [全体アーキテクチャ](#2-全体アーキテクチャ)
3. [ユースケース一覧と実現手段](#3-ユースケース一覧と実現手段)
4. [「スキーマ／Config／コード」の三分割](#4-スキーマconfigコードの三分割)
5. [スキーマ仕様（ディレクティブ）](#5-スキーマ仕様ディレクティブ)
6. [ジェネレータ設計](#6-ジェネレータ設計)
7. [実行エンジン設計](#7-実行エンジン設計)
8. [DB マッピングと SQL 生成](#8-db-マッピングと-sql-生成)
9. [ページネーション](#9-ページネーション)
10. [認証・認可](#10-認証認可)
11. [セキュリティ（DoS 対策）](#11-セキュリティdos-対策)
12. [エラー仕様](#12-エラー仕様)
13. [可観測性](#13-可観測性)
14. [Introspection](#14-introspection)
15. [HTTP トランスポート](#15-http-トランスポート)
16. [Playground（Vue）](#16-playgroundvue)
17. [Config 仕様](#17-config-仕様)
18. [テスト戦略](#18-テスト戦略)
19. [ロードマップ](#19-ロードマップ)
20. [未決事項](#20-未決事項)
21. [付録 A：サンプルスキーマ全文](#付録-aサンプルスキーマ全文)

---

## 0. 概要・ゴール・非ゴール

### 0.1 目的

読み取り専用 API（BFF・管理画面・ダッシュボード・公開データ API）を、**スキーマを書くだけで N+1 なし・安全・観測可能**な状態で提供する。gqlgen が苦手とする「DB アクセス層の自動化」「生成速度」「手書きコードとの衝突」を解消する。

### 0.2 ゴール

| # | ゴール | 測定可能な基準 |
|---|---|---|
| G1 | スキーマ 1 箇所で完結 | 外部 YAML（gqlgen.yml 相当）不要。生成設定は CLI フラグのみ |
| G2 | N+1 ゼロを構造的に保証 | 任意クエリの SQL 発行数 ≤ `深さ × リレーション種類数`。テストで回数をアサート可能 |
| G3 | 高速な生成 | 100 型規模のスキーマで生成 < 1 秒（`go/packages` 不使用） |
| G4 | 実行時リフレクションなし | 生成コードは静的ディスパッチ（switch）のみ |
| G5 | 型不一致はコンパイルエラー | スキーマと Go 構造体の不整合はジェネレータの lint か `go build` で検出 |
| G6 | 本番安全なデフォルト | `mode: production` で introspection / playground / 詳細エラーはすべて OFF |
| G7 | Postman 並みの Playground | タブ・コレクション・環境変数・履歴・SQL デバッグ表示 |

### 0.3 非ゴール

- Mutation / Subscription（パース段階で `OPERATION_NOT_SUPPORTED` を返す）
- Apollo Federation / Schema Stitching
- `@defer` / `@stream`（v1 範囲外。将来検討）
- 任意の ORM との統合（SQL 生成は自前。`database/sql` 互換ドライバのみ想定）

---

## 1. 設計判断（ADR）

| ID | 判断 | 理由 | 却下した代替案 |
|---|---|---|---|
| ADR-1 | **レベル単位（幅優先）実行**で DataLoader を flush する | 待ち時間ゼロ・バッチ境界が決定的・SQL 回数が予測可能 | 時間待ち方式（`wait_ms`）: レイテンシ増・非決定的 |
| ADR-2 | 生成設定はスキーマのディレクティブと CLI フラグのみ | 二重管理の排除 | gqlgen.yml 方式 |
| ADR-3 | パーサ／バリデータは v1 で `vektah/gqlparser/v2` を **内部 interface の背後で**利用し、v2 で自前実装に差し替え可能にする | 仕様準拠の検証済み実装を流用して早く立ち上げる。gqlparser は gqlgen 本体ではなく独立ライブラリ | 最初から自前: 工数大・仕様バグのリスク |
| ADR-4 | 生成コードは interface と実行コードのみ。ユーザーのファイルには一切触れない | gqlgen の resolver.go 再生成による衝突の解消 | resolver スタブ生成・マージ |
| ADR-5 | 設定を「スキーマ／Config／コード（Options）」の三つに分ける | 認証関数や DB ハンドルは YAML に書けないため | スキーマと Config の二分割 |
| ADR-6 | ジェネレータは `go/parser` で `@goModel` の参照先パッケージだけを構文解析する（型チェックなし） | `go/packages` の読み込みが gqlgen の遅さの主因 | `go/packages` + `go/types` |
| ADR-7 | 内部用ディレクティブは introspection と公開 SDL から必ず除外する | DB カラム名・ロール名の漏洩防止 | 公開する: 情報漏洩 |
| ADR-8 | `@auth` を付けられるのは Nullable フィールドだけ（lint でエラー） | 拒否時の null が親に伝播して親ごと消える事故を防ぐ | 実行時警告のみ |

---

## 2. 全体アーキテクチャ

### 2.1 リポジトリ構成

```
gqllite-lab/
├── cmd/gqllite/              # CLI: generate / check / sdl / watch
├── gqllite/                  # ランタイム（ユーザーが import する公開パッケージ）
│   ├── server.go             # http.Handler, Options
│   ├── config.go             # Config 構造体・読み込み・プリセット
│   ├── schema/               # コンパイル済みスキーマ表現
│   ├── parse/                # パーサ／バリデータの抽象（ADR-3）
│   ├── cache/                # AST / 検証結果の LRU キャッシュ
│   ├── limits/               # 深さ・エイリアス・コスト・トークン数
│   ├── exec/                 # プランナ・レベル単位実行・null 伝播・レスポンス生成
│   ├── loader/               # バッチローダー基盤
│   ├── sqlgen/               # SQL ビルダー（方言: postgres / mysql / sqlite）
│   ├── auth/                 # Principal, @auth 判定
│   ├── gqlerr/               # エラー型・コード・マスキング
│   ├── introspection/        # __schema / __type
│   ├── observe/              # 構造化ログ・OTel・debug 拡張
│   └── playground/           # go:embed 済みの Vue ビルド成果物
├── internal/codegen/         # ジェネレータ本体
├── playground/               # Vue 3 ソース（Vite）
├── examples/drone/           # サンプル（付録 A のスキーマ）
└── docs/
```

### 2.2 リクエスト処理フロー

```
HTTP Request
  │
  ├─[15] トランスポート      メソッド/Content-Type 判定, body サイズ上限, CORS
  ├─[10] 認証               Options.Authenticator → Principal を ctx に格納
  ├─[11] Persisted Query    APQ ハッシュ解決 / allowlist 照合
  ├─[7]  パース             キャッシュ参照（キー: sha256(query)）→ ミスならパース（トークン数上限）
  ├─[7]  検証               仕様検証（キャッシュ済み）, Mutation/Subscription 拒否
  ├─[11] 静的制限           深さ → エイリアス → コスト（変数適用後）
  ├─[14] Introspection 判定 無効時は __schema/__type を拒否
  ├─[7]  プラン             @skip/@include 評価, フィールド収集, SQL カラム計画
  ├─[7]  実行               レベル単位実行, ローダー flush, 認可, null 伝播
  ├─[12] エラー整形          マスキング, extensions.code 付与
  ├─[13] 観測               アクセスログ, スロークエリ WARN, debug 拡張
  ▼
HTTP Response
```

---

## 3. ユースケース一覧と実現手段

| カテゴリ | ユースケース | 実現手段 | 該当章 | Phase |
|---|---|---|---|---|
| ① 基本 | 単一・複数フィールド, 階層取得 | 生成された静的ディスパッチ | 6, 7 | 1 |
| | 変数・エイリアス・Fragment | パーサ／バリデータ, フィールド収集 | 7 | 1 |
| | `@include` / `@skip` | プラン時に評価 | 7 | 1 |
| | Union / Interface | `__typename` 判定, Inline Fragment の型条件 | 7, 8 | 2 |
| | カスタムスカラー | `@goType` + Marshal/Unmarshal interface | 5, 6 | 1 |
| ② 性能 | N+1 防止（1:1 / N:1 / 1:N / N:N） | `@belongsTo` / `@hasMany` / `@manyToMany` + レベル単位 flush | 7, 8 | 2 |
| | SELECT 句最適化 | プラン時に必要カラムと FK を計算 | 8 | 2 |
| | AST キャッシュ | LRU（パース＋検証結果） | 7 | 1 |
| | 兄弟フィールドの並列解決 | 同一レベル内でリゾルバを並列実行（上限付き） | 7 | 2 |
| ③ ページング | カーソル（Keyset） | `@paginate` → Connection 自動生成 | 9 | 3 |
| | 件数上限 | `min(@paginate.maxFirst, max_page_size)` | 9 | 3 |
| ④ 認証認可 | ヘッダー連携 | `Options.Authenticator` | 10 | 4 |
| | フィールド単位の認可 | `@auth` | 10 | 4 |
| | CORS | Config `http.cors` | 15 | 1 |
| ⑤ DoS 対策 | 深さ制限 | `limits.Depth` | 11 | 4 |
| | エイリアス・複雑度制限 | `limits.Alias`, `@cost` + `limits.Cost` | 11 | 4 |
| | Introspection の環境別制御 | Config `introspection_enabled` | 14 | 1 |
| | Persisted Query / allowlist | Config `persisted_queries` | 11 | 5 |
| ⑥ エラー・観測 | 部分成功 | null 伝播アルゴリズム | 7, 12 | 1 |
| | エラーマスキング | `mask_internal_errors` | 12 | 1 |
| | アクセスログ | 構造化 JSON ログ | 13 | 4 |
| | トレーシング | OpenTelemetry | 13 | 5 |
| ⑦ DX | Playground | Vue 製、go:embed で同梱 | 16 | 6 |
| | 型不一致の検知 | 生成時 lint + コンパイルエラー | 6 | 1 |
| | クライアント型生成 | TS 型 / Vue composable（任意） | 6 | 6 |

---

## 4. 「スキーマ／Config／コード」の三分割

| 書く場所 | 判断基準 | 例 |
|---|---|---|
| **スキーマ（.graphqls）** | 「何が・どの型で・どこから取れるか」。デプロイ環境に依存しない契約とマッピング | 型, Null 許容, DB テーブル/カラム, リレーション, 必要ロール, フィールドコスト, ページ上限 |
| **Config（YAML / 環境変数）** | 「どれだけ許すか・環境ごとに変えるか」。再ビルドなしで変更したい値 | 深さ上限, タイムアウト, Playground ON/OFF, CORS, ログ閾値 |
| **コード（`gqllite.Options`）** | 「実行時のオブジェクト・関数」。YAML では表現できないもの | `*sql.DB`, Authenticator, Resolver 実装, Logger, カスタムスカラー実装 |

```go
srv := gqllite.New(generated.Schema, gqllite.Options{
    Config:        cfg,                    // gqllite.LoadConfig("config.yaml")
    DB:            db,                     // *sql.DB
    Dialect:       sqlgen.Postgres,
    Resolvers:     &resolvers.Root{...},   // 生成された interface を実装したもの
    Authenticator: auth.JWT(jwtKeyFunc),   // func(*http.Request) (auth.Principal, error)
    Logger:        slog.Default(),
})
http.Handle("/", srv)
```

---

## 5. スキーマ仕様（ディレクティブ）

### 5.1 標準要素

- `type Query { ... }` のみを書く。`Mutation` / `Subscription` があれば生成エラー
- Object / Interface / Union / Enum / Input / Scalar はすべて利用できる
- Connection / Edge / PageInfo は **書かない**（`@paginate` から自動生成。§9）

### 5.2 ディレクティブ一覧

すべて「内部用」で、introspection と公開 SDL からは除外される（ADR-7）。ジェネレータが定義を内蔵しているため、ユーザーが `directive @...` を宣言する必要はない（宣言してもよい。同一なら無視し、異なれば生成エラー）。

```graphql
# ---- Go マッピング ----
directive @goModel(model: String!) on OBJECT | INPUT_OBJECT | INTERFACE | UNION | ENUM
directive @goType(type: String!) on SCALAR
directive @goField(name: String!) on FIELD_DEFINITION
directive @resolver on FIELD_DEFINITION

# ---- DB マッピング ----
directive @table(name: String!, pk: [String!] = ["id"]) on OBJECT
directive @dbColumn(name: String!) on FIELD_DEFINITION
directive @belongsTo(fk: String!, references: String = "id") on FIELD_DEFINITION
directive @hasMany(fk: String!, references: String = "id", orderBy: [String!] = ["id"]) on FIELD_DEFINITION
directive @manyToMany(through: String!, fk: String!, otherFk: String!, orderBy: [String!] = ["id"]) on FIELD_DEFINITION
directive @lookup(by: String = "id") on FIELD_DEFINITION
directive @discriminator(column: String!) on INTERFACE | UNION
directive @variant(value: String!) on OBJECT

# ---- ページング・コスト・認可 ----
directive @paginate(maxFirst: Int, defaultFirst: Int) on FIELD_DEFINITION
directive @cost(value: Int = 1, multipliers: [String!], assumedSize: Int) on FIELD_DEFINITION
directive @auth(roles: [String!]!) on FIELD_DEFINITION | OBJECT
```

### 5.3 各ディレクティブの仕様

| ディレクティブ | 意味 | 制約（違反すると生成エラー） |
|---|---|---|
| `@goModel` | 既存の Go 型に対応付ける。省略時は `models_gen.go` に構造体を生成 | 参照先パッケージを `go/parser` で解析でき、型が存在すること |
| `@goType` | スカラーの Go 型。型は `gqllite.Scalar` interface（`MarshalGQL` / `UnmarshalGQL`）を満たすか、組み込みアダプタがあること | 組み込みアダプタ: `time.Time`, `json.RawMessage`, `github.com/shopspring/decimal.Decimal` |
| `@goField` | Go 構造体のフィールド名がスキーマと異なる場合に指定 | 指定したフィールドが存在すること |
| `@resolver` | 必ずユーザー実装のリゾルバで解決する | — |
| `@table` | この型が対応するテーブルと主キー | `@goModel` の構造体か生成構造体のどちらかであること |
| `@dbColumn` | カラム名の上書き。省略時は `snake_case(fieldName)` | 親型が `@table` を持つこと |
| `@belongsTo` | **自テーブル**に外部キーがある（N:1 / 1:1）。戻り値は単一オブジェクト | 戻り値の型が `@table` を持つこと。fk は自テーブルのカラム |
| `@hasMany` | **相手テーブル**に外部キーがある（1:N）。戻り値はリストか Connection | 戻り値の要素型が `@table` を持つこと |
| `@manyToMany` | 中間テーブル経由（N:N） | 同上 |
| `@lookup` | Query 直下で主キー（または一意カラム）による 1 件取得を自動生成 | Query のフィールドで、引数名が `by` と一致すること |
| `@discriminator` / `@variant` | 単一テーブル継承の Union / Interface を判別するカラムと値 | すべての実装型に `@variant` があること |
| `@paginate` | Connection 型の自動生成とページ上限 | フィールドがリスト型であること（Connection に書き換えられる） |
| `@cost` | 複雑度計算のコスト（§11.3） | multipliers に挙げた引数が Int 型であること |
| `@auth` | 必要なロール（いずれか一つを持てばよい）。OBJECT に付けると、その型を返す全フィールドに適用 | **付けるフィールドは Nullable であること**（ADR-8） |

### 5.4 フィールド解決の優先順位

各フィールドは次の順に解決方法が決まる。どれにも当てはまらなければ生成エラー（解決方法のヒントを表示）。

1. `@resolver` → ユーザー実装のリゾルバ
2. `@belongsTo` / `@hasMany` / `@manyToMany` → 自動 SQL ＋ ローダー
3. Query 直下の `@lookup` / `@paginate` → 自動 SQL
4. `@goField` で指定した構造体フィールド、または名前が一致するフィールド（`speedKmh` → `SpeedKmh`。`ID` などの頭字語は正規化して比較）→ 直接参照
5. 同名のメソッド `func (T) SpeedKmh() float64` → 呼び出し（`(ctx)` を受け取る、または `error` を返す形も可）

---

## 6. ジェネレータ設計

### 6.1 CLI

```
gqllite generate --schema "schema/**/*.graphqls" --out ./graph/generated --pkg generated [--ts ./web/src/gql] [--vue]
gqllite check    --schema ...      # lint のみ（CI 向け）
gqllite sdl      --schema ...      # 内部ディレクティブを除いた公開 SDL を出力
gqllite watch    --schema ... ...  # ファイル監視して再生成（デバウンス 100ms）
```

`//go:generate gqllite generate ...` で呼び出す想定。設定ファイルは持たない（ADR-2）。

### 6.2 処理パイプライン

```
.graphqls 群 ─► パース ─► マージ ─► ディレクティブ解釈 ─► Go 型解決（go/parser） ─► lint
                                                                               │
                         ┌─────────────────────────────────────────────────────┘
                         ▼
               中間表現（IR: Type / Field / Relation / Resolution）
                         │
       ┌─────────┬───────┼─────────┬──────────┬────────────┐
       ▼         ▼       ▼         ▼          ▼            ▼
   schema.go models.go resolvers.go exec.go  sql.go   public.graphqls (+ TS / Vue)
```

### 6.3 生成物

| ファイル | 内容 |
|---|---|
| `schema_gen.go` | コンパイル済みスキーマ（型表・フィールド表を Go のリテラルとして埋め込む。起動時のパースが不要） |
| `models_gen.go` | `@goModel` のない Object / Input / Enum の構造体。Enum には `IsValid` / `MarshalGQL` / `UnmarshalGQL` |
| `resolvers_gen.go` | 型ごとのリゾルバ interface（`@resolver` 付きフィールドと、自動解決できない root フィールドだけ） |
| `exec_gen.go` | フィールドディスパッチ（`switch fieldName`）、引数のデコード、スカラーの直列化 |
| `sql_gen.go` | テーブルのメタデータ、フィールド→カラム表、Scan 関数、リレーションごとのローダー定義 |
| `public.graphqls` | 公開 SDL（introspection と同じ内容） |
| `*.ts` / `use*.ts` | （任意）TypeScript 型、Vue composable |

#### 生成コードのイメージ

```go
// Code generated by gqllite. DO NOT EDIT.

type QueryResolver interface {
    Search(ctx context.Context, args QuerySearchArgs, sel gqllite.Selection) ([]SearchResult, error)
}

type CarrierResolver interface {
    StatusLabel(ctx context.Context, obj *domain.Carrier) (string, error)
}

type ResolverRoot interface {
    Query() QueryResolver
    Carrier() CarrierResolver
}

// exec_gen.go（抜粋）
func (e *executor) fieldCarrier(n *exec.Node, f *exec.Field, obj *domain.Carrier) {
    switch f.Name {
    case "id":
        n.SetScalar(f, gqllite.MarshalID(obj.ID))
    case "speedKmh":
        n.SetScalar(f, gqllite.MarshalFloat(obj.SpeedKmh)) // フィールドが無ければコンパイルエラー（G5）
    case "mountedDrone":
        n.Defer(f, loaderCarrierMountedDrone, obj.DroneID) // レベル末尾で flush（§7）
    case "statusLabel":
        n.Resolve(f, func(ctx context.Context) (any, error) {
            return e.r.Carrier().StatusLabel(ctx, obj)
        })
    case "__typename":
        n.SetScalar(f, gqllite.MarshalString("Carrier"))
    }
}
```

### 6.4 lint ルール

| ID | ルール | 重大度 |
|---|---|---|
| L001 | `Mutation` / `Subscription` が定義されている | error |
| L002 | フィールドの解決方法が決まらない（§5.4） | error |
| L003 | `@auth` が non-null フィールドに付いている | error |
| L004 | `@belongsTo` の fk が自テーブルに存在しない（`@goModel` 構造体にも対応フィールドがない） | error |
| L005 | `@paginate` がリスト以外に付いている | error |
| L006 | `@hasMany` のリストに `@paginate` も `@cost(assumedSize)` もない（無制限リスト） | warn |
| L007 | 同じテーブルに対して異なる `@table` 型が pk 違いで定義されている | warn |
| L008 | Union / Interface を DB で解決するのに `@discriminator` がない | error（`@resolver` があれば除外） |
| L009 | 循環参照があり、すべての経路で `@cost` が 0 | warn |

### 6.5 gqlgen との比較（差別化ポイント）

| 観点 | gqlgen | gqllite |
|---|---|---|
| 設定 | スキーマ + gqlgen.yml | スキーマのみ |
| 生成速度 | `go/packages` で遅い | `go/parser` のみ |
| N+1 | dataloader を手書き | ディレクティブから自動生成 |
| SELECT 最適化 | 手書き（`CollectFields`） | 自動 |
| リゾルバファイル | 再生成で衝突しやすい | ユーザーのファイルに触れない |
| 実行 | interface + 一部リフレクション | 静的ディスパッチ |
| クライアント | 別ツールが必要 | TS 型 / Vue composable を任意で出力 |

---

## 7. 実行エンジン設計

### 7.1 キャッシュ

- キー: `sha256(query)`。値: パース済み AST ＋検証結果 ＋静的解析結果（深さ・エイリアス数）
- LRU（`ast_cache_size`）。検証エラーになったクエリもキャッシュする（DoS 的な再送への対策）
- 変数に依存する処理（`@skip` / `@include`、コストの multiplier、SELECT カラム計画）は**キャッシュしない**。実行ごとに計算する

### 7.2 プラン

1. operation を選ぶ（`operationName`）。Query 以外なら `OPERATION_NOT_SUPPORTED`
2. 変数を型変換・検証する（`BAD_USER_INPUT`）
3. 静的制限: 深さ（キャッシュ値）→ エイリアス（キャッシュ値）→ コスト（変数を適用して計算）

### 7.3 レベル単位実行（ADR-1）

```
type Node struct {        // レスポンスツリーの 1 オブジェクト
    parent   *Node
    typ      *schema.Object
    value    any            // Go のオブジェクト
    fields   []*Field       // 収集済みフィールド（@skip/@include, 型条件を適用済み）
    out      []OutValue     // 出力（フィールド順を保持）
    nulled   bool
}

frontier := []*Node{ root }
for len(frontier) > 0 {
    // Phase A: 収集と分類
    for each node in frontier:
        for each field in node.fields:
            switch resolution(field):
            case Direct:   node.SetScalar / 子 Node を作って next に追加
            case Loader:   loader.Register(key) → pending に追加
            case Resolver: resolvers に追加

    // Phase B: ディスパッチ（並列）
    errgroup(limit = resolver_concurrency):
        - 全ローダーを flush（ローダー 1 種につき 1 クエリ。max_batch を超えたら分割）
        - Resolver を並列実行

    // Phase C: 値の補完
    for each pending/resolved result:
        completeValue(): 型チェック, スカラー直列化, リスト展開
        オブジェクトなら子 Node を作って next に追加
        エラーなら null 伝播（7.4）→ 消えた部分木は next から除外

    frontier = next
}
```

**SQL 発行数の上限**: レベル L で使われるローダーの種類数を k_L とすると、合計は Σ k_L × ⌈キー数 / max_batch⌉ になる。テストではこれをアサートする（§18）。

#### カスタムリゾルバの中からローダーを呼ぶ場合

`gqllite.Load(ctx, loader, key)` はブロッキング API として提供する。リゾルバの goroutine 数を数えておき、**実行中のリゾルバがすべてローダー待ちになった時点**で該当ローダーを flush する（待ち時間ゼロのアイドル検知）。時間待ちは使わない。

### 7.4 null 伝播（部分成功）

1. フィールドでエラーが起きたら `errors` に `{message, path, extensions.code}` を追加する
2. そのフィールドが Nullable なら `null` を設定して終わり
3. non-null なら親 Node を `nulled = true` にし、親フィールドについて 2 から繰り返す（root まで届いたら `data: null`）
4. `nulled` になった Node の子孫は frontier から除外し、以降の SQL を発行しない

### 7.5 タイムアウトとキャンセル

- `query_timeout_sec` で `context.WithTimeout`。期限切れになったら、未解決のフィールドを `TIMEOUT` エラーにして部分結果を返す
- クライアントが切断したら ctx をキャンセルし、DB クエリも中断する

### 7.6 レスポンス直列化

フィールド順を保持した出力ツリーを、自前の JSON ライタでストリーム書き出しする（`map` は使わない）。

---

## 8. DB マッピングと SQL 生成

### 8.1 SELECT カラム計画

あるレベルで `@table` 型 T を取得するときに SELECT するカラムは、次の和集合になる。

- 選択されたスカラーフィールドのカラム（`@dbColumn` か snake_case）
- 主キー（常に）
- 選択された `@belongsTo` の fk（子の取得に必要）
- `@hasMany` の references カラム（通常は pk）
- `@discriminator` カラム
- `@resolver` フィールドが `@requires(columns: [...])` を持つ場合はそのカラム（§20 未決事項）

**同じローダーへの複数の要求**（エイリアスなどで選択が異なる場合）は、カラムの和集合をとって 1 クエリにまとめる。

### 8.2 リレーションごとの SQL（PostgreSQL の例）

**@belongsTo（N:1）**: `Carrier.mountedDrone @belongsTo(fk: "drone_id")`

```sql
SELECT id, name, battery FROM drones WHERE id = ANY($1)
```

**@hasMany（1:N、ページングなし）**: `Carrier.logs @hasMany(fk: "carrier_id")`

```sql
SELECT id, carrier_id, message FROM flight_logs WHERE carrier_id = ANY($1) ORDER BY carrier_id, id
```

**@hasMany ＋ @paginate（親ごとに first 件）**: 一番難しいケース。ウィンドウ関数を使う。

```sql
SELECT * FROM (
  SELECT d.id, d.name, d.carrier_id,
         ROW_NUMBER() OVER (PARTITION BY d.carrier_id ORDER BY d.id) AS __rn
  FROM drones d
  WHERE d.carrier_id = ANY($1)
    AND (d.id) > ($2)              -- after カーソル（あれば）
) t
WHERE t.__rn <= $3                 -- first + 1（hasNextPage 判定用）
ORDER BY t.carrier_id, t.__rn
```

`totalCount` が選択されている場合に限り、別クエリ `SELECT carrier_id, COUNT(*) ... GROUP BY carrier_id` を同じレベルで並列に発行する。

**@manyToMany**:

```sql
SELECT j.carrier_id AS __parent, t.id, t.label
FROM carrier_tags j JOIN tags t ON t.id = j.tag_id
WHERE j.carrier_id = ANY($1)
ORDER BY j.carrier_id, t.id
```

### 8.3 方言

```go
type Dialect interface {
    Placeholder(i int) string            // $1 / ?
    InList(col string, n int) string     // = ANY($1) / IN (?,?,?)
    SupportsArrayParam() bool
    QuoteIdent(s string) string
}
```

MySQL / SQLite では `IN (?, ...)` を使い、`max_batch` で分割する。

### 8.4 Union / Interface

- 単一テーブル継承: `@discriminator(column: "kind")` と各型の `@variant(value: "...")` を使う。カラム計画は**全実装型が選択したカラムの和集合**
- 複数テーブルにまたがる Union（例: 検索結果）は `@resolver` で解決する。返り値は `gqllite.Typed{TypeName, Value}`、またはモデルが `GQLTypeName() string` を実装する

### 8.5 Root フィールドの自動解決とリゾルバ用ヘルパ

- `@lookup`: `SELECT ... FROM t WHERE <by> = $1`（ローダー経由なので、同一レベルの複数 lookup もまとまる）
- `@paginate`（root）: フィルタなしの Keyset 一覧
- フィルタ付きの一覧などはリゾルバで実装する。そのためのヘルパを提供する:

```go
func (r *queryResolver) Carriers(ctx context.Context, args generated.QueryCarriersArgs, sel gqllite.Selection) (*gqllite.Page[domain.Carrier], error) {
    q := sqlgen.SelectFor[domain.Carrier](sel)             // 必要カラムは計画済み
    if args.Filter != nil && args.Filter.Status != nil {
        q = q.Where("status = ?", *args.Filter.Status)
    }
    return gqllite.Paginate(ctx, r.db, q, args.PageArgs)   // Keyset ページング
}
```

---

## 9. ページネーション

### 9.1 自動生成される型

`drones(...): [Drone!]! @paginate` と書くと、次のように書き換えられる。

```graphql
drones(first: Int, after: String): DroneConnection!

type DroneConnection { edges: [DroneEdge!]!  nodes: [Drone!]!  pageInfo: PageInfo!  totalCount: Int! }
type DroneEdge       { cursor: String!  node: Drone! }
type PageInfo        { hasNextPage: Boolean!  endCursor: String }
```

v1 は前方向のみ（`first` / `after`）。`last` / `before` は Phase 3 以降に検討する。

### 9.2 件数上限

- 実効上限 = `min(@paginate.maxFirst ?? ∞, config.max_page_size)`
- `first` 省略時 = `@paginate.defaultFirst ?? config.default_page_size`
- 上限を超えたら**エラー**（`BAD_USER_INPUT`）にする。黙って切り詰めるとクライアントのバグを隠すため。Config `page_size_overflow: error | clamp` で変更可能

### 9.3 カーソル

- 内容: `orderBy` カラムの値の組（Keyset）を JSON にして base64url でエンコード
- `cursor_secret` が設定されていれば HMAC-SHA256 で署名し、改ざんされたカーソルは `BAD_USER_INPUT` にする
- 不透明な値としてクライアントに渡す。フォーマットは非公開

---

## 10. 認証・認可

### 10.1 認証（コードで指定）

```go
type Principal interface {
    Subject() string
    HasRole(role string) bool
}
type Authenticator func(r *http.Request) (Principal, error)
```

- 返された Principal は ctx に格納され、`auth.From(ctx)` で取得できる
- Authenticator がエラーを返した場合: Config `auth.reject_invalid_token: true` なら HTTP 401。false なら匿名として続行する（公開フィールドは取得可能）

### 10.2 認可（`@auth`）

- 判定はフィールドを解決する**前**に行う（拒否されたフィールドは SQL を発行しない）
- 未認証なら `UNAUTHENTICATED`、ロールが足りなければ `FORBIDDEN`。値は null（Nullable のみ許可: ADR-8）
- プラン時にも判定し、拒否されるフィールドのカラムは SELECT から外す
- 拡張点として `Options.Authorizer func(ctx, field FieldInfo, p Principal) error` を用意し、ロール以外の判定（テナント境界など）を差し込めるようにする

---

## 11. セキュリティ（DoS 対策）

### 11.1 チェックの順序（安いものから）

| 順 | チェック | 失敗時のコード | タイミング |
|---|---|---|---|
| 1 | body サイズ `max_request_body_bytes` | HTTP 413 | 読み込み時 |
| 2 | バッチ配列の件数 `max_batch_operations` | `BAD_REQUEST` | 読み込み時 |
| 3 | Persisted Query の照合 | `PERSISTED_QUERY_NOT_FOUND` / `PERSISTED_QUERY_NOT_ALLOWED` | パース前 |
| 4 | トークン数 `max_tokens` | `GRAPHQL_PARSE_FAILED` | パース中 |
| 5 | 深さ `max_query_depth` | `QUERY_TOO_DEEP` | キャッシュ |
| 6 | エイリアス数 `max_aliases` | `TOO_MANY_ALIASES` | キャッシュ |
| 7 | コスト `max_query_complexity` | `QUERY_TOO_COMPLEX` | 変数適用後 |
| 8 | Introspection の可否 | `INTROSPECTION_DISABLED` | 検証後 |
| 9 | 実行タイムアウト | `TIMEOUT` | 実行中 |

### 11.2 深さの定義

フラグメントを展開した後のフィールドのネスト数。`__typename` は数えない。introspection の `ofType` のネストも数える（`ofType` 攻撃への対策）。

### 11.3 コストの計算

```
cost(selectionSet) = Σ cost(field)
cost(field) = value(field) + mult(field) × cost(field.selectionSet)

value(field) = @cost.value ?? (スカラー: 0, オブジェクト: 1)
mult(field)  = 次のうち最初に決まったもの
               ① @cost.multipliers に挙げた引数の値の積
               ② @paginate フィールドなら実効 first
               ③ @cost.assumedSize
               ④ リスト型なら config.default_list_size（既定 10）
               ⑤ 1
```

Playground では送信前に同じ計算をして表示する（§16）。

### 11.4 Persisted Query

| モード | 挙動 | 想定環境 |
|---|---|---|
| `off` | 任意のクエリを受け付ける | 開発 |
| `apq` | Apollo APQ 互換（`extensions.persistedQuery.sha256Hash`）。キャッシュ用途 | ステージング / 公開 API |
| `allowlist` | 事前登録したハッシュのみ実行する。`gqllite persisted export` で `.graphql` ファイル群から生成 | 自社フロント専用の本番 |

---

## 12. エラー仕様

### 12.1 レスポンス形式

```json
{
  "data": { "carrier": { "id": "1", "secretCode": null } },
  "errors": [{
    "message": "forbidden",
    "path": ["carrier", "secretCode"],
    "locations": [{ "line": 3, "column": 5 }],
    "extensions": { "code": "FORBIDDEN", "requestId": "01JF..." }
  }]
}
```

### 12.2 コード一覧

| code | 意味 | ユーザーに見せるメッセージ |
|---|---|---|
| `GRAPHQL_PARSE_FAILED` | 構文エラー | そのまま |
| `GRAPHQL_VALIDATION_FAILED` | 仕様検証エラー | そのまま |
| `OPERATION_NOT_SUPPORTED` | Mutation / Subscription | そのまま |
| `BAD_USER_INPUT` | 変数・引数・カーソルが不正 | そのまま |
| `QUERY_TOO_DEEP` / `TOO_MANY_ALIASES` / `QUERY_TOO_COMPLEX` | 制限超過 | 上限値と実測値を含める |
| `INTROSPECTION_DISABLED` | 本番での introspection | そのまま |
| `PERSISTED_QUERY_NOT_FOUND` / `PERSISTED_QUERY_NOT_ALLOWED` | APQ / allowlist | そのまま |
| `UNAUTHENTICATED` / `FORBIDDEN` | 認証・認可 | 固定文言 |
| `TIMEOUT` | 実行タイムアウト | 固定文言 |
| `INTERNAL_SERVER_ERROR` | それ以外すべて | **マスク対象** |

### 12.3 マスキング

- リゾルバが返した error のうち `gqlerr.Public`（`gqlerr.New(code, msg)` で作ったもの）はそのまま返す
- それ以外の error（DB エラーなど）は `mask_internal_errors: true` のとき `"internal error"` ＋ `requestId` に置き換え、元のエラーとスタックはログにだけ出す
- `false`（開発）のときは `extensions.detail` に元のメッセージ、`extensions.stack` にスタックを付ける
- リゾルバの panic は recover して `INTERNAL_SERVER_ERROR` にし、そのフィールドだけを失敗させる

### 12.4 HTTP ステータス

GraphQL over HTTP 仕様に従う。

- `Accept: application/graphql-response+json`: リクエストエラー（パース・検証・制限）は 400、実行時エラーを含む部分成功は 200
- `Accept: application/json`（従来形式）: 常に 200（body サイズ超過の 413 と、認証拒否設定時の 401 を除く）

---

## 13. 可観測性

### 13.1 アクセスログ（1 リクエスト 1 行、JSON）

```json
{
  "time": "2026-12-08T10:00:00Z", "level": "INFO", "msg": "graphql",
  "request_id": "01JF...", "operation_name": "CarrierDetail", "operation_hash": "a1b2c3...",
  "persisted": false, "cache_hit": true,
  "depth": 4, "aliases": 2, "cost": 132,
  "duration_ms": 18.4, "parse_ms": 0, "validate_ms": 0, "execute_ms": 17.9,
  "sql_count": 3, "sql_ms": 12.1, "levels": 4,
  "error_count": 1, "error_codes": ["FORBIDDEN"],
  "subject": "user:42", "client_name": "web", "client_version": "1.4.0"
}
```

- `duration_ms > slow_query_threshold_ms` のときは level=WARN にし、`query`（log_query_text が true の場合）を含める
- 変数は `log_variables: false` が既定。true でも `log_redact_keys`（password, token など）はマスクする
- `client_name` / `client_version` は `apollographql-client-name` 互換のヘッダーから取る

### 13.2 OpenTelemetry

- スパン: `graphql.request` → `graphql.parse` / `graphql.validate` / `graphql.execute` → `graphql.level[n]` → `db.query`（ローダー単位）
- フィールド単位のスパンはコストが高いので既定で OFF（`tracing.field_spans`）

### 13.3 デバッグ拡張（Playground 連携）

`debug_enabled: true` かつリクエストヘッダー `X-Gqllite-Debug: 1` があるときだけ、レスポンスの `extensions.debug` に次を付ける。

```json
{
  "timing": { "parse": 0.1, "validate": 0.2, "execute": 17.9 },
  "levels": [
    { "depth": 1, "ms": 3.2, "loaders": [{ "name": "Query.carrier@lookup", "keys": 1, "batches": 1, "ms": 2.9 }] },
    { "depth": 2, "ms": 6.0, "loaders": [{ "name": "Carrier.drones@hasMany", "keys": 1, "batches": 1, "ms": 5.4 }],
      "resolvers": [{ "path": "carrier.statusLabel", "ms": 0.4 }] }
  ],
  "sql": [
    { "loader": "Carrier.drones@hasMany", "text": "SELECT ...", "args": 3, "rows": 11, "ms": 5.4 }
  ],
  "warnings": ["N+1 suspected: resolver Carrier.statusLabel called gqllite.Load 10 times in level 2"]
}
```

---

## 14. Introspection

- `__schema` / `__type` / `__typename` を仕様どおりに実装する。互換性は graphql-js の `getIntrospectionQuery()`（`includeDeprecated`, `specifiedByUrl`, `isRepeatable` を含む）の出力で検証する
- 内部ディレクティブ（§5.2 のすべて）は `__schema.directives` と各要素の出力から除外する（ADR-7）
- `introspection_enabled: false` のとき:
  - `__schema` / `__type` を含むクエリは `INTROSPECTION_DISABLED`
  - `__typename` は常に許可する（クライアントのキャッシュが壊れないように）
- 公開 SDL は `sdl_endpoint_enabled: true` のとき `GET {endpoint}/sdl` で配信する。introspection とは独立した設定で、CI や社内ツールで使う想定。トークンで保護することもできる（`sdl_endpoint_token`）

---

## 15. HTTP トランスポート

| 項目 | 仕様 |
|---|---|
| POST | `Content-Type: application/json` のみ（CSRF の preflight を強制）。`application/graphql` は受け付けない |
| GET | `?query=&variables=&operationName=&extensions=` に対応。Query 専用なので安全。`Cache-Control` は Config `get_cache_control` で指定（既定 `no-store`） |
| バッチ | JSON 配列のリクエストに対応（上限 `max_batch_operations`、既定 1 ＝無効） |
| 圧縮 | `Accept-Encoding: gzip` に対応 |
| CORS | `http.cors`（許可するオリジン・ヘッダー・メソッド、`max_age`、`allow_credentials`）。オリジンの `*` と credentials の併用は起動時エラー |
| ヘルスチェック | `GET /healthz`（Config で無効化可能） |

---

## 16. Playground（Vue）

### 16.1 技術スタック

| 用途 | 採用 |
|---|---|
| フレームワーク | Vue 3（Composition API）+ TypeScript + Vite |
| 状態管理 | Pinia |
| エディタ | CodeMirror 6 + `cm6-graphql`（補完・検証・ホバー） |
| GraphQL 処理 | `graphql`（graphql-js）: クライアント側でのパース・検証・コスト計算 |
| 永続化 | IndexedDB（Dexie） |
| UI | 自前の軽量コンポーネント（依存を減らしてバンドルを小さくする）。ダーク／ライト対応 |
| 配信 | ビルド成果物を `gqllite/playground/dist` に置き `go:embed`。目標サイズ: gzip で 600KB 以下 |

### 16.2 画面構成

```
┌───────────────────────────────────────────────────────────────────────────┐
│ [Env: local ▾]  [Endpoint: http://localhost:8080/graphql]   ⚙  ☾          │
├──────────────┬──────────────────────────────────┬─────────────────────────┤
│ Collections  │ Tab1 │ Tab2 │ +                  │ Response │ Debug │ Docs │
│ ▸ Carrier    │ ┌──────────────────────────────┐ │ 200 · 18ms · 2.1KB      │
│   ・detail   │ │ query CarrierDetail($id:ID!) │ │ { "data": ... }         │
│   ・list     │ │ { carrier(id:$id) { ... } }  │ │                         │
│ History      │ └──────────────────────────────┘ │ ── Debug ──             │
│ Explorer     │ [Variables] [Headers] [Settings] │ L1 ▇ 3.2ms (1 SQL)      │
│  ☐ carrier   │ depth 4 · cost 132/500 · ▶ Run   │ L2 ▇▇ 6.0ms (1 SQL)     │
└──────────────┴──────────────────────────────────┴─────────────────────────┘
```

### 16.3 機能一覧

| 分類 | 機能 | Phase |
|---|---|---|
| 基本（GraphiQL 相当） | スキーマ連動の補完・エラー表示・整形、Docs ブラウザ、変数・ヘッダーの編集、複数 operation の選択実行 | 6a |
| | Explorer（スキーマツリーのチェックボックスでクエリを組み立てる。必須引数は変数として自動追加） | 6a |
| Postman 相当 | タブ（未保存の状態も保持）、コレクション（フォルダ・並び替え・複製）、履歴（検索・再実行） | 6b |
| | 環境（local / stg / prod）ごとのエンドポイントと変数。`{{token}}` をヘッダー・変数内で展開。秘密値はマスク表示し、エクスポートから除外 | 6b |
| | インポート／エクスポート（独自 JSON、Postman Collection v2.1 の GraphQL リクエスト）、cURL / fetch コード生成 | 6b |
| | レスポンス情報（ステータス・時間・サイズ）、JSON ツリー表示・検索・コピー | 6b |
| gqllite 独自 | 送信前の深さ・コスト表示（上限との比較、超過時は警告） | 6c |
| | Debug タブ: レベル別ウォーターフォール、SQL 一覧（整形表示）、ローダーのバッチ数、N+1 の疑い警告 | 6c |
| | 前回のレスポンスとの diff、性能の比較 | 6c |
| | 生成済み TS 型 / Vue composable のプレビュー | 6c |

### 16.4 サーバーとの連携

- サーバーは `index.html` の配信時に `window.__GQLLITE__ = { endpoint, debugAvailable, version }` を埋め込む
- スキーマは introspection で取得する。introspection が無効なら SDL エンドポイントを試し、それも無効なら手動で SDL を読み込む
- CSP: `default-src 'self'`。外部 CDN は使わない（オフライン環境でも動く）
- `playground_enabled: false` のときはルート自体を登録しない（404）

---

## 17. Config 仕様

### 17.1 読み込みの優先順位

`組み込み既定値 < mode プリセット < YAML ファイル < 環境変数 < Options（コード）`

環境変数名: `GQLLITE_` ＋ 大文字スネークケースのパス（例: `GQLLITE_LIMITS_MAX_QUERY_DEPTH=8`、`GQLLITE_HTTP_CORS_ALLOWED_ORIGINS=a,b`）。

### 17.2 mode プリセット

| 項目 | development | production |
|---|---|---|
| playground_enabled | true | false |
| introspection_enabled | true | false |
| debug_enabled | true | false |
| mask_internal_errors | false | true |
| log_query_text | true | false |
| persisted_queries | off | off（allowlist を推奨） |

起動時に、production で上の安全設定が上書きされていたら WARN ログを出す。

### 17.3 全項目

```yaml
mode: production                     # development | production

server:
  endpoint_path: /graphql
  playground_enabled: false
  playground_path: /playground
  introspection_enabled: false
  sdl_endpoint_enabled: false
  sdl_endpoint_token: ""
  debug_enabled: false
  healthz_enabled: true

http:
  max_request_body_bytes: 1048576
  max_batch_operations: 1
  get_enabled: true
  get_cache_control: "no-store"
  cors:
    allowed_origins: []
    allowed_headers: ["Content-Type", "Authorization"]
    allowed_methods: ["GET", "POST", "OPTIONS"]
    allow_credentials: false
    max_age_sec: 600

limits:
  max_tokens: 5000
  max_query_depth: 10
  max_aliases: 15
  max_query_complexity: 1000
  default_list_size: 10
  query_timeout_sec: 10

pagination:
  default_page_size: 20
  max_page_size: 100
  page_size_overflow: error          # error | clamp
  cursor_secret: ""                  # 空なら署名しない

execution:
  ast_cache_size: 1000
  loader_max_batch: 500
  resolver_concurrency: 16           # 1 リクエスト内のリゾルバ並列数
  db_concurrency: 4                  # 1 リクエスト内の同時 SQL 数

persisted_queries:
  mode: off                          # off | apq | allowlist
  allowlist_path: ""
  apq_cache_size: 10000

auth:
  reject_invalid_token: true

errors:
  mask_internal_errors: true

observability:
  slow_query_threshold_ms: 500
  log_query_text: false
  log_variables: false
  log_redact_keys: ["password", "token", "secret", "authorization"]
  tracing:
    enabled: false
    field_spans: false
```

注意: 以前の設計にあった `dataloader_wait_ms` は ADR-1 により**廃止**した。

### 17.4 起動時の検証

- 範囲外の値（0 以下の上限など）はエラーにする
- `max_page_size` が、スキーマ上のどの `@paginate.maxFirst` よりも小さい場合は INFO で知らせる（実効値がどう決まるかの通知）
- CORS で `*` と credentials を併用していればエラー

---

## 18. テスト戦略

| 層 | 手法 |
|---|---|
| パーサ／検証 | graphql-js / gqlparser のテストベクタを流用。`go test -fuzz` でパーサをファジング |
| Introspection | graphql-js で生成した期待値とのゴールデン比較 |
| ジェネレータ | `testdata/*.graphqls` → 生成コードのゴールデンテスト ＋ 生成物の `go build` ＋ lint の期待エラー |
| 実行エンジン | null 伝播・部分成功・`@skip` / `@include`・Fragment の表駆動テスト |
| SQL | testcontainers（PostgreSQL / MySQL）と SQLite で実際に実行。**SQL 発行回数のアサート**ヘルパを提供する: `gqltest.AssertSQLCount(t, srv, query, 3)` |
| セキュリティ | 深さ・コスト・エイリアス攻撃クエリ集、ofType 攻撃、巨大 body |
| E2E | Playwright で Playground（補完・実行・コレクション保存・Debug 表示） |
| ベンチマーク | gqlgen と同一スキーマ・同一データで比較（レイテンシ p50 / p99、アロケーション、SQL 数） |

---

## 19. ロードマップ

| Phase | 内容 | 完了条件 |
|---|---|---|
| 1 | パース／検証の抽象、キャッシュ、静的ディスパッチの実行エンジン（DB なし）、null 伝播、エラー／マスキング、introspection、HTTP・CORS、ジェネレータ v1（`@goModel` / `@goType` / `@goField` / `@resolver`） | 手書きリゾルバだけのサンプルが動き、introspection のゴールデンテストに通る |
| 2 | レベル単位実行 ＋ ローダー、`@table` / `@dbColumn` / `@belongsTo` / `@hasMany` / `@manyToMany` / `@lookup`、SELECT 最適化、Union / Interface | examples/drone で SQL 回数のアサートが通る |
| 3 | `@paginate`、Connection 自動生成、親ごとのページング（ウィンドウ関数）、カーソル署名 | 3 方言で E2E が通る |
| 4 | `@auth`、深さ・エイリアス・`@cost`、アクセスログ | セキュリティテスト集が通る |
| 5 | Persisted Query（APQ / allowlist）、OpenTelemetry、debug 拡張 | — |
| 6a/b/c | Playground（基本 → Postman 相当 → 独自機能）、TS / Vue 出力 | Playwright の E2E が通る |

---

## 20. 未決事項

| # | 論点 | 現時点の案 |
|---|---|---|
| Q1 | `@resolver` フィールドが必要とするカラムの宣言 | `@requires(columns: ["status", "updated_at"])` を追加する |
| Q2 | root 一覧のフィルタを自動生成するか | v1 はリゾルバ＋ `sqlgen.SelectFor` ヘルパのみ。将来 `@filter` を検討 |
| Q3 | 双方向ページング（`last` / `before`） | Phase 3 以降 |
| Q4 | パーサを自前実装に置き換える時期 | ADR-3 の interface を維持し、ベンチマーク結果を見て判断 |
| Q5 | `totalCount` のコスト | 選択されたときだけ COUNT を発行。`@cost` で重みを付ける |
| Q6 | 複数 DB / 外部 API のローダー | `loader.Define(name, func(ctx, keys) ...)` で汎用ローダーを登録し、`@batch(loader: "name", key: "...")` で使う案 |
| Q7 | Playground を単独アプリ（デスクトップ / 独立 Web）としても配布するか | v1 は埋め込みのみ |

---

## 付録 A：サンプルスキーマ全文

```graphql
scalar DateTime @goType(type: "time.Time")
scalar Decimal  @goType(type: "github.com/shopspring/decimal.Decimal")

enum CarrierStatus { ACTIVE MAINTENANCE RETIRED }

type Query {
  carrier(id: ID!): Carrier @lookup
  carriers(status: CarrierStatus): [Carrier!]! @paginate(maxFirst: 50) @resolver
  drone(id: ID!): Drone @lookup
  search(text: String!): [SearchResult!]! @resolver @cost(value: 5, assumedSize: 20)
}

type Carrier @goModel(model: "example.com/drone/domain.Carrier") @table(name: "carriers") {
  id: ID!
  name: String!
  status: CarrierStatus!
  speedKmh: Float! @dbColumn(name: "speed_kmh")
  payloadKg: Decimal!
  createdAt: DateTime!
  mountedDrone: Drone @belongsTo(fk: "drone_id")
  drones: [Drone!]! @hasMany(fk: "carrier_id", orderBy: ["id"]) @paginate(maxFirst: 100)
  tags: [Tag!]! @manyToMany(through: "carrier_tags", fk: "carrier_id", otherFk: "tag_id") @cost(assumedSize: 10)
  statusLabel: String! @resolver
  internalSecretCode: String @auth(roles: ["ADMIN"])
}

type Drone @table(name: "drones") {
  id: ID!
  name: String!
  battery: Int!
  carrier: Carrier @belongsTo(fk: "carrier_id")
}

type Tag @table(name: "tags") {
  id: ID!
  label: String!
}

union SearchResult = Carrier | Drone
```

### このスキーマに対するクエリと SQL 発行数の例

```graphql
query CarrierDetail($id: ID!) {
  carrier(id: $id) {                 # L1: carriers WHERE id = ANY        (1)
    name
    mountedDrone { name battery }    # L2: drones WHERE id = ANY          (1)
    drones(first: 10) {              # L2: drones ROW_NUMBER PARTITION BY (1) ※別ローダー
      nodes { name carrier { name } }# L3: carriers WHERE id = ANY        (1)
      pageInfo { hasNextPage endCursor }
    }
    tags { label }                   # L2: carrier_tags JOIN tags         (1)
  }
}
```

合計 **5 クエリ**。`carriers` 一覧で 100 件を取得しても、発行数は同じく 5 クエリになる（N+1 なし）。
