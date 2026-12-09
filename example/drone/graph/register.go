// Package graph はドローンの公開スキーマと、フリートのサービスの対応を登録する。
//
// ふつうのフィールドを足すときは、スキーマにフィールドを書き、ここで 1 行登録するだけでよい:
//
//	d.Field("model", gqllite.Prop(func(d fleet.Drone) string { return d.Model }))
package graph

import (
	"context"
	"log/slog"
	"time"

	drone "github.com/aq35/gqllite-lab/example/drone"
	"github.com/aq35/gqllite-lab/example/drone/apperr"
	"github.com/aq35/gqllite-lab/example/drone/authz"
	"github.com/aq35/gqllite-lab/example/drone/domain"
	"github.com/aq35/gqllite-lab/example/drone/fleet"
	"github.com/aq35/gqllite-lab/gqllite"
)

// Viewer はログイン中の主体。
type Viewer struct {
	Subject  string
	TenantID string
	Role     string
	Assigned *fleet.DroneID
}

// Reading はスナップショットと、それを取得した時刻（stale の判断に使う）。
type Reading struct {
	fleet.Snapshot
	FetchedAt time.Time
}

// PrincipalOf は gqllite の主体からアプリの主体を取り出す（Cognito の Authenticator が Data に入れる）。
func PrincipalOf(p *gqllite.Principal) (authz.Principal, bool) {
	if p == nil {
		return authz.Principal{}, false
	}
	ap, ok := p.Data.(authz.Principal)
	return ap, ok
}

// DronePolicy は「見てよい機体」を Guard に委譲して決める。
func DronePolicy(g authz.Guard) *gqllite.Policy {
	return gqllite.NewPolicy("drone.visible", func(_ context.Context, p *gqllite.Principal) (gqllite.Access, error) {
		ap, ok := PrincipalOf(p)
		if !ok || ap.TenantID != p.TenantID {
			return gqllite.DenyAll(), nil // アプリの主体が無い・食い違う
		}
		ids, all := g.Visible(ap)
		if all {
			return gqllite.AllowAll(), nil
		}
		keys := make([]any, len(ids))
		for i, id := range ids {
			keys[i] = fleet.DroneID(id)
		}
		return gqllite.AllowKeys(keys...), nil
	})
}

func visibility(acc gqllite.Access) fleet.Visibility {
	ids, all := gqllite.AccessKeys[fleet.DroneID](acc)
	return fleet.Visibility{All: all, IDs: ids}
}

// Register はスキーマとフリートのサービスを結び付ける。
func Register(r *gqllite.Registry, svc *fleet.Service) {
	policy := DronePolicy(authz.Guard{})
	r.Permissions(func(p *gqllite.Principal, perm string) bool {
		ap, ok := PrincipalOf(p)
		return ok && authz.HasPermission(ap, perm)
	})

	// ---- 取得元 ----
	droneItems := gqllite.NewItemSource(r, "fleet.GetDrones",
		func(ctx context.Context, req gqllite.ItemRequest[fleet.DroneID]) (gqllite.BatchResult[fleet.DroneID, fleet.Drone], error) {
			m, err := svc.GetDrones(ctx, req.Scope.ID(), req.Keys, visibility(req.Access))
			return gqllite.BatchResult[fleet.DroneID, fleet.Drone]{Values: m}, err
		}, gqllite.SourceMaxKeys(50)).
		Restrict(func(d fleet.Drone) any { return d.ID }, policy)

	droneList := gqllite.NewListSource(r, "fleet.ListDrones",
		func(ctx context.Context, req gqllite.PageRequest[gqllite.NoKey]) (map[gqllite.NoKey]gqllite.Page[fleet.Drone], error) {
			pg, err := svc.ListDrones(ctx, req.Scope.ID(), visibility(req.Access), req.First, req.After, req.WantTotal)
			if err != nil {
				return nil, err
			}
			return map[gqllite.NoKey]gqllite.Page[fleet.Drone]{{}: {Items: pg.Items, HasNext: pg.HasNext, Total: pg.Total}}, nil
		}, fleet.DroneCursor, gqllite.SourcePageSize(20, 100)).
		Restrict(func(d fleet.Drone) any { return d.ID }, policy)

	flightList := gqllite.NewListSource(r, "fleet.FlightsByDrone",
		func(ctx context.Context, req gqllite.PageRequest[fleet.DroneID]) (map[fleet.DroneID]gqllite.Page[fleet.Flight], error) {
			pages, errs, err := svc.FlightsByDrone(ctx, req.Scope.ID(), req.Keys, visibility(req.Access), req.First, req.After, req.WantTotal)
			if err != nil {
				return nil, err
			}
			out := make(map[fleet.DroneID]gqllite.Page[fleet.Flight], len(pages)+len(errs))
			for id, pg := range pages {
				out[id] = gqllite.Page[fleet.Flight]{Items: pg.Items, HasNext: pg.HasNext, Total: pg.Total}
			}
			for id, e := range errs {
				out[id] = gqllite.Page[fleet.Flight]{Err: e}
			}
			return out, nil
		}, fleet.FlightCursor, gqllite.SourceMaxKeys(50), gqllite.SourcePageSize(10, 50)).
		Restrict(func(f fleet.Flight) any { return f.DroneID }, policy)

	// スナップショットは機体ごとに 1 回だけ取る（同じリクエストの中で、別の階層・別のフィールドに現れても再利用される）
	droneID := gqllite.Prop(func(d fleet.Drone) fleet.DroneID { return d.ID })
	snap := gqllite.Batch("fleet.Snapshots", droneID,
		func(ctx context.Context, req gqllite.BatchRequest[fleet.DroneID]) (gqllite.BatchResult[fleet.DroneID, Reading], error) {
			m, errs, err := svc.Snapshots(ctx, req.Scope.ID(), req.Keys)
			if err != nil {
				return gqllite.BatchResult[fleet.DroneID, Reading]{}, err
			}
			now := svc.Now()
			out := make(map[fleet.DroneID]Reading, len(m))
			for id, s := range m {
				out[id] = Reading{Snapshot: s, FetchedAt: now}
			}
			return gqllite.BatchResult[fleet.DroneID, Reading]{Values: out, Errors: errs}, nil
		})

	// ---- Query ----
	q := r.Query()
	q.Field("viewer", gqllite.RootValue(func(_ context.Context, p *gqllite.Principal) (Viewer, error) {
		if p == nil {
			return Viewer{}, gqllite.NewError(gqllite.CodeUnauthenticated, "authentication required")
		}
		v := Viewer{Subject: p.Subject, TenantID: p.TenantID}
		if ap, ok := PrincipalOf(p); ok {
			v.Role = string(ap.Role)
			if ap.AssignedDroneID != "" {
				id := fleet.DroneID(ap.AssignedDroneID)
				v.Assigned = &id
			}
		}
		return v, nil
	}))
	q.Field("drone", gqllite.LookupFrom(droneItems, "id"))
	q.Field("drones", gqllite.ListFrom(droneList))

	// ---- 型 ----
	v := gqllite.BindSource[Viewer](r, "Viewer")
	v.Field("subject", gqllite.Prop(func(v Viewer) string { return v.Subject }))
	v.Field("tenantId", gqllite.Prop(func(v Viewer) string { return v.TenantID }))
	v.Field("role", gqllite.Prop(func(v Viewer) string { return v.Role }))
	v.Field("assignedDrone", gqllite.BelongsToFromOpt(gqllite.Prop(func(v Viewer) *fleet.DroneID { return v.Assigned }), droneItems))

	d := gqllite.BindSource[fleet.Drone](r, "Drone")
	d.Field("id", droneID)
	d.Field("name", gqllite.Prop(func(d fleet.Drone) string { return d.Name }))
	d.Field("model", gqllite.Prop(func(d fleet.Drone) string { return d.Model }))
	d.Field("serialNumber", gqllite.Prop(func(d fleet.Drone) string { return d.SerialNumber }), gqllite.RequirePermission(authz.PermSerialRead))
	d.Field("maintenanceNote", gqllite.Prop(func(d fleet.Drone) string { return d.MaintenanceNote }), gqllite.RequirePermission(authz.PermMaintenanceRead))
	d.Field("telemetry", gqllite.NestedOpt(snap))
	d.Field("batteryLevel", gqllite.Derive1(snap, func(m gqllite.Maybe[Reading]) *string {
		if !m.OK {
			return nil
		}
		s := domain.BatteryLevel(m.Val.BatteryPct)
		return &s
	}))
	d.Field("stale", gqllite.Derive1(snap, func(m gqllite.Maybe[Reading]) *bool {
		if !m.OK {
			return nil
		}
		s := domain.IsStale(m.Val.ObservedAt, m.Val.FetchedAt)
		return &s
	}))
	d.Field("returnHomeAvailable", gqllite.Derive1(snap, func(m gqllite.Maybe[Reading]) *bool {
		if !m.OK {
			return nil
		}
		ok := domain.ReturnHomeAvailable(m.Val.Mode, m.Val.BatteryPct, domain.IsStale(m.Val.ObservedAt, m.Val.FetchedAt))
		return &ok
	}))
	// 値のリスト（[Capability!]・[String!]）。スナップショットが無ければ null、何もなければ空のリスト
	d.Field("capabilities", gqllite.Derive1(snap, func(m gqllite.Maybe[Reading]) []string {
		if !m.OK {
			return nil
		}
		return domain.Capabilities(m.Val.Mode, m.Val.BatteryPct, domain.IsStale(m.Val.ObservedAt, m.Val.FetchedAt))
	}))
	d.Field("reasonCodes", gqllite.Derive1(snap, func(m gqllite.Maybe[Reading]) []string {
		if !m.OK {
			return nil
		}
		return domain.ReasonCodes(m.Val.Mode, m.Val.BatteryPct, domain.IsStale(m.Val.ObservedAt, m.Val.FetchedAt))
	}))
	d.Field("flights", gqllite.HasManyFrom(droneID, flightList))

	t := gqllite.BindSource[Reading](r, "Telemetry")
	t.Field("version", gqllite.Prop(func(r Reading) int64 { return r.Version }))
	t.Field("capturedAt", gqllite.Prop(func(r Reading) time.Time { return r.CapturedAt }))
	t.Field("observedAt", gqllite.Prop(func(r Reading) time.Time { return r.ObservedAt }))
	t.Field("stale", gqllite.Prop(func(r Reading) bool { return domain.IsStale(r.ObservedAt, r.FetchedAt) }))
	t.Field("batteryPct", gqllite.Prop(func(r Reading) int { return r.BatteryPct }))
	t.Field("mode", gqllite.Prop(func(r Reading) string { return r.Mode }))
	t.Field("latitude", gqllite.Prop(func(r Reading) float64 { return r.Lat }))
	t.Field("longitude", gqllite.Prop(func(r Reading) float64 { return r.Lng }))
	t.Field("altitudeM", gqllite.Prop(func(r Reading) float64 { return r.AltitudeM }))

	f := gqllite.BindSource[fleet.Flight](r, "Flight")
	f.Field("id", gqllite.Prop(func(f fleet.Flight) string { return f.ID }))
	f.Field("startedAt", gqllite.Prop(func(f fleet.Flight) time.Time { return f.StartedAt }))
	f.Field("distanceM", gqllite.Prop(func(f fleet.Flight) int { return f.DistanceM }))
	f.Field("drone", gqllite.BelongsToFrom(gqllite.Prop(func(f fleet.Flight) fleet.DroneID { return f.DroneID }), droneItems))
}

// New は Engine を作る（DB は使わないので Store は nil）。
func New(svc *fleet.Service, cfg gqllite.Config, logger *slog.Logger) (*gqllite.Engine, error) {
	r, err := gqllite.NewRegistry(drone.Schema)
	if err != nil {
		return nil, err
	}
	Register(r, svc)
	eng, err := gqllite.New(r, nil, cfg, logger)
	if err != nil {
		return nil, err
	}
	eng.SetErrorMapper(MapError)
	return eng, nil
}

// MapError はアプリのエラーを公開エラーにする。Kind・Message・Params と request_id だけを出し、Cause は出さない。
// INTERNAL は詳細を隠し、request_id だけを付ける。apperr 以外のエラーは gqllite の既定（マスク）に任せる。
func MapError(ctx context.Context, err error) *gqllite.Error {
	ae, ok := apperr.As(err)
	if !ok {
		return nil
	}
	var e *gqllite.Error
	switch ae.Kind {
	case apperr.Internal:
		e = gqllite.NewError(gqllite.CodeInternal, "internal error")
	case apperr.InvalidInput:
		e = gqllite.NewError(gqllite.CodeBadUserInput, "%s", ae.Message)
	default:
		e = gqllite.NewError(string(ae.Kind), "%s", ae.Message)
	}
	if ae.Kind != apperr.Internal && len(ae.Params) > 0 {
		params := make(map[string]any, len(ae.Params))
		for k, v := range ae.Params {
			params[k] = v
		}
		e.Extensions["params"] = params
	}
	if id := apperr.RequestID(ctx); id != "" {
		e.Extensions["requestId"] = id
	}
	return e
}
