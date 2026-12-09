// ドローンの読み取り API のサンプルサーバー（DB 不要）。
//
//	go run ./cmd/droneserver
//	curl -s localhost:8081/graphql -H 'Content-Type: application/json' -H 'X-Demo-User: op1' \
//	  -d '{"query":"{ viewer { role assignedDrone { name telemetry { batteryPct stale } } } }"}'
//
// 開発用の X-Demo-User: admin / op1（d1 担当）/ op3（d3 担当）/ op0（担当なし）/ admin2（別テナント）/ guest。
// DRONE_COGNITO_REGION・DRONE_COGNITO_USER_POOL_ID・DRONE_COGNITO_CLIENT_ID を設定すると、
// Cognito の ID トークン（Authorization: Bearer）で認証する（X-Demo-User は使えなくなる）。
package main

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/aq35/gqllite-lab/example/drone/apperr"
	"github.com/aq35/gqllite-lab/example/drone/authz"
	"github.com/aq35/gqllite-lab/example/drone/cognito"
	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/example/drone/graph"
	"github.com/aq35/gqllite-lab/gqllite"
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
	svc := fleet.Fixture()
	eng, err := graph.New(svc, cfg, logger)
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
	h := gqllite.NewHandler(eng, auth, logger)
	srv := &http.Server{Addr: addr, Handler: withRequestID(h), ReadHeaderTimeout: 5 * time.Second}
	logger.Info("listening", "addr", addr)
	return srv.ListenAndServe()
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

// withRequestID はリクエスト ID を context に入れる（エラーの extensions.requestId とログの突き合わせに使う）。
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		id := hex.EncodeToString(b)
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(apperr.WithRequestID(r.Context(), id)))
	})
}
