// Package ingest applies what agents report to the observed-state store
// (#26, ADR-0010). The gateway hands it every state frame, directly (one
// replica) or through the JetStream stream AGENT_STATE (natsbus); either way
// Handle decides the outcome: done, retry later (a delta gap that may close,
// or a store error), or drop (data that can never be stored). It also asks
// agents for a full snapshot (a resync) when the stored state has diverged.
package ingest

import (
	"context"
	"errors"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/state"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// Store is what ingest needs from the observed-state store.
type Store interface {
	ApplyDelta(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, d *agentv1.StateDelta) (state.DeltaDecision, error)
	AddSnapshotChunk(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, s *agentv1.StateSnapshot) (store.SnapshotResult, error)
	Heartbeat(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, hb *agentv1.Heartbeat) (state.HeartbeatVerdict, error)
	RequestResync(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, reason agentv1.ResyncRequest_Reason) (store.ResyncResult, error)
}

// Resyncer sends a ResyncRequest to an agent, wherever its tunnel is.
type Resyncer func(ctx context.Context, id *agentv1.Identity, req *agentv1.ResyncRequest) error

// Outcome is what to do with a frame after Handle.
type Outcome int

// Outcomes.
const (
	// Done: handled (applied, a duplicate, or ignored); acknowledge it.
	Done Outcome = iota + 1
	// Retry: try again later (a delta gap that may close, a store error).
	Retry
	// Drop: can never be handled (unstorable data); discard it.
	Drop
)

func (o Outcome) String() string {
	switch o {
	case Done:
		return "done"
	case Retry:
		return "retry"
	case Drop:
		return "drop"
	default:
		return "unknown"
	}
}

// LastAttempt is the attempt to pass when there is no redelivery (frames
// handled in-process): a delta gap then resyncs at once.
const LastAttempt = 1 << 30

// Ingestor handles state frames.
type Ingestor struct {
	Store  Store
	Resync Resyncer
	Log    *slog.Logger
	// MaxGapRetries is how many deliveries of a delta that leaves a gap are
	// retried before the hub asks for a snapshot instead. Default 3.
	MaxGapRetries int
	// MaxStoreRetries bounds redeliveries after store errors; then the frame
	// is dropped (a resync recovers the state), so a frame that always fails
	// can't loop forever. Default 20.
	MaxStoreRetries int
	// Frames counts handled frames by type and outcome (optional).
	Frames *prometheus.CounterVec
	// Changed, if set, is called after an agent's observed state changed:
	// a delta or a complete snapshot was applied (the drift engine's
	// trigger, #33). Not for duplicates, gaps or heartbeats.
	Changed func(ctx context.Context, id *agentv1.Identity)
}

// NewFramesCounter returns the counter for Ingestor.Frames.
func NewFramesCounter() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bp_hub_ingest_frames_total", Help: "Agent state frames handled, by type and outcome.",
	}, []string{"type", "outcome"})
}

func (i *Ingestor) maxStoreRetries() int {
	if i.MaxStoreRetries <= 0 {
		return 20
	}
	return i.MaxStoreRetries
}

func (i *Ingestor) log() *slog.Logger {
	if i.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return i.Log
}

// Handle applies one frame from agent id. attempt is 1 for the first
// delivery and counts up on redeliveries.
func (i *Ingestor) Handle(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, f *agentv1.Frame, attempt int) Outcome {
	typ, out := "other", Done
	switch b := f.GetBody().(type) {
	case *agentv1.Frame_Heartbeat:
		typ, out = "heartbeat", i.heartbeat(ctx, id, mode, b.Heartbeat)
	case *agentv1.Frame_Snapshot:
		typ, out = "snapshot", i.snapshot(ctx, id, mode, b.Snapshot)
	case *agentv1.Frame_Delta:
		typ, out = "delta", i.delta(ctx, id, mode, b.Delta, attempt)
	}
	if out == Retry && attempt >= i.maxStoreRetries() && typ != "delta" {
		i.log().WarnContext(ctx, "giving up on agent state frame after repeated failures", "agent", store.AgentKey(id), "frame", typ)
		out = Drop
	}
	if i.Frames != nil {
		i.Frames.WithLabelValues(typ, out.String()).Inc()
	}
	return out
}

func (i *Ingestor) heartbeat(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, hb *agentv1.Heartbeat) Outcome {
	v, err := i.Store.Heartbeat(ctx, id, mode, hb)
	if err != nil {
		return i.storeError(ctx, id, "heartbeat", err)
	}
	if v.Resync {
		i.send(ctx, id, v.Reason, v.HubGeneration)
	}
	return Done
}

func (i *Ingestor) snapshot(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, s *agentv1.StateSnapshot) Outcome {
	res, err := i.Store.AddSnapshotChunk(ctx, id, mode, s)
	if err != nil {
		return i.storeError(ctx, id, "snapshot", err)
	}
	if res == store.SnapshotApplied && i.Changed != nil {
		i.Changed(ctx, id)
	}
	if res == store.SnapshotCorrupt {
		i.log().WarnContext(ctx, "agent sent a snapshot that can't be applied; asking again",
			"agent", store.AgentKey(id), "snapshot", s.GetSnapshotId())
		i.request(ctx, id, mode, agentv1.ResyncRequest_REASON_HASH_MISMATCH)
	}
	return Done
}

func (i *Ingestor) delta(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, d *agentv1.StateDelta, attempt int) Outcome {
	dec, err := i.Store.ApplyDelta(ctx, id, mode, d)
	if err != nil {
		if out := i.storeError(ctx, id, "delta", err); out == Drop || attempt < i.maxStoreRetries() {
			return out
		}
		i.log().WarnContext(ctx, "giving up on agent delta after repeated failures", "agent", store.AgentKey(id))
		return Drop
	}
	if dec == state.DeltaApply && i.Changed != nil {
		i.Changed(ctx, id)
	}
	if dec != state.DeltaGap {
		return Done
	}
	maxRetries := i.MaxGapRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	if attempt < maxRetries {
		return Retry // the missing delta may still be in flight
	}
	if res := i.request(ctx, id, mode, agentv1.ResyncRequest_REASON_GENERATION_GAP); res.Staging && attempt < i.maxStoreRetries() {
		return Retry // a snapshot is arriving: this delta probably follows on from it
	}
	return Done
}

// storeError: unstorable data is dropped (resending won't fix it); anything
// else is retried.
func (i *Ingestor) storeError(ctx context.Context, id *agentv1.Identity, what string, err error) Outcome {
	if errors.Is(err, store.ErrInvalidResource) {
		i.log().WarnContext(ctx, "dropping agent data that can't be stored", "agent", store.AgentKey(id), "frame", what, "err", err)
		return Drop
	}
	i.log().WarnContext(ctx, "storing agent state failed; will retry", "agent", store.AgentKey(id), "frame", what, "err", err)
	return Retry
}

// request records a resync (rate-limited) and sends it if recorded.
func (i *Ingestor) request(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, reason agentv1.ResyncRequest_Reason) store.ResyncResult {
	res, err := i.Store.RequestResync(ctx, id, mode, reason)
	if err != nil {
		i.log().WarnContext(ctx, "recording resync request failed", "agent", store.AgentKey(id), "err", err)
		return res
	}
	if res.Recorded {
		i.send(ctx, id, reason, res.HubGeneration)
	}
	return res
}

func (i *Ingestor) send(ctx context.Context, id *agentv1.Identity, reason agentv1.ResyncRequest_Reason, hubGen uint64) {
	if i.Resync == nil {
		return
	}
	i.log().InfoContext(ctx, "asking agent for a full snapshot", "agent", store.AgentKey(id), "reason", reason.String())
	if err := i.Resync(ctx, id, &agentv1.ResyncRequest{Reason: reason, HubGeneration: hubGen}); err != nil {
		// Not fatal: the next heartbeat checks again once the rate limit allows.
		i.log().InfoContext(ctx, "resync request not delivered", "agent", store.AgentKey(id), "err", err)
	}
}
