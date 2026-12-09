package gqllite

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"

	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// ColumnInspector はデータベースの列の情報を読む（*sqlrepo.Repo が実装する）。
type ColumnInspector interface {
	TableColumns(ctx context.Context, table string) (map[string]sqlrepo.ColumnInfo, error)
}

// VerifyDatabase は登録した列をデータベースと照合する（設計書 §6.5。読み取りのみで DDL は実行しない）。
//
//   - 列が存在しない → error（マイグレーションの適用漏れ・db タグの誤り）
//   - NULL を許す列を、ポインタでない型で宣言している → warning（NULL が入っていると UNEXPECTED_NULL になる）
//
// 起動時に呼び、error ならサーバーを起動しないことを推奨する。
func (e *Engine) VerifyDatabase(ctx context.Context, ins ColumnInspector) (warnings []string, err error) {
	reg := e.reg
	var errs []error
	cache := map[string]map[string]sqlrepo.ColumnInfo{}
	tablesOf := func(owner reflect.Type) []*tableDef {
		var out []*tableDef
		for _, t := range reg.tables {
			if t.goType == owner {
				out = append(out, t)
			}
		}
		return out
	}
	cols := append([]*node(nil), reg.columns...)
	sort.Slice(cols, func(i, j int) bool { return cols[i].id < cols[j].id })
	for _, n := range cols {
		for _, t := range tablesOf(n.owner) {
			info, ok := cache[t.name]
			if !ok {
				info, err = ins.TableColumns(ctx, t.name)
				if err != nil {
					return nil, fmt.Errorf("gqllite: read columns of %s: %w", t.name, err)
				}
				if len(info) == 0 {
					errs = append(errs, fmt.Errorf("gqllite: table %s does not exist", t.name))
				}
				cache[t.name] = info
			}
			if len(info) == 0 {
				continue
			}
			c, exists := info[n.column]
			if !exists {
				errs = append(errs, fmt.Errorf("gqllite: %s: column %s.%s does not exist", n, t.name, n.column))
				continue
			}
			if c.Nullable && n.out.Kind() != reflect.Pointer {
				warnings = append(warnings, fmt.Sprintf("%s: column %s.%s is nullable but %s cannot hold NULL (a NULL value becomes UNEXPECTED_NULL)", n, t.name, n.column, n.out))
			}
		}
	}
	return warnings, errors.Join(errs...)
}
