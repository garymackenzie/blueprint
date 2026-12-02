// Package state decides how the hub applies what agents report (#26,
// ADR-0010): whether a delta follows on from the stored state, is a duplicate
// or leaves a gap; whether a snapshot is complete and intact; and whether a
// heartbeat shows the stored state has diverged, so the hub should ask the
// agent for a full snapshot (a resync). It does no I/O.
package state

import (
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Current is what the hub holds for one agent.
type Current struct {
	// Known is false until the first complete snapshot has been applied.
	Known      bool
	Generation uint64
	Hash       protocol.StateHash
	// BehindSince is when heartbeats first reported a generation other than
	// the stored one (deltas may still be in flight, or the heartbeat was
	// overtaken by a later delta); zero when in step.
	BehindSince time.Time
	// ResyncRequestedAt is when the hub last asked for a snapshot.
	ResyncRequestedAt time.Time
}

// DeltaDecision says what to do with a StateDelta.
type DeltaDecision int

// Delta decisions.
const (
	// DeltaApply: the delta follows on from the stored generation.
	DeltaApply DeltaDecision = iota + 1
	// DeltaDuplicate: already applied (or older); acknowledge and skip.
	DeltaDuplicate
	// DeltaGap: an earlier delta is missing, or there is no state yet. Retry
	// a little later in case it is in flight; if it persists, resync.
	DeltaGap
)

// ClassifyDelta decides what to do with d given the stored state.
func ClassifyDelta(cur Current, d *agentv1.StateDelta) DeltaDecision {
	switch {
	case !cur.Known:
		return DeltaGap
	case d.GetGeneration() <= cur.Generation:
		return DeltaDuplicate
	case d.GetBaseGeneration() == cur.Generation:
		return DeltaApply
	default:
		// Starts after what we hold (a delta is missing), or overlaps it
		// (some changes applied, others not): only a snapshot is safe.
		return DeltaGap
	}
}

// Policy tunes when the hub asks for a resync.
type Policy struct {
	// BehindGrace is how long heartbeats may report a generation other than
	// the stored one before the hub asks for a snapshot: a newer one while
	// deltas are in flight, an older one while stale heartbeats drain.
	BehindGrace time.Duration
	// MinResyncInterval bounds how often one agent is asked for a snapshot.
	MinResyncInterval time.Duration
}

// DefaultPolicy suits the default 30s heartbeat.
var DefaultPolicy = Policy{BehindGrace: 90 * time.Second, MinResyncInterval: 5 * time.Minute}

// HeartbeatVerdict is what a heartbeat tells the hub.
type HeartbeatVerdict struct {
	// Resync is true when the hub should ask for a snapshot now (Reason says
	// why). False also when one is needed but was asked for recently.
	Resync bool
	Reason agentv1.ResyncRequest_Reason
	// BehindSince is the new value to store for Current.BehindSince.
	BehindSince time.Time
	// HubGeneration is the generation the hub holds (for ResyncRequest).
	HubGeneration uint64
}

// CheckHeartbeat compares a heartbeat with the stored state.
func CheckHeartbeat(p Policy, cur Current, hb *agentv1.Heartbeat, now time.Time) HeartbeatVerdict {
	v := HeartbeatVerdict{HubGeneration: cur.Generation}
	need := agentv1.ResyncRequest_REASON_UNSPECIFIED
	hash, hashOK := protocol.ParseStateHash(hb.GetStateHash())
	switch {
	case !cur.Known:
		need = agentv1.ResyncRequest_REASON_HUB_RESTART // the hub holds no state for this agent
	case hb.GetGeneration() != cur.Generation:
		// Ahead: deltas may still be in flight. Behind: frames are applied
		// out of order (ADR-0010), so this is usually a heartbeat sent before
		// a delta the hub has already applied; the next one is in step. (An
		// agent that restarted sends a snapshot on its new session anyway.)
		// Either way, wait out the grace period before resyncing.
		v.BehindSince = cur.BehindSince
		if v.BehindSince.IsZero() {
			v.BehindSince = now
		}
		if now.Sub(v.BehindSince) >= p.BehindGrace {
			need = agentv1.ResyncRequest_REASON_GENERATION_GAP // the deltas never came, or the agent went back
		}
	case !hashOK || hash != cur.Hash:
		need = agentv1.ResyncRequest_REASON_HASH_MISMATCH // same generation, different state
	}
	if need == agentv1.ResyncRequest_REASON_UNSPECIFIED {
		return v
	}
	v.Reason = need
	v.Resync = cur.ResyncRequestedAt.IsZero() || now.Sub(cur.ResyncRequestedAt) >= p.MinResyncInterval
	return v
}

// CheckSnapshot verifies an assembled snapshot against the hash the agent
// sent on its last chunk.
func CheckSnapshot(resources []*agentv1.Resource, wireHash []byte) bool {
	want, ok := protocol.ParseStateHash(wireHash)
	return ok && protocol.HashOf(resources) == want
}
