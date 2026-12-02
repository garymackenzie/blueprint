package server

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// fakeRegistrar records calls and returns canned results.
type fakeRegistrar struct {
	err      error
	reg      registration.Registration
	chain    []*x509.Certificate
	gotReq   registration.RegisterRequest
	gotRenew registration.RenewRequest
	gotCSR   []byte
	gotToken registration.Token
	gotDesc  string
	gotID    string
	gotIdent *agentv1.Identity
	gotBy    string
	gotCSV   string
	gotState registration.Status
}

func (f *fakeRegistrar) Register(_ context.Context, req registration.RegisterRequest) (registration.Registration, error) {
	f.gotReq = req
	return f.reg, f.err
}

func (f *fakeRegistrar) Status(_ context.Context, csr []byte) (registration.Registration, error) {
	f.gotCSR = csr
	return f.reg, f.err
}

func (f *fakeRegistrar) Issue(_ context.Context, csr []byte) ([]*x509.Certificate, error) {
	f.gotCSR = csr
	return f.chain, f.err
}

func (f *fakeRegistrar) Renew(_ context.Context, req registration.RenewRequest) ([]*x509.Certificate, error) {
	f.gotCSR = append(append([]byte{}, req.CSR...), req.Signature...)
	f.gotRenew = req
	return f.chain, f.err
}

func (f *fakeRegistrar) RevokeAgent(_ context.Context, id *agentv1.Identity, by string) error {
	f.gotIdent, f.gotBy = id, by
	return f.err
}

func (f *fakeRegistrar) CreateToken(_ context.Context, t registration.Token, d string) (string, registration.Token, error) {
	f.gotToken, f.gotDesc = t, d
	t.ID = "0123456789abcdef"
	return "bpr_0123456789abcdef.secret", t, f.err
}

func (f *fakeRegistrar) RevokeToken(_ context.Context, id string) error {
	f.gotID = id
	return f.err
}

func (f *fakeRegistrar) List(_ context.Context, s registration.Status) ([]registration.Registration, error) {
	f.gotState = s
	return []registration.Registration{f.reg}, f.err
}

func (f *fakeRegistrar) Approve(_ context.Context, id string, ident *agentv1.Identity, by string) (registration.Registration, error) {
	f.gotID, f.gotIdent, f.gotBy = id, ident, by
	return f.reg, f.err
}

func (f *fakeRegistrar) Reject(_ context.Context, id, by string) (registration.Registration, error) {
	f.gotID, f.gotBy = id, by
	return f.reg, f.err
}

func (f *fakeRegistrar) ImportInventory(_ context.Context, r io.Reader) (int, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	f.gotCSV = string(b)
	return 2, f.err
}

const adminToken = "admin-secret"

func regServer(f *fakeRegistrar) http.Handler {
	return New(Options{Registrar: f, Auth: StaticToken{Token: adminToken}})
}

func call(t *testing.T, h http.Handler, method, path, body string, admin bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	if admin {
		req.Header.Set("Authorization", "Bearer "+adminToken)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var pendingReg = registration.Registration{
	ID: "11111111-2222-3333-4444-555555555555", Status: registration.StatusPending, Reason: "awaiting approval",
	Mode:     agentv1.AgentMode_AGENT_MODE_NODE,
	Identity: &agentv1.Identity{Fleet: "retail", Node: "pos-01"}, Facts: registration.Facts{Serial: "S1"},
}

func TestRegisterEndpoint(t *testing.T) {
	t.Parallel()
	f := &fakeRegistrar{reg: pendingReg}
	h := regServer(f)
	rec := call(t, h, http.MethodPost, "/v1/register",
		`{"token":"bpr_x","mode":"node","csr":"AQID","facts":{"serial":"s1","macs":["aa:bb:cc:dd:ee:ff"],"hostname":"pos-01"}}`, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d: %s", rec.Code, rec.Body)
	}
	if f.gotReq.Token != "bpr_x" || f.gotReq.Mode != agentv1.AgentMode_AGENT_MODE_NODE ||
		!bytes.Equal(f.gotReq.CSR, []byte{1, 2, 3}) || f.gotReq.Facts.MACs[0] != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("request not passed through: %+v", f.gotReq)
	}
	// A pending machine doesn't see the suggested identity or other details.
	body := rec.Body.String()
	if strings.Contains(body, "identity") || strings.Contains(body, pendingReg.ID) || !strings.Contains(body, `"pending"`) {
		t.Fatalf("agent view leaks or lacks fields: %s", body)
	}

	f.reg.Status = registration.StatusApproved
	rec = call(t, h, http.MethodPost, "/v1/register/status", `{"csr":"AQID"}`, false)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"node":"pos-01"`) {
		t.Fatalf("approved status: %d %s", rec.Code, rec.Body)
	}
}

func TestCertificateEndpoint(t *testing.T) {
	t.Parallel()
	root, err := pki.NewRootCA("r", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRegistrar{chain: []*x509.Certificate{root.Cert}}
	rec := call(t, regServer(f), http.MethodPost, "/v1/register/certificate", `{"csr":"AQID"}`, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		ChainPEM string `json:"chain_pem"`
	}
	if err = json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	certs, err := pki.ParseCertsPEM([]byte(out.ChainPEM))
	if err != nil || len(certs) != 1 || !certs[0].Equal(root.Cert) {
		t.Fatalf("chain = %v, %v", certs, err)
	}
}

func TestRegistrationErrorMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err  error
		code int
		leak bool // the message may be shown
	}{
		{registration.ErrTokenInvalid, http.StatusUnauthorized, false},
		{fmt.Errorf("%w: revoked", registration.ErrTokenInvalid), http.StatusUnauthorized, false},
		{registration.ErrMalformedToken, http.StatusUnauthorized, false},
		{registration.ErrInvalidFacts, http.StatusBadRequest, true},
		{pki.ErrInvalidCSR, http.StatusBadRequest, true},
		{protocol.ErrInvalidIdentity, http.StatusBadRequest, true},
		{registration.ErrNotFound, http.StatusNotFound, false},
		{registration.ErrRejected, http.StatusForbidden, false},
		{registration.ErrAgentRevoked, http.StatusForbidden, true}, // caller proved it holds the key
		{registration.ErrOfflineTooLong, http.StatusForbidden, true},
		{registration.ErrRenewalProof, http.StatusForbidden, true},
		{fmt.Errorf("%w: %w", registration.ErrRenewalProof, pki.ErrInvalidCSR), http.StatusForbidden, true},
		{registration.ErrKeyReuse, http.StatusBadRequest, true},
		{registration.ErrMisdirected, http.StatusMisdirectedRequest, true}, // never 403 (ADR-0022)
		{registration.ErrNotApproved, http.StatusConflict, true},
		{registration.ErrAlreadyIssued, http.StatusConflict, true},
		{registration.ErrKeyRegistered, http.StatusConflict, true},
		{errors.New("pq: connection to db.internal:5432 refused"), http.StatusInternalServerError, false},
	}
	for _, tt := range tests {
		f := &fakeRegistrar{err: tt.err}
		rec := call(t, regServer(f), http.MethodPost, "/v1/register/status", `{"csr":"AQID"}`, false)
		if rec.Code != tt.code {
			t.Errorf("%v: code %d, want %d", tt.err, rec.Code, tt.code)
		}
		if strings.Contains(rec.Body.String(), "db.internal") {
			t.Errorf("%v: internal detail leaked: %s", tt.err, rec.Body)
		}
		if !tt.leak && strings.Contains(rec.Body.String(), "revoked") {
			t.Errorf("token failure reason leaked: %s", rec.Body)
		}
	}
}

func TestRegistrationBadBodies(t *testing.T) {
	t.Parallel()
	h := regServer(&fakeRegistrar{})
	for name, body := range map[string]string{
		"not json":      `nope`,
		"unknown field": `{"csr":"AQID","admin":true}`,
		"bad base64":    `{"csr":"***"}`,
		"wrong type":    `{"csr":5}`,
		"trailing data": `{"csr":"AQID"}{"csr":"AQID"}`,
		"trailing junk": `{"csr":"AQID"} x`,
	} {
		rec := call(t, h, http.MethodPost, "/v1/register/status", body, false)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "json:") || strings.Contains(rec.Body.String(), "uint8") {
			t.Errorf("%s: decoder detail leaked: %s", name, rec.Body)
		}
	}
	rec := call(t, h, http.MethodPost, "/v1/register/status", `{"csr":"`+strings.Repeat("A", maxJSONBody)+`"}`, false)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: code %d", rec.Code)
	}
}

func TestAdminRoutesRequireAuth(t *testing.T) {
	t.Parallel()
	h := regServer(&fakeRegistrar{reg: pendingReg})
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/registration-tokens"},
		{http.MethodDelete, "/api/v1/registration-tokens/abc"},
		{http.MethodGet, "/api/v1/registrations"},
		{http.MethodPost, "/api/v1/registrations/x/approve"},
		{http.MethodPost, "/api/v1/registrations/x/reject"},
		{http.MethodPost, "/api/v1/inventory"},
		{http.MethodPost, "/api/v1/agents/revoke"},
	} {
		if rec := call(t, h, r.method, r.path, `{}`, false); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth: %d", r.method, r.path, rec.Code)
		}
	}
	// Without a Registrar the routes don't exist.
	if rec := call(t, New(Options{}), http.MethodPost, "/v1/register", `{}`, false); rec.Code != http.StatusNotFound {
		t.Errorf("disabled registration: %d", rec.Code)
	}
}

func TestAdminTokenAndDecisions(t *testing.T) {
	t.Parallel()
	f := &fakeRegistrar{reg: pendingReg}
	h := regServer(f)

	rec := call(t, h, http.MethodPost, "/api/v1/registration-tokens",
		`{"fleet":"retail","site":"store-1","max_uses":50,"expires_in":"24h","description":"image v1"}`, true)
	if rec.Code != http.StatusCreated || rec.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(rec.Body.String(), `"token":"bpr_0123456789abcdef.secret"`) {
		t.Fatalf("create token: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if f.gotToken.Fleet != "retail" || f.gotToken.MaxUses != 50 || f.gotDesc != "image v1" ||
		time.Until(f.gotToken.ExpiresAt) < 23*time.Hour {
		t.Fatalf("token request: %+v", f.gotToken)
	}
	for _, bad := range []string{`{"fleet":"x","expires_in":"soon"}`, `{"fleet":"x","expires_in":"-1h"}`, `{"fleet":"x","max_uses":-1}`} {
		if rec = call(t, h, http.MethodPost, "/api/v1/registration-tokens", bad, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}

	if rec = call(t, h, http.MethodDelete, "/api/v1/registration-tokens/0123456789abcdef", "", true); rec.Code != http.StatusNoContent || f.gotID != "0123456789abcdef" {
		t.Fatalf("revoke: %d %q", rec.Code, f.gotID)
	}

	rec = call(t, h, http.MethodGet, "/api/v1/registrations", "", true)
	if rec.Code != http.StatusOK || f.gotState != registration.StatusPending ||
		!strings.Contains(rec.Body.String(), pendingReg.ID) || !strings.Contains(rec.Body.String(), `"serial":"S1"`) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if call(t, h, http.MethodGet, "/api/v1/registrations?status=issued", "", true); f.gotState != registration.StatusIssued {
		t.Fatalf("status filter: %q", f.gotState)
	}

	rec = call(t, h, http.MethodPost, "/api/v1/registrations/"+pendingReg.ID+"/approve",
		`{"fleet":"retail","site":"store-1","node":"till-1"}`, true)
	if rec.Code != http.StatusOK || f.gotID != pendingReg.ID || f.gotBy != "dev-token" || f.gotIdent.GetNode() != "till-1" {
		t.Fatalf("approve: %d id=%q by=%q ident=%v", rec.Code, f.gotID, f.gotBy, f.gotIdent)
	}
	if rec = call(t, h, http.MethodPost, "/api/v1/registrations/abc/approve", "", true); rec.Code != http.StatusOK || f.gotIdent.GetFleet() != "" {
		t.Fatalf("approve with empty body (accept suggestion): %d %v", rec.Code, f.gotIdent)
	}
	// A chunked empty body (unknown length) also accepts the suggestion.
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/registrations/abc/approve", io.NopCloser(strings.NewReader("")))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+adminToken)
	chunked := httptest.NewRecorder()
	h.ServeHTTP(chunked, req)
	if chunked.Code != http.StatusOK {
		t.Fatalf("chunked empty approve: %d %s", chunked.Code, chunked.Body)
	}
	if rec = call(t, h, http.MethodPost, "/api/v1/registrations/abc/reject", "", true); rec.Code != http.StatusOK || f.gotID != "abc" {
		t.Fatalf("reject: %d %q", rec.Code, f.gotID)
	}

	csv := "serial,mac,fleet,site,cluster,node,site_group\nS1,,retail,s,,n,\n"
	rec = call(t, h, http.MethodPost, "/api/v1/inventory", csv, true)
	if rec.Code != http.StatusOK || f.gotCSV != csv || !strings.Contains(rec.Body.String(), `"imported":2`) {
		t.Fatalf("inventory: %d %s", rec.Code, rec.Body)
	}

	f.err = registration.ErrWrongState
	if rec = call(t, h, http.MethodGet, "/api/v1/registrations?status=bogus", "", true); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad status filter: %d", rec.Code)
	}
	f.err = registration.ErrIdentityTaken
	if rec = call(t, h, http.MethodPost, "/api/v1/registrations/x/approve", `{"fleet":"retail"}`, true); rec.Code != http.StatusConflict {
		t.Fatalf("taken: %d", rec.Code)
	}
}

func TestRegistrationRoutesPropagateErrors(t *testing.T) {
	t.Parallel()
	routes := []struct {
		method, path, body string
		admin, hasBody     bool
	}{
		{http.MethodPost, "/v1/register", `{"mode":"cluster"}`, false, true},
		{http.MethodPost, "/v1/register/certificate", `{"csr":"AQID"}`, false, true},
		{http.MethodPost, "/api/v1/registration-tokens", `{"fleet":"x"}`, true, true},
		{http.MethodDelete, "/api/v1/registration-tokens/x", ``, true, false},
		{http.MethodGet, "/api/v1/registrations", ``, true, false},
		{http.MethodPost, "/api/v1/registrations/x/approve", `{"fleet":"x"}`, true, true},
		{http.MethodPost, "/api/v1/registrations/x/reject", ``, true, false},
		{http.MethodPost, "/api/v1/inventory", `x`, true, false},
		{http.MethodPost, "/v1/renew", `{"csr":"AQID"}`, false, true},
		{http.MethodPost, "/api/v1/agents/revoke", `{"fleet":"x"}`, true, true},
	}
	for _, r := range routes {
		f := &fakeRegistrar{err: registration.ErrNotFound}
		if rec := call(t, regServer(f), r.method, r.path, r.body, r.admin); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: service error gave %d", r.method, r.path, rec.Code)
		}
		if r.hasBody {
			if rec := call(t, regServer(f), r.method, r.path, `{"nope":1}`, r.admin); rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s: bad body gave %d", r.method, r.path, rec.Code)
			}
		}
	}
}

func TestModeAndIdentityHelpers(t *testing.T) {
	t.Parallel()
	for _, m := range []string{"node", "cluster", ""} {
		if got := modeString(parseMode(m)); got != m {
			t.Errorf("mode round trip %q -> %q", m, got)
		}
	}
	if identityView(nil) != nil {
		t.Error("nil identity should stay nil")
	}
	if principalName(context.Background()) != "unknown" {
		t.Error("missing principal")
	}
}

func TestAgentViewHidesReasonAndPendingIdentity(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		status       registration.Status
		showIdentity bool
	}{
		{registration.StatusPending, false},
		{registration.StatusRejected, false},
		{registration.StatusApproved, true},
		{registration.StatusIssued, true},
		{registration.StatusRevoked, false},
		{registration.StatusRetired, false},
	} {
		f := &fakeRegistrar{reg: registration.Registration{
			Status: tt.status, Reason: "rejected by alice; identity retail/store-1//till-1 already assigned",
			Identity: &agentv1.Identity{Fleet: "retail", Site: "store-9", Node: "secret-node"},
		}}
		for _, path := range []string{"/v1/register", "/v1/register/status"} {
			rec := call(t, regServer(f), http.MethodPost, path, `{"csr":"AQID"}`, false)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || strings.Contains(body, "alice") || strings.Contains(body, "till-1") || !strings.Contains(body, `"message"`) {
				t.Errorf("%s %s: %d %s", tt.status, path, rec.Code, body)
			}
			if strings.Contains(body, "secret-node") != tt.showIdentity {
				t.Errorf("%s %s: identity shown=%v, want %v", tt.status, path, !tt.showIdentity, tt.showIdentity)
			}
		}
	}
}

func TestRenewAndRevokeAgentEndpoints(t *testing.T) {
	t.Parallel()
	root, err := pki.NewRootCA("r", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRegistrar{chain: []*x509.Certificate{root.Cert}}
	h := regServer(f)
	rec := call(t, h, http.MethodPost, "/v1/renew", `{"csr":"AQID","signature":"BAU="}`, false)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "BEGIN CERTIFICATE") || !bytes.Equal(f.gotCSR, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("renew: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, h, http.MethodPost, "/api/v1/agents/revoke", `{"fleet":"lab","site":"ship","node":"bridge-1"}`, true)
	if rec.Code != http.StatusNoContent || f.gotIdent.GetNode() != "bridge-1" || f.gotBy != "dev-token" {
		t.Fatalf("revoke agent: %d %v", rec.Code, f.gotIdent)
	}
	for _, e := range []error{registration.ErrRenewalProof, registration.ErrStaleKey} {
		f.err = e
		if rec = call(t, h, http.MethodPost, "/v1/renew", `{"csr":"AQID","signature":"BAU="}`, false); rec.Code != http.StatusForbidden ||
			strings.Contains(rec.Body.String(), "another renewal") {
			t.Fatalf("%v: %d %s", e, rec.Code, rec.Body)
		}
	}
}
