package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

type fakePolicies struct {
	mu       sync.Mutex
	listArgs []any
	set      []PolicyView
	cleared  []PolicyScope
	changed  []string
	clearErr error
	err      error
}

func (f *fakePolicies) List(_ context.Context, fleets []string, fleet string) ([]PolicyView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listArgs = []any{fleets, fleet}
	return nil, f.err
}

func (f *fakePolicies) Set(_ context.Context, p PolicyView) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set = append(f.set, p)
	return 7, f.err
}

func (f *fakePolicies) Clear(_ context.Context, sc PolicyScope, _, _ string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, sc)
	return 8, f.clearErr
}

func (f *fakePolicies) Effective(_ context.Context, id *agentv1.Identity) (EffectivePolicyView, error) {
	return EffectivePolicyView{Source: "site", Version: 3, WriteLocked: id.GetSite() == "locked", Capabilities: []string{"mcp"}}, f.err
}

func (f *fakePolicies) Changed(_ context.Context, fleet string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changed = append(f.changed, fleet)
}

func policyHub(t *testing.T) (http.Handler, *fakePolicies, map[string]string) {
	t.Helper()
	m := newMemTokens()
	toks := map[string]string{
		"viewer":   m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil),
		"operator": m.issue(t, "o", rbac.Grant{Role: rbac.Operator}, nil),
		"admin":    m.issue(t, "ana", rbac.Grant{Role: rbac.Admin}, nil),
		"labadmin": m.issue(t, "la", rbac.Grant{Role: rbac.Admin, Fleets: []string{"lab"}}, nil),
	}
	fp := &fakePolicies{}
	return New(Options{Auth: TokenAuth{Store: m}, Policies: fp}), fp, toks
}

func TestPolicySetAndClear(t *testing.T) {
	t.Parallel()
	h, fp, tok := policyHub(t)
	tests := []struct {
		path  string
		want  PolicyScope
		level string
	}{
		{"/api/v1/tool-policies/retail/-/-/-", PolicyScope{Fleet: "retail", Level: "fleet"}, "fleet"},
		{"/api/v1/tool-policies/retail/lyon/-/-", PolicyScope{Fleet: "retail", Site: "lyon", Level: "site"}, "site"},
		{"/api/v1/tool-policies/retail/lyon/edge/-", PolicyScope{Fleet: "retail", Site: "lyon", Cluster: "edge", Level: "agent"}, "agent"},
		{"/api/v1/tool-policies/retail/lyon/-/pi-1", PolicyScope{Fleet: "retail", Site: "lyon", Node: "pi-1", Level: "agent"}, "agent"},
	}
	for _, tc := range tests {
		rec := doBody(t, h, http.MethodPut, tc.path, `{"disabled_tools":["get_logs","get_events","get_logs"],"allow_read_write":true}`, bearer(tok["admin"]))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":7`) || !strings.Contains(rec.Body.String(), `"level":"`+tc.level+`"`) {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		got := fp.set[len(fp.set)-1]
		if diff := cmp.Diff(tc.want, got.Scope); diff != "" {
			t.Errorf("%s scope (-want +got):\n%s", tc.path, diff)
		}
		if diff := cmp.Diff([]string{"get_events", "get_logs"}, got.DisabledTools); diff != "" || !got.AllowReadWrite || got.UpdatedBy != "ana" || got.TokenID == "" {
			t.Errorf("%s policy %+v %s", tc.path, got, diff)
		}
	}
	if rec := doBody(t, h, http.MethodDelete, "/api/v1/tool-policies/retail/lyon/-/-", "", bearer(tok["admin"])); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"version":8`) || fp.cleared[0].Level != "site" {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body.String())
	}
	if diff := cmp.Diff([]string{"retail", "retail", "retail", "retail", "retail"}, fp.changed); diff != "" {
		t.Fatalf("changes delivered (-want +got):\n%s", diff)
	}
	fp.clearErr = ErrNoPolicy
	if rec := doBody(t, h, http.MethodDelete, "/api/v1/tool-policies/retail/paris/-/-", "", bearer(tok["admin"])); rec.Code != http.StatusNotFound {
		t.Fatalf("clear missing: %d", rec.Code)
	}
}

func TestPolicyRefusals(t *testing.T) {
	t.Parallel()
	h, fp, tok := policyHub(t)
	tests := []struct {
		name, method, path, body, token string
		want                            int
	}{
		{"operator may not set", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{}`, "operator", http.StatusForbidden},
		{"other fleet", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{}`, "labadmin", http.StatusNotFound},
		{"cluster without site", http.MethodPut, "/api/v1/tool-policies/retail/-/edge/-", `{}`, "admin", http.StatusBadRequest},
		{"bad label", http.MethodPut, "/api/v1/tool-policies/Retail/-/-/-", `{}`, "admin", http.StatusBadRequest},
		{"bad tool", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{"disabled_tools":["Get-Logs"]}`, "admin", http.StatusBadRequest},
		{"too many tools", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{"disabled_tools":[` + strings.Repeat(`"t",`, 64) + `"t"]}`, "admin", http.StatusBadRequest},
		{"bad JSON", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{`, "admin", http.StatusBadRequest},
		{"misspelt field", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{"disable_tools":["get_logs"]}`, "admin", http.StatusBadRequest},
		{"trailing data", http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{} {}`, "admin", http.StatusBadRequest},
		{"viewer may not clear", http.MethodDelete, "/api/v1/tool-policies/retail/-/-/-", "", "viewer", http.StatusForbidden},
		{"list bad fleet", http.MethodGet, "/api/v1/tool-policies?fleet=Bad!", "", "viewer", http.StatusBadRequest},
	}
	for _, tc := range tests {
		if rec := doBody(t, h, tc.method, tc.path, tc.body, bearer(tok[tc.token])); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	if len(fp.set) != 0 || len(fp.changed) != 0 {
		t.Fatalf("refused requests changed something: %v %v", fp.set, fp.changed)
	}
}

func TestPolicyRead(t *testing.T) {
	t.Parallel()
	h, fp, tok := policyHub(t)
	rec := do(t, h, http.MethodGet, "/api/v1/tool-policies?fleet=lab", bearer(tok["labadmin"]))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"policies":[]`) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if fleets := fp.listArgs[0].([]string); len(fleets) != 1 || fleets[0] != "lab" || fp.listArgs[1] != "lab" {
		t.Fatalf("list args = %v", fp.listArgs)
	}
	rec = do(t, h, http.MethodGet, "/api/v1/agents/retail/locked/edge/-/tool-policy", bearer(tok["viewer"]))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"write_locked":true`) || !strings.Contains(rec.Body.String(), `"source":"site"`) {
		t.Fatalf("effective: %d %s", rec.Code, rec.Body.String())
	}
	fp.err = errors.New("db down")
	for _, path := range []string{"/api/v1/tool-policies", "/api/v1/agents/retail/lyon/edge/-/tool-policy"} {
		if rec = do(t, h, http.MethodGet, path, bearer(tok["viewer"])); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s with a store error: %d", path, rec.Code)
		}
	}
	if rec = doBody(t, h, http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{}`, bearer(tok["admin"])); rec.Code != http.StatusInternalServerError {
		t.Fatalf("set with a store error: %d", rec.Code)
	}
	fp.clearErr = errors.New("db down")
	if rec = doBody(t, h, http.MethodDelete, "/api/v1/tool-policies/retail/-/-/-", "", bearer(tok["admin"])); rec.Code != http.StatusInternalServerError {
		t.Fatalf("clear with a store error: %d", rec.Code)
	}
}

func TestPolicySetEmptyListIsAList(t *testing.T) {
	t.Parallel()
	h, _, tok := policyHub(t)
	rec := doBody(t, h, http.MethodPut, "/api/v1/tool-policies/retail/-/-/-", `{}`, bearer(tok["admin"]))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"disabled_tools":[]`) {
		t.Fatalf("empty set: %d %s", rec.Code, rec.Body.String())
	}
}
