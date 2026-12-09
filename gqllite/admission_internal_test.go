package gqllite

import (
	"context"
	"testing"
	"time"
)

// 匿名（テナントの無い主体）は全体で MaxInFlightAnonymous まで。テナントの枠とは別に数える。
func TestAdmissionAnonymousLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxInFlight, cfg.MaxQueued, cfg.MaxQueueWait = 10, 0, time.Millisecond
	cfg.MaxInFlightAnonymous, cfg.MaxInFlightPerTenant = 1, 1
	a := newAdmission(cfg)
	ctx := context.Background()
	r1, _ := a.acquire(ctx, nil)
	if r1 == nil {
		t.Fatal("first anonymous request rejected")
	}
	if r, reason := a.acquire(ctx, &Principal{Subject: "x"}); r != nil || reason != ReasonAnonymousLimit {
		t.Errorf("second anonymous: %v", reason)
	}
	r2, _ := a.acquire(ctx, &Principal{Subject: "u", TenantID: "t1"})
	if r2 == nil {
		t.Error("a tenant was blocked by anonymous traffic")
	}
	r1()
	r1() // 2 回呼んでも 1 回だけ返す
	r2()
	if len(a.perKey) != 0 || len(a.slots) != 0 {
		t.Errorf("leaked: keys=%v slots=%d", a.perKey, len(a.slots))
	}
}
