// gqllite はコード生成と変更の確認のコマンド。
//
//	gqllite gen -schema schema.graphqls -pkg schema -o schema/fields_gen.go
//	gqllite diff [-allow-breaking] OLD.graphqls NEW.graphqls   # 破壊的な変更があれば終了コード 1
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
	"github.com/aq35/gqllite-lab/gqllite/schemadiff"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "diff" {
		os.Exit(diff(os.Args[2:]))
	}
	if len(os.Args) < 2 || os.Args[1] != "gen" {
		fmt.Fprintln(os.Stderr, "usage: gqllite gen -schema FILE -pkg NAME -o FILE\n       gqllite diff [-allow-breaking] OLD NEW")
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

// diff は 2 つのスキーマの変更を表示する。破壊的な変更があれば 1（-allow-breaking なら 0）。
func diff(args []string) int {
	fs := flag.NewFlagSet("diff", flag.ExitOnError)
	allow := fs.Bool("allow-breaking", false, "破壊的な変更があっても終了コード 0 にする（リリースの方針で合意した場合だけ）")
	_ = fs.Parse(args)
	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: gqllite diff [-allow-breaking] OLD NEW")
		return 2
	}
	oldSDL, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		fail(err)
	}
	newSDL, err := os.ReadFile(fs.Arg(1))
	if err != nil {
		fail(err)
	}
	cs, err := schemadiff.Diff(string(oldSDL), string(newSDL))
	if err != nil {
		fail(err)
	}
	for _, c := range cs {
		fmt.Println(c)
	}
	if len(cs) == 0 {
		fmt.Println("no changes")
	}
	if schemadiff.HasBreaking(cs) && !*allow {
		fmt.Fprintln(os.Stderr, "gqllite: breaking changes found (see docs/operations.md, versioning)")
		return 1
	}
	return 0
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "gqllite:", err)
	os.Exit(1)
}
