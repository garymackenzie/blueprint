package natsbus

import (
	"testing"
	"time"
)

func TestIdentityFromSubject(t *testing.T) {
	t.Parallel()
	id, ok := identityFromSubject("bp.state.retail.store-1._.pos-1")
	if !ok || id.GetFleet() != "retail" || id.GetSite() != "store-1" || id.GetCluster() != "" || id.GetNode() != "pos-1" {
		t.Fatalf("node subject: %v %v", id, ok)
	}
	if id, ok = identityFromSubject("bp.state.retail.store-1.edge._"); !ok || id.GetCluster() != "edge" || id.GetNode() != "" {
		t.Fatalf("cluster subject: %v %v", id, ok)
	}
	for _, bad := range []string{"bp.state.a.b.c", "bp.other.a.b.c.d", "x.y.a.b.c.d", ""} {
		if _, ok = identityFromSubject(bad); ok {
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
