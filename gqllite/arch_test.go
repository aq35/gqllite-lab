package gqllite_test

import (
	"os/exec"
	"strings"
	"testing"
)

// 設計書 §9・§15: 業務ロジック・外部サービス・取得層は GraphQL を知らない。
// これらのパッケージが gqllite 本体や gqlparser に依存していないことを、依存グラフで確かめる。
func TestArchitectureBoundaries(t *testing.T) {
	forbidden := []string{"github.com/aq35/gqllite-lab/gqllite", "github.com/vektah/gqlparser"}
	pkgs := map[string][]string{
		"github.com/aq35/gqllite-lab/example/carrier/domain":    nil,
		"github.com/aq35/gqllite-lab/example/carrier/eta":       nil,
		"github.com/aq35/gqllite-lab/example/carrier/licensing": nil,
		"github.com/aq35/gqllite-lab/example/carrier/weather":   nil,
		"github.com/aq35/gqllite-lab/gqllite/scope":             nil,
		"github.com/aq35/gqllite-lab/gqllite/sqlrepo":           {"github.com/aq35/gqllite-lab/gqllite/scope"},
	}
	for pkg, allowed := range pkgs {
		out, err := exec.Command("go", "list", "-deps", pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("go list %s: %v\n%s", pkg, err, out)
		}
		for _, dep := range strings.Fields(string(out)) {
			if dep == pkg || contains(allowed, dep) {
				continue
			}
			for _, f := range forbidden {
				if dep == f || strings.HasPrefix(dep, f+"/") {
					t.Errorf("%s depends on %s", pkg, dep)
				}
			}
		}
	}
	// domain は標準ライブラリだけ
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "github.com/aq35/gqllite-lab/example/carrier/domain").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if deps := strings.Fields(string(out)); len(deps) != 1 {
		t.Errorf("domain has non-standard dependencies: %v", deps)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
