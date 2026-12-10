package gqllite

import (
	"fmt"
	"time"
)

// Config は環境によって変わる振る舞いと、システム保護のための閾値をまとめたもの。
// 「何がどの型で取れるか」はスキーマに、「どれだけ許すか」はここに書く。
type Config struct {
	// 負荷制限（SQL 実行前に QueryPlan の段階で検証する）
	MaxDepth        int // 最大ネスト深さ（introspection のフィールドは数えない）
	MaxAliases      int // 1 クエリあたりの最大エイリアス数
	MaxPageSize     int // first の上限（ListOption の MaxFirst とは小さいほうが有効になる）
	DefaultPageSize int // first 省略時の件数（ListOption の DefaultFirst が優先）
	// MaxCost は計画から見積もったコスト（おおよそ返しうる行数。cost.go）の上限。0 なら無制限
	MaxCost int
	// CostListEstimate はページングの無いリスト（HasMany のリスト・NestedList・値のリスト）1 つあたりの推定件数
	CostListEstimate int
	// MaxValueListLength はスカラー・列挙型のリスト（値のリスト）1 つの最大要素数。超えたらその位置を RESPONSE_TOO_LARGE にする。0 なら無制限
	MaxValueListLength int

	// I/O
	DBConcurrency int // 1 階層・1 段の中で並列に実行する取得（SQL・Batch）の数
	BatchMaxKeys  int // Batch 1 回あたりのキー数の既定値（BatchOption の MaxKeys が優先）

	// 負荷の制御（admission.go）。0 なら無制限
	MaxInFlight          int           // プロセス全体で同時に実行するリクエストの数
	MaxQueued            int           // 枠が空くのを待てるリクエストの数（超えたら OVERLOADED: queue_full）
	MaxQueueWait         time.Duration // 待てる時間（超えたら OVERLOADED: queue_timeout）
	MaxInFlightPerTenant int           // 1 テナントが実行中と待ち行列で使える数（超えたら tenant_limit）
	MaxInFlightAnonymous int           // 匿名（テナントの無い主体）全体で使える数（超えたら anonymous_limit）
	// MaxResponseBytes は HTTP の応答の大きさの上限（JSON にした後）。超えたら data を返さず RESPONSE_TOO_LARGE。0 なら無制限
	MaxResponseBytes int

	// 実行
	// QueryTimeout は 1 リクエストの実行（Execute の中の取得・計算・組み立て）の期限。枠の待ち時間（MaxQueueWait）・
	// 本文の読み込み・認証・応答の書き込みは含まない（それらは http.Server の ReadTimeout・WriteTimeout で制限する）
	QueryTimeout  time.Duration
	ASTCacheSize  int
	PlanCacheSize int // 計画のキャッシュ（クエリ・operation・変数・主体のロールが同じなら再利用）。0 で無効

	// Persisted Query（persisted.go）
	PersistedQueries PersistedMode
	APQCacheSize     int               // APQ で覚えるクエリの数
	TrustedDocuments map[string]string // SHA-256（16 進）→ クエリ本文。PersistedTrusted では、これ以外のクエリを拒否する

	// エラー
	// SummarizeErrors は、同じエラー（コード・メッセージ・位置が同じ）が複数の path で起きたときに 1 件にまとめる（オプトイン）。
	// 最初の path を path に、ほかを extensions.affectedPaths（最大 MaxAffectedPaths 件）に入れ、件数を extensions.affectedCount に入れる。
	// 既定（false）は GraphQL 仕様どおり、エラーの位置ごとに 1 件（それぞれの path）を返す。
	// 有効にすると、標準のクライアントは affectedPaths を読まないため、2 件目以降の位置のエラーを見落とす。
	SummarizeErrors  bool
	MaxAffectedPaths int
	MaxErrors        int // errors の最大件数。超えた分は 1 件の TOO_MANY_ERRORS にまとめる。0 なら無制限

	// 環境ごとの切り替え
	IntrospectionEnabled bool
	PlaygroundEnabled    bool
	MaskInternalErrors   bool
	DebugEnabled         bool   // X-Gqllite-Debug: 1 のリクエストに extensions.debug（SQL・計画・時間）を付ける。本番では無効にする
	DebugRole            string // 空でなければ、このロールを持つ主体にだけ debug を返す（ステージング向け）
	// DebugBindValues は debug の SQL にバインド値をそのまま出す（既定は型だけ。値は個人情報・秘密を含みうる）
	DebugBindValues bool
	// LogPanicValues は recover した panic の値をログに出す（既定は型・指紋・スタックだけ）
	LogPanicValues bool

	// 追跡
	ServiceVersion string // アプリのバージョン（ビルドの識別子）。ログ・トレース・監査に出す

	// HTTP
	LivenessPath   string // 空なら提供しない（既定 /healthz）
	ReadinessPath  string // 空なら提供しない（既定 /readyz）
	EndpointPath   string
	PlaygroundPath string
	// Playground の初期値。ヘッダーの値には環境変数 {{name}} を書ける（例: "X-Tenant-ID": "{{tenant}}"）
	PlaygroundHeaders map[string]string
	PlaygroundQuery   string
	MaxBodyBytes      int64
	AllowedOrigins    []string // "*" はすべて許可
}

// DefaultConfig は本番向けの安全な既定値を返す。
func DefaultConfig() Config {
	return Config{
		MaxDepth:             10,
		MaxAliases:           15,
		MaxPageSize:          100,
		DefaultPageSize:      20,
		MaxCost:              20000,
		CostListEstimate:     10,
		MaxValueListLength:   1000,
		DBConcurrency:        4,
		BatchMaxKeys:         1000,
		QueryTimeout:         10 * time.Second,
		MaxInFlight:          256,
		MaxQueued:            256,
		MaxQueueWait:         2 * time.Second,
		MaxInFlightPerTenant: 64,
		MaxInFlightAnonymous: 16,
		MaxResponseBytes:     8 << 20,
		ASTCacheSize:         1000,
		PlanCacheSize:        1000,
		APQCacheSize:         1000,
		MaxAffectedPaths:     20,
		MaxErrors:            100,
		IntrospectionEnabled: false,
		PlaygroundEnabled:    false,
		MaskInternalErrors:   true,
		EndpointPath:         "/graphql",
		LivenessPath:         "/healthz",
		ReadinessPath:        "/readyz",
		PlaygroundPath:       "/playground",
		MaxBodyBytes:         1 << 20,
	}
}

// DevelopmentConfig はローカル開発向け（introspection・Playground・詳細エラーを有効化）。
func DevelopmentConfig() Config {
	c := DefaultConfig()
	c.IntrospectionEnabled = true
	c.PlaygroundEnabled = true
	c.MaskInternalErrors = false
	c.DebugEnabled = true
	c.PersistedQueries = PersistedAPQ
	c.PlaygroundHeaders = map[string]string{"X-Tenant-ID": "{{tenant}}", "X-User-ID": "{{user}}", "X-Roles": "{{roles}}"}
	c.AllowedOrigins = []string{"http://localhost:3000", "http://localhost:5173"}
	return c
}

// Validate は明らかに不正な値を起動時に弾く。
func (c Config) Validate() error {
	positive := map[string]int{
		"MaxDepth":         c.MaxDepth,
		"MaxAliases":       c.MaxAliases,
		"MaxPageSize":      c.MaxPageSize,
		"DefaultPageSize":  c.DefaultPageSize,
		"DBConcurrency":    c.DBConcurrency,
		"BatchMaxKeys":     c.BatchMaxKeys,
		"CostListEstimate": c.CostListEstimate,
	}
	for name, v := range positive {
		if v <= 0 {
			return fmt.Errorf("gqllite: config %s must be > 0 (got %d)", name, v)
		}
	}
	if c.DefaultPageSize > c.MaxPageSize {
		return fmt.Errorf("gqllite: config DefaultPageSize (%d) exceeds MaxPageSize (%d)", c.DefaultPageSize, c.MaxPageSize)
	}
	if c.QueryTimeout <= 0 {
		return fmt.Errorf("gqllite: config QueryTimeout must be > 0")
	}
	if c.MaxQueued > 0 && c.MaxQueueWait <= 0 {
		return fmt.Errorf("gqllite: config MaxQueueWait must be > 0 when MaxQueued > 0")
	}
	for name, v := range map[string]int{"MaxInFlight": c.MaxInFlight, "MaxQueued": c.MaxQueued, "MaxInFlightPerTenant": c.MaxInFlightPerTenant, "MaxInFlightAnonymous": c.MaxInFlightAnonymous, "MaxResponseBytes": c.MaxResponseBytes, "ASTCacheSize": c.ASTCacheSize, "PlanCacheSize": c.PlanCacheSize, "MaxErrors": c.MaxErrors, "MaxAffectedPaths": c.MaxAffectedPaths, "MaxCost": c.MaxCost, "APQCacheSize": c.APQCacheSize, "MaxValueListLength": c.MaxValueListLength} {
		if v < 0 {
			return fmt.Errorf("gqllite: config %s must be >= 0 (got %d)", name, v)
		}
	}
	if err := validatePersisted(c); err != nil {
		return err
	}
	// debug は SQL・内部エラーの詳細を返すので、内部エラーを隠す設定（本番）と組み合わせるのは設定ミスとみなす
	if c.DebugEnabled && c.MaskInternalErrors && c.DebugRole == "" {
		return fmt.Errorf("gqllite: config DebugEnabled exposes SQL and internal errors, but MaskInternalErrors is on; disable debug in production or restrict it with DebugRole")
	}
	return nil
}
