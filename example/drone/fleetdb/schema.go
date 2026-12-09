package fleetdb

import _ "embed"

// MySQLSchema・PostgresSchema はテーブルの DDL（テスト・サンプル用。本番のマイグレーションはアプリの道具で管理する）。
var (
	//go:embed schema_mysql.sql
	MySQLSchema string
	//go:embed schema_postgres.sql
	PostgresSchema string
)
