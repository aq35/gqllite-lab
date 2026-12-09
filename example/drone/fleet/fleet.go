// Package fleet はドローンの機体・テレメトリ・飛行記録を持つサービス（DB を持たないサンプルの「バックエンド」）。
//
// 実際のアプリでは別のモジュール・外部サービス・機体のゲートウェイに当たる。gqllite からは
// 一括取得の API（キーの集合をまとめて受け取る）だけを呼ぶ。読み取りの API は副作用を持たない。
// SendCommand は比較用に置いてある（Query からは呼ばれないことをテストで確かめる）。
//
// 呼び出し回数・渡されたキーを数えるので、I/O の回数をテストできる。
package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/aq35/gqllite-lab/example/drone/apperr"
)

// DroneID は機体の ID。
type DroneID string

// Drone は機体の台帳情報。
type Drone struct {
	ID              DroneID
	TenantID        string
	Name            string
	Model           string
	SerialNumber    string
	MaintenanceNote string
}

// Snapshot は機体の状態の版。Version と CapturedAt はバックエンドがこの版を作ったときに進む。
// ObservedAt は機体がこの値を観測した時刻（機体の報告が途絶えると古いまま）。
type Snapshot struct {
	DroneID    DroneID
	Version    int64
	CapturedAt time.Time
	ObservedAt time.Time
	BatteryPct int
	Mode       string // IDLE / FLYING / RETURNING / LANDED
	Lat, Lng   float64
	AltitudeM  float64
}

// Flight は飛行記録。
type Flight struct {
	ID        string
	DroneID   DroneID
	TenantID  string
	StartedAt time.Time
	DistanceM int
}

// 機体の台帳の部分（取得元の語彙。gqllite の SourceParts・Part の名前）。
// ID・テナント・名前・機種は常に取得する。部分取得できる実装（DB）は、要求された部分の列だけを読む。
const (
	PartSerial      = "serial"      // SerialNumber
	PartMaintenance = "maintenance" // MaintenanceNote（大きなテキストになりうる）
)

// DroneParts は部分の名前の一覧。
var DroneParts = []string{PartSerial, PartMaintenance}

// VersionKey は機体とスナップショットの版の組。版を指定して詳細を取るときのキー。
type VersionKey struct {
	DroneID DroneID
	Version int64
}

// Diagnostics はスナップショットの版ごとの大きな詳細（モーターの温度・エラーコード）。
// スナップショットと同じ版のものだけが意味を持つ。
type Diagnostics struct {
	DroneID     DroneID
	Version     int64
	MotorTempsC []float64
	ErrorCodes  []string
}

// KeepVersions はメモリの実装が詳細を残す版の数（最新を含む）。古い版の詳細は取得できない。
const KeepVersions = 2

// Reader はフリートの読み取りのポート。インメモリ（Service）と DB（fleetdb.Store）が実装する。
//
// 共通の約束（契約テスト gqltest.SourceContract と fleettest で確かめる）:
//   - tenant が空なら UNAUTHENTICATED。別テナント・見てはいけない・存在しない機体は区別せず結果に入れない
//   - 一覧は名前順（同名は ID 順）、飛行記録は新しい順（同時刻は ID の降順）。認可は件数とページングの前に適用する
//   - カーソルは DroneCursor・FlightCursor の形式（実装をまたいで同じ）
//   - Snapshots は 1 回の呼び出しの中で一貫した最新の版。DiagnosticsAt は指定した版だけを返し、無ければ
//     キーごとに VERSION_UNAVAILABLE（最新の版で置き換えない）
//   - parts は必要な部分。実装は全部を返してもよく、返した部分を fetched で知らせる（nil は全部）
type Reader interface {
	Now() time.Time
	GetDrones(ctx context.Context, tenant string, ids []DroneID, vis Visibility, parts []string) (drones map[DroneID]Drone, fetched []string, err error)
	ListDrones(ctx context.Context, tenant string, vis Visibility, first int, after string, wantTotal bool, parts []string) (page Page[Drone], fetched []string, err error)
	Snapshots(ctx context.Context, tenant string, ids []DroneID) (map[DroneID]Snapshot, map[DroneID]error, error)
	FlightsByDrone(ctx context.Context, tenant string, ids []DroneID, vis Visibility, first int, after string, wantTotal bool) (map[DroneID]Page[Flight], map[DroneID]error, error)
	DiagnosticsAt(ctx context.Context, tenant string, keys []VersionKey) (map[VersionKey]Diagnostics, map[VersionKey]error, error)
}

var _ Reader = (*Service)(nil)

// Visibility は見てよい機体（呼び出し側の認可の結果）。All なら絞り込まない。
type Visibility struct {
	All bool
	IDs []DroneID
}

func (v Visibility) allows(id DroneID) bool { return v.All || slices.Contains(v.IDs, id) }

// Page は一覧の 1 ページ。
type Page[T any] struct {
	Items   []T
	HasNext bool
	Total   int
}

// Service はメモリ上のフリート。並行に呼んでよい。
type Service struct {
	mu       sync.Mutex
	now      func() time.Time
	drones   map[DroneID]Drone
	snaps    map[DroneID]Snapshot
	diags    map[VersionKey]Diagnostics
	flights  map[DroneID][]Flight
	calls    map[string]int
	keys     map[string]int
	commands int

	failSnap    map[DroneID]error
	failFlights map[DroneID]error
	// AfterSnapshots はスナップショットを読んだ直後に呼ばれる（テストで「取得の途中で更新が入る」状況を作る）。
	AfterSnapshots func()
	// Block は呼び出しの始めに呼ばれる。ctx のキャンセルを守るテストに使う。
	Block func(ctx context.Context, method string) error
}

// New は空のフリートを作る。now はスナップショットの CapturedAt に使う。
func New(now func() time.Time) *Service {
	return &Service{now: now, drones: map[DroneID]Drone{}, snaps: map[DroneID]Snapshot{}, diags: map[VersionKey]Diagnostics{}, flights: map[DroneID][]Flight{},
		calls: map[string]int{}, keys: map[string]int{}, failSnap: map[DroneID]error{}, failFlights: map[DroneID]error{}}
}

// Now は時計。
func (s *Service) Now() time.Time { return s.now() }

// AddDrone は機体を登録する。
func (s *Service) AddDrone(d Drone) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drones[d.ID] = d
}

// PutSnapshot はスナップショットの新しい版を作る（Version を進め、CapturedAt を今にする）。
func (s *Service) PutSnapshot(id DroneID, update func(*Snapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sn := s.snaps[id]
	version := sn.Version
	update(&sn)
	sn.DroneID, sn.Version = id, version+1 // update が構造体ごと置き換えても、ID と版はここで決める
	sn.CapturedAt = s.now()
	s.snaps[id] = sn
	// 版ごとの詳細を作り、古い版の詳細を捨てる（KeepVersions 個だけ残す）
	s.diags[VersionKey{id, sn.Version}] = MakeDiagnostics(sn)
	delete(s.diags, VersionKey{id, sn.Version - KeepVersions})
}

// MakeDiagnostics はスナップショットから詳細の値を作る（サンプルの決まった値）。
func MakeDiagnostics(sn Snapshot) Diagnostics {
	base := 30 + float64(100-sn.BatteryPct)/10
	codes := []string{}
	if sn.BatteryPct < 15 {
		codes = append(codes, "E_BATTERY")
	}
	return Diagnostics{DroneID: sn.DroneID, Version: sn.Version, MotorTempsC: []float64{base, base + 0.5, base + 1, base + 1.5}, ErrorCodes: codes}
}

// DropDiagnostics は機体 id の版 version の詳細を捨てる（版が取得できない状況のテスト用）。
func (s *Service) DropDiagnostics(id DroneID, version int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.diags, VersionKey{id, version})
}

// Dump は保持しているデータの写し（DB の実装に同じデータを入れるのに使う）。順序は決まっている。
type Dump struct {
	Drones      []Drone
	Snapshots   []Snapshot
	Diagnostics []Diagnostics
	Flights     []Flight
}

// Dump はデータの写しを返す。
func (s *Service) Dump() Dump {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d Dump
	for _, x := range s.drones {
		d.Drones = append(d.Drones, x)
	}
	slices.SortFunc(d.Drones, func(a, b Drone) int { return cmp.Compare(a.ID, b.ID) })
	for _, x := range s.snaps {
		d.Snapshots = append(d.Snapshots, x)
	}
	slices.SortFunc(d.Snapshots, func(a, b Snapshot) int { return cmp.Compare(a.DroneID, b.DroneID) })
	for _, x := range s.diags {
		d.Diagnostics = append(d.Diagnostics, x)
	}
	slices.SortFunc(d.Diagnostics, func(a, b Diagnostics) int {
		return cmp.Or(cmp.Compare(a.DroneID, b.DroneID), cmp.Compare(a.Version, b.Version))
	})
	for _, fs := range s.flights {
		d.Flights = append(d.Flights, fs...)
	}
	slices.SortFunc(d.Flights, func(a, b Flight) int { return cmp.Compare(a.ID, b.ID) })
	return d
}

// AddFlight は飛行記録を登録する。
func (s *Service) AddFlight(f Flight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flights[f.DroneID] = append(s.flights[f.DroneID], f)
}

// FailSnapshot は機体 id のスナップショットの取得を失敗させる（部分的な失敗のテスト用）。
func (s *Service) FailSnapshot(id DroneID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failSnap[id] = err
}

// FailFlights は機体 id の飛行記録の取得を失敗させる。
func (s *Service) FailFlights(id DroneID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failFlights[id] = err
}

// Calls は method の呼び出し回数。"ListDrones.total"・"FlightsByDrone.total" は件数を数えた回数。
func (s *Service) Calls(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[method] }

// Keys は method に渡されたキーの数の合計。
func (s *Service) Keys(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.keys[method] }

// CommandsSent は送ったコマンドの数（Query からは 0 のままのはず）。
func (s *Service) CommandsSent() int { s.mu.Lock(); defer s.mu.Unlock(); return s.commands }

// ResetCounters は呼び出し回数を消す。
func (s *Service) ResetCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls, s.keys = map[string]int{}, map[string]int{}
}

func (s *Service) enter(ctx context.Context, method string, keys int) error {
	if b := s.Block; b != nil {
		if err := b(ctx, method); err != nil {
			return err
		}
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

func (s *Service) count(name string) {
	s.mu.Lock()
	s.calls[name]++
	s.mu.Unlock()
}

func requireTenant(tenant string) error {
	if tenant == "" {
		return apperr.New(apperr.Unauthenticated, "tenant is required", nil, nil)
	}
	return nil
}

// GetDrones は機体をまとめて返す。別テナント・見てはいけない・存在しない機体は結果に入れない（区別しない）。
// メモリの実装は部分取得をしない（parts を無視して全部を返し、fetched は nil）。
func (s *Service) GetDrones(ctx context.Context, tenant string, ids []DroneID, vis Visibility, parts []string) (map[DroneID]Drone, []string, error) {
	if err := requireTenant(tenant); err != nil {
		return nil, nil, err
	}
	if err := s.enter(ctx, "GetDrones", len(ids)); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[DroneID]Drone{}
	for _, id := range ids {
		if d, ok := s.drones[id]; ok && d.TenantID == tenant && vis.allows(id) {
			out[id] = d
		}
	}
	return out, nil, nil
}

// DroneCursorValue は機体の並び順（名前、ID）の位置。
type DroneCursorValue struct {
	Name string  `json:"n"`
	ID   DroneID `json:"i"`
}

// DroneCursor は機体のカーソル。
func DroneCursor(d Drone) string {
	b, _ := json.Marshal(DroneCursorValue{d.Name, d.ID})
	return string(b)
}

func compareDrone(a, b Drone) int {
	return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) // ID がタイブレーカー
}

// ListDrones は機体の一覧（名前順、同名は ID 順）。認可（vis）を件数とページングの前に適用する。
func (s *Service) ListDrones(ctx context.Context, tenant string, vis Visibility, first int, after string, wantTotal bool, parts []string) (Page[Drone], []string, error) {
	var pg Page[Drone]
	if err := requireTenant(tenant); err != nil {
		return pg, nil, err
	}
	if err := s.enter(ctx, "ListDrones", 1); err != nil {
		return pg, nil, err
	}
	cur, err := ParseDroneCursor(after)
	if err != nil {
		return pg, nil, err
	}
	s.mu.Lock()
	var all []Drone
	for _, d := range s.drones {
		if d.TenantID == tenant && vis.allows(d.ID) {
			all = append(all, d)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(all, compareDrone)
	if wantTotal {
		pg.Total = len(all)
		s.count("ListDrones.total")
	}
	start := 0
	if cur != nil {
		start = len(all)
		for i, d := range all {
			if compareDrone(d, Drone{Name: cur.Name, ID: cur.ID}) > 0 {
				start = i
				break
			}
		}
	}
	rest := all[start:]
	if len(rest) > first {
		rest, pg.HasNext = rest[:first], true
	}
	pg.Items = rest
	return pg, nil, nil
}

// ParseDroneCursor は DroneCursor の文字列を読む（"" なら nil）。
func ParseDroneCursor(after string) (*DroneCursorValue, error) {
	if after == "" {
		return nil, nil
	}
	cur := &DroneCursorValue{}
	if err := json.Unmarshal([]byte(after), cur); err != nil {
		return nil, apperr.New(apperr.InvalidInput, "invalid cursor", nil, err)
	}
	return cur, nil
}

// ParseFlightCursor は FlightCursor の文字列を読む（"" なら nil）。
func ParseFlightCursor(after string) (*FlightCursorValue, error) {
	if after == "" {
		return nil, nil
	}
	cur := &FlightCursorValue{}
	if err := json.Unmarshal([]byte(after), cur); err != nil {
		return nil, apperr.New(apperr.InvalidInput, "invalid cursor", nil, err)
	}
	return cur, nil
}

// DiagnosticsAt は指定した版の詳細を返す。保持していない版はキーごとに VERSION_UNAVAILABLE（最新で置き換えない）。
// 機体の認可は呼び出し側の責任（見てよい機体のスナップショットから作ったキーだけを渡す）。
func (s *Service) DiagnosticsAt(ctx context.Context, tenant string, keys []VersionKey) (map[VersionKey]Diagnostics, map[VersionKey]error, error) {
	if err := requireTenant(tenant); err != nil {
		return nil, nil, err
	}
	if err := s.enter(ctx, "DiagnosticsAt", len(keys)); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out, errs := map[VersionKey]Diagnostics{}, map[VersionKey]error{}
	for _, k := range keys {
		d, ok := s.drones[k.DroneID]
		if !ok || d.TenantID != tenant {
			continue
		}
		if dg, ok := s.diags[k]; ok {
			out[k] = dg
			continue
		}
		errs[k] = VersionUnavailable(k)
	}
	return out, errs, nil
}

// VersionUnavailable は指定した版の詳細が無いときのエラー（実装をまたいで同じ）。
func VersionUnavailable(k VersionKey) error {
	return apperr.New(apperr.VersionUnavailable, "diagnostics for this telemetry version are no longer available",
		map[string]string{"droneId": string(k.DroneID), "version": fmt.Sprint(k.Version)}, nil)
}

// Snapshots は機体ごとの最新のスナップショットをまとめて返す（1 回の呼び出しの中では一貫した版）。
// 機体の認可は呼び出し側の責任（見てよい機体のキーだけを渡す）。
func (s *Service) Snapshots(ctx context.Context, tenant string, ids []DroneID) (map[DroneID]Snapshot, map[DroneID]error, error) {
	if err := requireTenant(tenant); err != nil {
		return nil, nil, err
	}
	if err := s.enter(ctx, "Snapshots", len(ids)); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	out, errs := map[DroneID]Snapshot{}, map[DroneID]error{}
	for _, id := range ids {
		d, ok := s.drones[id]
		if !ok || d.TenantID != tenant {
			continue
		}
		if err := s.failSnap[id]; err != nil {
			errs[id] = err
			continue
		}
		if sn, ok := s.snaps[id]; ok {
			out[id] = sn
		}
	}
	after := s.AfterSnapshots
	s.mu.Unlock()
	if after != nil {
		after()
	}
	return out, errs, nil
}

// FlightCursorValue は飛行記録の並び順（開始時刻の降順、ID の降順）の位置。
type FlightCursorValue struct {
	At time.Time `json:"t"`
	ID string    `json:"i"`
}

// FlightCursor は飛行記録のカーソル。
func FlightCursor(f Flight) string {
	b, _ := json.Marshal(FlightCursorValue{f.StartedAt.UTC(), f.ID})
	return string(b)
}

func compareFlight(a, b Flight) int {
	return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(b.ID, a.ID)) // 新しい順、同時刻は ID の降順
}

// FlightsByDrone は機体ごとの飛行記録のページをまとめて返す（同じ first・after をすべての機体に適用する）。
// 見てはいけない機体の記録は返さない（空のページ）。機体ごとの失敗は Page.Err ではなく errs に入れる。
func (s *Service) FlightsByDrone(ctx context.Context, tenant string, ids []DroneID, vis Visibility, first int, after string, wantTotal bool) (map[DroneID]Page[Flight], map[DroneID]error, error) {
	if err := requireTenant(tenant); err != nil {
		return nil, nil, err
	}
	if err := s.enter(ctx, "FlightsByDrone", len(ids)); err != nil {
		return nil, nil, err
	}
	cur, err := ParseFlightCursor(after)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if wantTotal {
		s.calls["FlightsByDrone.total"]++
	}
	out, errs := map[DroneID]Page[Flight]{}, map[DroneID]error{}
	for _, id := range ids {
		if !vis.allows(id) {
			continue
		}
		if err := s.failFlights[id]; err != nil {
			errs[id] = err
			continue
		}
		var all []Flight
		for _, f := range s.flights[id] {
			if f.TenantID == tenant {
				all = append(all, f)
			}
		}
		slices.SortFunc(all, compareFlight)
		var pg Page[Flight]
		if wantTotal {
			pg.Total = len(all)
		}
		start := 0
		if cur != nil {
			start = len(all)
			for i, f := range all {
				if compareFlight(f, Flight{StartedAt: cur.At, ID: cur.ID}) > 0 {
					start = i
					break
				}
			}
		}
		rest := all[start:]
		if len(rest) > first {
			rest, pg.HasNext = rest[:first], true
		}
		pg.Items = rest
		out[id] = pg
	}
	return out, errs, nil
}

// SendCommand は機体にコマンドを送る（書き込み）。gqllite の Query からは呼ばない。
func (s *Service) SendCommand(_ context.Context, id DroneID, cmd string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.drones[id]; !ok {
		return apperr.New(apperr.NotFound, "drone not found", map[string]string{"droneId": string(id)}, nil)
	}
	s.commands++
	_ = cmd
	return nil
}

// ---- サンプルデータ ----

// Base はサンプルの時計の基準時刻。
var Base = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// Fixture は小さなサンプルのフリートを作る。
//
//	t1: d1 Alpha（Operator op1 の担当、飛行 3 件、テレメトリ新しい）
//	    d2 Bravo（飛行 0 件）
//	    d3 Charlie（Operator op3 の担当、飛行 5 件、テレメトリ古い）
//	    d4 Delta（テレメトリなし）
//	t2: x1 Xray（別テナント）
func Fixture() *Service {
	s := New(func() time.Time { return Base })
	add := func(tenant string, id DroneID, name, model string, flights int) {
		s.AddDrone(Drone{ID: id, TenantID: tenant, Name: name, Model: model, SerialNumber: "SN-" + string(id), MaintenanceNote: "note for " + string(id)})
		for i := 0; i < flights; i++ {
			s.AddFlight(Flight{ID: fmt.Sprintf("%s-f%d", id, i+1), DroneID: id, TenantID: tenant, StartedAt: Base.Add(-time.Duration(i+1) * time.Hour), DistanceM: 1000 * (i + 1)})
		}
	}
	add("t1", "d1", "Alpha", "QX-4", 3)
	add("t1", "d2", "Bravo", "QX-4", 0)
	add("t1", "d3", "Charlie", "HX-8", 5)
	add("t1", "d4", "Delta", "HX-8", 1)
	add("t2", "x1", "Xray", "QX-4", 2)
	s.PutSnapshot("d1", func(sn *Snapshot) {
		*sn = Snapshot{ObservedAt: Base.Add(-5 * time.Second), BatteryPct: 82, Mode: "FLYING", Lat: 35.68, Lng: 139.76, AltitudeM: 120}
	})
	s.PutSnapshot("d2", func(sn *Snapshot) {
		*sn = Snapshot{ObservedAt: Base.Add(-10 * time.Second), BatteryPct: 45, Mode: "IDLE", Lat: 35.60, Lng: 139.70}
	})
	s.PutSnapshot("d3", func(sn *Snapshot) {
		*sn = Snapshot{ObservedAt: Base.Add(-10 * time.Minute), BatteryPct: 12, Mode: "FLYING", Lat: 35.70, Lng: 139.80, AltitudeM: 80}
	})
	s.PutSnapshot("x1", func(sn *Snapshot) { *sn = Snapshot{ObservedAt: Base, BatteryPct: 99, Mode: "IDLE"} })
	return s
}

// Scaled は t1 に n 機（それぞれ飛行 2 件とテレメトリ付き）を持つフリートを作る（I/O の回数の計測用）。
func Scaled(n int) *Service {
	s := New(func() time.Time { return Base })
	for i := 0; i < n; i++ {
		id := DroneID(fmt.Sprintf("s%03d", i))
		s.AddDrone(Drone{ID: id, TenantID: "t1", Name: fmt.Sprintf("Unit %03d", i), Model: "QX-4"})
		for j := 0; j < 2; j++ {
			s.AddFlight(Flight{ID: fmt.Sprintf("%s-f%d", id, j), DroneID: id, TenantID: "t1", StartedAt: Base.Add(-time.Duration(j+1) * time.Hour), DistanceM: 500})
		}
		s.PutSnapshot(id, func(sn *Snapshot) { *sn = Snapshot{ObservedAt: Base, BatteryPct: 50 + i%50, Mode: "IDLE"} })
	}
	return s
}
