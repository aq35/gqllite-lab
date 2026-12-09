package domain

import (
	"slices"
	"testing"
	"time"
)

func TestIsStale(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{{0, false}, {StaleAfter, false}, {StaleAfter + time.Second, true}} {
		if got := IsStale(now.Add(-c.age), now); got != c.want {
			t.Errorf("IsStale(age=%v) = %v, want %v", c.age, got, c.want)
		}
	}
}

func TestBatteryLevel(t *testing.T) {
	for pct, want := range map[int]string{100: "HIGH", 70: "HIGH", 69: "MEDIUM", 40: "MEDIUM", 39: "LOW", 15: "LOW", 14: "CRITICAL", 0: "CRITICAL"} {
		if got := BatteryLevel(pct); got != want {
			t.Errorf("BatteryLevel(%d) = %s, want %s", pct, got, want)
		}
	}
}

func TestCapabilitiesAndReasons(t *testing.T) {
	cases := []struct {
		mode    string
		pct     int
		stale   bool
		caps    []string
		reasons []string
	}{
		{"FLYING", 80, false, []string{"HOLD", "RETURN_HOME", "LAND"}, []string{}},
		{"FLYING", 12, true, []string{}, []string{"TELEMETRY_STALE", "BATTERY_LOW"}},
		{"IDLE", 45, false, []string{"TAKE_OFF"}, []string{}},
		{"IDLE", 20, false, []string{}, []string{}},
	}
	for _, c := range cases {
		if got := Capabilities(c.mode, c.pct, c.stale); !slices.Equal(got, c.caps) || got == nil {
			t.Errorf("Capabilities(%+v) = %#v", c, got)
		}
		if got := ReasonCodes(c.mode, c.pct, c.stale); !slices.Equal(got, c.reasons) || got == nil {
			t.Errorf("ReasonCodes(%+v) = %#v", c, got)
		}
	}
}

func TestReturnHomeAvailable(t *testing.T) {
	cases := []struct {
		mode  string
		pct   int
		stale bool
		want  bool
	}{
		{"FLYING", 50, false, true},
		{"FLYING", 50, true, false},
		{"FLYING", 4, false, false},
		{"IDLE", 50, false, false},
	}
	for _, c := range cases {
		if got := ReturnHomeAvailable(c.mode, c.pct, c.stale); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}
