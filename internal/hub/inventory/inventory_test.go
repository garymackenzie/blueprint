package inventory

import (
	"errors"
	"testing"
	"time"
)

func TestThresholds(t *testing.T) {
	t.Parallel()
	now := time.Now()
	th := DefaultThresholds
	for d, want := range map[time.Duration]AgentStatus{0: Online, 89 * time.Second: Online, 2 * time.Minute: Stale, 15 * time.Minute: Stale, 16 * time.Minute: Offline} {
		if got := th.Of(now.Add(-d), now); got != want {
			t.Errorf("last seen %v ago: %s, want %s", d, got, want)
		}
	}
	if th.Of(time.Time{}, now) != Offline {
		t.Error("never seen should be offline")
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	if !(Scope{}).Sees("x") || !(Scope{Fleets: []string{"a"}}).Sees("a") || (Scope{Fleets: []string{"a"}}).Sees("b") {
		t.Error("Scope.Sees")
	}
	for _, s := range []string{"online", "degraded", "offline", "unknown"} {
		if !ValidSiteStatus(s) {
			t.Errorf("%s invalid", s)
		}
	}
	if ValidSiteStatus("stale") {
		t.Error("stale is an agent status, not a site status")
	}
	if l := LocationOf(map[string]string{"lat": "51.5", "lon": "-0.12"}); l == nil || l.Lat != 51.5 || l.Lon != -0.12 {
		t.Errorf("location = %+v", l)
	}
	for _, bad := range []map[string]string{{}, {"lat": "x", "lon": "1"}, {"lat": "91", "lon": "0"}, {"lat": "0", "lon": "181"}} {
		if LocationOf(bad) != nil {
			t.Errorf("LocationOf(%v) should be nil", bad)
		}
	}
	for in, want := range map[int]int{0: 50, -1: 50, 20: 20, 500: 500, 501: 500} {
		if got := ClampLimit(in); got != want {
			t.Errorf("ClampLimit(%d) = %d", in, got)
		}
	}
	var c SiteCursor
	if err := DecodeCursor(EncodeCursor(SiteCursor{Fleet: "f", Site: "s"}), &c); err != nil || c.Site != "s" {
		t.Errorf("cursor round trip: %+v %v", c, err)
	}
	if err := DecodeCursor("", &c); err != nil || c.Site != "s" {
		t.Error("empty cursor should change nothing")
	}
	for _, bad := range []string{"!!", "bm90IGpzb24"} {
		if err := DecodeCursor(bad, &c); !errors.Is(err, ErrBadCursor) {
			t.Errorf("DecodeCursor(%q) = %v", bad, err)
		}
	}
}
