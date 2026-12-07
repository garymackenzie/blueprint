//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus/natstest"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// TestDriftEngine: a rendered target gets a report from the sweep at
// start, and an agent's new state changes it within seconds, on a hub with
// NATS and on one without (ADR-0026).
func TestDriftEngine(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	natsURL := os.Getenv("BP_TEST_NATS_URL")
	for _, withNATS := range []bool{false, true} {
		t.Run(fmt.Sprintf("nats=%v", withNATS), func(t *testing.T) {
			if withNATS && natsURL == "" {
				t.Skip("BP_TEST_NATS_URL not set")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pool, err := pgxpool.New(ctx, dbURL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			migs, err := store.Migrations()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.Migrate(ctx, pool, migs); err != nil {
				t.Fatal(err)
			}
			log, err := logging.New(os.Stderr, "warn", "text")
			if err != nil {
				t.Fatal(err)
			}
			var bus *natsbus.Bus
			if withNATS {
				if bus, err = natsbus.Connect(ctx, natsURL, "it-drift", log, natsbus.Namespace(natstest.Namespace(t, natsURL, "dr"))); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(bus.Close)
			}

			fleet := fmt.Sprintf("dr%d", time.Now().UnixNano())
			id := render.TargetID{Fleet: fleet, Site: "s1", Cluster: "main"}
			putGoldenRender(ctx, t, pool, id)

			observed := &store.Observed{Pool: pool}
			eng, err := newDrift(ctx, config.Drift{Workers: 2, MinInterval: 200 * time.Millisecond, HistoryMonths: 3},
				pool, observed, time.Minute, bus, prometheus.NewRegistry(), log)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(eng.close)
			done := make(chan error, 1)
			go func() { done <- eng.run(ctx) }()

			reports := &store.DriftReports{Pool: pool}
			first := waitReport(ctx, t, reports, id, "")
			if first.Status != drift.StatusOK || len(first.Report.Agents) != 0 {
				t.Fatalf("first report: %+v", first)
			}

			// The cluster's node agent reports its OS: ingest's hook marks it.
			agent := &agentv1.Identity{Fleet: fleet, Site: "s1", Cluster: "main", Node: "n1"}
			rs := []*agentv1.Resource{{
				Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_OS, ApiVersion: "node.blueprint.dev/v1alpha1", Kind: "OSRelease", Name: "os"},
				ResourceVersion: "1", Json: []byte(`{"release":{"id":"sles","versionId":"16.0"}}`),
			}}
			h := protocol.HashOf(rs)
			snap := &agentv1.StateSnapshot{SnapshotId: "s1", Generation: 1, ChunkIndex: 0, ChunkCount: 1, Resources: rs, StateHash: h.Bytes()}
			if res, err := observed.AddSnapshotChunk(ctx, agent, agentv1.AgentMode_AGENT_MODE_NODE, snap); err != nil || res != store.SnapshotApplied {
				t.Fatalf("snapshot: %v, %v", res, err)
			}
			eng.agentChanged(ctx, agent)
			second := waitReport(ctx, t, reports, id, first.Digest)
			if len(second.Report.Agents) != 1 {
				t.Errorf("second report's agents: %+v", second.Report.Agents)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("run: %v", err)
			}
		})
	}
}

func putGoldenRender(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id render.TargetID) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "render", "testdata", "golden", "retail-europe-rke2-cluster.json"))
	if err != nil {
		t.Fatal(err)
	}
	var res render.Result
	if err = json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	res.ID = id
	if _, err = (&store.Rendered{Pool: pool}).Put(ctx, id.Fleet, 1, []render.Result{res}, true); err != nil {
		t.Fatal(err)
	}
}

// waitReport waits for id's report to exist with a digest other than not.
func waitReport(ctx context.Context, t *testing.T, reports *store.DriftReports, id render.TargetID, not string) drift.Stored {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s, err := reports.Get(ctx, id)
		if err == nil && s.Digest != not {
			return s
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("no new drift report for %v", id)
	return drift.Stored{}
}
