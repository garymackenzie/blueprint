package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

type fakeTrust struct {
	mu     sync.Mutex
	set    []string
	fleets []string
	setErr error
	err    error
}

func (f *fakeTrust) List(_ context.Context, fleets []string) ([]RelayTrustView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fleets = fleets
	return nil, f.err
}

func (f *fakeTrust) Get(_ context.Context, fleet string) (RelayTrustView, error) {
	return RelayTrustView{Fleet: fleet, Trust: "blind", History: []TrustChangeView{{Trust: "blind", ChangedBy: "ana"}}}, f.err
}

func (f *fakeTrust) Set(_ context.Context, fleet, trust, by, tokenID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set = append(f.set, fleet+" "+trust+" "+by+" "+tokenID)
	return f.setErr
}

func TestRelayTrustRoutes(t *testing.T) {
	t.Parallel()
	m := newMemTokens()
	tok := map[string]string{
		"viewer":   m.issue(t, "v", rbac.Grant{Role: rbac.Viewer}, nil),
		"operator": m.issue(t, "o", rbac.Grant{Role: rbac.Operator}, nil),
		"admin":    m.issue(t, "ana", rbac.Grant{Role: rbac.Admin}, nil),
		"labadmin": m.issue(t, "la", rbac.Grant{Role: rbac.Admin, Fleets: []string{"lab"}}, nil),
	}
	ft := &fakeTrust{}
	h := New(Options{Auth: TokenAuth{Store: m}, RelayTrust: ft})

	if rec := do(t, h, http.MethodGet, "/api/v1/relay-trust", bearer(tok["viewer"])); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default":"blind"`) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/relay-trust", bearer(tok["labadmin"])); rec.Code != http.StatusOK || len(ft.fleets) != 1 || ft.fleets[0] != "lab" {
		t.Fatalf("scoped list: %d %v", rec.Code, ft.fleets)
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/relay-trust/retail", bearer(tok["viewer"])); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"changed_by":"ana"`) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	tests := []struct {
		name, tok, path, body string
		want                  int
	}{
		{"admin turns trust on", "admin", "/api/v1/relay-trust/retail", `{"trust":"trusted"}`, http.StatusOK},
		{"and off", "admin", "/api/v1/relay-trust/retail", `{"trust":"blind"}`, http.StatusOK},
		{"operators can't", "operator", "/api/v1/relay-trust/retail", `{"trust":"trusted"}`, http.StatusForbidden},
		{"viewers can't", "viewer", "/api/v1/relay-trust/retail", `{"trust":"trusted"}`, http.StatusForbidden},
		{"another fleet's admin can't", "labadmin", "/api/v1/relay-trust/retail", `{"trust":"trusted"}`, http.StatusNotFound},
		{"own fleet", "labadmin", "/api/v1/relay-trust/lab", `{"trust":"trusted"}`, http.StatusOK},
		{"unknown mode", "admin", "/api/v1/relay-trust/retail", `{"trust":"sometimes"}`, http.StatusBadRequest},
		{"unknown field", "admin", "/api/v1/relay-trust/retail", `{"trust":"trusted","why":"x"}`, http.StatusBadRequest},
		{"bad fleet", "admin", "/api/v1/relay-trust/Bad_Fleet", `{"trust":"trusted"}`, http.StatusBadRequest},
	}
	for _, tc := range tests {
		if rec := doBody(t, h, http.MethodPut, tc.path, tc.body, bearer(tok[tc.tok])); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
		}
	}
	ft.mu.Lock()
	if len(ft.set) != 3 || !strings.HasPrefix(ft.set[0], "retail trusted ana ") || !strings.HasPrefix(ft.set[2], "lab trusted la ") {
		t.Fatalf("stored %v", ft.set)
	}
	ft.mu.Unlock()

	ft.setErr = ErrTrustUnavailable
	if rec := doBody(t, h, http.MethodPut, "/api/v1/relay-trust/retail", `{"trust":"trusted"}`, bearer(tok["admin"])); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "NATS") {
		t.Fatalf("unavailable: %d %s", rec.Code, rec.Body)
	}
	ft.setErr, ft.err = errors.New("db down"), errors.New("db down")
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/v1/relay-trust/retail", `{"trust":"blind"}`},
		{http.MethodGet, "/api/v1/relay-trust/retail", ""},
		{http.MethodGet, "/api/v1/relay-trust", ""},
	} {
		if rec := doBody(t, h, r.method, r.path, r.body, bearer(tok["admin"])); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s with the store down: %d", r.method, r.path, rec.Code)
		}
	}
}
