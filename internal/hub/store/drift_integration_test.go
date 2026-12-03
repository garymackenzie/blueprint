//go:build integration

package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

func migratedDrift(t *testing.T) (*DriftReports, *Rendered) {
	t.Helper()
	r := migratedRendered(t)
	return &DriftReports{Pool: r.Pool}, r
}

var (
	driftT0     = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	inputA      = strings.Repeat("aa", 32)
	inputB      = strings.Repeat("bb", 32)
	renderedSum = strings.Repeat("cc", 32)
)

func driftReport(site string, drifted int) *drift.Report {
	r := drift.Invalid(render.TargetID{Fleet: "retail", Site: site}, 7, renderedSum)
	r.Layers = []drift.LayerSummary{{Layer: desired.LayerOS, InSync: 3, Drifted: drifted, Unknown: 1}}
	for range drifted {
		r.Entries = append(r.Entries, drift.Entry{Layer: desired.LayerOS, State: drift.Drifted, Path: "spec.x"})
	}
	return r
}

func storedAt(r *drift.Report, input string, at time.Time) drift.Stored {
	return drift.Stored{Report: r, Status: drift.StatusOK, InputDigest: input, ComputedAt: at}
}

func TestDriftReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, _ := migratedDrift(t)
	id := render.TargetID{Fleet: "retail", Site: "s1"}

	if p, err := d.Previous(ctx, id); err != nil || p.Found {
		t.Fatalf("Previous before any run = %+v, %v", p, err)
	}
	if _, err := d.Get(ctx, id); !errors.Is(err, render.ErrNotFound) {
		t.Fatalf("Get before any run: %v", err)
	}

	// First report: changed, one history entry.
	changed, err := d.Put(ctx, storedAt(driftReport("s1", 1), inputA, driftT0))
	if err != nil || !changed {
		t.Fatalf("first Put = %v, %v", changed, err)
	}
	first, err := d.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(driftReport("s1", 1), first.Report); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
	if !first.ChangedAt.Equal(driftT0) || !first.ComputedAt.Equal(driftT0) || first.InputDigest != inputA {
		t.Errorf("stored = %+v", first)
	}

	// Same report from another input: not changed, changed_at kept.
	changed, err = d.Put(ctx, storedAt(driftReport("s1", 1), inputB, driftT0.Add(time.Minute)))
	if err != nil || changed {
		t.Fatalf("same Put = %v, %v", changed, err)
	}
	p, err := d.Previous(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	want := drift.Previous{
		Found: true, Status: drift.StatusOK, Engine: drift.EngineVersion, InputDigest: inputB,
		Digest: first.Digest, ComputedAt: driftT0.Add(time.Minute),
	}
	if diff := cmp.Diff(want, p); diff != "" {
		t.Errorf("Previous (-want +got):\n%s", diff)
	}
	if err = d.Touch(ctx, id, driftT0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(ctx, id)
	if err != nil || !got.ChangedAt.Equal(driftT0) || !got.ComputedAt.Equal(driftT0.Add(2*time.Minute)) {
		t.Fatalf("after Touch = %+v, %v", got, err)
	}

	// A different report: changed, a second history entry; then the target
	// stops rendering, which is a change of status too.
	if changed, err = d.Put(ctx, storedAt(driftReport("s1", 3), inputA, driftT0.Add(time.Hour))); err != nil || !changed {
		t.Fatalf("changed Put = %v, %v", changed, err)
	}
	invalid := drift.Stored{
		Report: drift.Invalid(id, 8, renderedSum), Status: drift.StatusDesiredInvalid,
		InputDigest: inputB, ComputedAt: driftT0.Add(2 * time.Hour),
	}
	if changed, err = d.Put(ctx, invalid); err != nil || !changed {
		t.Fatalf("invalid Put = %v, %v", changed, err)
	}

	hist, err := d.History(ctx, id, time.Time{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got3 []string
	for _, h := range hist {
		got3 = append(got3, string(h.Status)+"@"+h.RecordedAt.UTC().Format("15:04"))
	}
	if diff := cmp.Diff([]string{"desired-invalid@12:00", "ok@11:00", "ok@10:00"}, got3); diff != "" {
		t.Errorf("history (-want +got):\n%s", diff)
	}
	if hist[1].Layers[0].Drifted != 3 {
		t.Errorf("history layers = %+v", hist[1].Layers)
	}
	older, err := d.History(ctx, id, hist[1].RecordedAt, 10)
	if err != nil || len(older) != 1 || older[0].Digest != first.Digest {
		t.Fatalf("history before 11:00 = %+v, %v", older, err)
	}

	past, err := d.HistoryReport(ctx, id, first.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(driftReport("s1", 1), past.Report); diff != "" {
		t.Errorf("past report (-want +got):\n%s", diff)
	}
	for _, digest := range []string{inputA, "zz", ""} {
		if _, err = d.HistoryReport(ctx, id, digest); !errors.Is(err, render.ErrNotFound) {
			t.Errorf("HistoryReport(%q) = %v", digest, err)
		}
	}
}

func TestDriftReportsPutRejectsBadReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, _ := migratedDrift(t)
	noRender := driftReport("s1", 0)
	noRender.Render = ""
	for name, s := range map[string]drift.Stored{
		"no report":       {InputDigest: inputA, ComputedAt: driftT0},
		"no input digest": storedAt(driftReport("s1", 0), "", driftT0),
		"short input":     storedAt(driftReport("s1", 0), "aa", driftT0),
		"no render":       storedAt(noRender, inputA, driftT0),
	} {
		if _, err := d.Put(ctx, s); !errors.Is(err, ErrBadDrift) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Status is checked by the schema.
	s := storedAt(driftReport("s1", 0), inputA, driftT0)
	s.Status = "weird"
	if _, err := d.Put(ctx, s); err == nil {
		t.Error("an unknown status was stored")
	}
}

func TestDriftReportsDeleteGone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, r := migratedDrift(t)
	if _, err := r.Put(ctx, "retail", 1, []render.Result{okResult("kept", "", `{}`)}, true); err != nil {
		t.Fatal(err)
	}
	for _, site := range []string{"kept", "gone"} {
		if _, err := d.Put(ctx, storedAt(driftReport(site, 0), inputA, driftT0)); err != nil {
			t.Fatal(err)
		}
	}
	n, err := d.DeleteGone(ctx)
	if err != nil || n != 1 {
		t.Fatalf("DeleteGone = %d, %v", n, err)
	}
	if _, err = d.Get(ctx, render.TargetID{Fleet: "retail", Site: "gone"}); !errors.Is(err, render.ErrNotFound) {
		t.Errorf("gone: %v", err)
	}
	if _, err = d.Get(ctx, render.TargetID{Fleet: "retail", Site: "kept"}); err != nil {
		t.Errorf("kept: %v", err)
	}
	// History outlives the report until retention.
	if h, err := d.History(ctx, render.TargetID{Fleet: "retail", Site: "gone"}, time.Time{}, 10); err != nil || len(h) != 1 {
		t.Errorf("gone's history = %v, %v", h, err)
	}
}

func TestDriftReportsDueAndSweepLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, r := migratedDrift(t)
	results := []render.Result{
		okResult("fresh", "", `{"a":1}`), okResult("old", "", `{"a":1}`), okResult("rerendered", "", `{"a":1}`),
		okResult("older-engine", "", `{"a":1}`), okResult("never", "edge", `{"a":1}`),
	}
	if _, err := r.Put(ctx, "retail", 1, results, true); err != nil {
		t.Fatal(err)
	}
	digest := results[0].Digest
	put := func(site string, at time.Time, change func(*drift.Report)) {
		t.Helper()
		rep := drift.Invalid(render.TargetID{Fleet: "retail", Site: site}, 1, digest)
		if change != nil {
			change(rep)
		}
		if _, err := d.Put(ctx, storedAt(rep, inputA, at)); err != nil {
			t.Fatal(err)
		}
	}
	put("fresh", driftT0, nil)
	put("old", driftT0.Add(-time.Hour), nil)
	put("rerendered", driftT0, func(rep *drift.Report) { rep.Render = renderedSum })
	put("older-engine", driftT0, func(rep *drift.Report) { rep.Engine = drift.EngineVersion - 1 })
	put("gone", driftT0, nil)

	due, err := d.Due(ctx, drift.EngineVersion, driftT0.Add(-10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var sites []string
	for _, id := range due {
		sites = append(sites, id.Site+"/"+id.Cluster)
	}
	if diff := cmp.Diff([]string{"never/edge", "old/", "older-engine/", "rerendered/"}, sites); diff != "" {
		t.Errorf("due (-want +got):\n%s", diff)
	}

	unlock, ok, err := d.LockSweep(ctx)
	if err != nil || !ok {
		t.Fatalf("LockSweep = %v, %v", ok, err)
	}
	if _, again, lErr := d.LockSweep(ctx); lErr != nil || again {
		t.Fatalf("a second LockSweep while held = %v, %v", again, lErr)
	}
	unlock()
	unlock2, ok, err := d.LockSweep(ctx)
	if err != nil || !ok {
		t.Fatalf("LockSweep after unlock = %v, %v", ok, err)
	}
	unlock2()
}

func TestDriftHistoryPartitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, _ := migratedDrift(t)
	id := render.TargetID{Fleet: "retail", Site: "s1"}

	// A report written before its month's partition exists lands in the
	// default partition, and is moved when the partition is created.
	if _, err := d.Put(ctx, storedAt(driftReport("s1", 1), inputA, driftT0)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if err := d.EnsureHistoryPartitions(ctx, driftT0, 2); err != nil {
			t.Fatal(err)
		}
	}
	var inDefault int
	if err := d.Pool.QueryRow(ctx, `SELECT count(*) FROM drift_history_default`).Scan(&inDefault); err != nil || inDefault != 0 {
		t.Fatalf("default partition holds %d, %v", inDefault, err)
	}
	if _, err := d.Put(ctx, storedAt(driftReport("s1", 2), inputA, driftT0.AddDate(0, 1, 0))); err != nil {
		t.Fatal(err)
	}

	// A cutoff of 2026-12-01 drops November's partition only.
	dropped, err := d.DropHistoryBefore(ctx, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"drift_history_y2026m11"}, dropped); diff != "" {
		t.Errorf("dropped (-want +got):\n%s", diff)
	}
	h, err := d.History(ctx, id, time.Time{}, 10)
	if err != nil || len(h) != 1 || h[0].Layers[0].Drifted != 2 {
		t.Fatalf("history after retention = %+v, %v", h, err)
	}
	// The current report isn't history: retention leaves it.
	if _, err = d.Get(ctx, id); err != nil {
		t.Error(err)
	}
}
