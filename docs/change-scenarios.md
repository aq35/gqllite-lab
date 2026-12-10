# 変更シナリオのコスト（issue #3）

ドローンのサンプル（`example/drone`）で、よくある 5 つの変更が「どのファイルの・どの責務に・どれだけ波及するか」を記録する。
行数だけで判断しないために、各シナリオで次の 6 項目を書く。

- **ファイル**: 触るファイル
- **責務**: そのファイルで変わる判断（ただの転記か、仕様の判断か）
- **重複**: 同じ知識を 2 か所以上に書く箇所（実装の差し替えで増える）
- **テスト**: 足す・変えるテストと、自動で効くテスト
- **概念**: 開発者が知っている必要のある gqllite の概念
- **エンジンの複雑さ**: gqllite 本体に変更が要るか

作業時間は**目安（推定）**で、この PR で実際に計測した値ではない。行数は参考として、このブランチの実際の差分から取った。

前提: 層の分担は §20.12（`docs/design.md`）のとおり。公開スキーマ（`schema.graphqls`）・純粋関数（`domain`）・認可（`authz`）・接着（`graph/register.go`）・取得元（`fleet.Reader` の実装: `fleet.Service`／`fleetdb.Store`）。

---

## 1. 既存の取得元からフィールドを 1 つ足す

例: `Drone.firmwareVersion: String`（台帳の列を 1 つ増やす）

| 項目 | 内容 |
|---|---|
| ファイル | `schema.graphqls`（1 行）、`fleet/fleet.go`（`Drone` の項目 1 つ）、`graph/register.go`（`d.Field("firmwareVersion", gqllite.Prop(...))` 1 行）、DB の実装なら `fleetdb/schema_*.sql`（列）・`fleetdb/store.go`（行の型と SELECT の列）・アプリのマイグレーション |
| 責務 | 仕様の判断は「誰に見せるか」（権限が要るなら `RequirePermission`）と「大きいか」（大きいなら `Part` に入れ、`fleet.DroneParts` に部分を足す）の 2 つだけ。残りは転記 |
| 重複 | メモリと DB の 2 実装で、項目の読み出しを 2 回書く。DB の DDL は MySQL と PostgreSQL で 2 回 |
| テスト | 自動で効く: `TestIsolation`／`TestIsolationOnBothSources`（新しいフィールドだけを選んでも同じ値）、`TestSwapMemoryAndDB`（`swapQueries` に足せば 2 実装の一致）。足す: 値そのものの期待値（仕様から） |
| 概念 | `Prop`。大きい値なら `Part`・`SourceParts`・`Fetched` |
| エンジンの複雑さ | 変更なし |

目安: メモリのみ 15 分、DB を含めて 30〜60 分（マイグレーションの手順は別）。

## 2. 計算フィールドに入力を 1 つ足す

例: `statusLabel` に「保守中か」を足す（`Derive2(name, snap)` → `Derive3(name, snap, maintenance)`）

| 項目 | 内容 |
|---|---|
| ファイル | `domain/domain.go`（`StatusLabel` の引数）、`domain/domain_test.go`、`graph/register.go`（`Derive3` に入力の Value を 1 つ足す） |
| 責務 | 仕様の判断は `domain` の純粋関数だけ。登録は「どの Value を渡すか」の配線 |
| 重複 | なし。入力の取得は計画が自動で足す（`needed` は推移的）。入力が部分（`Part`）なら、取得元への `Fields` にも自動で入る |
| テスト | `domain` の表テスト（DB も GraphQL も不要）。自動で効く: `CheckIsolation`（`statusLabel` だけを選んでも入力が取得される）、契約テストの `Parts`（要求される部分が変わったら期待値の更新が要る） |
| 概念 | `DeriveN`、部分取得（`Part`）との関係 |
| エンジンの複雑さ | 変更なし |

注意: 入力が別の取得元（例: スナップショットの `Batch`）にあると、`statusLabel` を選ぶだけでその取得が 1 回増える。I/O の回数は `gqltest.Record` の `SourceCount` で確かめる。

目安: 15〜30 分。

## 3. 取得元をメモリから DB に移す

この PR で実際に行った（`fleetdb`）。

| 項目 | 内容 |
|---|---|
| ファイル | 新規: `fleetdb/store.go`（`fleet.Reader` の実装、約 530 行）、`fleetdb/schema_mysql.sql`・`schema_postgres.sql`（各 52 行）、`fleetdb/schema.go`、`fleetdb/fleetdbtest`（テスト補助）。変更: 起動（`cmd/droneserver` の `openReader`）。**変更なし**: `schema.graphqls`・`domain`・`authz`・`graph/register.go` |
| 責務 | 取得元の契約（§20.3）をそのまま DB で守る: テナント・Access をページングと件数の前に適用、名前→ID の安定した並びと Keyset カーソル、`first` まで、`totalCount` は選んだときだけ、見えないキーは結果に入れない、ctx を守る、DB のエラーを内部エラーに包む |
| 重複 | 並び順（名前→ID）とカーソルの形式を、メモリの比較関数と SQL の `ORDER BY name, id`／`name > ? OR (name = ? AND id > ?)` の 2 か所に書く。版の保持数（`fleet.KeepVersions`）も 2 か所で使う。カーソルの解析は `fleet.ParseDroneCursor` を共用して重複を避けた |
| テスト | 新規: `TestSwapMemoryAndDB`（10 クエリ × 8 主体 × ページの走査で 2 実装の応答が一致）、`TestSourceContract`（仕様から書いた期待値で、各実装を独立に確認）。並びを逆にする変異を入れると 16 か所の差分で検出されることを確認した |
| 概念 | 取得元の契約（§20.3）、`Fields`／`Fetched`、`gqltest.SourceContract` |
| エンジンの複雑さ | 部分取得（`Fields`・`Fetched`）を足した（§21）。差し替えそのものにはエンジンの変更は要らない |

目安: 1〜2 日（DDL・ページングの SQL・2 つの方言・テスト）。マイグレーションの運用はアプリ側の作業で、ここには含めない。

## 4. 担当機体の認可の規則を変える

例: Operator は「担当機体」だけでなく「同じチームの機体」も見られる

| 項目 | 内容 |
|---|---|
| ファイル | `authz/authz.go`（`Guard.Visible`）、主体にチームの情報が要るなら `authz.Principal` と `cognito`（クレームの対応）、テストの期待値（`graph_test.go` の `TestAuthorizationMatrix`、`contract_test.go` の `contractExpect`） |
| 責務 | 仕様の判断は `Guard.Visible` の 1 か所。Policy（`DronePolicy`）は Guard を呼ぶだけで、結果（`Access`）は一覧・単件・リレーション・件数のすべてに同じものが渡る |
| 重複 | なし（取得元は `fleet.Visibility` を受け取って適用するだけなので、規則が変わっても 2 実装は変わらない）。ただし `Visibility` の形（ID の集合）で表せない規則（例: 「チーム ID が一致」）にすると、両方の実装に条件を足す必要がある。そのときは `AllowKeys` で ID の集合に展開するか、取得元の引数を増やす |
| テスト | 期待値の表を仕様から書き直す。契約テストが一覧・単件・件数・ページの一致を全主体について確かめる（`item/cross-principal`、`list/visibility-order-count`）。計画のキャッシュで混ざらないことは既存の `TestPlanCacheDoesNotMixUsers` |
| 概念 | `Policy`・`Access`（`AllowAll`／`AllowKeys`／`DenyAll`）、Policy はリクエストごとに 1 回 |
| エンジンの複雑さ | 変更なし |

目安: 規則が ID の集合で表せるなら 30 分〜1 時間、表せないなら半日（2 実装の条件と契約テスト）。

## 5. 大きな詳細を足す

この PR で実際に行った（`Telemetry.diagnostics`）。

| 項目 | 内容 |
|---|---|
| ファイル | `schema.graphqls`（型と Nullable のフィールド）、`fleet/fleet.go`（`Diagnostics`・`VersionKey`・`Reader.DiagnosticsAt`・メモリの実装）、`fleetdb`（テーブルと実装）、`graph/register.go`（`Batch` と `NestedOpt`、`Bind`）、`apperr`（`VERSION_UNAVAILABLE`） |
| 責務 | 仕様の判断は「どの版の詳細か」（スナップショットの版に固定。最新で置き換えない）と「取れないときにどうするか」（null と `VERSION_UNAVAILABLE`）。選ばれたときだけ取る（計画が自動で決める） |
| 重複 | メモリと DB の 2 実装。版の保持数（`KeepVersions`） |
| テスト | `detail_test.go`（選ばれたときだけ取る、版に固定、取れない版はエラー）、契約テストの `Snapshot.Detail`（2 実装で同じ確認） |
| 概念 | `Batch`（キーは `VersionKey`）、`NestedOpt`、リクエスト内の再利用（同じ版のキーは 1 回） |
| エンジンの複雑さ | 変更なし |

目安: メモリのみ 1〜2 時間、DB を含めて半日。

---

## まとめ

| シナリオ | 仕様の判断の場所 | 実装の数だけ増える作業 | エンジンの変更 |
|---|---|---|---|
| 1. フィールドを足す | 権限・大きさ | 項目の読み出し、DDL | なし |
| 2. 計算の入力を足す | `domain` | なし | なし |
| 3. メモリ → DB | 取得元の契約 | 実装 1 つ | なし（部分取得は別の改善） |
| 4. 認可の規則 | `authz.Guard` | 規則が ID の集合で表せないときだけ | なし |
| 5. 大きな詳細 | 版の固定・取れないとき | 取得の実装、DDL | なし |

実装を 2 つ持つ費用は、主に「取得の実装と DDL を 2 回書くこと」と「並び順・カーソル・版の保持数を 2 か所で守ること」。後者は `gqltest.SourceContract` で、仕様から書いた期待値に対して各実装を独立に確かめることで抑える（2 実装を比べるだけでは、両方が同じ間違いをしたときに見つからない）。
