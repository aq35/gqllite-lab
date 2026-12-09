package gqllite

// コスト分析: 計画（objectSet）から行数を見積もり、I/O の前に重すぎるクエリを拒否する。
//
// 見積もり（各集合の推定行数）:
//   - Query のルックアップ: 1
//   - Query の一覧・HasMany の Connection: 親の推定行数 × first
//   - HasMany のリスト・NestedList: 親の推定行数 × CostListEstimate
//   - BelongsTo・OneOf の分岐・Nested: 親の推定行数（親 1 行につき高々 1 行）
//   - 取得元: RootValue・LookupFrom・BelongsToFrom は親の推定行数、ListFrom・HasManyFrom は親の推定行数 × first。呼び出し 1 回を +1
//
// コスト = Σ 集合（SQL を発行する集合は 1 回の取得 + 推定行数。件数の取得は +1）
//        + Σ Batch（集合ごとに 1 回）+ Σ LoadEach（推定行数ぶん）
// SQL の回数は件数によらず一定なので、コストは主に「返しうる行数」を表す。

const costCap = 1 << 40 // 桁あふれ防止

func satMul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > costCap/b {
		return costCap
	}
	return a * b
}

func satAdd(a, b int64) int64 {
	if a+b > costCap {
		return costCap
	}
	return a + b
}

// estimateCost は計画のコストと、集合ごとの推定行数を返す。sets は親が先に並んでいる。
func estimateCost(plan *queryPlan, cfg Config) (int64, map[*objectSet]int64) {
	listEst := int64(cfg.CostListEstimate)
	if listEst <= 0 {
		listEst = 1
	}
	rows := make(map[*objectSet]int64, len(plan.sets))
	var cost int64
	for _, s := range plan.sets {
		var n int64
		parent := int64(1)
		if s.parent != nil {
			parent = rows[s.parent]
		}
		switch s.origin {
		case originLookup:
			n = 1
		case originList:
			n = listEst
			if s.page != nil {
				n = int64(s.page.first)
			}
		case originRelation:
			switch {
			case s.page != nil:
				n = satMul(parent, int64(s.page.first))
			case s.rel != nil && s.rel.kind == relHasMany:
				n = satMul(parent, listEst)
			default:
				n = parent
			}
		case originNested:
			n = parent
			if s.rel != nil && s.rel.mode == nestedList {
				n = satMul(parent, listEst)
			}
		case originSource:
			n = parent // RootValue・LookupFrom・BelongsToFrom: 親 1 行につき高々 1 件
			if s.page != nil {
				n = satMul(parent, int64(s.page.first)) // ListFrom・HasManyFrom: 親ごとに first 件
			}
			cost = satAdd(cost, 1) // 取得元の呼び出し（キーの分割は数えない）
		}
		rows[s] = n
		if s.table != nil {
			cost = satAdd(cost, satAdd(1, n))
			if s.needCount {
				cost = satAdd(cost, 1)
			}
		} else {
			cost = satAdd(cost, n)
		}
		for _, v := range s.eval {
			if v.kind != nBatch {
				continue
			}
			if v.batch.each {
				cost = satAdd(cost, n)
			} else {
				cost = satAdd(cost, 1)
			}
		}
	}
	return cost, rows
}
