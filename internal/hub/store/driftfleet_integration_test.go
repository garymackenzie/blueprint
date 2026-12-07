//go:build integration

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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

// heatTarget is the layers the 20k test gives target j: deterministic, so
// the expected heatmap can be computed here.
func heatTarget(j int, l desired.Layer) (drifted, unknown, failed int, worst invariants.Severity) {
	li := int(l)
	if (j*7+li*3)%11 == 0 {
		drifted = j%5 + 1
	}
	if (j+li)%13 == 0 {
		unknown = 2
	}
	if l == desired.LayerOS && j%17 == 0 {
		failed, worst = 1, invariants.SeverityHigh
		if j%34 == 0 {
			worst = invariants.SeverityCritical
		}
	}
	return drifted, unknown, failed, worst
}

// heatGroups is the groups of target j's render: one of 30, and for half
// the targets a second.
func heatGroups(j int) []string {
	b := j % 60
	gs := []string{fmt.Sprintf("g%02d", b%30)}
	if b >= 30 {
		gs = append(gs, fmt.Sprintf("g%02d", (b+7)%30))
	}
	return gs
}

// The heatmap of 20k targets across 30 groups and 3 label keys is right
// and fast enough (ADR-0027: the target is under 300 ms on CI Postgres;
// the bound here is generous so it doesn't flake).
func TestDriftHeatmapAt20kTargets(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 20k reports")
	}
	t.Parallel()
	ctx := context.Background()
	d, _ := migratedDrift(t)
	const n = 20000
	for _, q := range []string{
		`INSERT INTO fleets (id) VALUES ('retail')`,
		`INSERT INTO sites (fleet_id, id, labels)
		 SELECT 'retail', format('s%s', lpad(j::text, 5, '0')),
		        jsonb_strip_nulls(jsonb_build_object('region', 'r' || (j % 5), 'type', 't' || (j % 4),
		            'tier', CASE WHEN j % 3 <> 0 THEN 'x' || (j % 2) END))
		 FROM generate_series(0, 19999) j`,
		`INSERT INTO rendered_bodies (digest, body, scopes)
		 SELECT sha256(('body' || b)::text::bytea), '{}',
		        ARRAY['Global', format('Group g%s', lpad((b % 30)::text, 2, '0'))]
		          || CASE WHEN b >= 30 THEN ARRAY[format('Group g%s', lpad(((b + 7) % 30)::text, 2, '0'))] ELSE '{}' END
		 FROM generate_series(0, 59) b`,
		`INSERT INTO rendered_targets (fleet_id, site_id, revision, status, digest)
		 SELECT 'retail', format('s%s', lpad(j::text, 5, '0')), 1, 'ok', sha256(('body' || (j % 60))::text::bytea)
		 FROM generate_series(0, 19999) j`,
		`INSERT INTO drift_reports (fleet_id, site_id, status, engine, revision, render_digest, input_digest, digest, body,
		     layers, drifted, unknown, failed_invariants, stale, computed_at, changed_at)
		 SELECT 'retail', format('s%s', lpad(j::text, 5, '0')), 'ok', 1, 1, sha256(j::text::bytea), sha256(j::text::bytea),
		        sha256(j::text::bytea), '{}', x.layers, x.d, x.u, x.f, j % 50 = 0, now(), now() - j * interval '1 second'
		 FROM generate_series(0, 19999) j
		 CROSS JOIN LATERAL (
		     SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
		                'layer', l,
		                'drifted', CASE WHEN (j * 7 + l * 3) % 11 = 0 THEN j % 5 + 1 ELSE 0 END,
		                'unknown', CASE WHEN (j + l) % 13 = 0 THEN 2 ELSE 0 END,
		                'invariantsFailed', CASE WHEN l = 2 AND j % 17 = 0 THEN 1 ELSE 0 END,
		                'worstSeverity', CASE WHEN l = 2 AND j % 34 = 0 THEN 'critical' WHEN l = 2 AND j % 17 = 0 THEN 'high' END))
		            ORDER BY l) AS layers,
		            sum(CASE WHEN (j * 7 + l * 3) % 11 = 0 THEN j % 5 + 1 ELSE 0 END) AS d,
		            sum(CASE WHEN (j + l) % 13 = 0 THEN 2 ELSE 0 END) AS u,
		            sum(CASE WHEN l = 2 AND j % 17 = 0 THEN 1 ELSE 0 END) AS f
		     FROM generate_series(1, 6) l) x`,
		// Three more fleets of the same size, so the freshness probe reads
		// one fleet out of several, as in production.
		`INSERT INTO drift_reports SELECT 'other' || k, site_id, cluster_id, status, engine, revision, render_digest, input_digest,
		     digest, body, layers, drifted, unknown, failed_invariants, stale, computed_at, changed_at
		 FROM drift_reports, generate_series(1, 3) k WHERE fleet_id = 'retail'`,
		`VACUUM ANALYZE drift_reports`,
		`ANALYZE sites`,
		`ANALYZE rendered_targets`,
		`ANALYZE rendered_bodies`,
	} {
		if _, err := d.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// What the heatmap by group should say.
	want := map[string]*drift.HeatRow{}
	for j := range n {
		for _, g := range heatGroups(j) {
			r := want[g]
			if r == nil {
				r = &drift.HeatRow{Key: g, Cells: make([]drift.HeatCell, 6)}
				want[g] = r
			}
			r.Targets++
			for i := range r.Cells {
				l := desired.Layer(i + 1)
				dr, un, failed, worst := heatTarget(j, l)
				c := &r.Cells[i]
				c.Layer = l
				switch {
				case dr > 0:
					c.Drifted++
				case un > 0:
					c.UnknownOnly++
				}
				c.Items += dr
				c.InvariantsFailed += failed
				if worst == invariants.SeverityCritical || (worst != "" && c.WorstSeverity == "") {
					c.WorstSeverity = worst
				}
			}
		}
	}
	for _, r := range want {
		for i := range r.Cells {
			r.Cells[i].Clean = r.Targets - r.Cells[i].Drifted - r.Cells[i].UnknownOnly
		}
	}

	start := time.Now()
	h, err := d.Heatmap(ctx, "retail", drift.Filter{}, drift.ByGroup, "")
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("heatmap by group of %d targets: %d rows in %v", n, len(h.Rows), took)
	if h.Targets != n || h.Invalid != 0 || len(h.Rows) != 30 || h.TruncatedRows != 0 {
		t.Fatalf("heatmap: %d targets, %d invalid, %d rows, %d truncated", h.Targets, h.Invalid, len(h.Rows), h.TruncatedRows)
	}
	for _, got := range h.Rows {
		if diff := cmp.Diff(*want[got.Key], got); diff != "" {
			t.Errorf("row %s (-want +got):\n%s", got.Key, diff)
		}
	}
	if took > 2*time.Second {
		t.Errorf("heatmap took %v; want well under 2s", took)
	}

	timed := func(what string, f func() error) {
		t.Helper()
		start := time.Now()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		took := time.Since(start)
		t.Logf("%s: %v", what, took)
		if took > 2*time.Second {
			t.Errorf("%s took %v", what, took)
		}
	}
	timed("heatmap by region", func() error {
		h, err := d.Heatmap(ctx, "retail", drift.Filter{}, drift.ByLabel, "region")
		if err == nil && (len(h.Rows) != 5 || h.Rows[0].Targets != n/5) {
			err = fmt.Errorf("rows %+v", h.Rows)
		}
		return err
	})
	timed("heatmap by tier, groups g01 or g02, OS drift", func() error {
		_, err := d.Heatmap(ctx, "retail", drift.Filter{Groups: []string{"g01", "g02"}, Layer: desired.LayerOS, State: drift.Drifted}, drift.ByLabel, "tier")
		return err
	})
	timed("facets", func() error {
		f, err := d.Facets(ctx, "retail", drift.Filter{})
		if err == nil && (len(f.Groups) != 30 || len(f.Labels) != 3) {
			err = fmt.Errorf("facets %+v", f)
		}
		return err
	})
	timed("totals", func() error {
		tot, err := d.FleetTotals(ctx, []string{"retail"})
		if err == nil && (len(tot) != 1 || tot[0].Targets != n || tot[0].Stale != n/50) {
			err = fmt.Errorf("totals %+v", tot)
		}
		return err
	})
	timed("list page of 50, group g03, region r1", func() error {
		page, next, err := d.List(ctx, "retail", drift.Filter{Groups: []string{"g03"}, Labels: map[string]string{"region": "r1"}}, "", 50)
		if err == nil && (len(page) == 0 || next == "") {
			err = fmt.Errorf("page of %d, next %q", len(page), next)
		}
		return err
	})

	// The freshness probe and the first list page read one fleet through an
	// index, not the whole table. (Whether the probe is index-only depends
	// on the visibility map, which other tests' open transactions hold
	// back, so only the absence of a sequential scan is checked.)
	for name, q := range map[string]string{
		"freshness probe": `SELECT count(*), max(changed_at) FROM drift_reports WHERE fleet_id = 'retail'`,
		"first list page": `SELECT site_id FROM drift_reports r WHERE r.fleet_id = 'retail' ORDER BY drifted DESC, site_id, cluster_id LIMIT 201`,
	} {
		plan := explain(t, d, q)
		t.Logf("%s plan:\n%s", name, plan)
		if strings.Contains(plan, "Seq Scan on drift_reports") {
			t.Errorf("%s scans the whole table", name)
		}
	}
}

func explain(t *testing.T, d *DriftReports, q string) string {
	t.Helper()
	rows, err := d.Pool.Query(context.Background(), "EXPLAIN "+q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}
