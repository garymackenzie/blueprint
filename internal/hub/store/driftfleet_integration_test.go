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
