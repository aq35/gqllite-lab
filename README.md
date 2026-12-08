# gqllite-lab

Query 専用・gqlgen 非依存の GraphQL 実行エンジン（Go + MySQL 8.0）。構文解析と検証だけ [vektah/gqlparser](https://github.com/vektah/gqlparser) を使う。

- 設計書: [docs/design.md](docs/design.md)（v0.2）
- サンプルスキーマ: [schema.graphqls](schema.graphqls)

> **注意**: 現在の `internal/gqllite` と `schema.graphqls` は、設計書 v0.1（スキーマにディレクティブを埋め込む方式）のプロトタイプです。
> 設計書 v0.2 では、公開スキーマを純粋な契約にし、マッピング・依存・計算・バッチを Go コードで登録する方式に変更しました。
> プロトタイプは v0.1 マイルストーンで置き換えます（設計書 §18「PR #1 のプロトタイプからの移行」）。

## 構成

| ファイル | 役割 |
|---|---|
| `schema.graphqls` | サンプルスキーマ（`@table` `@dbColumn` `@batchLoader` `@requires` `@paginate` `@auth` `@lookup`） |
| `internal/gqllite/catalog.go` | スキーマのディレクティブを検証し、実行用メタ情報（Catalog）を作る |
| `internal/gqllite/plan.go` | AST から QueryPlan を作る（SELECT 列の和集合、深さ・エイリアス・ページ上限、認可） |
| `internal/gqllite/sqlbuilder.go` | MySQL 向け SQL ビルダ（スコープ必須、IN 句 0 件ガード、チャンク分割、`ROW_NUMBER()`、カーソル） |
| `internal/gqllite/executor.go` | 階層ごとの幅優先バッチ実行、null 伝播、AST キャッシュ |
| `internal/gqllite/introspection.go` | `__schema` / `__type`（内部ディレクティブは非公開） |
| `internal/gqllite/handler.go` | `POST /graphql`（CORS・ヘッダーからスコープ抽出）、`GET /playground`（GraphiQL） |
| `cmd/server` | サンプルサーバー |
| `db/` | DDL とシードデータ |

## 動かし方

```bash
mysql -e "CREATE DATABASE gqllite"
mysql gqllite < db/schema.sql && mysql gqllite < db/seed.sql
GQLLITE_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go run ./cmd/server
```

ブラウザで http://localhost:8080/playground を開く。開発用の `HeaderAuthenticator` は `X-Tenant-ID` / `X-User-ID` / `X-Roles` ヘッダーを信用するので、本番では JWT 検証などの `Authenticator` に差し替えること。`GQLLITE_ENV=production` にすると Playground・introspection が無効になり、内部エラーはマスクされる。

## テスト

```bash
go test ./...
# MySQL 8.0 を使う結合テスト（DB の中身は db/*.sql で作り直される）
GQLLITE_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go test ./...
```
