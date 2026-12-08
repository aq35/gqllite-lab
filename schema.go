// Package gqllitelab はサンプルスキーマを埋め込んで公開する。
package gqllitelab

import _ "embed"

// SchemaSDL は schema.graphqls の内容。
//
//go:embed schema.graphqls
var SchemaSDL string
