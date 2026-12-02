package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/inventory"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// ErrNotFound is what an InventoryReader returns for something that doesn't
// exist or that the caller's scope hides (the two look the same).
var ErrNotFound = errors.New("not found")

// InventoryReader answers the read API (store.Inventory, adapted).
type InventoryReader interface {
	Summary(ctx context.Context, sc inventory.Scope) (inventory.Summary, error)
	Sites(ctx context.Context, q inventory.SiteQuery) ([]inventory.Site, string, error)
	Site(ctx context.Context, sc inventory.Scope, fleet, site string) (inventory.SiteDetail, error)
	SetSiteLabels(ctx context.Context, fleet, site string, labels map[string]string) (map[string]string, error)
	Resources(ctx context.Context, sc inventory.Scope, fleet, site, cluster, node string, q inventory.ResourceQuery) ([]inventory.Resource, string, []inventory.Facet, error)
	Resource(ctx context.Context, sc inventory.Scope, fleet, site, cluster, node string, layer int, apiVersion, kind, namespace, name string) (inventory.Resource, json.RawMessage, error)
}

type inventoryHandlers struct {
	o   Options
	inv InventoryReader
}

func registerInventoryRoutes(o Options, route func(string, http.Handler)) {
	if o.Inventory == nil {
		return
	}
	h := inventoryHandlers{o: o, inv: o.Inventory}
	viewer := func(pattern string, f http.HandlerFunc) { route(pattern, requireRole(o, rbac.Viewer, f)) }
	viewer("GET /api/v1/fleet/summary", h.summary)
	viewer("GET /api/v1/sites", h.sites)
	viewer("GET /api/v1/sites/{fleet}/{site}", h.site)
	viewer("GET /api/v1/agents/{fleet}/{site}/{cluster}/{node}/resources", h.resources)
	viewer("GET /api/v1/agents/{fleet}/{site}/{cluster}/{node}/resource", h.resource)
	route("PATCH /api/v1/sites/{fleet}/{site}/labels", requireRole(o, rbac.Admin, http.HandlerFunc(h.setLabels)))
}

func scopeOf(r *http.Request) inventory.Scope {
	p, _ := PrincipalFrom(r.Context())
	return inventory.Scope{Fleets: p.Grant.Fleets}
}

func (h inventoryHandlers) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	h.o.Logger.ErrorContext(r.Context(), what, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func badRequest(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
}

func (h inventoryHandlers) summary(w http.ResponseWriter, r *http.Request) {
	sum, err := h.inv.Summary(r.Context(), scopeOf(r))
	if err != nil {
		h.fail(w, r, "summarising fleet", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (h inventoryHandlers) sites(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	q := inventory.SiteQuery{Scope: scopeOf(r), Fleet: qs.Get("fleet"), Search: qs.Get("q"), Status: inventory.SiteStatus(qs.Get("status"))}
	if q.Status != "" && !inventory.ValidSiteStatus(string(q.Status)) {
		badRequest(w, "status must be online, degraded, offline or unknown")
		return
	}
	if err := inventory.DecodeCursor(qs.Get("cursor"), &q.After); err != nil {
		badRequest(w, err.Error())
		return
	}
	q.Limit, _ = strconv.Atoi(qs.Get("limit"))
	sites, next, err := h.inv.Sites(r.Context(), q)
	if err != nil {
		h.fail(w, r, "listing sites", err)
		return
	}
	if sites == nil {
		sites = []inventory.Site{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": sites, "next": next})
}

func (h inventoryHandlers) site(w http.ResponseWriter, r *http.Request) {
	d, err := h.inv.Site(r.Context(), scopeOf(r), r.PathValue("fleet"), r.PathValue("site"))
	if err != nil {
		h.fail(w, r, "reading site", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

var labelKeyRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._/-]{0,61}[a-zA-Z0-9])?$`)

func (h inventoryHandlers) setLabels(w http.ResponseWriter, r *http.Request) {
	fleet, site := r.PathValue("fleet"), r.PathValue("site")
	if !scopeOf(r).Sees(fleet) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if !identityLabelRE.MatchString(fleet) || !identityLabelRE.MatchString(site) {
		badRequest(w, "fleet and site must be DNS labels")
		return
	}
	var req struct {
		Labels map[string]string `json:"labels"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody)).Decode(&req); err != nil {
		badRequest(w, "invalid JSON")
		return
	}
	if len(req.Labels) == 0 || len(req.Labels) > 64 {
		badRequest(w, "give 1-64 labels")
		return
	}
	for k, v := range req.Labels {
		if !labelKeyRE.MatchString(k) || len(v) > 256 {
			badRequest(w, "label keys are 1-63 letters, digits and ._/-; values at most 256 characters")
			return
		}
		if strings.HasPrefix(k, desired.LabelPrefix) && v != "" { // removing a stale one is allowed
			badRequest(w, desired.LabelPrefix+"* labels (approval, maintenance window) belong in the desired-state files (ADR-0020)")
			return
		}
	}
	labels, err := h.inv.SetSiteLabels(r.Context(), fleet, site, req.Labels)
	if err != nil {
		h.fail(w, r, "setting site labels", err)
		return
	}
	p, _ := PrincipalFrom(r.Context())
	h.o.Logger.InfoContext(r.Context(), "site labels set", "fleet", fleet, "site", site, "by", p.Name)
	writeJSON(w, http.StatusOK, map[string]any{"labels": labels})
}

var identityLabelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// agentPath reads an agent's identity from the path ("-" for an absent
// cluster or node).
func agentPath(r *http.Request) (fleet, site, cluster, node string) {
	dash := func(s string) string {
		if s == "-" {
			return ""
		}
		return s
	}
	return r.PathValue("fleet"), r.PathValue("site"), dash(r.PathValue("cluster")), dash(r.PathValue("node"))
}

func (h inventoryHandlers) resources(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	q := inventory.ResourceQuery{Kind: qs.Get("kind"), Search: qs.Get("q")}
	if l := qs.Get("layer"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 0 || n > 32767 {
			badRequest(w, "layer must be a layer number")
			return
		}
		q.Layer = n
	}
	if err := inventory.DecodeCursor(qs.Get("cursor"), &q.After); err != nil {
		badRequest(w, err.Error())
		return
	}
	q.Limit, _ = strconv.Atoi(qs.Get("limit"))
	fleet, site, cluster, node := agentPath(r)
	rs, next, facets, err := h.inv.Resources(r.Context(), scopeOf(r), fleet, site, cluster, node, q)
	if err != nil {
		h.fail(w, r, "listing resources", err)
		return
	}
	if rs == nil {
		rs = []inventory.Resource{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"resources": rs, "next": next, "facets": facets})
}

func (h inventoryHandlers) resource(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	layer, err := strconv.Atoi(qs.Get("layer"))
	if err != nil || qs.Get("kind") == "" || qs.Get("name") == "" {
		badRequest(w, "layer, kind and name are required (api_version and namespace may be empty)")
		return
	}
	fleet, site, cluster, node := agentPath(r)
	meta, body, err := h.inv.Resource(r.Context(), scopeOf(r), fleet, site, cluster, node, layer, qs.Get("api_version"), qs.Get("kind"), qs.Get("namespace"), qs.Get("name"))
	if err != nil {
		h.fail(w, r, "reading resource", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resource": meta, "body": body})
}
