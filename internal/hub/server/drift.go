package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// ErrBadCursor is what a DriftReader returns for a cursor it didn't issue.
var ErrBadCursor = errors.New("bad cursor")

// DriftReader serves drift reports (#33, ADR-0026). Missing reports are
// render.ErrNotFound.
type DriftReader interface {
	// List returns fleet's reports, most drift first, a page at a time.
	List(ctx context.Context, fleet string, f drift.Filter, after string, limit int) ([]drift.Summary, string, error)
	// Get returns a target's current report.
	Get(ctx context.Context, id render.TargetID) (drift.Stored, error)
	// History lists a target's past reports recorded before before (zero:
	// now), newest first.
	History(ctx context.Context, id render.TargetID, before time.Time, limit int) ([]drift.HistoryEntry, error)
	// HistoryReport returns a target's past report with digest.
	HistoryReport(ctx context.Context, id render.TargetID, digest string) (drift.Stored, error)
	// Heatmap counts fleet's drift by row and layer (ADR-0027).
	Heatmap(ctx context.Context, fleet string, f drift.Filter, by drift.HeatmapBy, label string) (drift.Heatmap, error)
	// Facets lists the groups and site labels fleet's drift can be
	// filtered by.
	Facets(ctx context.Context, fleet string, f drift.Filter) (drift.Facets, error)
	// FleetTotals counts the targets of each of fleets (all if empty).
	FleetTotals(ctx context.Context, fleets []string) ([]drift.FleetTotals, error)
	// Freshness returns fleet's report count and newest change; if
	// neither moved, its drift didn't change.
	Freshness(ctx context.Context, fleet string) (int, time.Time, error)
}

// DriftList is a page of a fleet's reports.
type DriftList struct {
	Targets []drift.Summary `json:"targets"`
	// Next is the cursor for the next page (?after=); empty on the last.
	Next string `json:"next,omitempty"`
}

// DriftHistory is a page of a target's past reports.
type DriftHistory struct {
	Target  render.TargetID      `json:"target"`
	Entries []drift.HistoryEntry `json:"entries"`
}

// Page sizes.
const (
	defaultDriftList, maxDriftList       = 100, 1000
	defaultDriftHistory, maxDriftHistory = 50, 500
)

// layerNames are the ?layer= values: the desired-state sections.
var layerNames = map[string]desired.Layer{
	"firmware": desired.LayerFirmware, "os": desired.LayerOS, "kubernetes": desired.LayerKubernetes,
	"cni-csi": desired.LayerCNICSI, "operators": desired.LayerOperators, "workloads": desired.LayerWorkloads,
}

func registerDriftRoutes(o Options, route func(string, http.Handler)) {
	if o.Drift == nil {
		return
	}
	h := driftHandlers{o: o, targets: renderedHandlers{o: o}, cache: newDriftCache(o.now)}
	route("GET /api/v1/drift", requireRole(o, rbac.Viewer, http.HandlerFunc(h.fleets)))
	route("GET /api/v1/drift/{fleet}", requireRole(o, rbac.Viewer, http.HandlerFunc(h.list)))
	route("GET /api/v1/drift/{fleet}/heatmap", requireRole(o, rbac.Viewer, http.HandlerFunc(h.heatmap)))
	route("GET /api/v1/drift/{fleet}/facets", requireRole(o, rbac.Viewer, http.HandlerFunc(h.facets)))
	route("GET /api/v1/drift/{fleet}/sites/{site}", requireRole(o, rbac.Viewer, http.HandlerFunc(h.report)))
	route("GET /api/v1/drift/{fleet}/sites/{site}/history", requireRole(o, rbac.Viewer, http.HandlerFunc(h.history)))
	route("GET /api/v1/drift/{fleet}/sites/{site}/history/{digest}", requireRole(o, rbac.Viewer, http.HandlerFunc(h.past)))
}

type driftHandlers struct {
	o       Options
	targets renderedHandlers // target parsing and scope, as for renders
	cache   *driftCache      // heatmaps and facets
}

// filter reads the shared drift filter (parseFilter), answering 400 if
// it is malformed.
func filter(w http.ResponseWriter, r *http.Request) (drift.Filter, bool) {
	f, msg := parseFilter(r.URL.Query())
	if msg != "" {
		badRequest(w, msg)
		return f, false
	}
	return f, true
}

// limit reads ?limit=, def when absent.
func limit(w http.ResponseWriter, r *http.Request, def, most int) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > most {
		badRequest(w, "want ?limit= from 1 to "+strconv.Itoa(most))
		return 0, false
	}
	return n, true
}

func (h driftHandlers) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	if errors.Is(err, render.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no drift report"})
		return
	}
	if errors.Is(err, drift.ErrFingerprints) {
		badRequest(w, err.Error())
		return
	}
	h.o.Logger.ErrorContext(r.Context(), what, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func (h driftHandlers) list(w http.ResponseWriter, r *http.Request) {
	fleet, ok := fleetPath(w, r)
	if !ok {
		return
	}
	f, ok := filter(w, r)
	if !ok {
		return
	}
	n, ok := limit(w, r, defaultDriftList, maxDriftList)
	if !ok {
		return
	}
	targets, next, err := h.o.Drift.List(r.Context(), fleet, f, r.URL.Query().Get("after"), n)
	if errors.Is(err, ErrBadCursor) {
		badRequest(w, "?after= must be a cursor from a previous page")
		return
	}
	if err != nil {
		h.fail(w, r, "listing drift reports", err)
		return
	}
	writeJSON(w, http.StatusOK, DriftList{Targets: targets, Next: next})
}

// report is a target's current report, its entries narrowed by the filter
// (the layer summaries and invariants stay whole).
func (h driftHandlers) report(w http.ResponseWriter, r *http.Request) {
	id, ok := h.targets.target(w, r)
	if !ok {
		return
	}
	f, ok := filter(w, r)
	if !ok {
		return
	}
	st, err := h.o.Drift.Get(r.Context(), id)
	if err != nil {
		h.fail(w, r, "reading a drift report", err)
		return
	}
	if f.NarrowsEntries() && st.Report != nil {
		entries := []drift.Entry{}
		for _, e := range st.Report.Entries {
			if f.Matches(e) {
				entries = append(entries, e)
			}
		}
		st.Report.Entries = entries
	}
	writeJSON(w, http.StatusOK, st)
}

func (h driftHandlers) history(w http.ResponseWriter, r *http.Request) {
	id, ok := h.targets.target(w, r)
	if !ok {
		return
	}
	n, ok := limit(w, r, defaultDriftHistory, maxDriftHistory)
	if !ok {
		return
	}
	var before time.Time
	if raw := r.URL.Query().Get("before"); raw != "" {
		var err error
		if before, err = time.Parse(time.RFC3339Nano, raw); err != nil {
			badRequest(w, "want ?before= an RFC 3339 time, e.g. a recordedAt from the previous page")
			return
		}
	}
	entries, err := h.o.Drift.History(r.Context(), id, before, n)
	if err != nil {
		h.fail(w, r, "reading drift history", err)
		return
	}
	writeJSON(w, http.StatusOK, DriftHistory{Target: id, Entries: entries})
}

func (h driftHandlers) past(w http.ResponseWriter, r *http.Request) {
	id, ok := h.targets.target(w, r)
	if !ok {
		return
	}
	st, err := h.o.Drift.HistoryReport(r.Context(), id, r.PathValue("digest"))
	if err != nil {
		h.fail(w, r, "reading a past drift report", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
