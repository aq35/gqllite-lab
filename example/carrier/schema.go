// Package carrier は gqllite のサンプルアプリケーション（キャリア・ドローン・パイロット）。
package carrier

import _ "embed"

//go:generate go run ../../cmd/gqllite gen -schema schema.graphqls -pkg schema -o schema/fields_gen.go

// SchemaSDL は公開スキーマ。
//
//go:embed schema.graphqls
var SchemaSDL string
