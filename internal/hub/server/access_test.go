package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// memTokens is an in-memory token store.
type memTokens struct {
	mu      sync.Mutex
	tokens  map[string]rbac.Token
	touched map[string]int
	err     error
}

func newMemTokens() *memTokens {
	return &memTokens{tokens: map[string]rbac.Token{}, touched: map[string]int{}}
}

func (m *memTokens) Get(_ context.Context, id string) (rbac.Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return rbac.Token{}, m.err
	}
	t, ok := m.tokens[id]
	if !ok {
		return t, rbac.ErrTokenNotFound
	}
	return t, nil
}

func (m *memTokens) Touch(_ context.Context, id string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.touched[id]++
	return nil
}

func (m *memTokens) Create(_ context.Context, t rbac.Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.tokens[t.ID] = t
	return nil
}

func (m *memTokens) List(context.Context) ([]rbac.Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	var out []rbac.Token
	for _, t := range m.tokens {
		out = append(out, t)
	}
	return out, nil
}

func (m *memTokens) Revoke(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	t, ok := m.tokens[id]
	if !ok || !t.RevokedAt.IsZero() {
		return rbac.ErrTokenNotFound
	}
	t.RevokedAt = at
	m.tokens[id] = t
	return nil
}

// issue stores a token with grant and returns its secret.
func (m *memTokens) issue(t *testing.T, name string, g rbac.Grant, mutate func(*rbac.Token)) string {
	t.Helper()
	raw, tok, err := IssueToken(name, g, 0, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&tok)
	}
	if err := m.Create(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	return raw
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func TestTokenAuth(t *testing.T) {
	t.Parallel()
	m := newMemTokens()
	viewer := m.issue(t, "viewer", rbac.Grant{Role: rbac.Viewer, Fleets: []string{"edge"}}, nil)
	revoked := m.issue(t, "old", rbac.Grant{Role: rbac.Admin}, func(tk *rbac.Token) { tk.RevokedAt = time.Now() })
	expired := m.issue(t, "exp", rbac.Grant{Role: rbac.Admin}, func(tk *rbac.Token) { tk.ExpiresAt = time.Now().Add(-time.Minute) })
	h := New(Options{Auth: Chain{StaticToken{Token: "dev"}, TokenAuth{Store: m, Now: time.Now}}, Tokens: m})

	rec := do(t, h, http.MethodGet, "/api/v1/whoami", bearer(viewer))
	var who whoamiJSON
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &who) != nil || who.Name != "viewer" || who.Role != "viewer" || len(who.Fleets) != 1 {
		t.Fatalf("whoami: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/whoami", bearer("dev")); !strings.Contains(rec.Body.String(), `"role":"admin"`) || !strings.Contains(rec.Body.String(), `"fleets":[]`) {
		t.Errorf("dev token whoami: %s", rec.Body.String())
	}
	// Change the secret's last two characters; about 1 in 1,024 secrets already end in "AA".
	wrong := viewer[:len(viewer)-2] + "AA"
	if wrong == viewer {
		wrong = viewer[:len(viewer)-2] + "BA"
	}
	for name, tok := range map[string]string{
		"revoked": revoked, "expired": expired, "wrong secret": wrong,
		"unknown": "bpt_0123456789abcdef." + strings.Repeat("A", 43), "malformed": "bpt_nope", "other": "something",
	} {
		if rec := do(t, h, http.MethodGet, "/api/v1/whoami", bearer(tok)); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s token: %d", name, rec.Code)
		}
	}
	if m.touched[strings.Split(strings.TrimPrefix(viewer, "bpt_"), ".")[0]] == 0 {
		t.Error("use not recorded")
	}
	// A viewer can't reach admin routes.
	if rec := do(t, h, http.MethodGet, "/api/v1/api-tokens", bearer(viewer)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "admin") {
		t.Errorf("viewer on admin route: %d %s", rec.Code, rec.Body.String())
	}
	// A store failure is a 401 to the caller, logged, not a crash.
	m.err = errors.New("db down")
	if rec := do(t, h, http.MethodGet, "/api/v1/whoami", bearer(viewer)); rec.Code != http.StatusUnauthorized {
		t.Errorf("store error: %d", rec.Code)
	}
}

func TestTokenRoutes(t *testing.T) {
	t.Parallel()
	m := newMemTokens()
	h := New(Options{Auth: Chain{StaticToken{Token: "dev"}, TokenAuth{Store: m}}, Tokens: m})
	post := func(tok, body string) (int, apiTokenJSON) {
		rec := doBody(t, h, http.MethodPost, "/api/v1/api-tokens", body, bearer(tok))
		var v apiTokenJSON
		_ = json.Unmarshal(rec.Body.Bytes(), &v)
		return rec.Code, v
	}
	code, created := post("dev", `{"name":"edge admin","role":"admin","fleets":["edge"],"expires_in":"24h"}`)
	if code != http.StatusCreated || !strings.HasPrefix(created.Token, "bpt_") || created.ExpiresAt == nil || created.CreatedBy != "dev-token" {
		t.Fatalf("create: %d %+v", code, created)
	}
	// The fleet-scoped admin can create within its fleet, not beyond it.
	if code, _ := post(created.Token, `{"name":"edge viewer","role":"viewer","fleets":["edge"]}`); code != http.StatusCreated {
		t.Errorf("scoped admin, own fleet: %d", code)
	}
	if code, _ := post(created.Token, `{"name":"everything","role":"viewer"}`); code != http.StatusForbidden {
		t.Errorf("scoped admin creating an all-fleets token: %d", code)
	}
	for body, want := range map[string]int{
		`not json`:                   http.StatusBadRequest,
		`{"name":"x","role":"root"}`: http.StatusBadRequest,
		`{"name":"x","role":"viewer","expires_in":"soon"}`: http.StatusBadRequest,
		`{"name":"","role":"viewer"}`:                      http.StatusBadRequest,
	} {
		if code, _ := post("dev", body); code != want {
			t.Errorf("create %s: %d, want %d", body, code, want)
		}
	}
	// Listing: the scoped admin sees only tokens within its fleets; never secrets.
	list := func(tok string) []apiTokenJSON {
		rec := do(t, h, http.MethodGet, "/api/v1/api-tokens", bearer(tok))
		var v struct{ Tokens []apiTokenJSON }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil || strings.Contains(rec.Body.String(), "bpt_") {
			t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
		}
		return v.Tokens
	}
	if n := len(list("dev")); n != 2 {
		t.Errorf("dev sees %d tokens, want 2", n)
	}
	// Revoking: all-fleets admins only; then the token stops working.
	if rec := do(t, h, http.MethodDelete, "/api/v1/api-tokens/"+created.ID, bearer(created.Token)); rec.Code != http.StatusForbidden {
		t.Errorf("scoped admin revoking: %d", rec.Code)
	}
	if rec := do(t, h, http.MethodDelete, "/api/v1/api-tokens/"+created.ID, bearer("dev")); rec.Code != http.StatusNoContent {
		t.Errorf("revoke: %d", rec.Code)
	}
	if rec := do(t, h, http.MethodDelete, "/api/v1/api-tokens/"+created.ID, bearer("dev")); rec.Code != http.StatusNotFound {
		t.Errorf("second revoke: %d", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/whoami", bearer(created.Token)); rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked token still works: %d", rec.Code)
	}
	// Store failures are 500s.
	m.err = errors.New("db down")
	if code, _ := post("dev", `{"name":"x","role":"viewer"}`); code != http.StatusInternalServerError {
		t.Errorf("create with store down: %d", code)
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/api-tokens", bearer("dev")); rec.Code != http.StatusInternalServerError {
		t.Errorf("list with store down: %d", rec.Code)
	}
	if rec := do(t, h, http.MethodDelete, "/api/v1/api-tokens/x", bearer("dev")); rec.Code != http.StatusInternalServerError {
		t.Errorf("revoke with store down: %d", rec.Code)
	}
}

func TestRegistrationNeedsAllFleets(t *testing.T) {
	t.Parallel()
	m := newMemTokens()
	scoped := m.issue(t, "edge admin", rbac.Grant{Role: rbac.Admin, Fleets: []string{"edge"}}, nil)
	h := New(Options{Auth: TokenAuth{Store: m}, Registrar: &fakeRegistrar{}})
	if rec := do(t, h, http.MethodGet, "/api/v1/registrations", bearer(scoped)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "all fleets") {
		t.Errorf("scoped admin on registration: %d %s", rec.Code, rec.Body.String())
	}
}

func TestIssueTokenInvalid(t *testing.T) {
	t.Parallel()
	if _, _, err := IssueToken("", rbac.Grant{Role: rbac.Viewer}, 0, "x", time.Now()); !errors.Is(err, rbac.ErrInvalid) {
		t.Errorf("err = %v", err)
	}
}

func doBody(t *testing.T, h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
