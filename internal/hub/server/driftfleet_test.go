package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
)

// fleetCalls records what the fleet-wide routes asked of fakeDrift, and
// holds the cache's clock and the fleet's freshness.
type fleetCalls struct {
	mu       sync.Mutex
	clock    time.Time
	reports  int // what Freshness reports
	computed int // Heatmap and Facets calls
	by       drift.HeatmapBy
	label    string
	fleets   []string
	probeErr error
}

func (c *fleetCalls) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.clock }

func (c *fleetCalls) set(f func(c *fleetCalls)) { c.mu.Lock(); f(c); c.mu.Unlock() }

func (c *fleetCalls) get() fleetCalls {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fleetCalls{reports: c.reports, computed: c.computed, by: c.by, label: c.label, fleets: c.fleets}
}

func (f fakeDrift) Heatmap(_ context.Context, fleet string, flt drift.Filter, by drift.HeatmapBy, label string) (drift.Heatmap, error) {
	*f.filter = flt
	f.fleet.set(func(c *fleetCalls) { c.computed++; c.by, c.label = by, label })
	return drift.Heatmap{By: by, Label: label, Targets: 3, Rows: []drift.HeatRow{{Key: fleet, Targets: 3}}}, f.err
}

func (f fakeDrift) Facets(_ context.Context, _ string, flt drift.Filter) (drift.Facets, error) {
	*f.filter = flt
	f.fleet.set(func(c *fleetCalls) { c.computed++ })
	return drift.Facets{Groups: []drift.GroupFacet{{Name: "asia", Targets: 2}}, Labels: []drift.LabelFacet{}}, f.err
}

func (f fakeDrift) FleetTotals(_ context.Context, fleets []string) ([]drift.FleetTotals, error) {
	f.fleet.set(func(c *fleetCalls) { c.fleets = fleets })
	return []drift.FleetTotals{{Fleet: "lab", Targets: 4, Drifted: 1}}, f.err
}

func (f fakeDrift) Freshness(context.Context, string) (int, time.Time, error) {
	c := f.fleet
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reports, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), c.probeErr
}

func TestDriftFleetRoutes(t *testing.T) {
	t.Parallel()
	stale := true
	tests := []struct {
		name, who, path string
		code            int
		check           func(t *testing.T, f fakeDrift, body []byte)
	}{
		{"fleets, all", "viewer", "/api/v1/drift", 200, func(t *testing.T, f fakeDrift, body []byte) {
			var got DriftFleets
			if json.Unmarshal(body, &got) != nil || len(got.Fleets) != 1 || f.fleet.get().fleets != nil {
				t.Errorf("fleets: %s, asked %v", body, f.fleet.get().fleets)
			}
		}},
		{"fleets, one granted", "labviewer", "/api/v1/drift", 200, func(t *testing.T, f fakeDrift, _ []byte) {
			if got := f.fleet.get().fleets; !cmp.Equal(got, []string{"lab"}) {
				t.Errorf("asked for %v", got)
			}
		}},
		{"heatmap by group", "viewer", "/api/v1/drift/retail/heatmap", 200, func(t *testing.T, _ fakeDrift, body []byte) {
			var got DriftHeatmap
			if json.Unmarshal(body, &got) != nil || got.By != drift.ByGroup || got.Targets != 3 || got.ComputedAt.IsZero() {
				t.Errorf("heatmap: %s", body)
			}
		}},
		{
			"heatmap by label, filtered", "viewer",
			"/api/v1/drift/retail/heatmap?by=label:region&group=asia&group=eu&group=asia&label=type=hyper&label=tier=1&status=ok&stale=true&layer=os&state=drifted",
			200, func(t *testing.T, f fakeDrift, _ []byte) {
				want := drift.Filter{
					Layer: 2, State: drift.Drifted, Groups: []string{"asia", "eu"},
					Labels: map[string]string{"type": "hyper", "tier": "1"}, Status: drift.StatusOK, Stale: &stale,
				}
				if c := f.fleet.get(); !cmp.Equal(want, *f.filter) || c.by != drift.ByLabel || c.label != "region" {
					t.Errorf("asked %+v by %q %q", *f.filter, c.by, c.label)
				}
			},
		},
		{"heatmap of the whole fleet", "viewer", "/api/v1/drift/retail/heatmap?by=none&status=desired-invalid&stale=false", 200, func(t *testing.T, f fakeDrift, _ []byte) {
			if c := f.fleet.get(); c.by != drift.ByNone || f.filter.Status != drift.StatusDesiredInvalid || f.filter.Stale == nil || *f.filter.Stale {
				t.Errorf("asked %+v by %q", *f.filter, c.by)
			}
		}},
		{"facets", "viewer", "/api/v1/drift/retail/facets?layer=os", 200, func(t *testing.T, f fakeDrift, body []byte) {
			var got DriftFacets
			if json.Unmarshal(body, &got) != nil || len(got.Groups) != 1 || got.ComputedAt.IsZero() || f.filter.Layer != 2 {
				t.Errorf("facets: %s", body)
			}
		}},
		{"list with the shared filter", "viewer", "/api/v1/drift/retail?group=eu&label=region=eu", 200, func(t *testing.T, f fakeDrift, _ []byte) {
			if !cmp.Equal(drift.Filter{Groups: []string{"eu"}, Labels: map[string]string{"region": "eu"}}, *f.filter) {
				t.Errorf("asked %+v", *f.filter)
			}
		}},
		{"heatmap: bad by", "viewer", "/api/v1/drift/retail/heatmap?by=colour", 400, nil},
		{"heatmap: bad label key", "viewer", "/api/v1/drift/retail/heatmap?by=label:", 400, nil},
		{"heatmap: bad group", "viewer", "/api/v1/drift/retail/heatmap?group=Asia_1", 400, nil},
		{"heatmap: too many groups", "viewer", "/api/v1/drift/retail/heatmap?group=a&group=b&group=c&group=d&group=e&group=f&group=g&group=h&group=i", 400, nil},
		{"heatmap: label without a value", "viewer", "/api/v1/drift/retail/heatmap?label=region", 400, nil},
		{"heatmap: label twice", "viewer", "/api/v1/drift/retail/heatmap?label=region=eu&label=region=asia", 400, nil},
		{"heatmap: bad status", "viewer", "/api/v1/drift/retail/heatmap?status=fine", 400, nil},
		{"heatmap: bad stale", "viewer", "/api/v1/drift/retail/heatmap?stale=maybe", 400, nil},
		{"heatmap: bad layer", "viewer", "/api/v1/drift/retail/heatmap?layer=network", 400, nil},
		{"heatmap: fingerprint", "viewer", "/api/v1/drift/retail/heatmap?fingerprint=ab12", 400, nil},
		{"list: fingerprint", "viewer", "/api/v1/drift/retail?fingerprint=ab12", 400, nil},
		{"facets: bad state", "viewer", "/api/v1/drift/retail/facets?state=fine", 400, nil},
		{"heatmap: bad fleet", "viewer", "/api/v1/drift/Retail_1/heatmap", 400, nil},
		{"heatmap: another fleet", "labviewer", "/api/v1/drift/retail/heatmap", 404, nil},
		{"facets: another fleet", "labviewer", "/api/v1/drift/retail/facets", 404, nil},
		{"fleets: unauthenticated", "", "/api/v1/drift", 401, nil},
		{"heatmap: unauthenticated", "", "/api/v1/drift/retail/heatmap", 401, nil},
		{"facets: unauthenticated", "", "/api/v1/drift/retail/facets", 401, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, f, tok := driftHub(t, nil)
			hdr := map[string]string{}
			if tt.who != "" {
				hdr["Authorization"] = tok[tt.who]
			}
			rec := do(t, h, http.MethodGet, tt.path, hdr)
			if rec.Code != tt.code {
				t.Fatalf("code = %d, want %d: %s", rec.Code, tt.code, rec.Body)
			}
			if tt.check != nil {
				tt.check(t, f, rec.Body.Bytes())
			}
		})
	}
}

// The heatmap is computed once per TTL, fleet and normalised query, and
// again as soon as the fleet's reports move; unchanged answers are 304.
func TestDriftHeatmapCache(t *testing.T) {
	t.Parallel()
	h, f, tok := driftHub(t, nil)
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	f.fleet.set(func(c *fleetCalls) { c.clock, c.reports = t0, 5 })
	get := func(path, etag string) (int, string) {
		t.Helper()
		hdr := map[string]string{"Authorization": tok["viewer"]}
		if etag != "" {
			hdr["If-None-Match"] = etag
		}
		rec := do(t, h, http.MethodGet, path, hdr)
		return rec.Code, rec.Header().Get("ETag")
	}
	computed := func() int { return f.fleet.get().computed }

	code, etag := get("/api/v1/drift/retail/heatmap?group=a&group=b", "")
	if code != 200 || etag == "" || computed() != 1 {
		t.Fatalf("first: %d %q, computed %d", code, etag, computed())
	}
	// Same query, parameters in another order: from the cache.
	if code2, etag2 := get("/api/v1/drift/retail/heatmap?group=b&group=a&by=group", ""); code2 != 200 || etag2 != etag || computed() != 1 {
		t.Errorf("reordered: %d %q, computed %d", code2, etag2, computed())
	}
	if code, _ = get("/api/v1/drift/retail/heatmap?group=a&group=b", etag); code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d", code)
	}
	// Another query, and facets, are cached apart.
	get("/api/v1/drift/retail/heatmap?group=a", "")
	get("/api/v1/drift/retail/facets", "")
	if computed() != 3 {
		t.Errorf("computed %d, want 3", computed())
	}
	// After the TTL it is computed again; same content, same ETag.
	f.fleet.set(func(c *fleetCalls) { c.clock = t0.Add(driftCacheTTL) })
	if code, _ = get("/api/v1/drift/retail/heatmap?group=a&group=b", etag); code != http.StatusNotModified || computed() != 4 {
		t.Errorf("after the TTL: %d, computed %d", code, computed())
	}
	// A report changed: computed again before the TTL.
	f.fleet.set(func(c *fleetCalls) { c.reports = 6 })
	get("/api/v1/drift/retail/heatmap?group=a&group=b", "")
	if computed() != 5 {
		t.Errorf("after a change: computed %d", computed())
	}
}

func TestDriftFleetRoutesInternalError(t *testing.T) {
	t.Parallel()
	h, _, tok := driftHub(t, errors.New("db down"))
	for _, path := range []string{"/api/v1/drift", "/api/v1/drift/retail/heatmap", "/api/v1/drift/retail/facets"} {
		if rec := do(t, h, http.MethodGet, path, map[string]string{"Authorization": tok["viewer"]}); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	h, f, tok := driftHub(t, nil)
	f.fleet.set(func(c *fleetCalls) { c.probeErr = errors.New("db down") })
	if rec := do(t, h, http.MethodGet, "/api/v1/drift/retail/heatmap", map[string]string{"Authorization": tok["viewer"]}); rec.Code != http.StatusInternalServerError {
		t.Errorf("probe failing: %d", rec.Code)
	}
}

func TestDriftCacheEvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	c := newDriftCache(func() time.Time { return now })
	for i := range driftCacheEntries + 1 {
		c.put(fmt.Sprint(i), driftCacheEntry{probe: "p", at: now})
		if i == 0 {
			c.put("0", driftCacheEntry{probe: "p", at: now}) // replacing keeps one entry
		}
		if i == 1 {
			c.get("0", "p") // 0 is now more recent than 1
		}
	}
	if _, ok := c.get("1", "p"); ok {
		t.Error("the least recently used entry was kept")
	}
	for _, k := range []string{"0", "2", fmt.Sprint(driftCacheEntries)} {
		if _, ok := c.get(k, "p"); !ok {
			t.Errorf("entry %s was evicted", k)
		}
	}
	if _, ok := c.get("0", "other probe"); ok {
		t.Error("an entry computed at another freshness was served")
	}
	if _, ok := c.get("0", "p"); ok {
		t.Error("a stale entry is dropped, not kept")
	}
}

func TestFilterKeyIgnoresOrder(t *testing.T) {
	t.Parallel()
	a, msgA := parseFilter(url.Values{"group": {"b", "a"}, "label": {"x=1", "y=2"}, "stale": {"true"}})
	b, msgB := parseFilter(url.Values{"label": {"y=2", "x=1"}, "group": {"a", "b"}, "stale": {"1"}})
	if msgA != "" || msgB != "" || filterKey(a) != filterKey(b) {
		t.Errorf("keys %q and %q (%s %s)", filterKey(a), filterKey(b), msgA, msgB)
	}
	if filterKey(a) == filterKey(drift.Filter{}) {
		t.Error("a filter has the empty key")
	}
}
