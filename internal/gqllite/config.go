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
	MaxPageSize     int // first の上限（@paginate(maxFirst) とは小さいほうが有効になる）
	DefaultPageSize int // first 省略時の件数（@paginate(defaultFirst) が優先）

	// MySQL
	BatchSize     int // IN 句 1 回あたりの最大キー数（プレースホルダ数の上限対策）
	DBConcurrency int // 1 階層内で並列に発行する SQL の数

	// 実行
	QueryTimeout time.Duration
	ASTCacheSize int

	// 環境ごとの切り替え
	IntrospectionEnabled bool
	PlaygroundEnabled    bool
	MaskInternalErrors   bool

	// HTTP
	EndpointPath   string
	PlaygroundPath string
	MaxBodyBytes   int64
	AllowedOrigins []string // "*" はすべて許可
}

// DefaultConfig は本番向けの安全な既定値を返す。
func DefaultConfig() Config {
	return Config{
		MaxDepth:             10,
		MaxAliases:           15,
		MaxPageSize:          100,
		DefaultPageSize:      20,
		BatchSize:            500,
		DBConcurrency:        4,
		QueryTimeout:         10 * time.Second,
		ASTCacheSize:         1000,
		IntrospectionEnabled: false,
		PlaygroundEnabled:    false,
		MaskInternalErrors:   true,
		EndpointPath:         "/graphql",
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
	c.AllowedOrigins = []string{"http://localhost:3000", "http://localhost:5173"}
	return c
}

// Validate は明らかに不正な値を起動時に弾く。
func (c Config) Validate() error {
	positive := map[string]int{
		"MaxDepth":        c.MaxDepth,
		"MaxAliases":      c.MaxAliases,
		"MaxPageSize":     c.MaxPageSize,
		"DefaultPageSize": c.DefaultPageSize,
		"BatchSize":       c.BatchSize,
		"DBConcurrency":   c.DBConcurrency,
	}
	for name, v := range positive {
		if v <= 0 {
			return fmt.Errorf("gqllite: config %s must be > 0 (got %d)", name, v)
		}
	}
	if c.DefaultPageSize > c.MaxPageSize {
		return fmt.Errorf("gqllite: config DefaultPageSize (%d) exceeds MaxPageSize (%d)", c.DefaultPageSize, c.MaxPageSize)
	}
	if c.BatchSize > 10000 {
		return fmt.Errorf("gqllite: config BatchSize %d is too large for MySQL placeholders", c.BatchSize)
	}
	if c.QueryTimeout <= 0 {
		return fmt.Errorf("gqllite: config QueryTimeout must be > 0")
	}
	return nil
}
