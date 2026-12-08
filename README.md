# gqllite-lab

Query 専用・gqlgen 非依存の GraphQL 実行エンジン（Go + MySQL 8.0）。構文解析と検証だけ [vektah/gqlparser](https://github.com/vektah/gqlparser) を使う。

- 設計書: [docs/design.md](docs/design.md)（v0.2。実装は §18 の v0.1）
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

公開フィールドに必要な列（計算の入力を含む）だけを `SELECT` し、同じ条件の取得はエイリアスや位置をまたいでまとめる。
I/O は「階層 × 段」ごとに 1 回ずつで、行数によらない（N+1 にならない）。

## 構成

| パス | 役割 |
|---|---|
| `gqllite/` | 登録 API（`value.go` `registry.go`）、計画（`plan.go`: FetchPlan と ResponsePlan）、実行（`exec.go`: 階層 × 段）、組み立てと null 伝播（`assemble.go`）、introspection、HTTP と GraphiQL（`handler.go`）、DB 照合（`verify.go`） |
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

ブラウザで http://localhost:8080/playground を開く。起動時に、登録した列を `information_schema` と照合する（読み取りのみ。列が無ければ起動しない）。
開発用の `HeaderAuthenticator` は `X-Tenant-ID` / `X-User-ID` / `X-Roles` ヘッダーを信用するので、本番では JWT 検証などの `Authenticator` に差し替えること。
`GQLLITE_ENV=production` にすると Playground・introspection が無効になり、内部エラーはマスクされる。

## テスト

```bash
go test -race ./...
# MySQL 8.0 でも同じテストを実行する（DB の中身は example/carrier/db/*.sql で作り直される）
GQLLITE_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go test -race ./...
```

`example/carrier/graph` のテストは、`sqlrepo.Memory` と MySQL の両方で同じ結果になることと、MySQL で発行したすべての SQL に `` `tenant_id` = ? `` が入っていることを確かめる。CI（`.github/workflows/ci.yml`）は `mysql:8.0` のサービスコンテナで実行する。
