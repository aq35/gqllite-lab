# gqllite-lab

Query 専用・gqlgen 非依存の GraphQL 実行エンジン（Go + MySQL 8.0 / PostgreSQL）。構文解析と検証だけ [vektah/gqlparser](https://github.com/vektah/gqlparser) を使う。

- 設計書: [docs/design.md](docs/design.md)（v0.4。実装状況は §18 の実装メモ、サービス由来の Query とリソース認可は §20）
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

v0.3 で加えたもの。

| 機能 | 例 |
|---|---|
| フィルタ・並び順の引数 | `gqllite.List(carriers, gqllite.Filter("status", gqllite.Eq(carrierStatus)), gqllite.Filter("nameContains", gqllite.Contains(carrierName)), gqllite.SortBy("orderBy", map[string][]gqllite.Order{"NAME": {carrierName.Asc(), carrierID.Asc()}}))` |
| Go の値を取得元とする型 | `gqllite.BindSource[weather.Report](r, "Weather")` と `c.Field("weather", gqllite.NestedOpt(report))`（天気サービスの結果をそのままオブジェクトとして書く） |
| Union / Interface | `p.Field("assignedTo", gqllite.OneOf(assignedType, gqllite.WhenOpt("CARRIER", assignedID, carriers, carrierID), gqllite.WhenOpt("DRONE", assignedID, drones, droneID)))` |
| コスト分析 | `Config.MaxCost`（推定行数の上限。超えたら I/O の前に `QUERY_TOO_COSTLY`） |
| Persisted Query | `Config.PersistedQueries = gqllite.PersistedAPQ`（Apollo 互換）か `PersistedTrusted` + `TrustedDocuments`（許可リスト） |
| OpenTelemetry | `eng.SetHooks(gqllite.CombineHooks(eng.Hooks(), otelgqllite.Hooks(tp)))` |
| PostgreSQL | `sqlrepo.NewPostgresRepo(db, 500)`（ドライバは pgx） |
| JWT 認証 | `jwtauth.New(jwtauth.Config{Issuer: ..., Audience: ..., JWKSURL: ...})` |
| エンジン内部 | 計画のキャッシュ、同じエラーの要約（`extensions.affectedCount`）、null になると確定した行の子を取得しない |

v0.4（issue #2）で加えたもの。DB を持たないサービスからの読み取りを、SQL と同じ保証で公開する（`example/drone`）。

| 機能 | 例 |
|---|---|
| 主体から作る値 | `q.Field("viewer", gqllite.RootValue(func(ctx context.Context, p *gqllite.Principal) (Viewer, error) {...}))` |
| ID で単件・一覧（サービス） | `gqllite.LookupFrom(droneItems, "id")`・`gqllite.ListFrom(droneList)`（`NewItemSource`・`NewListSource`） |
| 親ごとの一覧（サービス） | `d.Field("flights", gqllite.HasManyFrom(droneID, flights))`（親のキーとページ条件をまとめて 1 回。親ごとの hasNext・cursor・totalCount） |
| リソース単位の認可 | `policy := gqllite.NewPolicy("drone.visible", fn)` → SQL は `gqllite.RestrictTable(drones, droneID, policy)`、サービスは `.Restrict(keyOf, policy)`。一覧・単件・リレーション・件数に同じ判定 |
| フィールドの権限 | `r.Permissions(fn)` と `gqllite.RequirePermission("drone.maintenance:read")` |
| リクエスト内の再利用 | 同じリクエストでは `Batch`・`ItemSource` の同じキーを 1 回だけ取る（スナップショットの版がそろう） |
| エラーの変換 | `eng.SetErrorMapper(func(ctx context.Context, err error) *gqllite.Error {...})`（コード・パラメータ・request_id。原因は出さない） |
| アプリの主体 | `Principal.Data`、`jwtauth.Config.Claims`（Cognito の例: `example/drone/cognito`） |

issue #3 で加えたもの（`docs/design.md` §21、`docs/change-scenarios.md`）。

| 機能 | 例 |
|---|---|
| 取得元の差し替え | `graph.Register(r, reader)` の `reader` をメモリ（`fleet.Service`）か DB（`fleetdb.Store`）にする。公開スキーマ・登録・認可は同じ |
| 部分取得 | `gqllite.SourceParts("serial", "maintenance")` と `gqllite.Part("serial", fn)`。取得元は `req.Fields` を見て、取った部分を `Fetched` で返す |
| 版を固定した詳細 | `Batch` のキーに版を入れる（`fleet.VersionKey`）。取れない版は null と `VERSION_UNAVAILABLE` |
| 契約テスト | `gqltest.SourceContract{...}.Run(t)`（能力ごとに選ぶ。期待値は仕様から書く） |

issue #4 で加えたもの（`docs/operations.md`、`docs/runbook.md`）。

| 機能 | 例 |
|---|---|
| 情報の境界 | ログ・トレース・監査にはコード・分類（`gqllite.ErrorType`）・ハッシュだけ。panic の値・SQL のバインド値・エラーのメッセージは既定で出さない |
| 負荷の制御 | `MaxInFlight`・`MaxQueued`・`MaxQueueWait`・`MaxInFlightPerTenant`・`MaxInFlightAnonymous` → `OVERLOADED`（503）。`gqllite.SourceConcurrency(n)`、`MaxResponseBytes` |
| 追跡 | `X-Request-ID`・`traceparent` の検証、`operation_hash`、`Outcome`、Policy の判定・拒否の規則、`gqllite.Annotate`、`otelgqllite.Metrics` |
| 監査 | `gqllite.NewAuditor(eng, sink, gqllite.AuditConfig{}, logger)`（上限つき・欠落は gap で通知） |
| 稼働の確認 | `/healthz`・`/readyz`・`h.AddReadyCheck`・`h.Drain()` |
| 変更の確認 | `gqllite diff old.graphqls new.graphqls`、`gqltest.Golden`・`gqltest.QueryReport`、fuzz、govulncheck（CI） |
| Trusted Documents の移行 | `PersistedQueries = "trusted-report"`（観測）→ `"trusted"`（強制） |

公開フィールドに必要な列（計算の入力を含む）だけを `SELECT` し、同じ条件の取得はエイリアスや位置をまたいでまとめる。
I/O は「階層 × 段」ごとに 1 回ずつで、行数によらない（N+1 にならない）。

## 構成

| パス | 役割 |
|---|---|
| `gqllite/` | 登録 API（`value.go` `registry.go`）、計画（`plan.go`: FetchPlan と ResponsePlan）、実行（`exec.go`: 階層 × 段）、組み立てと null 伝播（`assemble.go`）、introspection、HTTP（`handler.go`）、Playground の配信（`playground.go`）、デバッグ表示（`debug.go`）、`explain.go`、DB 照合（`verify.go`） |
| `gqllite/gen`・`cmd/gqllite` | フィールド名定数のコード生成（`gqllite gen`）とスキーマの変更の分類（`gqllite diff`） |
| `playground/` | Vue 製 Playground のソース。ビルド結果は `gqllite/playground/dist` に入り、`go:embed` で同梱される |
| `gqllite/scope` | テナントスコープの型。有効なスコープが無いと SQL を組み立てられない |
| `gqllite/sqlrepo` | MySQL 8.0・PostgreSQL 向けの取得層（sqlx。方言は実行前に書き換える）。GraphQL を知らない。0 件の IN を発行しない、500 件ごとに分割、`ROW_NUMBER()` による親ごとのページング、Keyset カーソル。テスト用の `Memory` も同じ意味で動く |
| `gqllite/gqltest` | テスト補助: I/O の記録（`Record`）、`CheckIsolation`、`BatchContract`、`SourceContract` |
| `gqllite/otelgqllite` | OpenTelemetry のトレースとメトリクス（本体は OpenTelemetry に依存しない） |
| `gqllite/schemadiff` | 公開スキーマの変更の分類（BREAKING・DANGEROUS・SAFE）。`gqllite diff` |
| `gqllite/jwtauth` | JWT（HMAC・RSA・ECDSA・JWKS）を検証する `Authenticator` |
| `example/carrier` | サンプル: 公開スキーマ、`domain`（純粋関数・標準ライブラリのみ）、`eta`・`licensing`・`weather`（外部サービス）、`graph`（登録＝唯一の接着層）、`db`（DDL とシード） |
| `example/drone` | サービス由来のサンプル: `fleet`（ポート `Reader` とメモリの実装）、`fleetdb`（DB の実装）、`authz`（主体・Guard・権限表）、`apperr`、`cognito`、`domain`、`graph`（登録と受け入れテスト） |
| `cmd/server` | サンプルサーバー（Carrier） |
| `cmd/droneserver` | DB 不要のドローン読み取り API（`X-Demo-User: admin` / `op1` などで試せる） |

## 動かし方

```bash
mysql gqllite < example/carrier/db/schema.sql
mysql gqllite < example/carrier/db/seed.sql
GQLLITE_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go run ./cmd/server
```

DB なしのドローンのサンプルは `go run ./cmd/droneserver`（:8081）。`-H 'X-Demo-User: op1'` で担当機体だけが見える。
`DRONE_PG_DSN='postgres://...' DRONE_DB_SEED=1 go run ./cmd/droneserver`（または `DRONE_MYSQL_DSN`）で同じ API を DB の実装で動かす（`DRONE_DB_SEED=1` はテーブルを作り直して固定データを入れる。デモ用）。

PostgreSQL なら `psql gqllite -f example/carrier/db/schema_postgres.sql -f example/carrier/db/seed.sql` で作り、`GQLLITE_PG_DSN='postgres://user:pass@127.0.0.1:5432/gqllite?sslmode=disable'` を渡す。

ブラウザで http://localhost:8080/playground/ を開く（Vue 製。CDN を使わない）。Debug にチェックを入れて実行すると、発行した SQL・階層ごとの取得と Batch・時間が Debug タブに出る。起動時に、登録した列を `information_schema` と照合する（読み取りのみ。列が無ければ起動しない）。
JWT の設定（`GQLLITE_JWT_ISSUER`・`GQLLITE_JWT_AUDIENCE`・`GQLLITE_JWT_JWKS_URL` または `GQLLITE_JWT_HMAC_SECRET`）が無ければ、開発用の `HeaderAuthenticator`（`X-Tenant-ID` / `X-User-ID` / `X-Roles` を信用する）を使う。
`GQLLITE_ENV=production` にすると Playground・introspection・debug が無効になり、内部エラーはマスクされる。このときヘッダー認証のままでは起動しない。
Persisted Query は `GQLLITE_PERSISTED=apq|trusted-report|trusted` と `GQLLITE_TRUSTED_DOCUMENTS=<JSON ファイル>`。

## テスト

```bash
go test -race ./...
# MySQL 8.0 でも同じテストを実行する（DB の中身は example/carrier/db/*.sql で作り直される）
GQLLITE_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go test -race ./...
# PostgreSQL でも（example/carrier/db/schema_postgres.sql で作り直される）
GQLLITE_TEST_PG_DSN='postgres://user:pass@127.0.0.1:5432/gqllite?sslmode=disable' go test -race ./...
```

`example/carrier/graph` のテストは、`sqlrepo.Memory`・MySQL・PostgreSQL で同じ結果になることと、発行したすべての SQL にテナントの条件が入っていることを確かめる。CI（`.github/workflows/ci.yml`）は `mysql:8.0` と `postgres:16` のサービスコンテナで実行する。

## Playground の開発

```bash
cd playground
npm ci
npm run dev     # http://localhost:5173（/graphql は :8080 のサーバーへ転送）
npm run build   # gqllite/playground/dist を更新する。dist はコミットする（CI で一致を確認）
```
