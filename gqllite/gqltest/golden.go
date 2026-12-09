package gqltest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/gqllite"
)

// ==== 変更の確認（issue #4）====
//
// 代表的なクエリについて、計画・I/O・コスト・認可の判定を安定した文字列にし、golden ファイルと比べる。
// スキーマ・登録・認可の規則・取得元の変更が、どのクエリの I/O・コスト・認可の流れを変えたかが PR の差分に出る。
//
//	GQLLITE_UPDATE_GOLDEN=1 go test ./...   # golden を書き直す（差分をレビューしてからコミットする）

// Golden は got を path のファイルと比べる。GQLLITE_UPDATE_GOLDEN=1 なら書き直す。
func Golden(t testing.TB, path, got string) {
	t.Helper()
	if os.Getenv("GQLLITE_UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with GQLLITE_UPDATE_GOLDEN=1 to create it)", err)
	}
	if string(want) != got {
		t.Errorf("%s is out of date (review the diff, then run with GQLLITE_UPDATE_GOLDEN=1):\n%s", path, LineDiff(string(want), got))
	}
}

// LineDiff は行単位の簡単な差分（- は golden、+ は今回）。
func LineDiff(want, got string) string {
	a, b := strings.Split(want, "\n"), strings.Split(got, "\n")
	// 最長共通部分列
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var out strings.Builder
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i, j = i+1, j+1
		case j < len(b) && (i == len(a) || dp[i][j+1] >= dp[i+1][j]):
			fmt.Fprintf(&out, "+ %s\n", b[j])
			j++
		default:
			fmt.Fprintf(&out, "- %s\n", a[i])
			i++
		}
	}
	return out.String()
}

// ReportCase は代表的なクエリ 1 つ（主体ごと）。
type ReportCase struct {
	Name      string
	Principal *gqllite.Principal
	Query     string
	Variables map[string]any
}

// QueryReport は各クエリを実行し、結果の分類・コスト・計画・I/O（取得元・SQL・Batch ごとの回数・キー数・部分）・
// 認可の判定・拒否したフィールド・エラーのコードを、並びの安定した文字列にする（データの値と時間は入れない）。
func QueryReport(t testing.TB, eng *gqllite.Engine, cases []ReportCase) string {
	t.Helper()
	rec := Record(eng)
	var b strings.Builder
	for _, c := range cases {
		rec.Reset()
		resp := eng.Execute(context.Background(), c.Principal, gqllite.Request{Query: c.Query, Variables: c.Variables})
		s := resp.Stats
		fmt.Fprintf(&b, "## %s\n", c.Name)
		fmt.Fprintf(&b, "query:    %s\n", strings.Join(strings.Fields(c.Query), " "))
		fmt.Fprintf(&b, "outcome:  %s\n", s.Outcome)
		fmt.Fprintf(&b, "plan:     depth=%d aliases=%d levels=%d cost=%d\n", s.Depth, s.Aliases, s.Levels, s.Cost)
		type io struct{ calls, keys int }
		ios := map[string]*io{}
		add := func(name string, keys int) {
			if ios[name] == nil {
				ios[name] = &io{}
			}
			ios[name].calls++
			ios[name].keys += keys
		}
		for _, f := range rec.Fetches() {
			name := f.Op + " " + f.Table
			if f.Op == "source" {
				name += " fields=[" + strings.Join(f.Fields, ",") + "]"
			}
			add(name, len(f.Keys))
		}
		for _, bt := range rec.Batches() {
			add("batch "+bt.Name, len(bt.Keys))
		}
		names := make([]string, 0, len(ios))
		for n := range ios {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			fmt.Fprintf(&b, "io:       %s calls=%d keys=%d\n", n, ios[n].calls, ios[n].keys)
		}
		fmt.Fprintf(&b, "memo:     hits=%d\n", s.MemoHits)
		for _, a := range s.Access {
			fmt.Fprintf(&b, "access:   %s=%s", a.Policy, a.Decision)
			if a.Decision == "keys" {
				fmt.Fprintf(&b, "(%d)", a.Keys)
			}
			b.WriteString("\n")
		}
		for _, d := range s.Denied {
			fmt.Fprintf(&b, "denied:   %s %s\n", d.Field, d.Rule)
		}
		var errs []string
		for _, e := range resp.Errors {
			errs = append(errs, e.Code()+"@"+ResultError{Path: e.Path}.PathString())
		}
		slices.Sort(errs)
		for _, e := range errs {
			fmt.Fprintf(&b, "error:    %s\n", e)
		}
		b.WriteString("\n")
	}
	return b.String()
}
