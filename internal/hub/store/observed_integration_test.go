//go:build integration

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/state"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func migratedObserved(t *testing.T) (*Observed, *clock) {
	t.Helper()
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Migrate(context.Background(), pool, migs); err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	return &Observed{Pool: pool, Now: c.now}, c
}

var (
	node    = &agentv1.Identity{Fleet: "retail", Site: "store-1", Node: "pos-1"}
	cluster = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge"}
	nodeM   = agentv1.AgentMode_AGENT_MODE_NODE
)

func pod(name, rv string) *agentv1.Resource {
	return &agentv1.Resource{
		Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "shop", Name: name},
		ResourceVersion: rv, Json: fmt.Appendf(nil, `{"name":%q,"rv":%q}`, name, rv),
	}
}

func snapshot(id string, gen uint64, chunkSize int, rs ...*agentv1.Resource) []*agentv1.StateSnapshot {
	n := (len(rs) + chunkSize - 1) / chunkSize
	if n == 0 {
		n = 1
	}
	out := make([]*agentv1.StateSnapshot, n)
	for i := range n {
		end := min(len(rs), (i+1)*chunkSize)
		out[i] = &agentv1.StateSnapshot{SnapshotId: id, Generation: gen, ChunkIndex: uint32(i), ChunkCount: uint32(n), Resources: rs[i*chunkSize : end]}
	}
	h := protocol.HashOf(rs)
	out[n-1].StateHash = h.Bytes()
	return out
}

func upsert(r *agentv1.Resource) *agentv1.Change {
	return &agentv1.Change{Op: agentv1.Change_OP_UPSERT, Resource: r}
}

func del(r *agentv1.Resource) *agentv1.Change {
	return &agentv1.Change{Op: agentv1.Change_OP_DELETE, Resource: &agentv1.Resource{Key: r.GetKey(), ResourceVersion: r.GetResourceVersion()}}
}

// must returns v, failing the test (by panicking) on err. Go can't pass a
// two-value call alongside t, hence no *testing.T.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// checkState asserts the stored resources and that the stored hash matches them.
func checkState(t *testing.T, o *Observed, id *agentv1.Identity, gen uint64, want ...*agentv1.Resource) {
	t.Helper()
	ctx := context.Background()
	a := must(o.Agent(ctx, id))
	got := must(o.Resources(ctx, id))
	if !a.Known || a.Generation != gen {
		t.Fatalf("agent state: known=%v gen=%d, want gen %d", a.Known, a.Generation, gen)
	}
	if len(got) != len(want) {
		t.Fatalf("%d resources, want %d", len(got), len(want))
	}
	if a.Hash != protocol.HashOf(want) || protocol.HashOf(got) != a.Hash {
		t.Fatal("stored hash doesn't match the stored resources")
	}
}

func TestObservedSnapshotsAndDeltas(t *testing.T) {
	o, clk := migratedObserved(t)
	ctx := context.Background()
	a, b, c := pod("a", "1"), pod("b", "1"), pod("c", "1")

	// A delta before any snapshot is a gap.
	if d := must(o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{BaseGeneration: 0, Generation: 1, Changes: []*agentv1.Change{upsert(a)}})); d != state.DeltaGap {
		t.Fatalf("delta before snapshot: %v", d)
	}

	// A chunked snapshot applies only when complete, in any chunk order.
	chunks := snapshot("s1", 3, 2, a, b, c)
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, chunks[1])); r != SnapshotPending {
		t.Fatalf("first chunk: %v", r)
	}
	if _, err := o.Agent(ctx, node); err != nil {
		t.Fatal(err) // row exists (seen), but not known yet
	}
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, chunks[0])); r != SnapshotApplied {
		t.Fatalf("last chunk: %v", r)
	}
	checkState(t, o, node, 3, a, b, c)
	if n := must(o.HistoryCount(ctx, node)); n != 3 {
		t.Fatalf("history after first snapshot: %d", n)
	}
	// The same snapshot again is a duplicate.
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, chunks[0])); r != SnapshotDuplicate {
		t.Fatalf("re-sent snapshot: %v", r)
	}

	// Deltas: apply, duplicate, gap.
	b2 := pod("b", "2")
	d4 := &agentv1.StateDelta{BaseGeneration: 3, Generation: 4, Changes: []*agentv1.Change{upsert(b2), del(c)}}
	if d := must(o.ApplyDelta(ctx, node, nodeM, d4)); d != state.DeltaApply {
		t.Fatalf("delta 4: %v", d)
	}
	checkState(t, o, node, 4, a, b2)
	if d := must(o.ApplyDelta(ctx, node, nodeM, d4)); d != state.DeltaDuplicate {
		t.Fatalf("delta 4 again: %v", d)
	}
	d6 := &agentv1.StateDelta{BaseGeneration: 5, Generation: 6, Changes: []*agentv1.Change{upsert(pod("d", "1"))}}
	if d := must(o.ApplyDelta(ctx, node, nodeM, d6)); d != state.DeltaGap {
		t.Fatalf("delta 6 before 5: %v", d)
	}
	checkState(t, o, node, 4, a, b2) // unchanged
	// Deleting something already gone, and an unknown op, change nothing.
	d5 := &agentv1.StateDelta{BaseGeneration: 4, Generation: 5, Changes: []*agentv1.Change{del(c), {Op: 99, Resource: a}}}
	if d := must(o.ApplyDelta(ctx, node, nodeM, d5)); d != state.DeltaApply {
		t.Fatalf("delta 5: %v", d)
	}
	checkState(t, o, node, 5, a, b2)
	if n := must(o.HistoryCount(ctx, node)); n != 5 { // +upsert b, +delete c
		t.Fatalf("history after deltas: %d", n)
	}

	// The agent restarts from generation 1: a new snapshot wins; history
	// records only real changes (c back, b back to rv 1; a unchanged).
	clk.add(time.Minute)
	for _, ch := range snapshot("s2", 1, 10, a, b, c) {
		if r := must(o.AddSnapshotChunk(ctx, node, nodeM, ch)); r != SnapshotApplied {
			t.Fatalf("restart snapshot: %v", r)
		}
	}
	checkState(t, o, node, 1, a, b, c)
	if n := must(o.HistoryCount(ctx, node)); n != 7 {
		t.Fatalf("history after restart snapshot: %d", n)
	}
	st := must(o.Agent(ctx, node))
	if !st.LastFullSync.Equal(clk.now()) || st.SnapshotID != "s2" || st.Mode != nodeM {
		t.Fatalf("summary: %+v", st)
	}

	// A snapshot whose resources don't match its hash is discarded.
	bad := snapshot("s3", 2, 10, a)
	bad[0].StateHash = protocol.HashOf([]*agentv1.Resource{b}).Bytes()
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, bad[0])); r != SnapshotCorrupt {
		t.Fatalf("corrupt snapshot: %v", r)
	}
	checkState(t, o, node, 1, a, b, c)

	// A body that isn't JSON refuses the whole delta.
	junk := pod("e", "1")
	junk.Json = []byte("not json")
	_, err := o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{BaseGeneration: 1, Generation: 2, Changes: []*agentv1.Change{upsert(pod("f", "1")), upsert(junk)}})
	if !errors.Is(err, ErrInvalidResource) {
		t.Fatalf("invalid JSON: %v", err)
	}
	checkState(t, o, node, 1, a, b, c)
	if _, err = o.Agent(ctx, &agentv1.Identity{Fleet: "x", Site: "y", Node: "z"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown agent: %v", err)
	}
}

func TestObservedHeartbeatsAndResync(t *testing.T) {
	o, clk := migratedObserved(t)
	ctx := context.Background()
	cm := agentv1.AgentMode_AGENT_MODE_CLUSTER
	hb := func(gen uint64, rs ...*agentv1.Resource) *agentv1.Heartbeat {
		h := protocol.HashOf(rs)
		return &agentv1.Heartbeat{Generation: gen, StateHash: h.Bytes()}
	}
	a := pod("a", "1")

	// No state yet: ask for a snapshot, once per interval.
	v := must(o.Heartbeat(ctx, cluster, cm, hb(1, a)))
	if !v.Resync || v.Reason != agentv1.ResyncRequest_REASON_HUB_RESTART {
		t.Fatalf("first heartbeat: %+v", v)
	}
	clk.add(time.Minute)
	if v = must(o.Heartbeat(ctx, cluster, cm, hb(1, a))); v.Resync {
		t.Fatal("asked again within the interval")
	}
	st := must(o.Agent(ctx, cluster))
	if !st.LastSeen.Equal(clk.now()) || st.ResyncReason != "REASON_HUB_RESTART" || st.Mode != cm {
		t.Fatalf("summary: %+v", st)
	}

	// The snapshot arrives: in step, and the request is cleared.
	for _, ch := range snapshot("s1", 1, 10, a) {
		must(o.AddSnapshotChunk(ctx, cluster, cm, ch))
	}
	if v = must(o.Heartbeat(ctx, cluster, cm, hb(1, a))); v.Resync {
		t.Fatalf("in-step heartbeat: %+v", v)
	}
	if st = must(o.Agent(ctx, cluster)); !st.ResyncRequestedAt.IsZero() {
		t.Fatal("resync request not cleared by the snapshot")
	}

	// Ahead: wait out the grace period, then resync.
	if v = must(o.Heartbeat(ctx, cluster, cm, hb(3, a))); v.Resync {
		t.Fatal("resync before the grace period")
	}
	clk.add(2 * time.Minute)
	if v = must(o.Heartbeat(ctx, cluster, cm, hb(3, a))); !v.Resync || v.Reason != agentv1.ResyncRequest_REASON_GENERATION_GAP {
		t.Fatalf("behind too long: %+v", v)
	}

	// RequestResync shares the same rate limit.
	if r := must(o.RequestResync(ctx, cluster, cm, agentv1.ResyncRequest_REASON_GENERATION_GAP)); r.Recorded {
		t.Fatal("resync recorded twice within the interval")
	}
	clk.add(10 * time.Minute)
	if r := must(o.RequestResync(ctx, cluster, cm, agentv1.ResyncRequest_REASON_OPERATOR_REQUEST)); !r.Recorded || r.HubGeneration != 1 {
		t.Fatalf("resync after the interval: %+v", r)
	}

	// While a snapshot is being staged, the hub doesn't ask for another.
	clk.add(10 * time.Minute)
	must(o.AddSnapshotChunk(ctx, cluster, cm, &agentv1.StateSnapshot{SnapshotId: "staging", ChunkIndex: 0, ChunkCount: 2}))
	if v = must(o.Heartbeat(ctx, cluster, cm, hb(9, a))); v.Resync {
		t.Fatal("resync asked for while a snapshot is being staged")
	}
	if r := must(o.RequestResync(ctx, cluster, cm, agentv1.ResyncRequest_REASON_GENERATION_GAP)); r.Recorded || !r.Staging {
		t.Fatalf("resync while a snapshot is being staged: %+v", r)
	}
	clk.add(3 * time.Minute) // the staged snapshot is stale now
	if r := must(o.RequestResync(ctx, cluster, cm, agentv1.ResyncRequest_REASON_GENERATION_GAP)); !r.Recorded || r.Staging {
		t.Fatalf("resync although the staged snapshot is stale: %+v", r)
	}

	// Staleness.
	if n := must(o.StaleAgents(ctx, clk.now().Add(-time.Minute))); n != 1 {
		t.Fatalf("stale agents: %d", n)
	}
	if n := must(o.StaleAgents(ctx, clk.now().Add(-time.Hour))); n != 0 {
		t.Fatalf("stale agents within the hour: %d", n)
	}
}

// TestObservedHeartbeatOvertakenByDelta is #149: ingest workers apply an
// agent's frames out of order, so a heartbeat sent just before a delta can
// be handled after it. That stale heartbeat must not cost a resync.
func TestObservedHeartbeatOvertakenByDelta(t *testing.T) {
	o, clk := migratedObserved(t)
	ctx := context.Background()
	a, b := pod("a", "1"), pod("b", "1")
	hb := func(gen uint64, rs ...*agentv1.Resource) *agentv1.Heartbeat {
		h := protocol.HashOf(rs)
		return &agentv1.Heartbeat{Generation: gen, StateHash: h.Bytes()}
	}
	for _, ch := range snapshot("s1", 1, 10, a) {
		must(o.AddSnapshotChunk(ctx, node, nodeM, ch))
	}
	synced := must(o.Agent(ctx, node)).LastFullSync

	// The agent sends heartbeat(1), then delta 1->2; the delta is applied first.
	if dec := must(o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{
		BaseGeneration: 1, Generation: 2, Changes: []*agentv1.Change{upsert(b)},
	})); dec != state.DeltaApply {
		t.Fatalf("delta: %v", dec)
	}
	clk.add(time.Second)
	if v := must(o.Heartbeat(ctx, node, nodeM, hb(1, a))); v.Resync {
		t.Fatalf("stale heartbeat asked for a resync: %+v", v)
	}
	if st := must(o.Agent(ctx, node)); !st.ResyncRequestedAt.IsZero() || !st.LastFullSync.Equal(synced) {
		t.Fatalf("stale heartbeat recorded a resync: %+v", st)
	}

	// The next heartbeat is in step: the wait ends.
	clk.add(time.Second)
	if v := must(o.Heartbeat(ctx, node, nodeM, hb(2, a, b))); v.Resync || !v.BehindSince.IsZero() {
		t.Fatalf("in-step heartbeat: %+v", v)
	}

	// An agent that really stays behind is resynced after the grace period.
	if v := must(o.Heartbeat(ctx, node, nodeM, hb(1, a))); v.Resync {
		t.Fatalf("resync before the grace period: %+v", v)
	}
	clk.add(2 * time.Minute)
	if v := must(o.Heartbeat(ctx, node, nodeM, hb(1, a))); !v.Resync || v.Reason != agentv1.ResyncRequest_REASON_GENERATION_GAP {
		t.Fatalf("behind past the grace period: %+v", v)
	}
	checkState(t, o, node, 2, a, b)
}

func TestObservedConcurrentDeltasForOneAgent(t *testing.T) {
	o, _ := migratedObserved(t)
	ctx := context.Background()
	for _, ch := range snapshot("s", 0, 10) {
		must(o.AddSnapshotChunk(ctx, node, nodeM, ch))
	}
	// Deltas 1..20 delivered concurrently and repeatedly: each applies exactly
	// once, in order, thanks to the row lock plus generation checks.
	var deltas []*agentv1.StateDelta
	var want []*agentv1.Resource
	for g := uint64(1); g <= 20; g++ {
		r := pod(fmt.Sprintf("p%02d", g), "1")
		want = append(want, r)
		deltas = append(deltas, &agentv1.StateDelta{BaseGeneration: g - 1, Generation: g, Changes: []*agentv1.Change{upsert(r)}})
	}
	for range 30 { // keep redelivering until everything applied
		var wg sync.WaitGroup
		for _, d := range deltas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := o.ApplyDelta(ctx, node, nodeM, d); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if a := must(o.Agent(ctx, node)); a.Generation == 20 {
			break
		}
	}
	checkState(t, o, node, 20, want...)
	if n := must(o.HistoryCount(ctx, node)); n != 20 {
		t.Fatalf("history: %d entries, want 20 (each delta once)", n)
	}
}

func TestObservedHistoryPartitionsAndSweep(t *testing.T) {
	o, clk := migratedObserved(t)
	ctx := context.Background()
	if err := o.EnsureHistoryPartitions(ctx, clk.now(), 2); err != nil {
		t.Fatal(err)
	}
	if err := o.EnsureHistoryPartitions(ctx, clk.now(), 2); err != nil { // idempotent
		t.Fatal(err)
	}
	for _, ch := range snapshot("s", 1, 10, pod("a", "1")) {
		must(o.AddSnapshotChunk(ctx, node, nodeM, ch))
	}
	var inDefault int
	if err := o.Pool.QueryRow(ctx, `SELECT count(*) FROM observed_history_default`).Scan(&inDefault); err != nil || inDefault != 0 {
		t.Fatalf("history landed in the default partition: %d %v", inDefault, err)
	}
	// Retention: cutting off at the start of January drops Nov and Dec 2026.
	dropped := must(o.DropHistoryBefore(ctx, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
	if len(dropped) != 2 || dropped[0] == dropped[1] {
		t.Fatalf("dropped %v", dropped)
	}
	if n := must(o.HistoryCount(ctx, node)); n != 0 {
		t.Fatalf("history after retention: %d", n)
	}
	// An abandoned snapshot's chunks are swept.
	must(o.AddSnapshotChunk(ctx, node, nodeM, snapshot("half", 2, 1, pod("a", "1"), pod("b", "1"))[0]))
	if n := must(o.SweepChunks(ctx, clk.now().Add(time.Second))); n != 1 {
		t.Fatalf("swept %d chunks", n)
	}
}

// Findings from the #65 review, each as a regression test.
func TestObservedReviewFindings(t *testing.T) {
	o, _ := migratedObserved(t)
	ctx := context.Background()
	file := func(ns, name, rv string) *agentv1.Resource {
		return &agentv1.Resource{
			Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_OS, Kind: "File", Namespace: ns, Name: name},
			ResourceVersion: rv, Json: []byte(`{}`),
		}
	}

	// Keys with "/" in names don't collide: both are kept, and deleting one
	// leaves the other, with the hash still matching the rows.
	ab, aSlashB := file("a", "b", "1"), file("", "a/b", "1")
	for _, ch := range snapshot("s1", 1, 10, ab, aSlashB) {
		if r := must(o.AddSnapshotChunk(ctx, node, nodeM, ch)); r != SnapshotApplied {
			t.Fatalf("snapshot with path-like names: %v", r)
		}
	}
	checkState(t, o, node, 1, ab, aSlashB)
	must(o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{BaseGeneration: 1, Generation: 2, Changes: []*agentv1.Change{del(ab)}}))
	checkState(t, o, node, 2, aSlashB)

	// A snapshot with the same key twice is corrupt (its hash would cancel).
	x := pod("x", "1")
	dup := snapshot("s2", 3, 10, x, x)
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, dup[0])); r != SnapshotCorrupt {
		t.Fatalf("duplicate keys: %v", r)
	}
	checkState(t, o, node, 2, aSlashB)

	// A redelivered older snapshot doesn't roll back newer state.
	a, b := pod("a", "1"), pod("b", "1")
	older := snapshot("s3", 3, 10, a)
	newer := snapshot("s4", 4, 10, a, b)
	must(o.AddSnapshotChunk(ctx, node, nodeM, older[0]))
	must(o.AddSnapshotChunk(ctx, node, nodeM, newer[0]))
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, older[0])); r != SnapshotDuplicate {
		t.Fatalf("redelivered older snapshot: %v", r)
	}
	checkState(t, o, node, 4, a, b)

	// Chunk limits: an absurd chunk count, and a count that changes within a
	// snapshot, are corrupt; a newer snapshot replaces one still in flight.
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, &agentv1.StateSnapshot{SnapshotId: "huge", ChunkCount: MaxSnapshotChunks + 1})); r != SnapshotCorrupt {
		t.Fatalf("huge chunk count: %v", r)
	}
	must(o.AddSnapshotChunk(ctx, node, nodeM, &agentv1.StateSnapshot{SnapshotId: "s5", ChunkIndex: 0, ChunkCount: 3}))
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, &agentv1.StateSnapshot{SnapshotId: "s5", ChunkIndex: 1, ChunkCount: 2})); r != SnapshotCorrupt {
		t.Fatalf("changing chunk count: %v", r)
	}
	must(o.AddSnapshotChunk(ctx, node, nodeM, &agentv1.StateSnapshot{SnapshotId: "s6", ChunkIndex: 0, ChunkCount: 2}))
	two := snapshot("s7", 5, 1, a, b)
	must(o.AddSnapshotChunk(ctx, node, nodeM, two[0]))
	var staged int
	if err := o.Pool.QueryRow(ctx, `SELECT count(*) FROM snapshot_chunks WHERE agent_id = $1`, AgentKey(node)).Scan(&staged); err != nil || staged != 1 {
		t.Fatalf("staged chunks: %d %v (older in-flight snapshot should be dropped)", staged, err)
	}
	if r := must(o.AddSnapshotChunk(ctx, node, nodeM, two[1])); r != SnapshotApplied {
		t.Fatalf("snapshot after the in-flight one was replaced: %v", r)
	}
	checkState(t, o, node, 5, a, b)

	// Valid JSON that Postgres refuses: a delta is refused as invalid; a
	// snapshot is corrupt, changes nothing, and leaves no chunks behind.
	nul := pod("nul", "1")
	nul.Json = []byte(`{"v":"\u0000"}`)
	if _, err := o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{BaseGeneration: 5, Generation: 6, Changes: []*agentv1.Change{upsert(nul)}}); !errors.Is(err, ErrInvalidResource) {
		t.Fatalf(`delta with "\u0000": %v`, err)
	}
	for _, ch := range snapshot("s8", 6, 10, a, nul) {
		if r := must(o.AddSnapshotChunk(ctx, node, nodeM, ch)); r != SnapshotCorrupt {
			t.Fatalf(`snapshot with "\u0000": %v`, r)
		}
	}
	checkState(t, o, node, 5, a, b)
	if err := o.Pool.QueryRow(ctx, `SELECT count(*) FROM snapshot_chunks`).Scan(&staged); err != nil || staged != 0 {
		t.Fatalf("chunks left after a refused snapshot: %d %v", staged, err)
	}
	// NUL in a key is refused before reaching Postgres.
	badKey := pod("a\x00b", "1")
	if _, err := o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{BaseGeneration: 5, Generation: 6, Changes: []*agentv1.Change{upsert(badKey)}}); !errors.Is(err, ErrInvalidResource) {
		t.Fatalf("NUL in key: %v", err)
	}
	// An out-of-range layer (proto enums are open) is refused, so it can't
	// alias another resource's row.
	alias := pod("a", "9")
	alias.Key.Layer = agentv1.Layer(65536 + int32(agentv1.Layer_LAYER_WORKLOADS))
	if _, err := o.ApplyDelta(ctx, node, nodeM, &agentv1.StateDelta{BaseGeneration: 5, Generation: 6, Changes: []*agentv1.Change{upsert(alias)}}); !errors.Is(err, ErrInvalidResource) {
		t.Fatalf("out-of-range layer: %v", err)
	}
	// A snapshot ID is required; the same state re-sent under a new ID (after
	// a hash-mismatch resync) applies.
	for _, badID := range []string{"", "bad\x00id", strings.Repeat("x", maxSnapshotID+1)} {
		if r := must(o.AddSnapshotChunk(ctx, node, nodeM, &agentv1.StateSnapshot{SnapshotId: badID, ChunkCount: 1})); r != SnapshotCorrupt {
			t.Fatalf("snapshot ID %q: %v", badID, r)
		}
	}
	if _, err := o.Pool.Exec(ctx, `UPDATE agent_state SET state_hash = $2 WHERE agent_id = $1`, AgentKey(node), make([]byte, 32)); err != nil {
		t.Fatal(err) // the hub's copy diverges
	}
	for _, ch := range snapshot("s9", 5, 10, a, b) {
		if r := must(o.AddSnapshotChunk(ctx, node, nodeM, ch)); r != SnapshotApplied {
			t.Fatalf("re-sent state under a new ID: %v", r)
		}
	}
	checkState(t, o, node, 5, a, b)
	// An invalid identity is refused.
	if _, err := o.Heartbeat(ctx, &agentv1.Identity{Fleet: "Bad/Fleet", Site: "s", Node: "n"}, nodeM, &agentv1.Heartbeat{}); err == nil {
		t.Fatal("invalid identity accepted")
	}

	// History rows that landed in the default partition (creation fell
	// behind) are moved when the month's partition is created.
	if _, err := o.Pool.Exec(ctx, `INSERT INTO observed_history (agent_id, recorded_at, generation, op, layer, api_version, kind, namespace, name, resource_version)
		VALUES ('x', '2027-02-10T00:00:00Z', 1, 'delete', 1, '', 'Pod', '', 'p', '1')`); err != nil {
		t.Fatal(err)
	}

	if err := o.EnsureHistoryPartitions(ctx, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), 1); err != nil {
		t.Fatalf("partitions with rows in the default partition: %v", err)
	}
	var inDefault, inFeb int
	if err := o.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM observed_history_default WHERE recorded_at >= '2027-02-01'), (SELECT count(*) FROM observed_history_y2027m02)`).Scan(&inDefault, &inFeb); err != nil {
		t.Fatal(err)
	}
	if inDefault != 0 || inFeb != 1 {
		t.Fatalf("rows not moved out of the default partition: default=%d feb=%d", inDefault, inFeb)
	}
}
