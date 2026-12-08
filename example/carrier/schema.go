// Package carrier は gqllite のサンプルアプリケーション（キャリア・ドローン・パイロット）。
package carrier

import _ "embed"

// SchemaSDL は公開スキーマ。
//
//go:embed schema.graphqls
var SchemaSDL string
