package gqllite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
)

func testResolvers() map[string]ResolverFunc {
	return map[string]ResolverFunc{
		"Carrier.statusLabel": func(_ context.Context, row RequiredRow, _ map[string]any) (any, error) {
			status, err := row.String("status")
			if err != nil {
				return nil, err
			}
			speed, err := row.Float64("speed_kmh")
			if err != nil {
				return nil, err
			}
			return fmt.Sprintf("%s (%.1f km/h)", strings.ToLower(status), speed), nil
		},
	}
}

func loadTestSchema(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../schema.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func testCatalog(t *testing.T) *Catalog {
	t.Helper()
	cat, err := LoadCatalog(loadTestSchema(t), testResolvers())
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// sqlRecorder は発行された SQL を記録する。
type sqlRecorder struct {
	mu   sync.Mutex
	sqls []SQL
}

func (r *sqlRecorder) record(s SQL) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sqls = append(r.sqls, s)
}

func (r *sqlRecorder) all() []SQL {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SQL(nil), r.sqls...)
}

// fakeDB はテーブル名ごとに固定の行を返し、`col IN (...)` のキーで絞り込む（SelectByKeys 用の最小実装）。
type fakeDB struct {
	tables map[string][]Row
}

func (f *fakeDB) Query(_ context.Context, query string, args ...any) ([]Row, error) {
	table := between(query, "FROM `", "`")
	keyCol := between(query, "AND `", "` IN (")
	rows := f.tables[table]
	if keyCol == "" {
		return rows, nil
	}
	keys := map[string]bool{}
	for _, a := range args[1:] {
		keys[keyString(a)] = true
	}
	var out []Row
	for _, r := range rows {
		if keys[keyString(r[keyCol])] {
			out = append(out, r)
		}
	}
	return out, nil
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	s = s[i+len(start):]
	j := strings.Index(s, end)
	if j < 0 {
		return ""
	}
	return s[:j]
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// normJSON は比較用に空白を除く（キー順はそのまま比較する）。
func normJSON(t *testing.T, s string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(s)); err != nil {
		t.Fatalf("invalid JSON %q: %v", s, err)
	}
	return buf.String()
}
