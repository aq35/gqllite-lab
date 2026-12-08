package sqlrepo

import (
	"strconv"
	"strings"
)

// Dialect は SQL の方言。QuerySpec は MySQL の形（`識別子` と ?）で文を組み立て、Repo が実行前に方言に合わせて書き換える。
// 組み立てる SQL には文字列リテラルが無く、識別子は [A-Za-z_][A-Za-z0-9_]* に限られるので、書き換えは字句の置換で正しい。
type Dialect int

const (
	MySQL    Dialect = iota // MySQL 8.0（既定）
	Postgres                // PostgreSQL 13 以上
)

func (d Dialect) String() string {
	if d == Postgres {
		return "postgres"
	}
	return "mysql"
}

// Rewrite は MySQL の形の SQL をこの方言に書き換える。PostgreSQL では:
//   - `x` → "x"、? → $1, $2, ...
//   - LIKE → ILIKE（OpContains を MySQL の既定の照合順序と同じく大文字小文字を区別しない比較にする）
//   - ASC → ASC NULLS FIRST、DESC → DESC NULLS LAST（NULL の並び順を MySQL・Memory と揃える）
func (d Dialect) Rewrite(sql string) string {
	if d != Postgres {
		return sql
	}
	var sb strings.Builder
	sb.Grow(len(sql) + 16)
	n := 0
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case c == '`':
			sb.WriteByte('"')
		case c == '?':
			n++
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(n))
		case word(sql, i, "LIKE"):
			sb.WriteString("ILIKE")
			i += len("LIKE") - 1
		case word(sql, i, "ASC"):
			sb.WriteString("ASC NULLS FIRST")
			i += len("ASC") - 1
		case word(sql, i, "DESC"):
			sb.WriteString("DESC NULLS LAST")
			i += len("DESC") - 1
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

// word は sql[i:] がキーワード w で始まり、前後が識別子の文字でないか。
func word(sql string, i int, w string) bool {
	if !strings.HasPrefix(sql[i:], w) {
		return false
	}
	if i > 0 && identByte(sql[i-1]) {
		return false
	}
	j := i + len(w)
	return j >= len(sql) || !identByte(sql[j])
}

func identByte(c byte) bool {
	return c == '_' || c == '"' || c == '`' || ('0' <= c && c <= '9') || ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z')
}

// columnsSQL は information_schema から列を読む文。
func (d Dialect) columnsSQL() string {
	if d == Postgres {
		return `SELECT column_name, is_nullable FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`
	}
	return "SELECT COLUMN_NAME AS `name`, IS_NULLABLE AS `nullable` FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?"
}
