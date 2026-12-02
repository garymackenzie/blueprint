package relays

import (
	"context"
	"errors"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

var (
	clusterMode = agentv1.AgentMode_AGENT_MODE_CLUSTER
	nodeMode    = agentv1.AgentMode_AGENT_MODE_NODE
	t0          = time.Unix(1_800_000_000, 0)
)

func cand(name string, mode agentv1.AgentMode, since time.Duration) Candidate {
	id := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}
	if mode == nodeMode {
		id.Node = name
	} else {
		id.Cluster = name
	}
	return Candidate{Identity: id, Mode: mode, Addresses: []string{name + ":8444"}, Since: t0.Add(since)}
}

func assigned(c Candidate, epoch uint64) Assignment {
	return Assignment{Epoch: epoch, Relay: c.Identity, Mode: c.Mode, Addresses: c.Addresses, Since: t0}
}

func TestDecide(t *testing.T) {
	t.Parallel()
	cl, n1, n2 := cand("c1", clusterMode, 0), cand("n1", nodeMode, -time.Hour), cand("n2", nodeMode, -2*time.Hour)
	now := t0.Add(10 * time.Minute)
	p := Policy{}
	lost := assigned(cl, 5)
	lost.LostAt = now.Add(-10 * time.Second)
	expired := assigned(cl, 5)
	expired.LostAt = now.Add(-31 * time.Second)
	freshCluster := cand("c1", clusterMode, 9*time.Minute) // connected a minute ago
	tests := []struct {
		name        string
		cur         Assignment
		cands       []Candidate
		up          bool
		wantRelay   string // "" for none
		wantChanged bool
		wantLost    bool
	}{
		{"nothing to do", Assignment{}, nil, false, "", false, false},
		{"a cluster agent beats older node agents", Assignment{}, []Candidate{n1, n2, cl}, false, "c1", true, false},
		{"among node agents the longest connected", Assignment{}, []Candidate{n1, n2}, false, "n2", true, false},
		{"a healthy relay stays", assigned(n1, 5), []Candidate{n1, n2}, true, "n1", false, false},
		{"a lost relay starts its grace period", assigned(cl, 5), []Candidate{n1}, false, "c1", true, true},
		{"within grace nothing changes", lost, []Candidate{n1}, false, "c1", false, true},
		{"back within grace", lost, []Candidate{cl, n1}, true, "c1", true, false},
		{"after grace the best candidate takes over", expired, []Candidate{n1, n2}, false, "n2", true, false},
		{"after grace with nobody left: direct", expired, nil, false, "", true, false},
		{"a returning cluster agent waits", assigned(n2, 5), []Candidate{freshCluster, n2}, true, "n2", false, false},
		{"then takes the role back", assigned(n2, 5), []Candidate{cl, n2}, true, "c1", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, changed := Decide(tc.cur, tc.cands, tc.up, now, p)
			name := ""
			if got.Relay != nil {
				name = got.Relay.GetNode()
				if name == "" {
					name = got.Relay.GetCluster()
				}
			}
			if name != tc.wantRelay || changed != tc.wantChanged || !got.LostAt.IsZero() != tc.wantLost {
				t.Fatalf("relay %q changed %v lost %v; want %q %v %v", name, changed, !got.LostAt.IsZero(), tc.wantRelay, tc.wantChanged, tc.wantLost)
			}
			if changed && got.Relay != nil && !Same(got.Relay, tc.cur.Relay) && got.Epoch <= tc.cur.Epoch {
				t.Fatalf("epoch %d not above %d", got.Epoch, tc.cur.Epoch)
			}
		})
	}
}

func TestDecideRefreshesAddresses(t *testing.T) {
	t.Parallel()
	c := cand("c1", clusterMode, 0)
	cur := assigned(c, 7)
	c.Addresses = []string{"10.0.0.9:8444"}
	got, changed := Decide(cur, []Candidate{c}, true, t0.Add(time.Minute), Policy{})
	if !changed || got.Addresses[0] != "10.0.0.9:8444" || got.Epoch <= 7 {
		t.Fatalf("got %+v changed %v", got, changed)
	}
}

func TestNextEpochKeepsIncreasingAcrossRestarts(t *testing.T) {
	t.Parallel()
	if e := NextEpoch(0, t0); e != uint64(t0.UnixMilli()) {
		t.Fatalf("first epoch %d", e)
	}
	if e := NextEpoch(uint64(t0.UnixMilli())+100, t0); e != uint64(t0.UnixMilli())+101 {
		t.Fatalf("epoch after a later one %d", e)
	}
}

func TestMemoryStore(t *testing.T) {
	t.Parallel()
	var m MemoryStore
	ctx := context.Background()
	a, rev, err := m.Get(ctx, "f", "s")
	if err != nil || rev != 0 || a.Epoch != 0 {
		t.Fatalf("empty get: %v %d %v", a, rev, err)
	}
	rev, err = m.CompareAndSet(ctx, "f", "s", Assignment{Epoch: 1}, 0)
	if err != nil || rev != 1 {
		t.Fatal(err)
	}
	if _, err = m.CompareAndSet(ctx, "f", "s", Assignment{Epoch: 2}, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	if a, rev, _ = m.Get(ctx, "f", "s"); a.Epoch != 1 || rev != 1 {
		t.Fatalf("get %v %d", a, rev)
	}
}
