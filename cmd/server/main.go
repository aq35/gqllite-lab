// サンプルサーバー。
//
//	GQLLITE_MYSQL_DSN='gqllite:gqllite@tcp(127.0.0.1:3306)/gqllite?parseTime=true&loc=UTC' go run ./cmd/server
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	gqllitelab "github.com/aq35/gqllite-lab"
	"github.com/aq35/gqllite-lab/internal/gqllite"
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

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("mysql: %w", err)
	}

	cat, err := gqllite.LoadCatalog(gqllitelab.SchemaSDL, Resolvers())
	if err != nil {
		return err
	}
	exec, err := gqllite.NewExecutor(cat, gqllite.NewSQLDB(db), cfg, logger)
	if err != nil {
		return err
	}
	h := gqllite.NewHandler(exec, gqllite.HeaderAuthenticator(), logger)

	logger.Info("listening", "addr", addr, "endpoint", cfg.EndpointPath, "playground", cfg.PlaygroundEnabled)
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	return srv.ListenAndServe()
}

// Resolvers は @requires 付きフィールドのカスタムリゾルバ。
func Resolvers() map[string]gqllite.ResolverFunc {
	return map[string]gqllite.ResolverFunc{
		"Carrier.statusLabel": func(ctx context.Context, row gqllite.RequiredRow, _ map[string]any) (any, error) {
			status, err := row.String("status")
			if err != nil {
				return nil, err
			}
			speed, err := row.Float64("speed_kmh")
			if err != nil {
				return nil, err
			}
			return fmt.Sprintf("%s (%.1f km/h)", strings.ToLower(status), speed), nil
		},
	}
}
