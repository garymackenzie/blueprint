package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// memSessions is an in-memory session store.
type memSessions struct {
	mu  sync.Mutex
	s   map[string]rbac.Session
	err error
}

func (m *memSessions) Create(_ context.Context, id []byte, s rbac.Session, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.s[string(id)] = s
	return nil
}

func (m *memSessions) Get(_ context.Context, id []byte, now time.Time) (rbac.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return rbac.Session{}, m.err
	}
	s, ok := m.s[string(id)]
	if !ok || !now.Before(s.ExpiresAt) {
		return rbac.Session{}, rbac.ErrSessionNotFound
	}
	return s, nil
}

func (m *memSessions) Delete(_ context.Context, id []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.s, string(id))
	return m.err
}

func sessionHub(t *testing.T) (http.Handler, *memSessions, *memTokens) {
	t.Helper()
	tokens := newMemTokens()
	sess := &memSessions{s: map[string]rbac.Session{}}
	auth := Chain{StaticToken{Token: "dev"}, TokenAuth{Store: tokens}, SessionAuth{Store: sess}}
	return New(Options{Auth: auth, Sessions: sess, Tokens: tokens, UI: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ui"))
	})}), sess, tokens
}

func req(h http.Handler, method, path, body string, hdr map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestSessionSignInAndOut(t *testing.T) {
	t.Parallel()
	h, sess, tokens := sessionHub(t)
	ui := map[string]string{UIHeader: "1"}
	viewer := tokens.issue(t, "ann", rbac.Grant{Role: rbac.Viewer, Fleets: []string{"lab"}}, nil)

	rec := req(h, http.MethodPost, "/api/v1/session", `{"token":"`+viewer+`"}`, ui)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"ann"`) {
		t.Fatalf("sign in: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]
	if cookie.Name != SessionCookie || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure || cookie.MaxAge <= 0 {
		t.Fatalf("cookie = %+v", cookie)
	}
	// The cookie authenticates, but only with the UI header (no CSRF).
	if r := req(h, http.MethodGet, "/api/v1/whoami", "", ui, cookie); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"fleets":["lab"]`) {
		t.Errorf("whoami by cookie: %d %s", r.Code, r.Body.String())
	}
	if r := req(h, http.MethodGet, "/api/v1/whoami", "", nil, cookie); r.Code != http.StatusUnauthorized {
		t.Errorf("cookie without the UI header: %d", r.Code)
	}
	// Revoking the token ends the session (the store joins on it; here, by hand).
	// Sign out deletes the session and clears the cookie.
	rec = req(h, http.MethodDelete, "/api/v1/session", "", ui, cookie)
	if rec.Code != http.StatusNoContent || rec.Result().Cookies()[0].MaxAge >= 0 || len(sess.s) != 0 {
		t.Fatalf("sign out: %d %+v %d", rec.Code, rec.Result().Cookies(), len(sess.s))
	}
	if r := req(h, http.MethodGet, "/api/v1/whoami", "", ui, cookie); r.Code != http.StatusUnauthorized {
		t.Errorf("after sign out: %d", r.Code)
	}
	// The dev token signs in as an admin over HTTPS: Secure cookie.
	rec = req(h, http.MethodPost, "/api/v1/session", `{"token":"dev"}`, map[string]string{UIHeader: "1", "X-Forwarded-Proto": "https"})
	if rec.Code != http.StatusOK || !rec.Result().Cookies()[0].Secure || !strings.Contains(rec.Body.String(), `"role":"admin"`) {
		t.Errorf("dev sign in over https: %d %+v", rec.Code, rec.Result().Cookies())
	}
}

func TestSessionRefusals(t *testing.T) {
	t.Parallel()
	h, sess, _ := sessionHub(t)
	ui := map[string]string{UIHeader: "1"}
	for name, c := range map[string]struct {
		method, body string
		hdr          map[string]string
		want         int
	}{
		"no UI header":        {http.MethodPost, `{"token":"dev"}`, nil, http.StatusForbidden},
		"bad JSON":            {http.MethodPost, `nope`, ui, http.StatusBadRequest},
		"empty token":         {http.MethodPost, `{"token":""}`, ui, http.StatusBadRequest},
		"wrong token":         {http.MethodPost, `{"token":"nope"}`, ui, http.StatusUnauthorized},
		"sign out, no head":   {http.MethodDelete, ``, nil, http.StatusForbidden},
		"sign out, no cookie": {http.MethodDelete, ``, ui, http.StatusNoContent},
	} {
		if rec := req(h, c.method, "/api/v1/session", c.body, c.hdr); rec.Code != c.want {
			t.Errorf("%s: %d, want %d", name, rec.Code, c.want)
		}
	}
	sess.err = errors.New("db down")
	if rec := req(h, http.MethodPost, "/api/v1/session", `{"token":"dev"}`, ui); rec.Code != http.StatusInternalServerError {
		t.Errorf("store down: %d", rec.Code)
	}
	if rec := req(h, http.MethodGet, "/api/v1/whoami", "", ui, &http.Cookie{Name: SessionCookie, Value: "x"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("store down on lookup: %d", rec.Code)
	}
	if rec := req(h, http.MethodDelete, "/api/v1/session", "", ui, &http.Cookie{Name: SessionCookie, Value: "x"}); rec.Code != http.StatusNoContent {
		t.Errorf("sign out with store down: %d", rec.Code)
	}
	// The UI is served at / for everything the API doesn't claim.
	if rec := req(h, http.MethodGet, "/sites/lab/x", "", nil); rec.Code != http.StatusOK || rec.Body.String() != "ui" {
		t.Errorf("ui: %d %q", rec.Code, rec.Body.String())
	}
}
