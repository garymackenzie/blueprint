package natsbus

import (
	"testing"
	"time"
)

func TestIdentityFromSubject(t *testing.T) {
	t.Parallel()
	id, ok := identityFromSubject(StatePrefix, "bp.state.retail.store-1._.pos-1")
	if !ok || id.GetFleet() != "retail" || id.GetSite() != "store-1" || id.GetCluster() != "" || id.GetNode() != "pos-1" {
		t.Fatalf("node subject: %v %v", id, ok)
	}
	if id, ok = identityFromSubject(StatePrefix, "bp.state.retail.store-1.edge._"); !ok || id.GetCluster() != "edge" || id.GetNode() != "" {
		t.Fatalf("cluster subject: %v %v", id, ok)
	}
	if id, ok = identityFromSubject("bp.ns.ns1.state", "bp.ns.ns1.state.f.s._.n"); !ok || id.GetFleet() != "f" {
		t.Fatalf("namespaced subject: %v %v", id, ok)
	}
	for _, bad := range []string{"bp.state.a.b.c", "bp.other.a.b.c.d", "x.y.a.b.c.d", "", "bp.state.a.b.c.d.e"} {
		if _, ok = identityFromSubject(StatePrefix, bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()
	for attempt, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 6: 30 * time.Second, 50: 30 * time.Second} {
		if got := retryDelay(attempt); got != want {
			t.Errorf("attempt %d: %v, want %v", attempt, got, want)
		}
	}
}

func TestRefreshTiming(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		ttl       time.Duration
		routes    int
		wantEvery time.Duration
		wantGap   time.Duration
	}{
		{"default TTL, a few routes", 15 * time.Minute, 3, 5 * time.Minute, 50 * time.Second},
		{"no routes", 15 * time.Minute, 0, 5 * time.Minute, 0},
		{"many routes: no pause shorter than a millisecond", 15 * time.Minute, 1_000_000, 5 * time.Minute, 0},
		{"short TTL in tests", 3 * time.Second, 2, time.Second, 250 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			every := refreshEvery(tt.ttl)
			if every != tt.wantEvery {
				t.Errorf("refreshEvery(%v) = %v, want %v", tt.ttl, every, tt.wantEvery)
			}
			// A pass is spread over half the interval, so it ends well
			// before the next one starts.
			if got := refreshGap(tt.routes, every/2); got != tt.wantGap {
				t.Errorf("refreshGap(%d, %v) = %v, want %v", tt.routes, every/2, got, tt.wantGap)
			}
		})
	}
}
