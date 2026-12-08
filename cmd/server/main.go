// Carrier サンプルのサーバー。
//
//	mysql -u gqllite -p gqllite < example/carrier/db/schema.sql
//	mysql -u gqllite -p gqllite < example/carrier/db/seed.sql
//	GQLLITE_MYSQL_DSN='gqllite:gqllite@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go run ./cmd/server
//
// PostgreSQL を使うときは schema_postgres.sql と seed.sql を流し、GQLLITE_PG_DSN を設定する:
//
//	psql gqllite -f example/carrier/db/schema_postgres.sql -f example/carrier/db/seed.sql
//	GQLLITE_PG_DSN='postgres://gqllite:gqllite@127.0.0.1:5432/gqllite?sslmode=disable' go run ./cmd/server
//
// http://localhost:8080/playground で GraphiQL が開く（GQLLITE_ENV=production では無効）。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	carrier "github.com/aq35/gqllite-lab/example/carrier"
	"github.com/aq35/gqllite-lab/example/carrier/fixture"
	"github.com/aq35/gqllite-lab/example/carrier/graph"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

func main() {
	explain := flag.Bool("explain", false, "登録内容（列・Batch・LoadEach がどの公開フィールドに流れるか）を表示して終了する")
	flag.Parse()
	if *explain {
		eng, err := newEngine(nil, gqllite.DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(eng.Explain().Text())
		return
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	dsn := os.Getenv("GQLLITE_MYSQL_DSN")
	if dsn == "" {
		dsn = "gqllite:gqllite@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC"
	}
	addr := os.Getenv("GQLLITE_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	cfg := gqllite.DefaultConfig()
	if os.Getenv("GQLLITE_ENV") != "production" {
		cfg = gqllite.DevelopmentConfig()
		cfg.PlaygroundQuery = playgroundQuery
	}
	// Persisted Query: GQLLITE_PERSISTED=apq|trusted、GQLLITE_TRUSTED_DOCUMENTS=許可リストの JSON ファイル
	if m := os.Getenv("GQLLITE_PERSISTED"); m != "" {
		cfg.PersistedQueries = gqllite.PersistedMode(m)
	}
	if path := os.Getenv("GQLLITE_TRUSTED_DOCUMENTS"); path != "" {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		cfg.TrustedDocuments, err = gqllite.ParseTrustedDocuments(f)
		f.Close()
		if err != nil {
			return err
		}
	}

	driver, dialect := "mysql", sqlrepo.MySQL
	if pg := os.Getenv("GQLLITE_PG_DSN"); pg != "" {
		dsn, driver, dialect = pg, "pgx", sqlrepo.Postgres
	}
	db, err := sqlx.Open(driver, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("%s: %w", dialect, err)
	}

	repo := sqlrepo.NewRepoDialect(db, 500, dialect)
	eng, err := newEngine(repo, cfg, logger)
	if err != nil {
		return err
	}
	// 登録した列を information_schema と照合する（読み取りのみ）。列が無ければ起動しない
	warnings, err := eng.VerifyDatabase(ctx, repo)
	for _, w := range warnings {
		logger.Warn("schema check", "detail", w)
	}
	if err != nil {
		return err
	}
	h := gqllite.NewHandler(eng, gqllite.HeaderAuthenticator(), logger)

	logger.Info("listening", "addr", addr, "endpoint", cfg.EndpointPath, "playground", cfg.PlaygroundEnabled)
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	return srv.ListenAndServe()
}

// newEngine はサンプルのエンジンを作る（外部サービスは偽物）。store が nil なら空のメモリ実装を使う。
func newEngine(store sqlrepo.Store, cfg gqllite.Config, logger *slog.Logger) (*gqllite.Engine, error) {
	reg, err := gqllite.NewRegistry(carrier.SchemaSDL)
	if err != nil {
		return nil, err
	}
	graph.Register(reg, fixture.Services())
	if store == nil {
		store = sqlrepo.NewMemory(nil)
	}
	return gqllite.New(reg, store, cfg, logger)
}

const playgroundQuery = `query Carriers($lat: Float! = 35.68, $lng: Float! = 139.76) {
  carriers(first: 3) {
    nodes {
      id
      name
      readiness
      distanceKm(lat: $lat, lng: $lng)
      model { name maxPayloadKg }
      drones(first: 2) { nodes { name } }
    }
    pageInfo { hasNextPage endCursor }
  }
}
`
