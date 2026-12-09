// ドローンの読み取り API のサンプルサーバー（DB 不要）。
//
//	go run ./cmd/droneserver
//	curl -s localhost:8081/graphql -H 'Content-Type: application/json' -H 'X-Demo-User: op1' \
//	  -d '{"query":"{ viewer { role assignedDrone { name telemetry { batteryPct stale } } } }"}'
//
// 開発用の X-Demo-User: admin / op1（d1 担当）/ op3（d3 担当）/ op0（担当なし）/ admin2（別テナント）/ guest。
// DRONE_COGNITO_REGION・DRONE_COGNITO_USER_POOL_ID・DRONE_COGNITO_CLIENT_ID を設定すると、
// Cognito の ID トークン（Authorization: Bearer）で認証する（X-Demo-User は使えなくなる）。
//
// 取得元の差し替え（issue #3）: DRONE_MYSQL_DSN または DRONE_PG_DSN を設定すると、メモリの fleet.Service の代わりに
// DB の fleetdb.Store を使う（公開スキーマ・登録・認可は同じ）。テーブルはアプリが作る（gqllite はマイグレーションを
// 管理しない）。デモでは DRONE_DB_SEED=1 で fleetdb/schema_*.sql を適用し、固定データを入れ直す。
//
// 運用（issue #4）: /healthz（liveness）・/readyz（readiness。DB の実装なら Ping）、SIGTERM で停止の準備（readiness を 503 に
// して DRONE_DRAIN_DELAY だけ待つ）をしてから、処理中のリクエストを終えて止まる。監査イベントは標準出力に JSON で出す。
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aq35/gqllite-lab/example/drone/authz"
	"github.com/aq35/gqllite-lab/example/drone/cognito"
	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/example/drone/fleetdb"
	"github.com/aq35/gqllite-lab/example/drone/graph"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
)

const playgroundQuery = `{
  viewer { subject role assignedDrone { name } }
  drones(first: 10) {
    totalCount
    nodes {
      id name batteryLevel stale returnHomeAvailable
      telemetry { version capturedAt observedAt mode batteryPct }
      flights(first: 2) { totalCount nodes { id startedAt distanceM } }
    }
  }
}`

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	addr := os.Getenv("GQLLITE_ADDR")
	if addr == "" {
		addr = ":8081"
	}
	cfg := gqllite.DefaultConfig()
	if os.Getenv("GQLLITE_ENV") != "production" {
		cfg = gqllite.DevelopmentConfig()
		cfg.PlaygroundQuery = playgroundQuery
	}
	// 時計を動かすと stale が変わる（デモでは固定の時刻を使う）
	reader, err := openReader(logger)
	if err != nil {
		return err
	}
	eng, err := graph.New(reader, cfg, logger)
	if err != nil {
		return err
	}
	var auth gqllite.Authenticator
	if region := os.Getenv("DRONE_COGNITO_REGION"); region != "" {
		auth, err = cognito.New(cognito.Config{Region: region, UserPoolID: os.Getenv("DRONE_COGNITO_USER_POOL_ID"), ClientID: os.Getenv("DRONE_COGNITO_CLIENT_ID")})
		if err != nil {
			return err
		}
	} else {
		logger.Warn("using X-Demo-User authentication (development only)")
		auth = demoAuth
	}
	// 監査: 標準出力の JSON（本番では監査ログの送り先に差し替える）。失った件数は gap として残る
	auditor := gqllite.NewAuditor(eng, gqllite.AuditSinkFunc(func(ctx context.Context, evs []gqllite.AuditEvent) error {
		for _, ev := range evs {
			logger.LogAttrs(ctx, slog.LevelInfo, "audit", slog.Any("event", ev))
		}
		return nil
	}), gqllite.AuditConfig{}, logger)
	eng.SetHooks(gqllite.CombineHooks(eng.Hooks(), auditor.Hooks()))

	h := gqllite.NewHandler(eng, auth, logger)
	if p, ok := reader.(interface{ Ping(context.Context) error }); ok {
		h.AddReadyCheck("fleet-db", p.Ping)
	}
	// 本文の読み込みと応答の書き込みの期限（QueryTimeout の範囲外）
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: cfg.QueryTimeout + 10*time.Second}

	errc := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", addr, "gqllite_version", gqllite.Version, "schema_hash", eng.SchemaHash())
		errc <- srv.ListenAndServe()
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err := <-errc:
		return err
	case sig := <-stop:
		// 停止の準備: readiness を 503 にして、ロードバランサーが外すのを待つ（その間も届いたリクエストは処理する）
		delay := 5 * time.Second
		if d, err := time.ParseDuration(os.Getenv("DRONE_DRAIN_DELAY")); err == nil {
			delay = d
		}
		logger.Info("draining", "signal", sig.String(), "delay", delay.String())
		h.Drain()
		time.Sleep(delay)
		ctx, cancel := context.WithTimeout(context.Background(), cfg.QueryTimeout+5*time.Second)
		defer cancel()
		err := srv.Shutdown(ctx) // 新しい接続を止め、処理中のリクエストを待つ
		if aerr := auditor.Close(ctx); aerr != nil {
			logger.Warn("audit flush incomplete", "pending", auditor.Stats().Pending)
		}
		logger.Info("stopped", "audit_dropped", auditor.Stats().Dropped)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// openReader は設定に応じてメモリか DB の実装を返す。
func openReader(logger *slog.Logger) (fleet.Reader, error) {
	fixture := fleet.Fixture()
	driver, dsn, dialect, ddl := "", "", sqlrepo.MySQL, ""
	if d := os.Getenv("DRONE_MYSQL_DSN"); d != "" {
		driver, dsn, dialect, ddl = "mysql", d, sqlrepo.MySQL, fleetdb.MySQLSchema
	} else if d := os.Getenv("DRONE_PG_DSN"); d != "" {
		driver, dsn, dialect, ddl = "pgx", d, sqlrepo.Postgres, fleetdb.PostgresSchema
	}
	if driver == "" {
		logger.Info("fleet source", "impl", "memory")
		return fixture, nil
	}
	db, err := sqlx.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	store := fleetdb.New(db, dialect, fixture.Now)
	if os.Getenv("DRONE_DB_SEED") == "1" {
		if err := fleetdb.ApplySchema(ctx, db, ddl); err != nil {
			return nil, err
		}
		if err := store.Load(ctx, fixture.Dump()); err != nil {
			return nil, err
		}
	}
	logger.Info("fleet source", "impl", driver) // DSN はログに出さない
	return store, nil
}

func demoAuth(r *http.Request) (*gqllite.Principal, error) {
	users := map[string]authz.Principal{
		"admin":  {Subject: "admin", TenantID: "t1", Role: authz.Admin},
		"op1":    {Subject: "op1", TenantID: "t1", Role: authz.Operator, AssignedDroneID: "d1"},
		"op3":    {Subject: "op3", TenantID: "t1", Role: authz.Operator, AssignedDroneID: "d3"},
		"op0":    {Subject: "op0", TenantID: "t1", Role: authz.Operator},
		"admin2": {Subject: "admin2", TenantID: "t2", Role: authz.Admin},
		"guest":  {Subject: "guest", TenantID: "t1", Role: "Guest"},
	}
	u, ok := users[r.Header.Get("X-Demo-User")]
	if !ok {
		return nil, nil
	}
	return &gqllite.Principal{Subject: u.Subject, TenantID: u.TenantID, Roles: []string{string(u.Role)}, Data: u}, nil
}
