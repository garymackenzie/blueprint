// Package server is the hub's HTTP surface: health, readiness, Prometheus
// metrics, machine registration (/v1/register*) and the /api tree behind an
// authentication middleware.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/version"
)

// ReadinessCheck reports whether a dependency (e.g. Postgres) is usable.
type ReadinessCheck func(ctx context.Context) error

// Principal is an authenticated caller of the /api tree: who, and what they
// may do (ADR-0014).
type Principal struct {
	Name  string
	Grant rbac.Grant
	// TokenID is the API token used, if any (empty for the dev token).
	TokenID string
}

// Authenticator decides who is calling. It returns ErrUnauthenticated for a
// missing or wrong credential.
type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

// ErrUnauthenticated means the request carried no valid credential.
var ErrUnauthenticated = errors.New("unauthenticated")

// DenyAll rejects every request. It is the default when nothing else is set.
type DenyAll struct{}

// Authenticate always fails.
func (DenyAll) Authenticate(*http.Request) (Principal, error) {
	return Principal{}, ErrUnauthenticated
}

// StaticToken accepts one bearer token, as an all-fleets admin. Development
// only.
type StaticToken struct {
	Token string
}

// Authenticate checks the Authorization header in constant time.
func (s StaticToken) Authenticate(r *http.Request) (Principal, error) {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.Token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Name: "dev-token", Grant: rbac.Grant{Role: rbac.Admin}}, nil
}

// Options configures the handler.
type Options struct {
	Logger    *slog.Logger
	Registry  *prometheus.Registry
	Auth      Authenticator
	Readiness map[string]ReadinessCheck
	// ReadyTimeout bounds each readiness check. Defaults to 2s.
	ReadyTimeout time.Duration
	// Registrar serves machine registration (ADR-0008). Nil disables the routes.
	Registrar Registrar
	// Tokens manages operator API tokens (ADR-0014). Nil disables the routes.
	Tokens TokenManager
	// Inventory serves the read API (#27). Nil disables the routes.
	Inventory InventoryReader
	// Sessions keeps web UI sessions (#27). Nil disables sign-in.
	Sessions SessionStore
	// UI serves the web UI at / (#27). Nil serves nothing there.
	UI http.Handler
	// Tools lists and calls agents' MCP tools (ADR-0016); ToolAudit records
	// the calls. Nil Tools disables the routes.
	Tools     ToolCaller
	ToolAudit ToolAudit
	// Policies keeps tool policies and delivers them (ADR-0016). Nil
	// disables the routes.
	Policies PolicyStore
	// Desired keeps desired-state revisions (ADR-0023). Nil disables the
	// routes.
	Desired DesiredStore
	// RelayTrust keeps fleets' site relay trust modes (ADR-0019). Nil
	// disables the routes.
	RelayTrust RelayTrustStore
	// Rendered serves rendered desired state and explain (#31, ADR-0024).
	// Nil disables the routes.
	Rendered RenderedReader
	// DesiredGit is the opt-in Git sync of desired state (ADR-0023). Nil
	// disables its routes.
	DesiredGit DesiredGit
	// Drift serves drift reports (ADR-0026, ADR-0027). Nil disables the
	// routes.
	Drift DriftReader
	// Now is the clock of the drift heatmap cache; nil is time.Now.
	Now func() time.Time
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

type principalKey struct{}

// PrincipalFrom returns the authenticated caller stored by the auth middleware.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// New builds the hub HTTP handler.
func New(o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Registry == nil {
		o.Registry = prometheus.NewRegistry()
	}
	if o.Auth == nil {
		o.Auth = DenyAll{}
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = 2 * time.Second
	}

	reqs := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "bp_hub_http_requests_total",
		Help: "HTTP requests by route and status code.",
	}, []string{"route", "code"})
	dur := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "bp_hub_http_request_duration_seconds",
		Help:    "HTTP request latency by route.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route"})
	o.Registry.MustRegister(reqs, dur)

	mux := http.NewServeMux()
	route := func(pattern string, h http.Handler) {
		mux.Handle(pattern, instrument(pattern, reqs, dur, h))
	}

	route("GET /healthz", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}))
	route("GET /readyz", readyHandler(o))
	route("GET /metrics", promhttp.HandlerFor(o.Registry, promhttp.HandlerOpts{}))
	route("GET /api/v1/version", requireRole(o, rbac.Viewer, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, version.Get())
	})))
	route("GET /api/v1/whoami", requireRole(o, rbac.Viewer, http.HandlerFunc(whoami)))
	registerRegistrationRoutes(o, route)
	registerTokenRoutes(o, route)
	registerInventoryRoutes(o, route)
	registerSessionRoutes(o, route)
	registerToolRoutes(o, route)
	registerPolicyRoutes(o, route)
	registerDesiredRoutes(o, route)
	registerRelayTrustRoutes(o, route)
	registerRenderedRoutes(o, route)
	registerDriftRoutes(o, route)
	if o.UI != nil {
		route("GET /", o.UI)
	}

	return logRequests(o.Logger, mux)
}

func readyHandler(o Options) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := map[string]string{}
		code := http.StatusOK
		for name, check := range o.Readiness {
			ctx, cancel := context.WithTimeout(r.Context(), o.ReadyTimeout)
			err := check(ctx)
			cancel()
			if err != nil {
				// Don't leak internals (hostnames, credentials) to unauthenticated callers.
				status[name] = "unavailable"
				code = http.StatusServiceUnavailable
				o.Logger.WarnContext(r.Context(), "readiness check failed", "check", name, "err", err)
				continue
			}
			status[name] = "ok"
		}
		writeJSON(w, code, status)
	})
}

// requireRole authenticates the caller and requires at least role min.
func requireRole(o Options, min rbac.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := o.Auth.Authenticate(r)
		if err != nil {
			if !errors.Is(err, ErrUnauthenticated) {
				o.Logger.WarnContext(r.Context(), "authenticating request", "err", err)
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="blueprint"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		if !p.Grant.Allows(min) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: needs the " + min.String() + " role"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// requireAllFleets wraps an admin route whose effects aren't scoped to a
// fleet yet (registration): fleet-scoped callers are refused.
func requireAllFleets(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p, _ := PrincipalFrom(r.Context()); !p.Grant.AllFleets() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: needs access to all fleets"})
			return
		}
		next(w, r)
	}
}

type whoamiJSON struct {
	Name   string   `json:"name"`
	Role   string   `json:"role"`
	Fleets []string `json:"fleets"`
}

func whoami(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFrom(r.Context())
	fleets := p.Grant.Fleets
	if fleets == nil {
		fleets = []string{}
	}
	writeJSON(w, http.StatusOK, whoamiJSON{Name: p.Name, Role: p.Grant.Role.String(), Fleets: fleets})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

func instrument(route string, reqs *prometheus.CounterVec, dur *prometheus.HistogramVec, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(rec, r)
		reqs.WithLabelValues(route, strconv.Itoa(rec.code)).Inc()
		dur.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}

func logRequests(log *slog.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(rec, r)
		level := slog.LevelDebug // health probes and scrapes are noisy
		if rec.code >= http.StatusInternalServerError {
			level = slog.LevelWarn
		}
		log.Log(r.Context(), level, "http request",
			"method", r.Method, "path", r.URL.Path, "code", rec.code, "duration", time.Since(start))
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // the client has gone if this fails; nothing useful to do
}
