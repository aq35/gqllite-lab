# gqllite-lab

Query 専用・gqlgen 非依存の GraphQL 実行エンジン（Go + MySQL 8.0）。構文解析と検証だけ [vektah/gqlparser](https://github.com/vektah/gqlparser) を使う。

- 設計書: [docs/design.md](docs/design.md)（v0.2。実装状況は §18 の実装メモ）
- 公開スキーマは純粋な API 契約（内部ディレクティブなし）。DB の列・依存関係・計算・外部サービスの一括取得・権限は、Go コードで宣言的に登録する

```go
carriers := gqllite.NewTable(r, "carriers", carrierID, carrierTenant)       // テナント列は必須
displayName := gqllite.Derive2(carrierName, carrierCode, domain.DisplayName) // 純粋関数
canDispatch := gqllite.Derive2(carrierStatus, carrierBattery, domain.CanDispatch)
arrival := gqllite.Batch("eta.EstimateBatch", etaQuery, graph.ETABatch(client), gqllite.Timeout(300*time.Millisecond))

c := gqllite.Bind(r, "Carrier", carriers)
c.Field("displayName", displayName)
c.Field("canDispatch", canDispatch)
c.Field("estimatedArrival", arrival)                                        // Maybe[time.Time] → Nullable の DateTime
c.Field("drones", gqllite.HasMany(carrierID, drones, droneCarrierID, gqllite.OrderBy(droneCreatedAt.Asc())))
c.Field("internalSecretCode", carrierSecret, gqllite.RequireRole("ADMIN"))
```

v0.2 では次も使える。

| 機能 | 例 |
|---|---|
| 引数付きの計算フィールド | `gqllite.Derive4(carrierLat, carrierLng, gqllite.Arg[domain.Carrier, float64]("lat"), gqllite.Arg[domain.Carrier, float64]("lng"), domain.DistanceKm)` |
| 共有マスタ（テナント条件なし） | `gqllite.NewUnscopedTable(r, "models", modelCode, "機種マスタは全テナント共通の参照データ")` |
| キーごとの取得（N+1 の保証外） | `gqllite.LoadEach("licensing.Status", licenseNo, fn)` |
| 構造体で受け取る計算 | `gqllite.DeriveStruct(func(in readinessIn) (string, error) {...}, canDispatch, carrierStatus, carrierBattery, carrierMounted)`（構造体のフィールドと入力を起動時に照合） |
| フィールド名の定数 | `go generate ./example/carrier`（`gqllite gen`）→ `schema.Carrier.CanDispatch` |
| 列の流れの確認 | `go run ./cmd/server -explain`（どの列・Batch がどの公開フィールドに流れるか） |

公開フィールドに必要な列（計算の入力を含む）だけを `SELECT` し、同じ条件の取得はエイリアスや位置をまたいでまとめる。
I/O は「階層 × 段」ごとに 1 回ずつで、行数によらない（N+1 にならない）。

## 構成

| パス | 役割 |
|---|---|
| `gqllite/` | 登録 API（`value.go` `registry.go`）、計画（`plan.go`: FetchPlan と ResponsePlan）、実行（`exec.go`: 階層 × 段）、組み立てと null 伝播（`assemble.go`）、introspection、HTTP（`handler.go`）、Playground の配信（`playground.go`）、デバッグ表示（`debug.go`）、`explain.go`、DB 照合（`verify.go`） |
| `gqllite/gen`・`cmd/gqllite` | フィールド名定数のコード生成（`gqllite gen`） |
| `playground/` | Vue 製 Playground のソース。ビルド結果は `gqllite/playground/dist` に入り、`go:embed` で同梱される |
| `gqllite/scope` | テナントスコープの型。有効なスコープが無いと SQL を組み立てられない |
| `gqllite/sqlrepo` | MySQL 8.0 向けの取得層（sqlx）。GraphQL を知らない。0 件の IN を発行しない、500 件ごとに分割、`ROW_NUMBER()` による親ごとのページング、Keyset カーソル。テスト用の `Memory` も同じ意味で動く |
| `gqllite/gqltest` | テスト補助: I/O の記録（`Record`）、`CheckIsolation`、`BatchContract` |
| `example/carrier` | サンプル: 公開スキーマ、`domain`（純粋関数・標準ライブラリのみ）、`eta`（外部サービス）、`graph`（登録＝唯一の接着層）、`db`（DDL とシード） |
| `cmd/server` | サンプルサーバー |

## 動かし方

```bash
mysql gqllite < example/carrier/db/schema.sql
mysql gqllite < example/carrier/db/seed.sql
GQLLITE_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go run ./cmd/server
```

ブラウザで http://localhost:8080/playground/ を開く（Vue 製。CDN を使わない）。Debug にチェックを入れて実行すると、発行した SQL・階層ごとの取得と Batch・時間が Debug タブに出る。起動時に、登録した列を `information_schema` と照合する（読み取りのみ。列が無ければ起動しない）。
開発用の `HeaderAuthenticator` は `X-Tenant-ID` / `X-User-ID` / `X-Roles` ヘッダーを信用するので、本番では JWT 検証などの `Authenticator` に差し替えること。
`GQLLITE_ENV=production` にすると Playground・introspection が無効になり、内部エラーはマスクされる。

## テスト

```bash
go test -race ./...
# MySQL 8.0 でも同じテストを実行する（DB の中身は example/carrier/db/*.sql で作り直される）
GQLLITE_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go test -race ./...
```

`example/carrier/graph` のテストは、`sqlrepo.Memory` と MySQL の両方で同じ結果になることと、MySQL で発行したすべての SQL に `` `tenant_id` = ? `` が入っていることを確かめる。CI（`.github/workflows/ci.yml`）は `mysql:8.0` のサービスコンテナで実行する。

## Playground の開発

```bash
cd playground
npm ci
npm run dev     # http://localhost:5173（/graphql は :8080 のサーバーへ転送）
npm run build   # gqllite/playground/dist を更新する。dist はコミットする（CI で一致を確認）
```
