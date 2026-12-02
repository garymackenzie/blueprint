package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
)

// MachineHandler serves only the four machine routes, and passes on the
// relay a request came through (ADR-0022).
func TestMachineHandler(t *testing.T) {
	t.Parallel()
	f := &fakeRegistrar{reg: pendingReg}
	h := MachineHandler(Options{Registrar: f, Auth: StaticToken{Token: adminToken}})
	via := &agentv1.Identity{Fleet: "retail", Site: "s1", Cluster: "c1"}
	do := func(method, path, body string, admin bool) int {
		req := httptest.NewRequestWithContext(WithRelay(context.Background(), via), method, path, strings.NewReader(body))
		if admin {
			req.Header.Set("Authorization", "Bearer "+adminToken)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, p := range []string{"/v1/register", "/v1/register/status", "/v1/register/certificate", "/v1/renew"} {
		if code := do(http.MethodPost, p, `{}`, false); code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			t.Errorf("%s: %d, want served", p, code)
		}
	}
	// Nothing else, even with an admin credential.
	for _, p := range []string{"/api/v1/registrations", "/api/v1/whoami", "/metrics", "/healthz", "/"} {
		if code := do(http.MethodGet, p, "", true); code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, code)
		}
	}
	if code := do(http.MethodPost, "/api/v1/registrations/x/approve", "", true); code != http.StatusNotFound {
		t.Errorf("approve: %d, want 404", code)
	}

	f.err = nil
	if code := do(http.MethodPost, "/v1/register", `{"token":"bpr_x","mode":"node","csr":"AQID"}`, false); code != http.StatusOK {
		t.Fatalf("register: %d", code)
	}
	if !proto.Equal(f.gotReq.Via, via) {
		t.Fatalf("register via %v, want %v", f.gotReq.Via, via)
	}
	if code := do(http.MethodPost, "/v1/renew", `{"csr":"AQID","signature":"AQID"}`, false); code != http.StatusOK {
		t.Fatalf("renew: %d", code)
	}
	if !proto.Equal(f.gotRenew.Via, via) {
		t.Fatalf("renew via %v, want %v", f.gotRenew.Via, via)
	}

	// A direct request carries no relay.
	call(t, regServer(f), http.MethodPost, "/v1/register", `{"token":"bpr_x","mode":"node","csr":"AQID"}`, false)
	if f.gotReq.Via != nil {
		t.Fatalf("direct register via %v", f.gotReq.Via)
	}

	// The admin view shows the relay.
	f.reg = registration.Registration{ID: "r1", Status: registration.StatusPending, Via: "retail/s1/c1/_"}
	rec := call(t, regServer(f), http.MethodGet, "/api/v1/registrations?status=pending", "", true)
	if !strings.Contains(rec.Body.String(), `"via_relay":"retail/s1/c1/_"`) {
		t.Fatalf("admin view without via_relay: %s", rec.Body)
	}
}
