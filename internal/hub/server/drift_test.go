package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// fakeDrift serves one report per target and records what it was asked.
type fakeDrift struct {
	err    error
	filter *drift.Filter
	after  *string
	limit  *int
	before *time.Time
	fleet  *fleetCalls // the fleet-wide routes (driftfleet_test.go)
}

func (f fakeDrift) List(_ context.Context, fleet string, flt drift.Filter, after string, limit int) ([]drift.Summary, string, error) {
	*f.filter, *f.after, *f.limit = flt, after, limit
	if after == "bogus" {
		return nil, "", ErrBadCursor
	}
	return []drift.Summary{{Target: render.TargetID{Fleet: fleet, Site: "lyon"}, Drifted: 2}}, "next1", f.err
}

func (f fakeDrift) report(id render.TargetID) drift.Stored {
	return drift.Stored{Status: drift.StatusOK, Digest: "cd", Report: &drift.Report{Target: id, Entries: []drift.Entry{
		{Layer: desired.LayerOS, State: drift.Drifted, Path: "a"},
		{Layer: desired.LayerWorkloads, State: drift.Unknown, Path: "b"},
		{Layer: desired.LayerWorkloads, State: drift.Missing, Path: "c"},
	}}}
}

func (f fakeDrift) Get(_ context.Context, id render.TargetID) (drift.Stored, error) {
	if id.Site == "missing" {
		return drift.Stored{}, render.ErrNotFound
	}
	return f.report(id), f.err
}

func (f fakeDrift) History(_ context.Context, _ render.TargetID, before time.Time, limit int) ([]drift.HistoryEntry, error) {
	*f.before, *f.limit = before, limit
	return []drift.HistoryEntry{{Digest: "cd", Revision: 3}}, f.err
}

func (f fakeDrift) HistoryReport(_ context.Context, id render.TargetID, digest string) (drift.Stored, error) {
	if digest != "cd" {
		return drift.Stored{}, render.ErrNotFound
	}
	return f.report(id), f.err
}

func driftHub(t *testing.T, err error) (http.Handler, fakeDrift, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":    "Bearer " + m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil),
		"labviewer": "Bearer " + m.issue(t, "lv", rbac.Grant{Role: rbac.Viewer, Fleets: []string{"lab"}}, nil),
	}
	f := fakeDrift{err: err, filter: new(drift.Filter), after: new(string), limit: new(int), before: new(time.Time), fleet: &fleetCalls{clock: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}}
	return New(Options{Auth: TokenAuth{Store: m}, Drift: f, Now: f.fleet.now}), f, toks
}

func TestDriftRoutes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, who, path string
		code            int
		check           func(t *testing.T, f fakeDrift, body []byte)
	}{
		{"list", "viewer", "/api/v1/drift/retail", 200, func(t *testing.T, f fakeDrift, body []byte) {
			var got DriftList
			if json.Unmarshal(body, &got) != nil || len(got.Targets) != 1 || got.Next != "next1" || *f.limit != defaultDriftList {
				t.Errorf("list: %s, limit %d", body, *f.limit)
			}
		}},
		{"list filtered, page 2", "viewer", "/api/v1/drift/retail?layer=workloads&state=missing&limit=5&after=next1", 200, func(t *testing.T, f fakeDrift, _ []byte) {
			if !cmp.Equal(*f.filter, drift.Filter{Layer: desired.LayerWorkloads, State: drift.Missing}) || *f.after != "next1" || *f.limit != 5 {
				t.Errorf("asked %+v after %q limit %d", *f.filter, *f.after, *f.limit)
			}
		}},
		{"list: bad layer", "viewer", "/api/v1/drift/retail?layer=network", 400, nil},
		{"list: bad state", "viewer", "/api/v1/drift/retail?state=fine", 400, nil},
		{"list: bad limit", "viewer", "/api/v1/drift/retail?limit=5000", 400, nil},
		{"list: bad cursor", "viewer", "/api/v1/drift/retail?after=bogus", 400, nil},
		{"list: bad fleet", "viewer", "/api/v1/drift/Retail_1", 400, nil},
		{"list: another fleet", "labviewer", "/api/v1/drift/retail", 404, nil},
		{"report", "viewer", "/api/v1/drift/retail/sites/lyon?cluster=edge", 200, func(t *testing.T, _ fakeDrift, body []byte) {
			var got drift.Stored
			if json.Unmarshal(body, &got) != nil || len(got.Report.Entries) != 3 || got.Report.Target.Cluster != "edge" {
				t.Errorf("report: %s", body)
			}
		}},
		{"report filtered", "viewer", "/api/v1/drift/retail/sites/lyon?layer=workloads&state=unknown", 200, func(t *testing.T, _ fakeDrift, body []byte) {
			var got drift.Stored
			if json.Unmarshal(body, &got) != nil || len(got.Report.Entries) != 1 || got.Report.Entries[0].Path != "b" {
				t.Errorf("filtered report: %s", body)
			}
		}},
		{"no report", "viewer", "/api/v1/drift/retail/sites/missing", 404, nil},
		{"report: another fleet", "labviewer", "/api/v1/drift/retail/sites/lyon", 404, nil},
		{"report: bad state", "viewer", "/api/v1/drift/retail/sites/lyon?state=x", 400, nil},
		{"history", "viewer", "/api/v1/drift/retail/sites/lyon/history?limit=2&before=2026-12-01T10:00:00Z", 200, func(t *testing.T, f fakeDrift, body []byte) {
			var got DriftHistory
			if json.Unmarshal(body, &got) != nil || len(got.Entries) != 1 || *f.limit != 2 || !f.before.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
				t.Errorf("history: %s, limit %d, before %v", body, *f.limit, *f.before)
			}
		}},
		{"history: bad before", "viewer", "/api/v1/drift/retail/sites/lyon/history?before=yesterday", 400, nil},
		{"history: bad limit", "viewer", "/api/v1/drift/retail/sites/lyon/history?limit=0", 400, nil},
		{"past report", "viewer", "/api/v1/drift/retail/sites/lyon/history/cd", 200, nil},
		{"unknown past report", "viewer", "/api/v1/drift/retail/sites/lyon/history/ef", 404, nil},
		{"unauthenticated", "", "/api/v1/drift/retail", 401, nil},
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

func TestDriftRoutesInternalError(t *testing.T) {
	t.Parallel()
	h, _, tok := driftHub(t, errors.New("db down"))
	for _, path := range []string{
		"/api/v1/drift/retail", "/api/v1/drift/retail/sites/lyon",
		"/api/v1/drift/retail/sites/lyon/history", "/api/v1/drift/retail/sites/lyon/history/cd",
	} {
		if rec := do(t, h, http.MethodGet, path, map[string]string{"Authorization": tok["viewer"]}); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}
