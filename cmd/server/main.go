// Carrier サンプルのサーバー。
//
//	mysql -u gqllite -p gqllite < example/carrier/db/schema.sql
//	mysql -u gqllite -p gqllite < example/carrier/db/seed.sql
//	GQLLITE_MYSQL_DSN='gqllite:gqllite@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go run ./cmd/server
//
// http://localhost:8080/playground で GraphiQL が開く（GQLLITE_ENV=production では無効）。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"

	carrier "github.com/aq35/gqllite-lab/example/carrier"
	"github.com/aq35/gqllite-lab/example/carrier/fixture"
	"github.com/aq35/gqllite-lab/example/carrier/graph"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

func main() {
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
	}

	db, err := sqlx.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("mysql: %w", err)
	}

	reg, err := gqllite.NewRegistry(carrier.SchemaSDL)
	if err != nil {
		return err
	}
	// サンプルなので ETA サービスは偽物を使う
	graph.Register(reg, fixture.Services())
	repo := sqlrepo.NewRepo(db, 500)
	eng, err := gqllite.New(reg, repo, cfg, logger)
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
