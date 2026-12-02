package state

import (
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

func TestClassifyDelta(t *testing.T) {
	t.Parallel()
	known := Current{Known: true, Generation: 5}
	tests := []struct {
		name string
		cur  Current
		base uint64
		gen  uint64
		want DeltaDecision
	}{
		{"follows on", known, 5, 6, DeltaApply},
		{"follows on, several generations", known, 5, 9, DeltaApply},
		{"duplicate", known, 4, 5, DeltaDuplicate},
		{"older", known, 1, 2, DeltaDuplicate},
		{"missing an earlier delta", known, 6, 7, DeltaGap},
		{"overlaps", known, 4, 7, DeltaGap},
		{"no state yet", Current{}, 0, 1, DeltaGap},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ClassifyDelta(tt.cur, &agentv1.StateDelta{BaseGeneration: tt.base, Generation: tt.gen}); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckHeartbeat(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	r := &agentv1.Resource{Key: &agentv1.ResourceKey{Kind: "Pod", Name: "a"}, ResourceVersion: "1"}
	h := protocol.HashOf([]*agentv1.Resource{r})
	other := protocol.HashOf(nil)
	known := Current{Known: true, Generation: 5, Hash: h}
	p := DefaultPolicy
	hb := func(gen uint64, hash protocol.StateHash) *agentv1.Heartbeat {
		return &agentv1.Heartbeat{Generation: gen, StateHash: hash.Bytes()}
	}
	none := agentv1.ResyncRequest_REASON_UNSPECIFIED
	tests := []struct {
		name       string
		cur        Current
		hb         *agentv1.Heartbeat
		resync     bool
		reason     agentv1.ResyncRequest_Reason
		behindFrom time.Time
	}{
		{"in step", known, hb(5, h), false, none, time.Time{}},
		{"hash differs", known, hb(5, other), true, agentv1.ResyncRequest_REASON_HASH_MISMATCH, time.Time{}},
		{"malformed hash", known, &agentv1.Heartbeat{Generation: 5, StateHash: []byte{1}}, true, agentv1.ResyncRequest_REASON_HASH_MISMATCH, time.Time{}},
		{"no state on the hub", Current{}, hb(5, h), true, agentv1.ResyncRequest_REASON_HUB_RESTART, time.Time{}},
		// Overtaken by a delta (#149): ingest workers apply frames out of
		// order, so a heartbeat sent before the delta can land after it.
		{"agent behind: wait", known, hb(4, other), false, none, now},
		{
			"agent behind, already waiting",
			Current{Known: true, Generation: 5, Hash: h, BehindSince: now.Add(-time.Minute)},
			hb(4, other), false, none, now.Add(-time.Minute),
		},
		{
			"agent behind too long",
			Current{Known: true, Generation: 5, Hash: h, BehindSince: now.Add(-2 * time.Minute)},
			hb(2, h), true, agentv1.ResyncRequest_REASON_GENERATION_GAP, now.Add(-2 * time.Minute),
		},
		{
			"in step again after a stale heartbeat",
			Current{Known: true, Generation: 5, Hash: h, BehindSince: now.Add(-time.Minute)},
			hb(5, h), false, none,
			time.Time{},
		},
		{"agent ahead: wait", known, hb(7, h), false, none, now},
		{
			"agent ahead too long",
			Current{Known: true, Generation: 5, Hash: h, BehindSince: now.Add(-2 * time.Minute)},
			hb(7, h), true, agentv1.ResyncRequest_REASON_GENERATION_GAP, now.Add(-2 * time.Minute),
		},
		{
			"needed but asked recently",
			Current{Known: true, Generation: 5, Hash: h, ResyncRequestedAt: now.Add(-time.Minute)},
			hb(5, other), false, agentv1.ResyncRequest_REASON_HASH_MISMATCH,
			time.Time{},
		},
		{
			"needed, asked long ago",
			Current{Known: true, Generation: 5, Hash: h, ResyncRequestedAt: now.Add(-time.Hour)},
			hb(5, other), true, agentv1.ResyncRequest_REASON_HASH_MISMATCH,
			time.Time{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			v := CheckHeartbeat(p, tt.cur, tt.hb, now)
			if v.Resync != tt.resync || v.Reason != tt.reason || !v.BehindSince.Equal(tt.behindFrom) {
				t.Fatalf("got %+v, want resync=%v reason=%v behind=%v", v, tt.resync, tt.reason, tt.behindFrom)
			}
		})
	}
}

func TestCheckSnapshot(t *testing.T) {
	t.Parallel()
	rs := []*agentv1.Resource{
		{Key: &agentv1.ResourceKey{Kind: "Pod", Name: "a"}, ResourceVersion: "1"},
		{Key: &agentv1.ResourceKey{Kind: "Pod", Name: "b"}, ResourceVersion: "4"},
	}
	h := protocol.HashOf(rs)
	if !CheckSnapshot(rs, h.Bytes()) {
		t.Fatal("intact snapshot refused")
	}
	if CheckSnapshot(rs[:1], h.Bytes()) {
		t.Fatal("incomplete snapshot accepted")
	}
	if CheckSnapshot(rs, nil) {
		t.Fatal("snapshot without a hash accepted")
	}
}
