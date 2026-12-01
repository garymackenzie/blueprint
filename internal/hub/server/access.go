package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// TokenStore is where operator API tokens live (store.APITokens).
type TokenStore interface {
	Get(ctx context.Context, id string) (rbac.Token, error)
	Touch(ctx context.Context, id string, at time.Time) error
}

// TokenAuth authenticates "Authorization: Bearer bpt_..." API tokens.
type TokenAuth struct {
	Store TokenStore
	Now   func() time.Time
}

// Authenticate looks the token up and compares its secret in constant time.
func (a TokenAuth) Authenticate(r *http.Request) (Principal, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(raw, rbac.TokenPrefix) {
		return Principal{}, ErrUnauthenticated
	}
	id, hash, err := rbac.ParseToken(raw)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	t, err := a.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, rbac.ErrTokenNotFound) {
			return Principal{}, ErrUnauthenticated
		}
		return Principal{}, fmt.Errorf("looking up API token: %w", err)
	}
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	if subtle.ConstantTimeCompare(hash, t.SecretHash) != 1 || !t.Usable(now) {
		return Principal{}, ErrUnauthenticated
	}
	if err := a.Store.Touch(r.Context(), id, now); err != nil {
		return Principal{}, err
	}
	return Principal{Name: t.Name, Grant: t.Grant, TokenID: t.ID}, nil
}

// Chain tries authenticators in order; the first that recognises the
// credential decides.
type Chain []Authenticator

// Authenticate returns the first success, the first real error, or
// ErrUnauthenticated.
func (c Chain) Authenticate(r *http.Request) (Principal, error) {
	for _, a := range c {
		p, err := a.Authenticate(r)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, ErrUnauthenticated) {
			return Principal{}, err
		}
	}
	return Principal{}, ErrUnauthenticated
}

// TokenManager creates, lists and revokes API tokens (store.APITokens).
type TokenManager interface {
	Create(ctx context.Context, t rbac.Token) error
	List(ctx context.Context) ([]rbac.Token, error)
	Revoke(ctx context.Context, id string, at time.Time) error
}

type apiTokenJSON struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Fleets     []string   `json:"fleets"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	// Token is the secret, returned once at creation.
	Token string `json:"token,omitempty"`
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func tokenView(t rbac.Token) apiTokenJSON {
	fleets := t.Grant.Fleets
	if fleets == nil {
		fleets = []string{}
	}
	return apiTokenJSON{
		ID: t.ID, Name: t.Name, Role: t.Grant.Role.String(), Fleets: fleets, CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt,
		ExpiresAt: timePtr(t.ExpiresAt), LastUsedAt: timePtr(t.LastUsedAt), RevokedAt: timePtr(t.RevokedAt),
	}
}

type createAPITokenJSON struct {
	Name      string   `json:"name"`
	Role      string   `json:"role"`
	Fleets    []string `json:"fleets"`
	ExpiresIn string   `json:"expires_in"` // Go duration; empty: never
}

// IssueToken builds a new token for grant, checking it (used by the API and
// by bp-hub admin-token).
func IssueToken(name string, grant rbac.Grant, expiresIn time.Duration, by string, now time.Time) (string, rbac.Token, error) {
	raw, id, hash, err := rbac.NewToken()
	if err != nil {
		return "", rbac.Token{}, err
	}
	t := rbac.Token{ID: id, Name: name, Grant: grant, SecretHash: hash, CreatedBy: by, CreatedAt: now}
	if expiresIn > 0 {
		t.ExpiresAt = now.Add(expiresIn)
	}
	if err := t.Validate(); err != nil {
		return "", rbac.Token{}, err
	}
	return raw, t, nil
}

func registerTokenRoutes(o Options, route func(string, http.Handler)) {
	if o.Tokens == nil {
		return
	}
	h := tokenHandlers{o: o}
	admin := func(pattern string, f http.HandlerFunc) { route(pattern, requireRole(o, rbac.Admin, f)) }
	admin("POST /api/v1/api-tokens", h.create)
	admin("GET /api/v1/api-tokens", h.list)
	admin("DELETE /api/v1/api-tokens/{id}", h.revoke)
}

type tokenHandlers struct{ o Options }

func (h tokenHandlers) internalError(w http.ResponseWriter, r *http.Request, what string, err error) {
	h.o.Logger.ErrorContext(r.Context(), what, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

// grantRequest parses a create request into a grant and lifetime.
func grantRequest(req createAPITokenJSON) (rbac.Grant, time.Duration, error) {
	role, err := rbac.ParseRole(req.Role)
	if err != nil {
		return rbac.Grant{}, 0, err
	}
	var ttl time.Duration
	if req.ExpiresIn != "" {
		if ttl, err = time.ParseDuration(req.ExpiresIn); err != nil || ttl <= 0 {
			return rbac.Grant{}, 0, errors.New("expires_in must be a positive duration, e.g. 720h")
		}
	}
	return rbac.Grant{Role: role, Fleets: req.Fleets}, ttl, nil
}

func (h tokenHandlers) create(w http.ResponseWriter, r *http.Request) {
	var req createAPITokenJSON
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	grant, ttl, err := grantRequest(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	p, _ := PrincipalFrom(r.Context())
	if !p.Grant.Covers(grant) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: a token can't grant more than its creator holds"})
		return
	}
	raw, t, err := IssueToken(req.Name, grant, ttl, p.Name, time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := h.o.Tokens.Create(r.Context(), t); err != nil {
		h.internalError(w, r, "creating API token", err)
		return
	}
	h.o.Logger.InfoContext(r.Context(), "API token created", "id", t.ID, "name", t.Name, "role", t.Grant.Role.String(), "by", p.Name)
	v := tokenView(t)
	v.Token = raw
	writeJSON(w, http.StatusCreated, v)
}

func (h tokenHandlers) list(w http.ResponseWriter, r *http.Request) {
	ts, err := h.o.Tokens.List(r.Context())
	if err != nil {
		h.internalError(w, r, "listing API tokens", err)
		return
	}
	p, _ := PrincipalFrom(r.Context())
	out := []apiTokenJSON{}
	for _, t := range ts {
		if p.Grant.Covers(t.Grant) { // a fleet-scoped admin sees tokens within its fleets
			out = append(out, tokenView(t))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

func (h tokenHandlers) revoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, _ := PrincipalFrom(r.Context())
	if !p.Grant.AllFleets() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: needs access to all fleets"})
		return
	}
	if err := h.o.Tokens.Revoke(r.Context(), id, time.Now()); err != nil {
		if errors.Is(err, rbac.ErrTokenNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no active token with that ID"})
			return
		}
		h.internalError(w, r, "revoking API token", err)
		return
	}
	h.o.Logger.InfoContext(r.Context(), "API token revoked", "id", id, "by", p.Name)
	w.WriteHeader(http.StatusNoContent)
}
