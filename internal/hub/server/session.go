package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// SessionCookie names the web UI's session cookie.
const SessionCookie = "bp_session"

// UIHeader must be on every request the web UI makes with its session
// cookie: browsers won't add a custom header cross-site without a CORS
// preflight the hub never allows, so a forged form or link can't use the
// cookie (CSRF), whatever the browser's SameSite support.
const UIHeader = "X-Blueprint-UI"

// SessionTTL is how long a web UI session lasts.
const SessionTTL = 12 * time.Hour

// SessionStore keeps web UI sessions by the hash of their cookie
// (store.Sessions).
type SessionStore interface {
	Create(ctx context.Context, idHash []byte, s rbac.Session, now time.Time) error
	Get(ctx context.Context, idHash []byte, now time.Time) (rbac.Session, error)
	Delete(ctx context.Context, idHash []byte) error
}

func hashSessionID(id string) []byte {
	h := sha256.Sum256([]byte(id))
	return h[:]
}

// SessionAuth authenticates the web UI's session cookie.
type SessionAuth struct {
	Store SessionStore
	Now   func() time.Time
}

func (a SessionAuth) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Authenticate accepts a live session cookie on a request that carries the
// UI header.
func (a SessionAuth) Authenticate(r *http.Request) (Principal, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" || r.Header.Get(UIHeader) == "" {
		return Principal{}, ErrUnauthenticated
	}
	s, err := a.Store.Get(r.Context(), hashSessionID(c.Value), a.now())
	if err != nil {
		if errors.Is(err, rbac.ErrSessionNotFound) {
			return Principal{}, ErrUnauthenticated
		}
		return Principal{}, err
	}
	return Principal{Name: s.Name, Grant: s.Grant, TokenID: s.TokenID}, nil
}

// secureRequest reports whether the browser reached the hub over HTTPS
// (directly, or through a proxy that says so).
func secureRequest(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	// Secure whenever the browser uses HTTPS; a lab hub on plain http needs
	// the cookie too (ADR-0015). HttpOnly and SameSite=Strict always.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is set for HTTPS requests, see above
		Name: SessionCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteStrictMode,
	})
}

func registerSessionRoutes(o Options, route func(string, http.Handler)) {
	if o.Sessions == nil {
		return
	}
	// Sign in: exchange an API token (or the dev token) for a session cookie.
	route("POST /api/v1/session", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(UIHeader) == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing " + UIHeader + " header"})
			return
		}
		var req struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.Token == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "give a token"})
			return
		}
		probe := r.Clone(r.Context())
		probe.Header = http.Header{"Authorization": {"Bearer " + req.Token}}
		p, err := o.Auth.Authenticate(probe)
		if err != nil {
			if !errors.Is(err, ErrUnauthenticated) {
				o.Logger.WarnContext(r.Context(), "signing in", "err", err)
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "that token isn't valid"})
			return
		}
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		id := base64.RawURLEncoding.EncodeToString(raw)
		now := time.Now()
		if err := o.Sessions.Create(r.Context(), hashSessionID(id), rbac.Session{
			TokenID: p.TokenID, Name: p.Name, Grant: p.Grant, ExpiresAt: now.Add(SessionTTL),
		}, now); err != nil {
			o.Logger.ErrorContext(r.Context(), "creating session", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		setSessionCookie(w, r, id, int(SessionTTL/time.Second))
		o.Logger.InfoContext(r.Context(), "signed in to the web UI", "name", p.Name, "role", p.Grant.Role.String())
		fleets := p.Grant.Fleets
		if fleets == nil {
			fleets = []string{}
		}
		writeJSON(w, http.StatusOK, whoamiJSON{Name: p.Name, Role: p.Grant.Role.String(), Fleets: fleets})
	}))
	// Sign out.
	route("DELETE /api/v1/session", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(UIHeader) == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing " + UIHeader + " header"})
			return
		}
		if c, err := r.Cookie(SessionCookie); err == nil && c.Value != "" {
			if err := o.Sessions.Delete(r.Context(), hashSessionID(c.Value)); err != nil {
				o.Logger.ErrorContext(r.Context(), "ending session", "err", err)
			}
		}
		setSessionCookie(w, r, "", -1)
		w.WriteHeader(http.StatusNoContent)
	}))
}
