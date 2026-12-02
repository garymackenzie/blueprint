package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/inventory"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// fakeInventory records queries and returns canned answers.
type fakeInventory struct {
	err       error
	lastScope inventory.Scope
	lastSites inventory.SiteQuery
	lastRes   inventory.ResourceQuery
	agent     [4]string
	labels    map[string]string
}

func (f *fakeInventory) Summary(_ context.Context, sc inventory.Scope) (inventory.Summary, error) {
	f.lastScope = sc
	return inventory.Summary{Sites: 3}, f.err
}

func (f *fakeInventory) Sites(_ context.Context, q inventory.SiteQuery) ([]inventory.Site, string, error) {
	f.lastSites = q
	return nil, "next-cursor", f.err
}

func (f *fakeInventory) Site(_ context.Context, sc inventory.Scope, fleet, site string) (inventory.SiteDetail, error) {
	f.lastScope = sc
	if f.err != nil {
		return inventory.SiteDetail{}, f.err
	}
	return inventory.SiteDetail{Site: inventory.Site{Fleet: fleet, Name: site, Status: inventory.SiteOnline}}, nil
}

func (f *fakeInventory) SetSiteLabels(_ context.Context, _, _ string, labels map[string]string) (map[string]string, error) {
	f.labels = labels
	return labels, f.err
}

func (f *fakeInventory) Resources(_ context.Context, sc inventory.Scope, fleet, site, cluster, node string, q inventory.ResourceQuery) ([]inventory.Resource, string, []inventory.Facet, error) {
	f.lastScope, f.lastRes, f.agent = sc, q, [4]string{fleet, site, cluster, node}
	return nil, "", []inventory.Facet{{Layer: 2, Kind: "Package", Count: 1}}, f.err
}

func (f *fakeInventory) Resource(_ context.Context, sc inventory.Scope, fleet, site, cluster, node string, layer int, apiVersion, kind, namespace, name string) (inventory.Resource, json.RawMessage, error) {
	f.lastScope, f.agent = sc, [4]string{fleet, site, cluster, node}
	return inventory.Resource{Layer: layer, APIVersion: apiVersion, Kind: kind, Namespace: namespace, Name: name}, json.RawMessage(`{"a":1}`), f.err
}

func inventoryHub(t *testing.T) (http.Handler, *fakeInventory, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":    m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil),
		"labviewer": m.issue(t, "lv", rbac.Grant{Role: rbac.Viewer, Fleets: []string{"lab"}}, nil),
		"admin":     m.issue(t, "a", rbac.Grant{Role: rbac.Admin}, nil),
		"labadmin":  m.issue(t, "la", rbac.Grant{Role: rbac.Admin, Fleets: []string{"lab"}}, nil),
	}
	inv := &fakeInventory{}
	return New(Options{Auth: TokenAuth{Store: m}, Inventory: inv}), inv, toks
}

func TestInventoryRoutes(t *testing.T) {
	t.Parallel()
	h, inv, tok := inventoryHub(t)
	if rec := do(t, h, http.MethodGet, "/api/v1/fleet/summary", bearer(tok["labviewer"])); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sites":3`) ||
		len(inv.lastScope.Fleets) != 1 {
		t.Errorf("summary: %d %s scope %v", rec.Code, rec.Body.String(), inv.lastScope)
	}
	rec := do(t, h, http.MethodGet, "/api/v1/sites?fleet=lab&q=store&status=degraded&limit=20&cursor="+inventory.EncodeCursor(inventory.SiteCursor{Fleet: "lab", Site: "a"}), bearer(tok["viewer"]))
	q := inv.lastSites
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sites":[]`) || !strings.Contains(rec.Body.String(), `"next":"next-cursor"`) ||
		q.Fleet != "lab" || q.Search != "store" || q.Status != inventory.SiteDegraded || q.Limit != 20 || q.After.Site != "a" {
		t.Errorf("sites: %d %s %+v", rec.Code, rec.Body.String(), q)
	}
	for _, path := range []string{
		"/api/v1/sites?status=sideways", "/api/v1/sites?cursor=!!", "/api/v1/agents/lab/s/-/n/resources?layer=x",
		"/api/v1/agents/lab/s/-/n/resources?cursor=!!", "/api/v1/agents/lab/s/-/n/resource?layer=2&kind=K",
	} {
		if r := do(t, h, http.MethodGet, path, bearer(tok["viewer"])); r.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", path, r.Code)
		}
	}
	if r := do(t, h, http.MethodGet, "/api/v1/sites/lab/store-1", bearer(tok["viewer"])); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"site":"store-1"`) {
		t.Errorf("site: %d %s", r.Code, r.Body.String())
	}
	rec = do(t, h, http.MethodGet, "/api/v1/agents/lab/store-1/-/pi-1/resources?layer=2&kind=Package&q=ssh", bearer(tok["viewer"]))
	if rec.Code != http.StatusOK || inv.agent != [4]string{"lab", "store-1", "", "pi-1"} || inv.lastRes.Layer != 2 || inv.lastRes.Kind != "Package" ||
		!strings.Contains(rec.Body.String(), `"facets":[{"layer":2,"kind":"Package","count":1}]`) {
		t.Errorf("resources: %d %s %v %+v", rec.Code, rec.Body.String(), inv.agent, inv.lastRes)
	}
	rec = do(t, h, http.MethodGet, "/api/v1/agents/lab/store-1/k3s/-/resource?layer=3&api_version=v1&kind=Node&name=a", bearer(tok["viewer"]))
	if rec.Code != http.StatusOK || inv.agent != [4]string{"lab", "store-1", "k3s", ""} || !strings.Contains(rec.Body.String(), `"body":{"a":1}`) {
		t.Errorf("resource: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/sites", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: %d", rec.Code)
	}
}

func TestInventoryErrors(t *testing.T) {
	t.Parallel()
	h, inv, tok := inventoryHub(t)
	inv.err = ErrNotFound
	for _, path := range []string{"/api/v1/sites/lab/x", "/api/v1/agents/lab/x/-/n/resources", "/api/v1/agents/lab/x/-/n/resource?layer=1&api_version=v&kind=k&name=n"} {
		if rec := do(t, h, http.MethodGet, path, bearer(tok["viewer"])); rec.Code != http.StatusNotFound {
			t.Errorf("%s not found: %d", path, rec.Code)
		}
	}
	inv.err = errors.New("db down")
	for _, path := range []string{
		"/api/v1/fleet/summary", "/api/v1/sites", "/api/v1/sites/lab/x", "/api/v1/agents/lab/x/-/n/resources",
		"/api/v1/agents/lab/x/-/n/resource?layer=1&api_version=v&kind=k&name=n",
	} {
		if rec := do(t, h, http.MethodGet, path, bearer(tok["viewer"])); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "db down") {
			t.Errorf("%s with db down: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := doBody(t, h, http.MethodPatch, "/api/v1/sites/lab/x/labels", `{"labels":{"a":"b"}}`, bearer(tok["admin"])); rec.Code != http.StatusInternalServerError {
		t.Errorf("labels with db down: %d", rec.Code)
	}
}

func TestSiteLabels(t *testing.T) {
	t.Parallel()
	h, inv, tok := inventoryHub(t)
	patch := func(who, path, body string) int {
		return doBody(t, h, http.MethodPatch, path, body, bearer(tok[who])).Code
	}
	if code := patch("admin", "/api/v1/sites/lab/store-1/labels", `{"labels":{"lat":"51.5","lon":"-0.1","region":""}}`); code != http.StatusOK || inv.labels["lat"] != "51.5" {
		t.Errorf("set labels: %d %v", code, inv.labels)
	}
	if code := patch("admin", "/api/v1/sites/lab/store-1/labels", `{"labels":{"blueprint.io/approval":"never"}}`); code != http.StatusBadRequest {
		t.Errorf("a policy label in the inventory: %d, want 400 (ADR-0020)", code)
	}
	if code := patch("admin", "/api/v1/sites/lab/store-1/labels", `{"labels":{"blueprint.io/approval":""}}`); code != http.StatusOK {
		t.Errorf("removing a stale policy label: %d", code)
	}
	if code := patch("labadmin", "/api/v1/sites/lab/store-1/labels", `{"labels":{"a":"b"}}`); code != http.StatusOK {
		t.Errorf("lab admin in its fleet: %d", code)
	}
	cases := map[string]struct {
		who, path, body string
		want            int
	}{
		"viewer":        {"viewer", "/api/v1/sites/lab/s/labels", `{"labels":{"a":"b"}}`, http.StatusForbidden},
		"other fleet":   {"labadmin", "/api/v1/sites/edge/s/labels", `{"labels":{"a":"b"}}`, http.StatusNotFound},
		"bad site name": {"admin", "/api/v1/sites/lab/Bad_Site/labels", `{"labels":{"a":"b"}}`, http.StatusBadRequest},
		"bad json":      {"admin", "/api/v1/sites/lab/s/labels", `nope`, http.StatusBadRequest},
		"no labels":     {"admin", "/api/v1/sites/lab/s/labels", `{"labels":{}}`, http.StatusBadRequest},
		"bad key":       {"admin", "/api/v1/sites/lab/s/labels", `{"labels":{"<x>":"b"}}`, http.StatusBadRequest},
		"long value":    {"admin", "/api/v1/sites/lab/s/labels", `{"labels":{"a":"` + strings.Repeat("x", 300) + `"}}`, http.StatusBadRequest},
	}
	for name, c := range cases {
		if code := patch(c.who, c.path, c.body); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
}
