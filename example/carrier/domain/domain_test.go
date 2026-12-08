package domain

import "testing"

func TestCanDispatch(t *testing.T) {
	cases := []struct {
		status  Status
		battery int
		want    bool
	}{
		{StatusActive, 30, true},
		{StatusActive, 29, false},
		{StatusMaintenance, 100, false},
		{StatusRetired, 100, false},
	}
	for _, c := range cases {
		if got := CanDispatch(c.status, c.battery); got != c.want {
			t.Errorf("CanDispatch(%s, %d) = %v, want %v", c.status, c.battery, got, c.want)
		}
	}
}

func TestDisplayNameAndBatteryLevel(t *testing.T) {
	if got := DisplayName("Alpha", "AL-1"); got != "Alpha (AL-1)" {
		t.Errorf("DisplayName = %q", got)
	}
	for pct, want := range map[int]string{100: "HIGH", 70: "HIGH", 69: "MEDIUM", 30: "MEDIUM", 29: "LOW"} {
		if got := BatteryLevel(pct); got != want {
			t.Errorf("BatteryLevel(%d) = %q, want %q", pct, got, want)
		}
	}
}
