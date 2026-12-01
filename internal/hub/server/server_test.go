package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"

	"github.com/prometheus/client_golang/prometheus"
)

func do(t *testing.T, h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	t.Parallel()
	rec := do(t, New(Options{}), http.MethodGet, "/healthz", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
}

func TestReadyz(t *testing.T) {
	t.Parallel()
	ok := func(context.Context) error { return nil }
	fail := func(context.Context) error { return errors.New("dial tcp db.internal:5432: secret detail") }
	slow := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

	tests := []struct {
		name     string
		checks   map[string]ReadinessCheck
		wantCode int
		want     map[string]string
	}{
		{name: "no checks", checks: nil, wantCode: http.StatusOK, want: map[string]string{}},
		{name: "all ok", checks: map[string]ReadinessCheck{"postgres": ok}, wantCode: http.StatusOK, want: map[string]string{"postgres": "ok"}},
		{name: "one failing", checks: map[string]ReadinessCheck{"postgres": fail, "nats": ok}, wantCode: http.StatusServiceUnavailable, want: map[string]string{"postgres": "unavailable", "nats": "ok"}},
		{name: "timeout counts as failure", checks: map[string]ReadinessCheck{"postgres": slow}, wantCode: http.StatusServiceUnavailable, want: map[string]string{"postgres": "unavailable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := New(Options{Readiness: tt.checks, ReadyTimeout: 20 * time.Millisecond})
			rec := do(t, h, http.MethodGet, "/readyz", nil)
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tt.wantCode)
			}
			if strings.Contains(rec.Body.String(), "secret detail") {
				t.Fatal("readiness response leaked internal error detail")
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestAPIAuth(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		auth     Authenticator
		header   string
		wantCode int
	}{
		{name: "default denies", auth: nil, header: "Bearer anything", wantCode: http.StatusUnauthorized},
		{name: "static token ok", auth: StaticToken{Token: "s3cret"}, header: "Bearer s3cret", wantCode: http.StatusOK},
		{name: "static token wrong", auth: StaticToken{Token: "s3cret"}, header: "Bearer nope", wantCode: http.StatusUnauthorized},
		{name: "static token missing header", auth: StaticToken{Token: "s3cret"}, header: "", wantCode: http.StatusUnauthorized},
		{name: "static token wrong scheme", auth: StaticToken{Token: "s3cret"}, header: "Basic s3cret", wantCode: http.StatusUnauthorized},
		{name: "empty static token never matches", auth: StaticToken{}, header: "Bearer ", wantCode: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hdr := map[string]string{}
			if tt.header != "" {
				hdr["Authorization"] = tt.header
			}
			rec := do(t, New(Options{Auth: tt.auth}), http.MethodGet, "/api/v1/version", hdr)
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d (%s)", rec.Code, tt.wantCode, rec.Body.String())
			}
			if rec.Code == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("401 without WWW-Authenticate")
			}
			if rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), `"version"`) {
				t.Fatalf("version body missing: %s", rec.Body.String())
			}
		})
	}
}

func TestPrincipalFrom(t *testing.T) {
	t.Parallel()
	var seen Principal
	h := requireRole(Options{Auth: StaticToken{Token: "t"}}, rbac.Viewer, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = PrincipalFrom(r.Context())
	}))
	do(t, h, http.MethodGet, "/", map[string]string{"Authorization": "Bearer t"})
	if seen.Name != "dev-token" || seen.Grant.Role != rbac.Admin {
		t.Fatalf("principal = %+v", seen)
	}
	if _, ok := PrincipalFrom(context.Background()); ok {
		t.Fatal("empty context should have no principal")
	}
}

func TestMetricsCountRequests(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	h := New(Options{Registry: reg})
	do(t, h, http.MethodGet, "/healthz", nil)
	do(t, h, http.MethodGet, "/api/v1/version", nil)

	rec := do(t, h, http.MethodGet, "/metrics", nil)
	body := rec.Body.String()
	for _, want := range []string{
		`bp_hub_http_requests_total{code="200",route="GET /healthz"} 1`,
		`bp_hub_http_requests_total{code="401",route="GET /api/v1/version"} 1`,
		`bp_hub_http_request_duration_seconds_bucket`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

func TestUnknownRouteAndMethod(t *testing.T) {
	t.Parallel()
	h := New(Options{})
	if rec := do(t, h, http.MethodGet, "/nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route: %d", rec.Code)
	}
	if rec := do(t, h, http.MethodPost, "/healthz", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method: %d", rec.Code)
	}
}
