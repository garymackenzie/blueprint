//go:build integration

package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// driftFleet is a small fleet with renders, site labels and reports:
//
//	lyon/edge   eu, k3s   region=eu type=hyper  OS drifted 2
//	lyon/       eu        region=eu type=hyper  firmware unknown 1
//	nice/       eu        region=eu             in sync
//	tokyo/main  asia, k3s region=asia           workloads missing 1, invariant failed (high), stale
//	osaka/      (none)    -                     OS drifted 1
//	bad/        invalid   region=eu             desired-invalid
//
// and a report in another fleet, lab.
func driftFleet(t *testing.T) *DriftReports {
	t.Helper()
	ctx := context.Background()
	d, rs := migratedDrift(t)
	for _, q := range []string{
		`INSERT INTO fleets (id) VALUES ('retail'), ('lab')`,
		`INSERT INTO sites (fleet_id, id, labels) VALUES
			('retail', 'lyon', '{"region": "eu", "type": "hyper"}'), ('retail', 'nice', '{"region": "eu"}'),
			('retail', 'tokyo', '{"region": "asia"}'), ('retail', 'osaka', '{}'), ('retail', 'bad', '{"region": "eu"}'),
			('lab', 'bench', '{"region": "eu"}')`,
	} {
		if _, err := d.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	body := func(groups ...string) string {
		sc := []string{`"Global"`}
		for _, g := range groups {
			sc = append(sc, `"Group `+g+`"`)
		}
		return `{"scopes":[` + strings.Join(sc, ",") + `],"items":[]}`
	}
	if _, err := rs.Put(ctx, "retail", 1, []render.Result{
		okResult("lyon", "edge", body("eu", "k3s")), okResult("lyon", "", body("eu")), okResult("nice", "", body("eu")),
		okResult("tokyo", "main", body("asia", "k3s")), okResult("osaka", "", body()), invalidResult("bad", "locked"),
	}, true); err != nil {
		t.Fatal(err)
	}
	put := func(fleet, site, cluster string, status drift.ReportStatus, stale bool, layers ...drift.LayerSummary) {
		t.Helper()
		r := drift.Invalid(render.TargetID{Fleet: fleet, Site: site, Cluster: cluster}, 1, renderedSum)
		if layers != nil {
			r.Layers = layers
		}
		r.Stale = stale
		s := storedAt(r, inputA, driftT0)
		s.Status = status
		if _, err := d.Put(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	put("retail", "lyon", "edge", drift.StatusOK, false, drift.LayerSummary{Layer: desired.LayerOS, Drifted: 2, InSync: 4})
	put("retail", "lyon", "", drift.StatusOK, false, drift.LayerSummary{Layer: desired.LayerFirmware, Unknown: 1})
	put("retail", "nice", "", drift.StatusOK, false, drift.LayerSummary{Layer: desired.LayerOS, InSync: 6})
	put("retail", "tokyo", "main", drift.StatusOK, true, drift.LayerSummary{
		Layer: desired.LayerWorkloads, Missing: 1, InvariantsFailed: 1, WorstSeverity: invariants.SeverityHigh,
	})
	put("retail", "osaka", "", drift.StatusOK, false, drift.LayerSummary{Layer: desired.LayerOS, Drifted: 1})
	put("retail", "bad", "", drift.StatusDesiredInvalid, false)
	put("lab", "bench", "", drift.StatusOK, false, drift.LayerSummary{Layer: desired.LayerOS, Drifted: 9})
	return d
}

func targetNames(ss []drift.Summary) []string {
	out := []string{}
	for _, s := range ss {
		out = append(out, s.Target.Site+"/"+s.Target.Cluster)
	}
	return out
}

func TestDriftListFilters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := driftFleet(t)
	yes, no := true, false
	for name, tt := range map[string]struct {
		f    drift.Filter
		want []string
	}{
		"all":                {drift.Filter{}, []string{"lyon/edge", "osaka/", "tokyo/main", "bad/", "lyon/", "nice/"}},
		"group eu":           {drift.Filter{Groups: []string{"eu"}}, []string{"lyon/edge", "lyon/", "nice/"}},
		"groups k3s or asia": {drift.Filter{Groups: []string{"k3s", "asia"}}, []string{"lyon/edge", "tokyo/main"}},
		"unknown group":      {drift.Filter{Groups: []string{"mars"}}, []string{}},
		"label region=eu":    {drift.Filter{Labels: map[string]string{"region": "eu"}}, []string{"lyon/edge", "bad/", "lyon/", "nice/"}},
		"two labels":         {drift.Filter{Labels: map[string]string{"region": "eu", "type": "hyper"}}, []string{"lyon/edge", "lyon/"}},
		"group and label":    {drift.Filter{Groups: []string{"k3s"}, Labels: map[string]string{"region": "asia"}}, []string{"tokyo/main"}},
		"group and layer":    {drift.Filter{Groups: []string{"eu"}, Layer: desired.LayerOS, State: drift.Drifted}, []string{"lyon/edge"}},
		"stale":              {drift.Filter{Stale: &yes}, []string{"tokyo/main"}},
		"not stale, eu":      {drift.Filter{Stale: &no, Groups: []string{"eu"}}, []string{"lyon/edge", "lyon/", "nice/"}},
		"desired-invalid":    {drift.Filter{Status: drift.StatusDesiredInvalid}, []string{"bad/"}},
	} {
		for _, limit := range []int{1, 100} {
			got, after := []string{}, ""
			for range 10 {
				page, next, err := d.List(ctx, "retail", tt.f, after, limit)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				got = append(got, targetNames(page)...)
				if after = next; after == "" {
					break
				}
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("%s, pages of %d (-want +got):\n%s", name, limit, diff)
			}
		}
	}
	for name, f := range map[string]drift.Filter{
		"status":      {Status: "weird"},
		"fingerprint": {Fingerprint: "ab12"},
	} {
		if _, _, err := d.List(ctx, "retail", f, "", 10); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, _, err := d.List(ctx, "retail", drift.Filter{Fingerprint: "ab12"}, "", 10); !errors.Is(err, drift.ErrFingerprints) {
		t.Errorf("fingerprint: %v", err)
	}
}

// row is a heatmap row with only the given cells set, the rest clean.
func row(key string, targets int, set map[desired.Layer]drift.HeatCell) drift.HeatRow {
	r := drift.HeatRow{Key: key, Targets: targets}
	for l := desired.LayerFirmware; l <= desired.LayerWorkloads; l++ {
		c := set[l]
		c.Layer, c.Clean = l, targets-c.Drifted-c.UnknownOnly
		r.Cells = append(r.Cells, c)
	}
	return r
}

func TestDriftHeatmap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := driftFleet(t)
	os2 := map[desired.Layer]drift.HeatCell{desired.LayerOS: {Drifted: 1, Items: 2}}
	tokyo := map[desired.Layer]drift.HeatCell{desired.LayerWorkloads: {Drifted: 1, Items: 1, InvariantsFailed: 1, WorstSeverity: invariants.SeverityHigh}}
	noGroup := row(drift.NoGroupKey, 1, map[desired.Layer]drift.HeatCell{desired.LayerOS: {Drifted: 1, Items: 1}})
	noGroup.None = true
	eu := row("eu", 3, map[desired.Layer]drift.HeatCell{desired.LayerOS: {Drifted: 1, Items: 2}, desired.LayerFirmware: {UnknownOnly: 1}})
	k3s := row("k3s", 2, map[desired.Layer]drift.HeatCell{
		desired.LayerOS:        {Drifted: 1, Items: 2},
		desired.LayerWorkloads: {Drifted: 1, Items: 1, InvariantsFailed: 1, WorstSeverity: invariants.SeverityHigh},
	})

	tests := []struct {
		name  string
		f     drift.Filter
		by    drift.HeatmapBy
		label string
		want  drift.Heatmap
	}{
		{"by group: the invalid target is left out", drift.Filter{}, drift.ByGroup, "", drift.Heatmap{
			By: drift.ByGroup, Targets: 6, Invalid: 1,
			Rows: []drift.HeatRow{eu, k3s, row("asia", 1, tokyo), noGroup},
		}},
		{"by group, filtered to k3s", drift.Filter{Groups: []string{"k3s"}}, drift.ByGroup, "", drift.Heatmap{
			By: drift.ByGroup, Targets: 2,
			Rows: []drift.HeatRow{k3s, row("asia", 1, tokyo), row("eu", 1, os2)},
		}},
		{"by region", drift.Filter{}, drift.ByLabel, "region", drift.Heatmap{
			By: drift.ByLabel, Label: "region", Targets: 6, Invalid: 1,
			Rows: []drift.HeatRow{
				row("eu", 4, map[desired.Layer]drift.HeatCell{desired.LayerOS: {Drifted: 1, Items: 2}, desired.LayerFirmware: {UnknownOnly: 1}}),
				row("asia", 1, tokyo),
				func() drift.HeatRow {
					r := row(drift.NoLabelKey, 1, map[desired.Layer]drift.HeatCell{desired.LayerOS: {Drifted: 1, Items: 1}})
					r.None = true
					return r
				}(),
			},
		}},
		{"whole fleet, stale only", drift.Filter{Stale: new(true)}, drift.ByNone, "", drift.Heatmap{
			By: drift.ByNone, Targets: 1, Rows: []drift.HeatRow{row("retail", 1, tokyo)},
		}},
		{"nothing matches", drift.Filter{Groups: []string{"mars"}}, drift.ByGroup, "", drift.Heatmap{
			By: drift.ByGroup, Rows: []drift.HeatRow{},
		}},
	}
	for _, tt := range tests {
		got, err := d.Heatmap(ctx, "retail", tt.f, tt.by, tt.label)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("%s (-want +got):\n%s", tt.name, diff)
		}
	}
	for name, call := range map[string]func() error{
		"label without key": func() error { _, err := d.Heatmap(ctx, "retail", drift.Filter{}, drift.ByLabel, ""); return err },
		"unknown rows":      func() error { _, err := d.Heatmap(ctx, "retail", drift.Filter{}, "colour", ""); return err },
		"fingerprint": func() error {
			_, err := d.Heatmap(ctx, "retail", drift.Filter{Fingerprint: "x"}, drift.ByGroup, "")
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestDriftFacetsTotalsAndFreshness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := driftFleet(t)

	facets, err := d.Facets(ctx, "retail", drift.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := drift.Facets{
		Groups: []drift.GroupFacet{{Name: "eu", Targets: 3, Drifted: 1}, {Name: "k3s", Targets: 2, Drifted: 2}, {Name: "asia", Targets: 1, Drifted: 1}},
		Labels: []drift.LabelFacet{
			{Key: "region", Values: []drift.LabelValue{{Value: "eu", Targets: 4}, {Value: "asia", Targets: 1}}},
			{Key: "type", Values: []drift.LabelValue{{Value: "hyper", Targets: 2}}},
		},
	}
	if diff := cmp.Diff(want, facets); diff != "" {
		t.Errorf("facets (-want +got):\n%s", diff)
	}
	facets, err = d.Facets(ctx, "retail", drift.Filter{Labels: map[string]string{"region": "asia"}})
	if err != nil || len(facets.Groups) != 2 || len(facets.Labels) != 1 || facets.Truncated {
		t.Errorf("facets of region=asia: %+v, %v", facets, err)
	}
	if _, err = d.Facets(ctx, "retail", drift.Filter{Fingerprint: "x"}); !errors.Is(err, drift.ErrFingerprints) {
		t.Errorf("facets with a fingerprint: %v", err)
	}

	totals, err := d.FleetTotals(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantTotals := []drift.FleetTotals{
		{Fleet: "lab", Targets: 1, Drifted: 1},
		{Fleet: "retail", Targets: 6, Drifted: 3, UnknownOnly: 1, FailedInvariants: 1, Stale: 1, Invalid: 1},
	}
	if diff := cmp.Diff(wantTotals, totals); diff != "" {
		t.Errorf("totals (-want +got):\n%s", diff)
	}
	if totals, err = d.FleetTotals(ctx, []string{"lab", "nowhere"}); err != nil || !cmp.Equal(wantTotals[:1], totals) {
		t.Errorf("totals of lab: %+v, %v", totals, err)
	}
	if totals, err = d.FleetTotals(ctx, []string{"nowhere"}); err != nil || totals == nil || len(totals) != 0 {
		t.Errorf("totals of an empty fleet: %#v, %v", totals, err)
	}

	n, newest, err := d.Freshness(ctx, "retail")
	if err != nil || n != 6 || !newest.Equal(driftT0) {
		t.Errorf("freshness = %d, %v, %v", n, newest, err)
	}
	if n, newest, err = d.Freshness(ctx, "nowhere"); err != nil || n != 0 || !newest.IsZero() {
		t.Errorf("freshness of nothing = %d, %v, %v", n, newest, err)
	}
}

// Facets cut at their limits and say so.
func TestDriftFacetsTruncate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, _ := migratedDrift(t)
	for _, q := range []string{
		`INSERT INTO fleets (id) VALUES ('retail')`,
		// 60 values of one key, and 25 keys.
		`INSERT INTO sites (fleet_id, id, labels)
		 SELECT 'retail', 's' || i, jsonb_build_object('store', 'v' || i, 'k' || (i % 25), 'x')
		 FROM generate_series(1, 60) i`,
		`INSERT INTO drift_reports (fleet_id, site_id, status, engine, revision, render_digest, input_digest, digest, body,
		     layers, drifted, unknown, failed_invariants, stale, computed_at, changed_at)
		 SELECT 'retail', 's' || i, 'ok', 1, 1, sha256(i::text::bytea), sha256(i::text::bytea), sha256(i::text::bytea), '{}',
		     '[]', 0, 0, 0, false, now(), now()
		 FROM generate_series(1, 60) i`,
	} {
		if _, err := d.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	f, err := d.Facets(ctx, "retail", drift.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if !f.Truncated || len(f.Labels) != drift.MaxFacetKeys || f.Labels[0].Key != "store" || len(f.Labels[0].Values) != drift.MaxFacetValues {
		t.Errorf("facets: truncated %v, %d keys, first %q with %d values", f.Truncated, len(f.Labels), f.Labels[0].Key, len(f.Labels[0].Values))
	}
}
