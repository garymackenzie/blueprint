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

	"github.com/garymackenzie/blueprint/internal/version"
)

// ReadinessCheck reports whether a dependency (e.g. Postgres) is usable.
type ReadinessCheck func(ctx context.Context) error

// Principal is an authenticated caller of the /api tree.
type Principal struct {
	Name string
}

// Authenticator decides who is calling. It returns ErrUnauthenticated for a
// missing or wrong credential.
type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

// ErrUnauthenticated means the request carried no valid credential.
var ErrUnauthenticated = errors.New("unauthenticated")

// DenyAll rejects every request. It is the default until hub RBAC lands (#27).
type DenyAll struct{}

// Authenticate always fails.
func (DenyAll) Authenticate(*http.Request) (Principal, error) {
	return Principal{}, ErrUnauthenticated
}

// StaticToken accepts one bearer token. Development only.
type StaticToken struct {
	Token string
}

// Authenticate checks the Authorization header in constant time.
func (s StaticToken) Authenticate(r *http.Request) (Principal, error) {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.Token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Name: "dev-token"}, nil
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
	route("GET /api/v1/version", requireAuth(o, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, version.Get())
	})))
	registerRegistrationRoutes(o, route)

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

func requireAuth(o Options, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := o.Auth.Authenticate(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="blueprint"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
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
