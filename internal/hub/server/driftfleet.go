package server

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
)

// Fleet-wide drift routes (#36, ADR-0027): the fleets a caller sees with
// their totals, a fleet's heatmap and its filter facets.

// Filter limits.
const (
	maxFilterGroups = 8
	maxFilterLabels = 8
)

// parseFilter reads the shared drift filter: ?layer=, ?state=, ?group=
// (repeated: any of), ?label=KEY=VALUE (repeated: all of), ?status=,
// ?stale= and the reserved ?fingerprint=. It returns a message for a 400
// if the query is malformed.
func parseFilter(q url.Values) (drift.Filter, string) {
	var f drift.Filter
	if l := q.Get("layer"); l != "" {
		var ok bool
		if f.Layer, ok = layerNames[l]; !ok {
			return f, "want ?layer= firmware, os, kubernetes, cni-csi, operators or workloads"
		}
	}
	if s := q.Get("state"); s != "" {
		if i := slices.IndexFunc(drift.States(), func(st drift.State) bool { return string(st) == s }); i >= 0 {
			f.State = drift.States()[i]
		} else {
			return f, "want ?state= in-sync, drifted, missing, unexpected or unknown"
		}
	}
	if q.Has("fingerprint") {
		return f, drift.ErrFingerprints.Error()
	}
	groups := q["group"]
	if len(groups) > maxFilterGroups {
		return f, "give at most " + strconv.Itoa(maxFilterGroups) + " ?group="
	}
	for _, g := range groups {
		if !identityLabelRE.MatchString(g) {
			return f, "want ?group= a desired-state group name, a DNS label"
		}
		if !slices.Contains(f.Groups, g) {
			f.Groups = append(f.Groups, g)
		}
	}
	if msg := parseLabels(q["label"], &f); msg != "" {
		return f, msg
	}
	switch st := drift.ReportStatus(q.Get("status")); st {
	case "", drift.StatusOK, drift.StatusDesiredInvalid:
		f.Status = st
	default:
		return f, "want ?status= ok or desired-invalid"
	}
	if raw := q.Get("stale"); raw != "" {
		stale, err := strconv.ParseBool(raw)
		if err != nil {
			return f, "want ?stale= true or false"
		}
		f.Stale = &stale
	}
	return f, ""
}

// parseLabels reads ?label=KEY=VALUE pairs into f, with the rule of PATCH
// .../labels.
func parseLabels(pairs []string, f *drift.Filter) string {
	if len(pairs) > maxFilterLabels {
		return "give at most " + strconv.Itoa(maxFilterLabels) + " ?label="
	}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || !labelKeyRE.MatchString(k) || len(v) > 256 {
			return "want ?label=KEY=VALUE: keys are 1-63 letters, digits and ._/-; values at most 256 characters"
		}
		if f.Labels == nil {
			f.Labels = map[string]string{}
		}
		if old, dup := f.Labels[k]; dup && old != v {
			return "?label= gives " + strconv.Quote(k) + " twice"
		}
		f.Labels[k] = v
	}
	return ""
}

// filterKey is a canonical form of f, for the cache: the order of query
// parameters doesn't change it.
func filterKey(f drift.Filter) string {
	v := url.Values{}
	if f.Layer != 0 {
		v.Set("layer", strconv.Itoa(int(f.Layer)))
	}
	if f.State != "" {
		v.Set("state", string(f.State))
	}
	groups := slices.Clone(f.Groups)
	slices.Sort(groups)
	v["group"] = groups
	for k, val := range f.Labels {
		v.Add("label", k+"="+val)
	}
	slices.Sort(v["label"])
	if f.Status != "" {
		v.Set("status", string(f.Status))
	}
	if f.Stale != nil {
		v.Set("stale", strconv.FormatBool(*f.Stale))
	}
	return v.Encode() // sorted by key
}

// fleetPath reads and checks the {fleet} path value: 400 if it isn't a
// fleet name, 404 if the caller can't see it.
func fleetPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	fleet := r.PathValue("fleet")
	if !identityLabelRE.MatchString(fleet) {
		badRequest(w, "want a fleet name, a DNS label")
		return "", false
	}
	if !scopeOf(r).Sees(fleet) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return "", false
	}
	return fleet, true
}

// DriftFleets is the fleets a caller sees, with their drift totals.
type DriftFleets struct {
	Fleets []drift.FleetTotals `json:"fleets"`
}

func (h driftHandlers) fleets(w http.ResponseWriter, r *http.Request) {
	totals, err := h.o.Drift.FleetTotals(r.Context(), scopeOf(r).Fleets)
	if err != nil {
		h.fail(w, r, "counting drift by fleet", err)
		return
	}
	writeJSON(w, http.StatusOK, DriftFleets{Fleets: totals})
}

// DriftHeatmap is a fleet's heatmap and when it was computed (it may be
// cached for up to driftCacheTTL).
type DriftHeatmap struct {
	drift.Heatmap
	ComputedAt time.Time `json:"computedAt"`
}

// DriftFacets is a fleet's filter facets and when they were computed.
type DriftFacets struct {
	drift.Facets
	ComputedAt time.Time `json:"computedAt"`
}

// heatmap serves ?by=group (the default), ?by=label:KEY or ?by=none, over
// the shared filter.
func (h driftHandlers) heatmap(w http.ResponseWriter, r *http.Request) {
	fleet, ok := fleetPath(w, r)
	if !ok {
		return
	}
	f, ok := filter(w, r)
	if !ok {
		return
	}
	by, label := drift.ByGroup, ""
	switch raw := r.URL.Query().Get("by"); {
	case raw == "" || raw == string(drift.ByGroup):
	case raw == string(drift.ByNone):
		by = drift.ByNone
	case strings.HasPrefix(raw, "label:") && labelKeyRE.MatchString(raw[len("label:"):]):
		by, label = drift.ByLabel, raw[len("label:"):]
	default:
		badRequest(w, "want ?by= group, none or label:KEY")
		return
	}
	key := "heatmap\x00" + fleet + "\x00" + string(by) + "\x00" + label + "\x00" + filterKey(f)
	h.cached(w, r, fleet, key, func(ctx context.Context, at time.Time) (any, any, error) {
		hm, err := h.o.Drift.Heatmap(ctx, fleet, f, by, label)
		return DriftHeatmap{Heatmap: hm, ComputedAt: at}, hm, err
	})
}

func (h driftHandlers) facets(w http.ResponseWriter, r *http.Request) {
	fleet, ok := fleetPath(w, r)
	if !ok {
		return
	}
	f, ok := filter(w, r)
	if !ok {
		return
	}
	h.cached(w, r, fleet, "facets\x00"+fleet+"\x00"+filterKey(f), func(ctx context.Context, at time.Time) (any, any, error) {
		fc, err := h.o.Drift.Facets(ctx, fleet, f)
		return DriftFacets{Facets: fc, ComputedAt: at}, fc, err
	})
}

// cached answers from the cache when the entry is younger than its TTL
// and the fleet's reports haven't moved since (Freshness), otherwise from
// compute, which returns the response and the part of it the ETag hashes
// (all but the time it was computed). It honours If-None-Match with 304.
func (h driftHandlers) cached(w http.ResponseWriter, r *http.Request, fleet, key string, compute func(ctx context.Context, at time.Time) (resp, content any, err error)) {
	n, newest, err := h.o.Drift.Freshness(r.Context(), fleet)
	if err != nil {
		h.fail(w, r, "probing drift", err)
		return
	}
	probe := strconv.Itoa(n) + "\x00" + newest.UTC().Format(time.RFC3339Nano)
	e, ok := h.cache.get(key, probe)
	if !ok {
		at := h.o.now().UTC()
		resp, content, err := compute(r.Context(), at)
		if err != nil {
			h.fail(w, r, "aggregating drift", err)
			return
		}
		body, err := json.Marshal(resp)
		if err != nil {
			h.fail(w, r, "encoding drift", err)
			return
		}
		hashed, _ := json.Marshal(content) // encodes if resp did
		sum := sha256.Sum256(hashed)
		e = driftCacheEntry{body: body, etag: `"` + hex.EncodeToString(sum[:16]) + `"`, probe: probe, at: at}
		h.cache.put(key, e)
	}
	w.Header().Set("ETag", e.etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if r.Header.Get("If-None-Match") == e.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(e.body, '\n'))
}

// Cache bounds (ADR-0027): one aggregation per fleet and filter per
// replica every 10 s at most, however many people have the page open.
const (
	driftCacheTTL     = 10 * time.Second
	driftCacheEntries = 128
)

type driftCacheEntry struct {
	body  []byte
	etag  string // a hash of body
	probe string // the fleet's Freshness when computed
	at    time.Time
}

// driftCache is a small LRU of encoded heatmaps and facets with a TTL.
type driftCache struct {
	now func() time.Time

	mu    sync.Mutex
	order *list.List // of *driftCacheItem, most recently used first
	items map[string]*list.Element
}

type driftCacheItem struct {
	key   string
	entry driftCacheEntry
}

func newDriftCache(now func() time.Time) *driftCache {
	return &driftCache{now: now, order: list.New(), items: map[string]*list.Element{}}
}

// get returns key's entry if it is younger than the TTL and was computed
// when the fleet's freshness was probe.
func (c *driftCache) get(key, probe string) (driftCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return driftCacheEntry{}, false
	}
	it, _ := el.Value.(*driftCacheItem)
	if it.entry.probe != probe || c.now().Sub(it.entry.at) >= driftCacheTTL {
		c.order.Remove(el)
		delete(c.items, key)
		return driftCacheEntry{}, false
	}
	c.order.MoveToFront(el)
	return it.entry, true
}

// put stores key's entry, evicting the least recently used past the bound.
func (c *driftCache) put(key string, e driftCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.Remove(el)
	}
	c.items[key] = c.order.PushFront(&driftCacheItem{key: key, entry: e})
	for c.order.Len() > driftCacheEntries {
		last := c.order.Back()
		it, _ := last.Value.(*driftCacheItem)
		c.order.Remove(last)
		delete(c.items, it.key)
	}
}
