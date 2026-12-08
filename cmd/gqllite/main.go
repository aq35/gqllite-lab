// gqllite はコード生成のコマンド。
//
//	gqllite gen -schema schema.graphqls -pkg schema -o schema/fields_gen.go
//
// go:generate から使う想定:
//
//	//go:generate go run github.com/aq35/gqllite-lab/cmd/gqllite gen -schema schema.graphqls -pkg schema -o schema/fields_gen.go
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aq35/gqllite-lab/gqllite/gen"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "gen" {
		fmt.Fprintln(os.Stderr, "usage: gqllite gen -schema FILE -pkg NAME -o FILE")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	schema := fs.String("schema", "schema.graphqls", "公開スキーマ（SDL）")
	pkg := fs.String("pkg", "schema", "生成するパッケージ名")
	out := fs.String("o", "", "出力ファイル（省略時は標準出力）")
	_ = fs.Parse(os.Args[2:])

	sdl, err := os.ReadFile(*schema)
	if err != nil {
		fail(err)
	}
	src, err := gen.Fields(string(sdl), *pkg)
	if err != nil {
		fail(err)
	}
	if *out == "" {
		_, _ = os.Stdout.Write(src)
		return
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fail(err)
	}
	if err := os.WriteFile(*out, src, 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "gqllite:", err)
	os.Exit(1)
}
