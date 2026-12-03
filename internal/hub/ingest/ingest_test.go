package ingest

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/state"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// fakeStore returns canned results and records resync requests.
type fakeStore struct {
	delta     state.DeltaDecision
	snap      store.SnapshotResult
	verdict   state.HeartbeatVerdict
	err       error
	allow     bool // RequestResync result
	staging   bool
	requested []agentv1.ResyncRequest_Reason
}

func (f *fakeStore) ApplyDelta(context.Context, *agentv1.Identity, agentv1.AgentMode, *agentv1.StateDelta) (state.DeltaDecision, error) {
	return f.delta, f.err
}

func (f *fakeStore) AddSnapshotChunk(context.Context, *agentv1.Identity, agentv1.AgentMode, *agentv1.StateSnapshot) (store.SnapshotResult, error) {
	return f.snap, f.err
}

func (f *fakeStore) Heartbeat(context.Context, *agentv1.Identity, agentv1.AgentMode, *agentv1.Heartbeat) (state.HeartbeatVerdict, error) {
	return f.verdict, f.err
}

func (f *fakeStore) RequestResync(_ context.Context, _ *agentv1.Identity, _ agentv1.AgentMode, r agentv1.ResyncRequest_Reason) (store.ResyncResult, error) {
	f.requested = append(f.requested, r)
	return store.ResyncResult{Recorded: f.allow, Staging: f.staging, HubGeneration: 41}, nil
}

var id = &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}

func frame(body any) *agentv1.Frame {
	f := &agentv1.Frame{}
	switch b := body.(type) {
	case *agentv1.StateDelta:
		f.Body = &agentv1.Frame_Delta{Delta: b}
	case *agentv1.StateSnapshot:
		f.Body = &agentv1.Frame_Snapshot{Snapshot: b}
	case *agentv1.Heartbeat:
		f.Body = &agentv1.Frame_Heartbeat{Heartbeat: b}
	case *agentv1.Ack:
		f.Body = &agentv1.Frame_Ack{Ack: b}
	}
	return f
}

func TestHandle(t *testing.T) {
	t.Parallel()
	gap := agentv1.ResyncRequest_REASON_GENERATION_GAP
	mismatch := agentv1.ResyncRequest_REASON_HASH_MISMATCH
	tests := []struct {
		name      string
		store     fakeStore
		frame     *agentv1.Frame
		attempt   int
		want      Outcome
		requested []agentv1.ResyncRequest_Reason
		sent      []agentv1.ResyncRequest_Reason
		changed   bool
	}{
		{"delta applied", fakeStore{delta: state.DeltaApply}, frame(&agentv1.StateDelta{}), 1, Done, nil, nil, true},
		{"delta duplicate", fakeStore{delta: state.DeltaDuplicate}, frame(&agentv1.StateDelta{}), 1, Done, nil, nil, false},
		{"delta gap: retry", fakeStore{delta: state.DeltaGap}, frame(&agentv1.StateDelta{}), 2, Retry, nil, nil, false},
		{"delta gap persists: resync", fakeStore{delta: state.DeltaGap, allow: true}, frame(&agentv1.StateDelta{}), 3, Done, []agentv1.ResyncRequest_Reason{gap}, []agentv1.ResyncRequest_Reason{gap}, false},
		{"delta gap, resync rate-limited", fakeStore{delta: state.DeltaGap}, frame(&agentv1.StateDelta{}), 3, Done, []agentv1.ResyncRequest_Reason{gap}, nil, false},
		{"delta gap while a snapshot arrives: keep it", fakeStore{delta: state.DeltaGap, staging: true}, frame(&agentv1.StateDelta{}), 3, Retry, []agentv1.ResyncRequest_Reason{gap}, nil, false},
		{"snapshot applied", fakeStore{snap: store.SnapshotApplied}, frame(&agentv1.StateSnapshot{}), 1, Done, nil, nil, true},
		{"snapshot corrupt: ask again", fakeStore{snap: store.SnapshotCorrupt, allow: true}, frame(&agentv1.StateSnapshot{}), 1, Done, []agentv1.ResyncRequest_Reason{mismatch}, []agentv1.ResyncRequest_Reason{mismatch}, false},
		{"heartbeat in step", fakeStore{}, frame(&agentv1.Heartbeat{}), 1, Done, nil, nil, false},
		{"heartbeat wants resync", fakeStore{verdict: state.HeartbeatVerdict{Resync: true, Reason: mismatch}}, frame(&agentv1.Heartbeat{}), 1, Done, nil, []agentv1.ResyncRequest_Reason{mismatch}, false},
		{"unstorable data: drop", fakeStore{err: store.ErrInvalidResource}, frame(&agentv1.StateDelta{}), 1, Drop, nil, nil, false},
		{"store down: retry", fakeStore{err: errors.New("connection refused")}, frame(&agentv1.Heartbeat{}), 1, Retry, nil, nil, false},
		{"snapshot, store down: retry", fakeStore{err: errors.New("connection refused")}, frame(&agentv1.StateSnapshot{}), 1, Retry, nil, nil, false},
		{"other frame: ignored", fakeStore{}, frame(&agentv1.Ack{}), 1, Done, nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := tt.store
			var (
				sent    []agentv1.ResyncRequest_Reason
				changed bool
			)
			i := &Ingestor{Store: &s, Frames: NewFramesCounter(), Changed: func(context.Context, *agentv1.Identity) { changed = true }, Resync: func(_ context.Context, _ *agentv1.Identity, r *agentv1.ResyncRequest) error {
				sent = append(sent, r.GetReason())
				return errors.New("agent not connected") // delivery failures are not fatal
			}}
			if got := i.Handle(context.Background(), id, agentv1.AgentMode_AGENT_MODE_NODE, tt.frame, tt.attempt); got != tt.want {
				t.Fatalf("outcome %v, want %v", got, tt.want)
			}
			if len(s.requested) != len(tt.requested) || len(sent) != len(tt.sent) {
				t.Fatalf("requested %v (want %v), sent %v (want %v)", s.requested, tt.requested, sent, tt.sent)
			}
			if changed != tt.changed {
				t.Errorf("Changed called: %v, want %v", changed, tt.changed)
			}
			metrics := make(chan prometheus.Metric, 4)
			i.Frames.Collect(metrics)
			if len(metrics) != 1 {
				t.Fatal("frame not counted")
			}
		})
	}
	// The hub's own generation goes into the request, not the agent's.
	var got *agentv1.ResyncRequest
	gen := &Ingestor{Store: &fakeStore{verdict: state.HeartbeatVerdict{Resync: true, HubGeneration: 7}}, Resync: func(_ context.Context, _ *agentv1.Identity, r *agentv1.ResyncRequest) error {
		got = r
		return nil
	}}
	gen.Handle(context.Background(), id, agentv1.AgentMode_AGENT_MODE_NODE, frame(&agentv1.Heartbeat{Generation: 99}), 1)
	if got.GetHubGeneration() != 7 {
		t.Fatalf("hub generation %d, want 7", got.GetHubGeneration())
	}
	gen.Store = &fakeStore{delta: state.DeltaGap, allow: true}
	gen.Handle(context.Background(), id, agentv1.AgentMode_AGENT_MODE_NODE, frame(&agentv1.StateDelta{BaseGeneration: 50}), 3)
	if got.GetHubGeneration() != 41 {
		t.Fatalf("hub generation after a gap %d, want 41", got.GetHubGeneration())
	}
	// A frame that keeps failing is dropped after MaxStoreRetries.
	failing := &Ingestor{Store: &fakeStore{err: errors.New("deadlock detected")}, MaxStoreRetries: 5}
	for _, f := range []*agentv1.Frame{frame(&agentv1.Heartbeat{}), frame(&agentv1.StateDelta{})} {
		if o := failing.Handle(context.Background(), id, agentv1.AgentMode_AGENT_MODE_NODE, f, 4); o != Retry {
			t.Fatalf("attempt 4: %v", o)
		}
		if o := failing.Handle(context.Background(), id, agentv1.AgentMode_AGENT_MODE_NODE, f, 5); o != Drop {
			t.Fatalf("attempt 5: %v", o)
		}
	}

	// No resyncer and no counter: still fine.
	i := &Ingestor{Store: &fakeStore{verdict: state.HeartbeatVerdict{Resync: true}}}
	if i.Handle(context.Background(), id, agentv1.AgentMode_AGENT_MODE_NODE, frame(&agentv1.Heartbeat{}), 1) != Done {
		t.Fatal("heartbeat without a resyncer")
	}
	for o, s := range map[Outcome]string{Done: "done", Retry: "retry", Drop: "drop", Outcome(9): "unknown"} {
		if o.String() != s {
			t.Errorf("%d: %q", o, o.String())
		}
	}
}
