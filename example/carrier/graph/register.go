// Package graph は公開スキーマと、ドメイン・DB・外部サービスを結び付ける唯一の接着層。
package graph

import (
	"context"
	"time"

	"github.com/aq35/gqllite-lab/example/carrier/domain"
	"github.com/aq35/gqllite-lab/example/carrier/eta"
	"github.com/aq35/gqllite-lab/example/carrier/licensing"
	"github.com/aq35/gqllite-lab/example/carrier/schema"
	"github.com/aq35/gqllite-lab/example/carrier/weather"
	"github.com/aq35/gqllite-lab/gqllite"
)

// 列トークン（db タグから列名を読む）
var (
	carrierID        = gqllite.Col(func(c *domain.Carrier) *int64 { return &c.ID })
	carrierTenant    = gqllite.Col(func(c *domain.Carrier) *string { return &c.TenantID })
	carrierName      = gqllite.Col(func(c *domain.Carrier) *string { return &c.Name })
	carrierCode      = gqllite.Col(func(c *domain.Carrier) *string { return &c.Code })
	carrierStatus    = gqllite.Col(func(c *domain.Carrier) *domain.Status { return &c.Status })
	carrierBattery   = gqllite.Col(func(c *domain.Carrier) *int { return &c.Battery })
	carrierLat       = gqllite.Col(func(c *domain.Carrier) *float64 { return &c.Lat })
	carrierLng       = gqllite.Col(func(c *domain.Carrier) *float64 { return &c.Lng })
	carrierCreatedAt = gqllite.Col(func(c *domain.Carrier) *time.Time { return &c.CreatedAt })
	carrierModel     = gqllite.Col(func(c *domain.Carrier) *string { return &c.ModelCode })
	carrierMounted   = gqllite.Col(func(c *domain.Carrier) **int64 { return &c.MountedDroneID })
	carrierSecret    = gqllite.Col(func(c *domain.Carrier) **string { return &c.InternalSecretCode })

	modelCode    = gqllite.Col(func(m *domain.Model) *string { return &m.Code })
	modelName    = gqllite.Col(func(m *domain.Model) *string { return &m.Name })
	modelPayload = gqllite.Col(func(m *domain.Model) *float64 { return &m.MaxPayloadKg })

	droneID        = gqllite.Col(func(d *domain.Drone) *int64 { return &d.ID })
	droneTenant    = gqllite.Col(func(d *domain.Drone) *string { return &d.TenantID })
	droneCarrierID = gqllite.Col(func(d *domain.Drone) *int64 { return &d.CarrierID })
	droneName      = gqllite.Col(func(d *domain.Drone) *string { return &d.Name })
	droneBattery   = gqllite.Col(func(d *domain.Drone) *int { return &d.Battery })
	droneCreatedAt = gqllite.Col(func(d *domain.Drone) *time.Time { return &d.CreatedAt })

	pilotID        = gqllite.Col(func(p *domain.Pilot) *int64 { return &p.ID })
	pilotTenant    = gqllite.Col(func(p *domain.Pilot) *string { return &p.TenantID })
	pilotCarrierID = gqllite.Col(func(p *domain.Pilot) *int64 { return &p.CarrierID })
	pilotName      = gqllite.Col(func(p *domain.Pilot) *string { return &p.Name })
	pilotLicense   = gqllite.Col(func(p *domain.Pilot) **string { return &p.License })
	pilotAsgType   = gqllite.Col(func(p *domain.Pilot) **string { return &p.AssignedType })
	pilotAsgID     = gqllite.Col(func(p *domain.Pilot) **int64 { return &p.AssignedID })
)

// ETATimeout は ETA サービス呼び出しの期限。
var ETATimeout = 300 * time.Millisecond

// ETABatch は ETA サービスを Batch 関数に合わせる（gqltest.BatchContract で単体検証できるよう公開している）。
func ETABatch(c eta.Client) func(context.Context, gqllite.BatchRequest[eta.Query]) (gqllite.BatchResult[eta.Query, time.Time], error) {
	return func(ctx context.Context, req gqllite.BatchRequest[eta.Query]) (gqllite.BatchResult[eta.Query, time.Time], error) {
		vals, errs, err := c.EstimateBatch(ctx, req.Scope.ID(), req.Keys)
		return gqllite.BatchResult[eta.Query, time.Time]{Values: vals, Errors: errs}, err
	}
}

// Services は登録に使う外部サービス。
type Services struct {
	ETA       eta.Client
	Licensing licensing.Client
	Weather   weather.Client
	// DronePolicy を指定すると、drones テーブルの行を Policy で絞る（リソース単位の認可の SQL 版。§20.4）。
	// 一覧・単件・リレーション・件数のすべての SQL に `id IN (...)` が付く。
	DronePolicy *gqllite.Policy
}

// WeatherBatch は天気サービスを Batch の形にする。天気はテナントのデータではないので scope は使わない。
func WeatherBatch(c weather.Client) func(context.Context, gqllite.BatchRequest[weather.Point]) (gqllite.BatchResult[weather.Point, weather.Report], error) {
	return func(ctx context.Context, req gqllite.BatchRequest[weather.Point]) (gqllite.BatchResult[weather.Point, weather.Report], error) {
		vals, err := c.Current(ctx, req.Keys)
		return gqllite.BatchResult[weather.Point, weather.Report]{Values: vals}, err
	}
}

// Register は Carrier サンプルの解決方法を登録する。
func Register(r *gqllite.Registry, svc Services) {
	etaClient := svc.ETA
	carriers := gqllite.NewTable(r, "carriers", carrierID, carrierTenant)
	drones := gqllite.NewTable(r, "drones", droneID, droneTenant)
	if svc.DronePolicy != nil {
		gqllite.RestrictTable(drones, droneID, svc.DronePolicy)
	}
	pilots := gqllite.NewTable(r, "pilots", pilotID, pilotTenant)
	models := gqllite.NewUnscopedTable(r, "models", modelCode, "機種マスタは全テナント共通の参照データ（メーカー公表値のみ）")

	// 計算（純粋関数）
	displayName := gqllite.Derive2(carrierName, carrierCode, domain.DisplayName)
	canDispatch := gqllite.Derive2(carrierStatus, carrierBattery, domain.CanDispatch)

	// 入力が多い計算は、型付きの入力構造体で受け取る（宣言していない入力は構造体に無いので読めない）
	type readinessIn struct {
		CanDispatch    bool // 計算の入力は順番で対応する
		Status         domain.Status
		Battery        int
		MountedDroneID *int64
	}
	readiness := gqllite.DeriveStruct(func(in readinessIn) (string, error) {
		return domain.Readiness(in.CanDispatch, in.Status, in.Battery, in.MountedDroneID), nil
	}, canDispatch, carrierStatus, carrierBattery, carrierMounted)

	// 外部サービスの一括取得
	etaQuery := gqllite.Derive3(carrierID, carrierLat, carrierLng,
		func(id int64, lat, lng float64) eta.Query { return eta.Query{CarrierID: id, Lat: lat, Lng: lng} })
	arrival := gqllite.Batch("eta.EstimateBatch", etaQuery, ETABatch(etaClient), gqllite.Timeout(ETATimeout))

	// 引数付きの計算と Batch：引数の値ごとに計算し、Batch のキーにも引数が入る
	argLat := gqllite.Arg[domain.Carrier, float64]("lat")
	argLng := gqllite.Arg[domain.Carrier, float64]("lng")
	distance := gqllite.Derive4(carrierLat, carrierLng, argLat, argLng, domain.DistanceKm)
	etaToQuery := gqllite.Derive3(carrierID, argLat, argLng,
		func(id int64, lat, lng float64) eta.Query { return eta.Query{CarrierID: id, Lat: lat, Lng: lng} })
	etaTo := gqllite.Batch("eta.EstimateBatch(to)", etaToQuery, ETABatch(etaClient), gqllite.Timeout(ETATimeout))

	c := gqllite.Bind(r, schema.TypeCarrier, carriers)
	c.Field(schema.Carrier.ID, carrierID)
	c.Field(schema.Carrier.Name, carrierName)
	c.Field(schema.Carrier.DisplayName, displayName)
	c.Field(schema.Carrier.Status, carrierStatus)
	c.Field(schema.Carrier.Battery, carrierBattery)
	c.Field(schema.Carrier.CanDispatch, canDispatch)
	c.Field(schema.Carrier.Readiness, readiness)
	c.Field(schema.Carrier.EstimatedArrival, arrival)
	c.Field(schema.Carrier.DistanceKm, distance)
	c.Field(schema.Carrier.ETATo, etaTo)
	c.Field(schema.Carrier.CreatedAt, carrierCreatedAt)
	c.Field(schema.Carrier.Model, gqllite.BelongsTo(carrierModel, models, modelCode))
	c.Field(schema.Carrier.MountedDrone, gqllite.BelongsToOpt(carrierMounted, drones, droneID))
	c.Field(schema.Carrier.Drones, gqllite.HasMany(carrierID, drones, droneCarrierID,
		gqllite.OrderBy(droneCreatedAt.Asc()), gqllite.MaxFirst(50),
		gqllite.Filter("minBattery", gqllite.Gte(droneBattery))))
	c.Field(schema.Carrier.Pilots, gqllite.HasMany(carrierID, pilots, pilotCarrierID, gqllite.OrderBy(pilotID.Asc())))
	c.Field(schema.Carrier.InternalSecretCode, carrierSecret, gqllite.RequireRole("ADMIN"))

	// 天気：Batch の結果（構造体）を、テーブルの無いオブジェクト型として書く
	point := gqllite.Derive2(carrierLat, carrierLng, weather.At)
	report := gqllite.Batch("weather.Current", point, WeatherBatch(svc.Weather), gqllite.Timeout(ETATimeout))
	c.Field(schema.Carrier.Weather, gqllite.NestedOpt(report))

	w := gqllite.BindSource[weather.Report](r, schema.TypeWeather)
	condition := gqllite.Prop(func(r weather.Report) string { return r.Condition })
	wind := gqllite.Prop(func(r weather.Report) float64 { return r.WindKph })
	w.Field(schema.Weather.Condition, condition)
	w.Field(schema.Weather.WindKph, wind)
	w.Field(schema.Weather.Flyable, gqllite.Derive2(condition, wind, domain.Flyable))
	w.Field(schema.Weather.Alerts, gqllite.NestedList(gqllite.Prop(func(r weather.Report) []weather.Alert { return r.Alerts })))

	wa := gqllite.BindSource[weather.Alert](r, schema.TypeWeatherAlert)
	wa.Field(schema.WeatherAlert.Level, gqllite.Prop(func(a weather.Alert) string { return a.Level }))
	wa.Field(schema.WeatherAlert.Message, gqllite.Prop(func(a weather.Alert) string { return a.Message }))

	d := gqllite.Bind(r, schema.TypeDrone, drones)
	d.Field(schema.Drone.ID, droneID)
	d.Field(schema.Drone.Name, droneName)
	d.Field(schema.Drone.Battery, droneBattery)
	d.Field(schema.Drone.BatteryLevel, gqllite.Derive1(droneBattery, domain.BatteryLevel))
	d.Field(schema.Drone.CreatedAt, droneCreatedAt)
	d.Field(schema.Drone.Carrier, gqllite.BelongsTo(droneCarrierID, carriers, carrierID))

	m := gqllite.Bind(r, schema.TypeModel, models)
	m.Field(schema.Model.Code, modelCode)
	m.Field(schema.Model.Name, modelName)
	m.Field(schema.Model.MaxPayloadKg, modelPayload)

	p := gqllite.Bind(r, schema.TypePilot, pilots)
	p.Field(schema.Pilot.ID, pilotID)
	p.Field(schema.Pilot.Name, pilotName)
	p.Field(schema.Pilot.License, pilotLicense)
	p.Field(schema.Pilot.AssignedTo, gqllite.OneOf(pilotAsgType,
		gqllite.WhenOpt("CARRIER", pilotAsgID, carriers, carrierID),
		gqllite.WhenOpt("DRONE", pilotAsgID, drones, droneID)))
	// 一括照会の API が無いので LoadEach（免許番号ごとに 1 回。N+1 防止の保証範囲外であることを承知で使う）
	licenseNo := gqllite.Derive1(pilotLicense, func(l *string) string {
		if l == nil {
			return ""
		}
		return *l
	})
	p.Field(schema.Pilot.LicenseStatus, gqllite.LoadEach("licensing.Status", licenseNo,
		func(ctx context.Context, req gqllite.LoadRequest[string]) (string, bool, error) {
			if req.Key == "" {
				return "", false, nil
			}
			return svc.Licensing.Status(ctx, req.Scope.ID(), req.Key)
		}))

	q := r.Query()
	q.Field(schema.Query.Carrier, gqllite.Lookup(carriers, carrierID, "id"))
	q.Field(schema.Query.Drone, gqllite.Lookup(drones, droneID, "id"))
	q.Field(schema.Query.Carriers, gqllite.List(carriers, gqllite.OrderBy(carrierCreatedAt.Desc()), gqllite.MaxFirst(50),
		gqllite.Filter("status", gqllite.Eq(carrierStatus)),
		gqllite.Filter("statusIn", gqllite.In(carrierStatus)),
		gqllite.Filter("minBattery", gqllite.Gte(carrierBattery)),
		gqllite.Filter("nameContains", gqllite.Contains(carrierName)),
		gqllite.SortBy("orderBy", map[string][]gqllite.Order{
			"NEWEST":       {carrierCreatedAt.Desc()},
			"OLDEST":       {carrierCreatedAt.Asc()},
			"NAME":         {carrierName.Asc()},
			"BATTERY_DESC": {carrierBattery.Desc()},
		})))
}
