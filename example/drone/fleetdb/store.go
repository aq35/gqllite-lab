// Package fleetdb はフリートの読み取りのポート（fleet.Reader）の DB 版（MySQL 8.0・PostgreSQL 13 以上）。
//
// インメモリの fleet.Service と同じ公開結果を返す（graph の差し替えテストと契約テストで確かめる）。
// 違いはストレージに固有の部分だけ:
//   - 台帳の部分（fleet.PartSerial・fleet.PartMaintenance）は、要求された列だけを SELECT する（転送量が実際に減る）。
//     メモリの実装は全部を返す（要求される項目が減っても、メモリの実装の I/O は減らない）
//   - 並び順のための照合順序（名前・ID はバイト順）は DDL で決める
//   - Snapshots は 1 つの SELECT で最新の版を読む（1 回の呼び出しの中の一貫性は DB の文単位の読み取りの一貫性による）
//   - DiagnosticsAt は (drone_id, version) を指定して読む。行が無ければ VERSION_UNAVAILABLE
//
// テーブル・マイグレーションはアプリの責務（schema_mysql.sql・schema_postgres.sql）。gqllite は DDL を実行しない。
package fleetdb

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/aq35/gqllite-lab/example/drone/apperr"
	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// Store は DB のフリート。並行に呼んでよい。
type Store struct {
	db      *sqlx.DB
	dialect sqlrepo.Dialect
	now     func() time.Time
	prefix  string // テーブル名の接頭辞（既定 "fleet_"）

	mu    sync.Mutex
	calls map[string]int
	keys  map[string]int
	cols  map[string][]string // メソッド → 最後に SELECT した台帳の列（部分取得の確認用）

	afterSnapshots func() // スナップショットを読んだ直後に呼ばれる（SetAfterSnapshots）
}

// SetAfterSnapshots は、スナップショットを読んだ直後に呼ぶ関数を設定する（テストで「取得の途中で更新が入る」状況を作る）。
func (s *Store) SetAfterSnapshots(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterSnapshots = f
}

var _ fleet.Reader = (*Store)(nil)

// New は Store を作る。now は stale の判断に使う時計（メモリの実装と同じものを渡す）。
func New(db *sqlx.DB, dialect sqlrepo.Dialect, now func() time.Time) *Store {
	return &Store{db: db, dialect: dialect, now: now, prefix: "fleet_", calls: map[string]int{}, keys: map[string]int{}, cols: map[string][]string{}}
}

// WithPrefix はテーブル名の接頭辞を変える（同じ DB を並行に使うテストを分ける）。DDL も同じ接頭辞で作る（PrefixDDL）。
func (s *Store) WithPrefix(prefix string) *Store {
	s.prefix = prefix
	return s
}

// PrefixDDL は DDL のテーブル名・索引名の接頭辞 "fleet_" を prefix に置き換える。
func PrefixDDL(ddl, prefix string) string { return strings.ReplaceAll(ddl, "fleet_", prefix) }

// Close は DB の接続を閉じる。
func (s *Store) Close() error { return s.db.Close() }

// Ping は DB に届くかを確かめる（readiness の確認に使う）。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Now は時計。
func (s *Store) Now() time.Time { return s.now() }

// Calls は method の呼び出し回数（fleet.Service と同じ名前）。
func (s *Store) Calls(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[method] }

// Keys は method に渡されたキーの数の合計。
func (s *Store) Keys(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.keys[method] }

// LastColumns は method が最後に SELECT した台帳の列。
func (s *Store) LastColumns(method string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cols[method]...)
}

func (s *Store) enter(ctx context.Context, tenant, method string, keys int) error {
	if tenant == "" {
		return apperr.New(apperr.Unauthenticated, "tenant is required", nil, nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.calls[method]++
	s.keys[method] += keys
	s.mu.Unlock()
	return nil
}

func (s *Store) q(sql string) string {
	return s.dialect.Rewrite(strings.ReplaceAll(sql, "fleet_", s.prefix))
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

// visible は ids のうち vis が許すもの。
func visible(ids []fleet.DroneID, vis fleet.Visibility) []fleet.DroneID {
	if vis.All {
		return ids
	}
	var out []fleet.DroneID
	for _, id := range ids {
		if slices.Contains(vis.IDs, id) {
			out = append(out, id)
		}
	}
	return out
}

// ledgerColumns は要求された部分に応じた台帳の列と、実際に取得する部分（fetched。nil ではない）。
func ledgerColumns(parts []string) ([]string, []string) {
	cols := []string{"id", "tenant_id", "name", "model"}
	fetched := []string{}
	if slices.Contains(parts, fleet.PartSerial) {
		cols = append(cols, "serial_number")
		fetched = append(fetched, fleet.PartSerial)
	}
	if slices.Contains(parts, fleet.PartMaintenance) {
		cols = append(cols, "maintenance_note")
		fetched = append(fetched, fleet.PartMaintenance)
	}
	sort.Strings(fetched)
	return cols, fetched
}

type droneRow struct {
	ID              string  `db:"id"`
	TenantID        string  `db:"tenant_id"`
	Name            string  `db:"name"`
	Model           string  `db:"model"`
	SerialNumber    *string `db:"serial_number"`
	MaintenanceNote *string `db:"maintenance_note"`
}

func (r droneRow) drone() fleet.Drone {
	d := fleet.Drone{ID: fleet.DroneID(r.ID), TenantID: r.TenantID, Name: r.Name, Model: r.Model}
	if r.SerialNumber != nil {
		d.SerialNumber = *r.SerialNumber
	}
	if r.MaintenanceNote != nil {
		d.MaintenanceNote = *r.MaintenanceNote
	}
	return d
}

func args(tenant string, ids []fleet.DroneID) []any {
	out := []any{tenant}
	for _, id := range ids {
		out = append(out, string(id))
	}
	return out
}

// GetDrones は機体をまとめて返す。要求された部分の列だけを読む。
func (s *Store) GetDrones(ctx context.Context, tenant string, ids []fleet.DroneID, vis fleet.Visibility, parts []string) (map[fleet.DroneID]fleet.Drone, []string, error) {
	if err := s.enter(ctx, tenant, "GetDrones", len(ids)); err != nil {
		return nil, nil, err
	}
	cols, fetched := ledgerColumns(parts)
	s.mu.Lock()
	s.cols["GetDrones"] = cols
	s.mu.Unlock()
	out := map[fleet.DroneID]fleet.Drone{}
	ids = visible(ids, vis)
	if len(ids) == 0 {
		return out, fetched, nil
	}
	var rows []droneRow
	sql := fmt.Sprintf("SELECT %s FROM fleet_drones WHERE tenant_id = ? AND id IN (%s)", strings.Join(cols, ", "), placeholders(len(ids)))
	if err := s.db.SelectContext(ctx, &rows, s.q(sql), args(tenant, ids)...); err != nil {
		return nil, nil, internal(err)
	}
	for _, r := range rows {
		out[fleet.DroneID(r.ID)] = r.drone()
	}
	return out, fetched, nil
}

// ListDrones は機体の一覧（名前順、同名は ID 順）。認可（vis）を件数とページングの前に SQL の条件として適用する。
func (s *Store) ListDrones(ctx context.Context, tenant string, vis fleet.Visibility, first int, after string, wantTotal bool, parts []string) (fleet.Page[fleet.Drone], []string, error) {
	var pg fleet.Page[fleet.Drone]
	if err := s.enter(ctx, tenant, "ListDrones", 1); err != nil {
		return pg, nil, err
	}
	cur, err := fleet.ParseDroneCursor(after)
	if err != nil {
		return pg, nil, err
	}
	cols, fetched := ledgerColumns(parts)
	s.mu.Lock()
	s.cols["ListDrones"] = cols
	s.mu.Unlock()
	if !vis.All && len(vis.IDs) == 0 {
		pg.Items = []fleet.Drone{}
		return pg, fetched, nil // 見てよい機体が無い（件数も 0）
	}
	where, wargs := "tenant_id = ?", []any{tenant}
	if !vis.All {
		where += fmt.Sprintf(" AND id IN (%s)", placeholders(len(vis.IDs)))
		wargs = args(tenant, vis.IDs)
	}
	if wantTotal {
		var n int
		if err := s.db.GetContext(ctx, &n, s.q("SELECT COUNT(*) FROM fleet_drones WHERE "+where), wargs...); err != nil {
			return pg, nil, internal(err)
		}
		pg.Total = n
		s.count("ListDrones.total")
	}
	pageWhere, pargs := where, append([]any(nil), wargs...)
	if cur != nil {
		pageWhere += " AND (name > ? OR (name = ? AND id > ?))"
		pargs = append(pargs, cur.Name, cur.Name, string(cur.ID))
	}
	var rows []droneRow
	sql := fmt.Sprintf("SELECT %s FROM fleet_drones WHERE %s ORDER BY name ASC, id ASC LIMIT %d", strings.Join(cols, ", "), pageWhere, first+1)
	if err := s.db.SelectContext(ctx, &rows, s.q(sql), pargs...); err != nil {
		return pg, nil, internal(err)
	}
	if len(rows) > first {
		rows, pg.HasNext = rows[:first], true
	}
	pg.Items = make([]fleet.Drone, 0, len(rows))
	for _, r := range rows {
		pg.Items = append(pg.Items, r.drone())
	}
	return pg, fetched, nil
}

type snapRow struct {
	DroneID    string    `db:"drone_id"`
	Version    int64     `db:"version"`
	CapturedAt time.Time `db:"captured_at"`
	ObservedAt time.Time `db:"observed_at"`
	BatteryPct int       `db:"battery_pct"`
	Mode       string    `db:"mode"`
	Lat        float64   `db:"lat"`
	Lng        float64   `db:"lng"`
	AltitudeM  float64   `db:"altitude_m"`
}

// Snapshots は機体ごとの最新の版を 1 つの SELECT で読む。
func (s *Store) Snapshots(ctx context.Context, tenant string, ids []fleet.DroneID) (map[fleet.DroneID]fleet.Snapshot, map[fleet.DroneID]error, error) {
	if err := s.enter(ctx, tenant, "Snapshots", len(ids)); err != nil {
		return nil, nil, err
	}
	out := map[fleet.DroneID]fleet.Snapshot{}
	if len(ids) == 0 {
		return out, nil, nil
	}
	var rows []snapRow
	sql := fmt.Sprintf(`SELECT drone_id, version, captured_at, observed_at, battery_pct, mode, lat, lng, altitude_m
FROM fleet_snapshots s
WHERE tenant_id = ? AND drone_id IN (%s)
  AND version = (SELECT MAX(version) FROM fleet_snapshots s2 WHERE s2.tenant_id = s.tenant_id AND s2.drone_id = s.drone_id)`, placeholders(len(ids)))
	if err := s.db.SelectContext(ctx, &rows, s.q(sql), args(tenant, ids)...); err != nil {
		return nil, nil, internal(err)
	}
	for _, r := range rows {
		out[fleet.DroneID(r.DroneID)] = fleet.Snapshot{DroneID: fleet.DroneID(r.DroneID), Version: r.Version, CapturedAt: r.CapturedAt.UTC(),
			ObservedAt: r.ObservedAt.UTC(), BatteryPct: r.BatteryPct, Mode: r.Mode, Lat: r.Lat, Lng: r.Lng, AltitudeM: r.AltitudeM}
	}
	s.mu.Lock()
	after := s.afterSnapshots
	s.mu.Unlock()
	if after != nil {
		after()
	}
	return out, nil, nil
}

type diagRow struct {
	DroneID     string `db:"drone_id"`
	Version     int64  `db:"version"`
	MotorTempsC string `db:"motor_temps_c"`
	ErrorCodes  string `db:"error_codes"`
}

// DiagnosticsAt は指定した版の詳細を読む。テナントの機体で、その版の行が無ければ VERSION_UNAVAILABLE。
func (s *Store) DiagnosticsAt(ctx context.Context, tenant string, keys []fleet.VersionKey) (map[fleet.VersionKey]fleet.Diagnostics, map[fleet.VersionKey]error, error) {
	if err := s.enter(ctx, tenant, "DiagnosticsAt", len(keys)); err != nil {
		return nil, nil, err
	}
	out, errs := map[fleet.VersionKey]fleet.Diagnostics{}, map[fleet.VersionKey]error{}
	if len(keys) == 0 {
		return out, errs, nil
	}
	conds := make([]string, len(keys))
	qargs := []any{tenant}
	for i, k := range keys {
		conds[i] = "(drone_id = ? AND version = ?)"
		qargs = append(qargs, string(k.DroneID), k.Version)
	}
	var rows []diagRow
	sql := "SELECT drone_id, version, motor_temps_c, error_codes FROM fleet_diagnostics WHERE tenant_id = ? AND (" + strings.Join(conds, " OR ") + ")"
	if err := s.db.SelectContext(ctx, &rows, s.q(sql), qargs...); err != nil {
		return nil, nil, internal(err)
	}
	for _, r := range rows {
		d := fleet.Diagnostics{DroneID: fleet.DroneID(r.DroneID), Version: r.Version}
		if err := json.Unmarshal([]byte(r.MotorTempsC), &d.MotorTempsC); err != nil {
			return nil, nil, internal(err)
		}
		if err := json.Unmarshal([]byte(r.ErrorCodes), &d.ErrorCodes); err != nil {
			return nil, nil, internal(err)
		}
		out[fleet.VersionKey{DroneID: d.DroneID, Version: d.Version}] = d
	}
	// 行の無いキー: テナントの機体なら「その版が無い」、そうでなければ結果に入れない（存在を明かさない）
	var missing []fleet.DroneID
	for _, k := range keys {
		if _, ok := out[k]; !ok {
			missing = append(missing, k.DroneID)
		}
	}
	if len(missing) > 0 {
		var known []string
		sql := fmt.Sprintf("SELECT id FROM fleet_drones WHERE tenant_id = ? AND id IN (%s)", placeholders(len(missing)))
		if err := s.db.SelectContext(ctx, &known, s.q(sql), args(tenant, missing)...); err != nil {
			return nil, nil, internal(err)
		}
		for _, k := range keys {
			if _, ok := out[k]; !ok && slices.Contains(known, string(k.DroneID)) {
				errs[k] = fleet.VersionUnavailable(k)
			}
		}
	}
	return out, errs, nil
}

type flightRow struct {
	ID        string    `db:"id"`
	DroneID   string    `db:"drone_id"`
	TenantID  string    `db:"tenant_id"`
	StartedAt time.Time `db:"started_at"`
	DistanceM int       `db:"distance_m"`
}

// FlightsByDrone は機体ごとの飛行記録のページを 1 つの SELECT（ウィンドウ関数）で読む。
func (s *Store) FlightsByDrone(ctx context.Context, tenant string, ids []fleet.DroneID, vis fleet.Visibility, first int, after string, wantTotal bool) (map[fleet.DroneID]fleet.Page[fleet.Flight], map[fleet.DroneID]error, error) {
	if err := s.enter(ctx, tenant, "FlightsByDrone", len(ids)); err != nil {
		return nil, nil, err
	}
	cur, err := fleet.ParseFlightCursor(after)
	if err != nil {
		return nil, nil, err
	}
	if wantTotal {
		s.count("FlightsByDrone.total")
	}
	out := map[fleet.DroneID]fleet.Page[fleet.Flight]{}
	ids = visible(ids, vis)
	if len(ids) == 0 {
		return out, nil, nil
	}
	for _, id := range ids {
		out[id] = fleet.Page[fleet.Flight]{}
	}
	where, wargs := fmt.Sprintf("tenant_id = ? AND drone_id IN (%s)", placeholders(len(ids))), args(tenant, ids)
	if wantTotal {
		var counts []struct {
			DroneID string `db:"drone_id"`
			N       int    `db:"n"`
		}
		if err := s.db.SelectContext(ctx, &counts, s.q("SELECT drone_id, COUNT(*) AS n FROM fleet_flights WHERE "+where+" GROUP BY drone_id"), wargs...); err != nil {
			return nil, nil, internal(err)
		}
		for _, c := range counts {
			pg := out[fleet.DroneID(c.DroneID)]
			pg.Total = c.N
			out[fleet.DroneID(c.DroneID)] = pg
		}
	}
	pageWhere, pargs := where, append([]any(nil), wargs...)
	if cur != nil {
		pageWhere += " AND (started_at < ? OR (started_at = ? AND id < ?))"
		pargs = append(pargs, cur.At.UTC(), cur.At.UTC(), cur.ID)
	}
	sql := fmt.Sprintf(`SELECT id, drone_id, tenant_id, started_at, distance_m FROM (
  SELECT id, drone_id, tenant_id, started_at, distance_m,
         ROW_NUMBER() OVER (PARTITION BY drone_id ORDER BY started_at DESC, id DESC) AS rn
  FROM fleet_flights WHERE %s
) x WHERE rn <= %d ORDER BY drone_id, rn`, pageWhere, first+1)
	var rows []flightRow
	if err := s.db.SelectContext(ctx, &rows, s.q(sql), pargs...); err != nil {
		return nil, nil, internal(err)
	}
	for _, r := range rows {
		id := fleet.DroneID(r.DroneID)
		pg := out[id]
		if len(pg.Items) == first {
			pg.HasNext = true
		} else {
			pg.Items = append(pg.Items, fleet.Flight{ID: r.ID, DroneID: id, TenantID: r.TenantID, StartedAt: r.StartedAt.UTC(), DistanceM: r.DistanceM})
		}
		out[id] = pg
	}
	return out, nil, nil
}

func (s *Store) count(name string) {
	s.mu.Lock()
	s.calls[name]++
	s.mu.Unlock()
}

// internal は DB のエラーを、原因（SQL・接続先）をクライアントに見せない内部エラーにする。
func internal(err error) error {
	if err == context.Canceled || err == context.DeadlineExceeded {
		return err
	}
	return apperr.New(apperr.Internal, "fleet database error", nil, err)
}

// ---- データの投入（テスト・サンプル用。マイグレーションではない）----

// ApplySchema は DDL ファイルの文を順に実行する。
func ApplySchema(ctx context.Context, db *sqlx.DB, ddl string) error {
	for _, stmt := range strings.Split(ddl, ";") {
		var lines []string
		for _, l := range strings.Split(stmt, "\n") {
			if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "--") {
				lines = append(lines, l)
			}
		}
		if s := strings.TrimSpace(strings.Join(lines, "\n")); s != "" {
			if _, err := db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("%w: %s", err, s)
			}
		}
	}
	return nil
}

// Load はメモリのフリートの写し（fleet.Service.Dump）を入れる。既存の行は消す。
func (s *Store) Load(ctx context.Context, d fleet.Dump) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exec := func(sql string, a ...any) error {
		_, err := tx.ExecContext(ctx, s.q(sql), a...)
		return err
	}
	for _, t := range []string{"fleet_flights", "fleet_diagnostics", "fleet_snapshots", "fleet_drones"} {
		if err := exec("DELETE FROM " + t); err != nil {
			return err
		}
	}
	tenant := map[fleet.DroneID]string{}
	for _, x := range d.Drones {
		tenant[x.ID] = x.TenantID
		if err := exec("INSERT INTO fleet_drones (tenant_id, id, name, model, serial_number, maintenance_note) VALUES (?, ?, ?, ?, ?, ?)",
			x.TenantID, string(x.ID), x.Name, x.Model, x.SerialNumber, x.MaintenanceNote); err != nil {
			return err
		}
	}
	for _, x := range d.Snapshots {
		if err := s.insertSnapshot(exec, tenant[x.DroneID], x); err != nil {
			return err
		}
	}
	for _, x := range d.Diagnostics {
		if err := insertDiag(exec, tenant[x.DroneID], x); err != nil {
			return err
		}
	}
	for _, x := range d.Flights {
		if err := exec("INSERT INTO fleet_flights (tenant_id, id, drone_id, started_at, distance_m) VALUES (?, ?, ?, ?, ?)",
			x.TenantID, x.ID, string(x.DroneID), x.StartedAt.UTC(), x.DistanceM); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) insertSnapshot(exec func(string, ...any) error, tenant string, x fleet.Snapshot) error {
	return exec("INSERT INTO fleet_snapshots (tenant_id, drone_id, version, captured_at, observed_at, battery_pct, mode, lat, lng, altitude_m) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		tenant, string(x.DroneID), x.Version, x.CapturedAt.UTC(), x.ObservedAt.UTC(), x.BatteryPct, x.Mode, x.Lat, x.Lng, x.AltitudeM)
}

func insertDiag(exec func(string, ...any) error, tenant string, x fleet.Diagnostics) error {
	temps, _ := json.Marshal(x.MotorTempsC)
	codes, _ := json.Marshal(x.ErrorCodes)
	return exec("INSERT INTO fleet_diagnostics (tenant_id, drone_id, version, motor_temps_c, error_codes) VALUES (?, ?, ?, ?, ?)",
		tenant, string(x.DroneID), x.Version, string(temps), string(codes))
}

// DropDiagnostics は版 version の詳細を消す（版が取得できない状況のテスト用）。
func (s *Store) DropDiagnostics(ctx context.Context, tenant string, id fleet.DroneID, version int64) error {
	_, err := s.db.ExecContext(ctx, s.q("DELETE FROM fleet_diagnostics WHERE tenant_id = ? AND drone_id = ? AND version = ?"), tenant, string(id), version)
	return err
}

// PutSnapshot は新しい版を書き、その版の詳細を作り、fleet.KeepVersions より古い版の詳細を消す（fleet.Service.PutSnapshot と同じ）。
func (s *Store) PutSnapshot(ctx context.Context, tenant string, id fleet.DroneID, update func(*fleet.Snapshot)) error {
	snaps, _, err := s.Snapshots(ctx, tenant, []fleet.DroneID{id})
	if err != nil {
		return err
	}
	sn := snaps[id]
	version := sn.Version
	update(&sn)
	sn.DroneID, sn.Version, sn.CapturedAt = id, version+1, s.now()
	exec := func(sql string, a ...any) error {
		_, err := s.db.ExecContext(ctx, s.q(sql), a...)
		return err
	}
	if err := s.insertSnapshot(exec, tenant, sn); err != nil {
		return err
	}
	if err := insertDiag(exec, tenant, fleet.MakeDiagnostics(sn)); err != nil {
		return err
	}
	return exec("DELETE FROM fleet_diagnostics WHERE tenant_id = ? AND drone_id = ? AND version <= ?", tenant, string(id), sn.Version-fleet.KeepVersions)
}
