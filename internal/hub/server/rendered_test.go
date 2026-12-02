package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

type fakeRendered struct{ err error }

func (f fakeRendered) Rendered(_ context.Context, id render.TargetID) (render.Stored, error) {
	if id.Site == "missing" {
		return render.Stored{}, render.ErrNotFound
	}
	return render.Stored{Result: render.Result{ID: id, Status: render.StatusOK, Digest: "ab", Body: json.RawMessage(`{"items":[]}`)}, Revision: 4}, f.err
}

func (f fakeRendered) Explain(_ context.Context, id render.TargetID, p desired.Path) ([]desired.TraceStep, error) {
	if id.Site == "nodesired" {
		return nil, render.ErrNoRevision
	}
	if p.String() == "os.unset" {
		return nil, f.err
	}
	return []desired.TraceStep{{ScopeRef: desired.ScopeRef{Scope: "Global", File: "global.yaml", Line: 3}, Action: desired.TraceSet, Value: json.RawMessage(`"1"`)}}, f.err
}

func renderedHub(t *testing.T, err error) (http.Handler, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":    m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil),
		"labviewer": m.issue(t, "lv", rbac.Grant{Role: rbac.Viewer, Fleets: []string{"lab"}}, nil),
	}
	return New(Options{Auth: TokenAuth{Store: m}, Rendered: fakeRendered{err: err}}), toks
}

func TestRenderedRoutes(t *testing.T) {
	t.Parallel()
	h, tok := renderedHub(t, nil)
	auth := func(who string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok[who]} }
	tests := []struct {
		name, who, path string
		code            int
		body            string
	}{
		{
			"rendered cluster", "viewer", "/api/v1/desired/retail/sites/lyon/rendered?cluster=edge", 200,
			`{"id":{"fleet":"retail","site":"lyon","cluster":"edge"},"status":"ok","digest":"ab","body":{"items":[]},"revision":4,"renderedAt":"0001-01-01T00:00:00Z","changedAt":"0001-01-01T00:00:00Z"}`,
		},
		{"not rendered", "viewer", "/api/v1/desired/retail/sites/missing/rendered", 404, `{"error":"not rendered"}`},
		{"another fleet", "labviewer", "/api/v1/desired/retail/sites/lyon/rendered", 404, `{"error":"not found"}`},
		{"bad cluster", "viewer", "/api/v1/desired/retail/sites/lyon/rendered?cluster=Edge_1", 400, ""},
		{
			"explain", "viewer", "/api/v1/desired/retail/sites/lyon/explain?path=os.sysctls%5Bvm.swappiness%5D.value", 200,
			`{"target":{"fleet":"retail","site":"lyon"},"path":"os.sysctls[vm.swappiness].value","steps":[{"scope":"Global","file":"global.yaml","line":3,"action":"set","value":"1"}]}`,
		},
		{
			"explain an unset path", "viewer", "/api/v1/desired/retail/sites/lyon/explain?path=os.unset", 200,
			`{"target":{"fleet":"retail","site":"lyon"},"path":"os.unset","steps":[]}`,
		},
		{"explain without a path", "viewer", "/api/v1/desired/retail/sites/lyon/explain", 400, ""},
		{"explain a malformed path", "viewer", "/api/v1/desired/retail/sites/lyon/explain?path=os%5B", 400, ""},
		{"no desired state", "viewer", "/api/v1/desired/retail/sites/nodesired/explain?path=os", 404, `{"error":"the fleet has no desired state"}`},
		{"unauthenticated", "", "/api/v1/desired/retail/sites/lyon/rendered", 401, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hdr := map[string]string{}
			if tt.who != "" {
				hdr = auth(tt.who)
			}
			rec := do(t, h, http.MethodGet, tt.path, hdr)
			if rec.Code != tt.code {
				t.Fatalf("code = %d, want %d: %s", rec.Code, tt.code, rec.Body)
			}
			if tt.body == "" {
				return
			}
			var got, want any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.body), &want); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("body (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRenderedRoutesInternalError(t *testing.T) {
	t.Parallel()
	h, tok := renderedHub(t, errors.New("db down"))
	for _, path := range []string{"/api/v1/desired/retail/sites/lyon/rendered", "/api/v1/desired/retail/sites/lyon/explain?path=os"} {
		rec := do(t, h, http.MethodGet, path, map[string]string{"Authorization": "Bearer " + tok["viewer"]})
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestRenderedRoutesDisabled(t *testing.T) {
	t.Parallel()
	m := newMemTokens()
	tok := m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil)
	rec := do(t, New(Options{Auth: TokenAuth{Store: m}}), http.MethodGet, "/api/v1/desired/retail/sites/lyon/rendered", map[string]string{"Authorization": "Bearer " + tok})
	if rec.Code != http.StatusNotFound {
		t.Errorf("without a reader: %d", rec.Code)
	}
}

// Revision and render routes share /api/v1/desired/{fleet}: registering
// both must not panic on overlapping patterns, and each must reach its own
// handler.
func TestRenderedAndRevisionRoutesCoexist(t *testing.T) {
	t.Parallel()
	m := newMemTokens()
	tok := m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil)
	h := New(Options{Auth: TokenAuth{Store: m}, Desired: &fakeDesired{}, Rendered: fakeRendered{}})
	auth := map[string]string{"Authorization": "Bearer " + tok}
	if rec := do(t, h, http.MethodGet, "/api/v1/desired/retail/sites/lyon/rendered", auth); rec.Code != http.StatusOK {
		t.Errorf("rendered: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/desired/retail/revisions", auth); rec.Code == http.StatusNotFound {
		t.Errorf("revisions: %d %s", rec.Code, rec.Body)
	}
}
