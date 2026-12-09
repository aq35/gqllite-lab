package gqllite

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/aq35/gqllite-lab/gqllite/sqlrepo"
)

// Debug は extensions.debug の中身（Playground の Debug タブ用）。
// 開発環境専用。テーブル名・列名・SQL が含まれるので、本番では Config.DebugEnabled を false にする。
type Debug struct {
	TimingMs map[string]float64 `json:"timingMs"` // parse / plan / execute / assemble / total
	Depth    int                `json:"depth"`
	Aliases  int                `json:"aliases"`
	Cost     int64              `json:"cost"`
	Sets     []DebugSet         `json:"sets"`
	Levels   []DebugLevel       `json:"levels"`
	SQL      []DebugSQL         `json:"sql"`
	Warnings []string           `json:"warnings"`
	Access   []DebugAccess      `json:"access,omitempty"`
}

// DebugAccess は Policy の判定 1 つ（リクエストごとに 1 回）。
type DebugAccess struct {
	Policy string `json:"policy"`
	Access string `json:"access"` // all / none / keys[...]
	Error  string `json:"error,omitempty"`
}

// DebugSet は取得計画の objectSet 1 つ分。
type DebugSet struct {
	ID      int      `json:"id"`
	Level   int      `json:"level"`
	Table   string   `json:"table"`
	Type    string   `json:"type"`
	Origin  string   `json:"origin"`
	Columns []string `json:"columns"`
	Values  []string `json:"values"` // 評価する値（列・計算・Batch）を段の順に
	Page    string   `json:"page,omitempty"`
	EstRows int64    `json:"estRows"` // コスト分析の推定行数
}

// DebugLevel は階層 1 つ分の実行記録。
type DebugLevel struct {
	Level   int          `json:"level"`
	Ms      float64      `json:"ms"`
	Fetches []DebugFetch `json:"fetches"`
	Batches []DebugBatch `json:"batches"`
	Pruned  int          `json:"pruned,omitempty"` // null になると確定したため子を取得しなかった行
}

// DebugFetch は Store の呼び出し 1 回。
type DebugFetch struct {
	Op      string   `json:"op"`
	Table   string   `json:"table"`
	Columns []string `json:"columns,omitempty"`
	InCol   string   `json:"inCol,omitempty"`
	Keys    int      `json:"keys"`
	Rows    int      `json:"rows"`
	Ms      float64  `json:"ms"`
	Error   string   `json:"error,omitempty"`
}

// DebugBatch は Batch / LoadEach の呼び出し 1 回。
type DebugBatch struct {
	Name     string  `json:"name"`
	Each     bool    `json:"each"`
	Keys     int     `json:"keys"`
	Returned int     `json:"returned"`
	Ms       float64 `json:"ms"`
	Error    string  `json:"error,omitempty"`
}

// DebugSQL は実行した SQL 1 本。
type DebugSQL struct {
	Text   string  `json:"text"`
	Args   []any   `json:"args"`
	Rows   int     `json:"rows"`
	Ms     float64 `json:"ms"`
	Error  string  `json:"error,omitempty"`
	Memory bool    `json:"memory,omitempty"` // メモリ実装が報告した等価な SQL（実行はしていない）
}

type debugCollector struct {
	mu     sync.Mutex
	out    *Debug
	start  time.Time
	last   time.Time
	levels map[int]*DebugLevel
	binds  bool // SQL のバインド値をそのまま出す（Config.DebugBindValues）
}

func newDebugCollector() *debugCollector {
	now := time.Now()
	return &debugCollector{out: &Debug{TimingMs: map[string]float64{}, Sets: []DebugSet{}, Levels: []DebugLevel{}, SQL: []DebugSQL{}, Warnings: []string{}}, start: now, last: now, levels: map[int]*DebugLevel{}}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// 以下のメソッドは nil でも呼べる（デバッグ無効時）。

func (d *debugCollector) mark(phase string) {
	if d == nil {
		return
	}
	now := time.Now()
	d.out.TimingMs[phase] = ms(now.Sub(d.last))
	d.last = now
}

func (d *debugCollector) level(n int) *DebugLevel {
	l := d.levels[n]
	if l == nil {
		l = &DebugLevel{Level: n, Fetches: []DebugFetch{}, Batches: []DebugBatch{}}
		d.levels[n] = l
	}
	return l
}

func (d *debugCollector) plan(p *queryPlan) {
	if d == nil {
		return
	}
	d.out.Depth, d.out.Aliases, d.out.Cost = p.depth, p.aliases, p.cost
	origins := map[originKind]string{originLookup: "lookup", originList: "list", originRelation: "relation", originNested: "nested", originSource: "source"}
	for _, s := range p.sets {
		ds := DebugSet{ID: s.id, Level: s.level, Type: s.obj.gqlName, Origin: origins[s.origin], Columns: s.cols, EstRows: p.rows[s]}
		if s.table != nil {
			ds.Table = s.table.name
		}
		if s.src != nil {
			ds.Table = s.src.String()
		}
		if s.rel != nil {
			ds.Origin = fmt.Sprintf("%s from set %d", origins[s.origin], s.parent.id)
		}
		if s.page != nil {
			ds.Page = s.page.key()
		}
		for _, n := range s.eval {
			label := n.String()
			switch n.kind {
			case nBatch:
				label = fmt.Sprintf("%s (batch, stage %d)", n.batch.name, n.depth)
				if n.batch.each {
					label = fmt.Sprintf("%s (loadEach, stage %d)", n.batch.name, n.depth)
				}
			case nDerive:
				label = fmt.Sprintf("%s (computed, stage %d)", n, n.depth)
			case nConst:
				label = fmt.Sprintf("%s = %v", n, n.constVal)
			}
			ds.Values = append(ds.Values, label)
		}
		d.out.Sets = append(d.out.Sets, ds)
	}
}

func (d *debugCollector) access(policy string, acc Access, err error) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.out.Access = append(d.out.Access, DebugAccess{Policy: policy, Access: acc.String(), Error: errString(err)})
}

func (d *debugCollector) levelDone(n int, elapsed time.Duration, pruned int) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.level(n)
	l.Ms, l.Pruned = ms(elapsed), pruned
}

func (d *debugCollector) fetch(ev FetchEvent) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.level(ev.Level)
	l.Fetches = append(l.Fetches, DebugFetch{Op: ev.Op, Table: ev.Table, Columns: ev.Columns, InCol: ev.InCol, Keys: len(ev.Keys), Rows: ev.Rows, Ms: ms(ev.Elapsed), Error: errString(ev.Err)})
}

func (d *debugCollector) batch(ev BatchEvent) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.level(ev.Level)
	l.Batches = append(l.Batches, DebugBatch{Name: ev.Name, Each: ev.Each, Keys: len(ev.Keys), Returned: len(ev.Returned), Ms: ms(ev.Elapsed), Error: errString(ev.Err)})
}

func (d *debugCollector) sql(t sqlrepo.StatementTrace) {
	d.mu.Lock()
	defer d.mu.Unlock()
	args := t.Args
	if !d.binds {
		args = redactArgs(args)
	}
	d.out.SQL = append(d.out.SQL, DebugSQL{Text: t.SQL, Args: args, Rows: t.Rows, Ms: ms(t.Elapsed), Error: errString(t.Err), Memory: t.Memory})
}

func (d *debugCollector) finish(resp *Response) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.out.TimingMs["total"] = ms(time.Since(d.start))
	keys := make([]int, 0, len(d.levels))
	for k := range d.levels {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		l := d.levels[k]
		each := map[string]int{}
		for _, b := range l.Batches {
			if b.Each {
				each[b.Name]++
			}
		}
		for name, n := range each {
			if n > 1 {
				d.out.Warnings = append(d.out.Warnings, fmt.Sprintf("level %d: LoadEach %s was called %d times (one per key; outside the N+1 guarantee)", k, name, n))
			}
		}
		d.out.Levels = append(d.out.Levels, *l)
	}
	sort.Strings(d.out.Warnings)
}
