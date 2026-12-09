// Package fleetdbtest は fleetdb.Store をテストで使うための補助（MySQL・PostgreSQL の DSN が環境変数にあるときだけ）。
//
//	GQLLITE_TEST_MYSQL_DSN='gqllite:gqllite@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC'
//	GQLLITE_TEST_PG_DSN='postgres://gqllite:gqllite@127.0.0.1:5432/gqllite?sslmode=disable'
package fleetdbtest

import (
	"context"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/example/drone/fleetdb"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// DB は使える実データベース 1 つ。
type DB struct {
	Name    string
	driver  string
	dsn     string
	dialect sqlrepo.Dialect
	ddl     string
}

// Available は環境変数に DSN がある DB の一覧。
func Available() []DB {
	var out []DB
	if dsn := os.Getenv("GQLLITE_TEST_MYSQL_DSN"); dsn != "" {
		out = append(out, DB{Name: "mysql", driver: "mysql", dsn: dsn, dialect: sqlrepo.MySQL, ddl: fleetdb.MySQLSchema})
	}
	if dsn := os.Getenv("GQLLITE_TEST_PG_DSN"); dsn != "" {
		out = append(out, DB{Name: "postgres", driver: "pgx", dsn: dsn, dialect: sqlrepo.Postgres, ddl: fleetdb.PostgresSchema})
	}
	return out
}

// Open はテーブル（接頭辞 prefix）を作り直し、svc のデータを入れた Store を返す。
// テストのパッケージごとに別の prefix を使うこと（go test はパッケージを並行に実行する）。
func (d DB) Open(t testing.TB, prefix string, svc *fleet.Service) *fleetdb.Store {
	t.Helper()
	db, err := sqlx.Open(d.driver, d.dsn)
	if err != nil {
		t.Fatalf("%s: %v", d.Name, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := fleetdb.ApplySchema(ctx, db, fleetdb.PrefixDDL(d.ddl, prefix)); err != nil {
		t.Fatalf("%s: schema: %v", d.Name, err)
	}
	st := fleetdb.New(db, d.dialect, svc.Now).WithPrefix(prefix)
	if err := st.Load(ctx, svc.Dump()); err != nil {
		t.Fatalf("%s: load: %v", d.Name, err)
	}
	return st
}
