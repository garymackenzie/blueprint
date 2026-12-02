package server

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Registrar is the registration service as the HTTP layer uses it
// (implemented by *registration.Service).
type Registrar interface {
	Register(ctx context.Context, req registration.RegisterRequest) (registration.Registration, error)
	Status(ctx context.Context, csr []byte) (registration.Registration, error)
	Issue(ctx context.Context, csr []byte) ([]*x509.Certificate, error)
	Renew(ctx context.Context, req registration.RenewRequest) ([]*x509.Certificate, error)
	RevokeAgent(ctx context.Context, identity *agentv1.Identity, by string) error
	CreateToken(ctx context.Context, t registration.Token, description string) (string, registration.Token, error)
	RevokeToken(ctx context.Context, id string) error
	List(ctx context.Context, status registration.Status) ([]registration.Registration, error)
	Approve(ctx context.Context, id string, identity *agentv1.Identity, by string) (registration.Registration, error)
	Reject(ctx context.Context, id, by string) (registration.Registration, error)
	ImportInventory(ctx context.Context, r io.Reader) (int, error)
}

var _ Registrar = (*registration.Service)(nil)

const (
	maxJSONBody      = 64 << 10 // facts + CSR are a few KiB
	maxInventoryBody = 16 << 20 // ~200k rows
)

type identityJSON struct {
	Fleet   string `json:"fleet"`
	Site    string `json:"site,omitempty"`
	Cluster string `json:"cluster,omitempty"`
	Node    string `json:"node,omitempty"`
}

func identityView(id *agentv1.Identity) *identityJSON {
	if id == nil {
		return nil
	}
	return &identityJSON{Fleet: id.GetFleet(), Site: id.GetSite(), Cluster: id.GetCluster(), Node: id.GetNode()}
}

type factsJSON struct {
	Serial            string   `json:"serial,omitempty"`
	Manufacturer      string   `json:"manufacturer,omitempty"`
	Model             string   `json:"model,omitempty"`
	Hostname          string   `json:"hostname,omitempty"`
	MACs              []string `json:"macs,omitempty"`
	TPMEndorsementKey string   `json:"tpm_ek,omitempty"`
	Cluster           string   `json:"cluster,omitempty"`
}

// registerJSON is the body of POST /v1/register. CSR is base64 DER (JSON []byte).
type registerJSON struct {
	Token string    `json:"token"`
	Mode  string    `json:"mode"`
	CSR   []byte    `json:"csr"`
	Facts factsJSON `json:"facts"`
}

type csrJSON struct {
	CSR []byte `json:"csr"`
}

// renewJSON is the body of POST /v1/renew: an identity CSR for a new key and
// pki.SignRenewal over it by the agent's current key (both base64).
type renewJSON struct {
	CSR       []byte `json:"csr"`
	Signature []byte `json:"signature"`
}

// agentRegistrationJSON is what a registering machine sees. Its caller is
// unauthenticated (anyone with a copy of the CSR can ask), so it carries a fixed
// message per status, never the detailed reason (which can name admins,
// identities or other hardware), and the identity only once it is assigned.
type agentRegistrationJSON struct {
	Status   registration.Status `json:"status"`
	Message  string              `json:"message"`
	Identity *identityJSON       `json:"identity,omitempty"`
}

var agentMessages = map[registration.Status]string{
	registration.StatusPending:  "awaiting approval by an administrator",
	registration.StatusApproved: "approved: request a certificate",
	registration.StatusRejected: "registration was rejected",
	registration.StatusIssued:   "certificate issued",
	registration.StatusRevoked:  "agent was revoked: register again with a new key",
	registration.StatusRetired:  "agent was offline too long: register again with a new key",
}

func agentView(r registration.Registration) agentRegistrationJSON {
	v := agentRegistrationJSON{Status: r.Status, Message: agentMessages[r.Status]}
	if r.Status == registration.StatusApproved || r.Status == registration.StatusIssued {
		v.Identity = identityView(r.Identity)
	}
	return v
}

// adminRegistrationJSON is the admin view, including facts and the suggested
// identity of pending registrations.
type adminRegistrationJSON struct {
	ID             string              `json:"id"`
	Status         registration.Status `json:"status"`
	Reason         string              `json:"reason"`
	Mode           string              `json:"mode"`
	Identity       *identityJSON       `json:"identity"`
	KeyFingerprint string              `json:"key_fingerprint"`
	TokenID        string              `json:"token_id"`
	Facts          factsJSON           `json:"facts"`
	DecidedBy      string              `json:"decided_by,omitempty"`
	CreatedAt      time.Time           `json:"created_at"`
	// ViaRelay is the site relay the registration arrived through, if any
	// (ADR-0022): a hint, not proof.
	ViaRelay string `json:"via_relay,omitempty"`
}

func adminView(r registration.Registration) adminRegistrationJSON {
	f := r.Facts
	return adminRegistrationJSON{
		ID: r.ID, Status: r.Status, Reason: r.Reason, Mode: modeString(r.Mode), Identity: identityView(r.Identity),
		KeyFingerprint: r.KeyFingerprint, TokenID: r.TokenID, DecidedBy: r.DecidedBy, CreatedAt: r.CreatedAt, ViaRelay: r.Via,
		Facts: factsJSON{
			Serial: f.Serial, Manufacturer: f.Manufacturer, Model: f.Model, Hostname: f.Hostname,
			MACs: f.MACs, TPMEndorsementKey: f.TPMEndorsementKey, Cluster: f.Cluster,
		},
	}
}

func modeString(m agentv1.AgentMode) string {
	switch m {
	case agentv1.AgentMode_AGENT_MODE_NODE:
		return "node"
	case agentv1.AgentMode_AGENT_MODE_CLUSTER:
		return "cluster"
	default:
		return ""
	}
}

func parseMode(s string) agentv1.AgentMode {
	switch s {
	case "node":
		return agentv1.AgentMode_AGENT_MODE_NODE
	case "cluster":
		return agentv1.AgentMode_AGENT_MODE_CLUSTER
	default:
		return agentv1.AgentMode_AGENT_MODE_UNSPECIFIED
	}
}

type tokenRequestJSON struct {
	Fleet       string `json:"fleet"`
	Site        string `json:"site,omitempty"`
	SiteGroup   string `json:"site_group,omitempty"`
	MaxUses     int    `json:"max_uses,omitempty"`
	ExpiresIn   string `json:"expires_in,omitempty"` // Go duration, e.g. "720h"; empty = never
	Description string `json:"description,omitempty"`
}

type tokenResponseJSON struct {
	ID        string     `json:"id"`
	Token     string     `json:"token"` // shown once; only its hash is stored
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// apiError maps service errors to HTTP. Unexpected errors are logged and
// returned as a generic 500 so internals don't leak to unauthenticated callers.
func (h *regHandlers) apiError(w http.ResponseWriter, r *http.Request, err error) {
	code, msg := http.StatusInternalServerError, "internal error"
	switch {
	case errors.Is(err, registration.ErrMisdirected):
		// Never 403: that tells a renewing agent to discard its identity.
		code, msg = http.StatusMisdirectedRequest, registration.ErrMisdirected.Error()
	case errors.Is(err, registration.ErrRenewalProof):
		code, msg = http.StatusForbidden, registration.ErrRenewalProof.Error()
	case errors.Is(err, registration.ErrKeyReuse):
		code, msg = http.StatusBadRequest, registration.ErrKeyReuse.Error()
	case errors.Is(err, errTooLarge):
		code, msg = http.StatusRequestEntityTooLarge, err.Error()
	case errors.Is(err, registration.ErrTokenInvalid), errors.Is(err, registration.ErrMalformedToken):
		code, msg = http.StatusUnauthorized, "registration token not accepted"
	case errors.Is(err, errBadRequest), errors.Is(err, registration.ErrInvalidFacts), errors.Is(err, pki.ErrInvalidCSR),
		errors.Is(err, protocol.ErrInvalidIdentity), errors.Is(err, registration.ErrBadInventory):
		code, msg = http.StatusBadRequest, err.Error()
	case errors.Is(err, registration.ErrNotFound):
		code, msg = http.StatusNotFound, "not found"
	case errors.Is(err, registration.ErrRejected):
		code, msg = http.StatusForbidden, "registration was rejected"
	case errors.Is(err, registration.ErrAgentRevoked):
		code, msg = http.StatusForbidden, "agent was revoked: register again with a new key"
	case errors.Is(err, registration.ErrOfflineTooLong):
		code, msg = http.StatusForbidden, registration.ErrOfflineTooLong.Error()
	case errors.Is(err, registration.ErrNotApproved), errors.Is(err, registration.ErrAlreadyIssued),
		errors.Is(err, registration.ErrKeyRegistered), errors.Is(err, registration.ErrIdentityTaken),
		errors.Is(err, registration.ErrIdentityMismatch), errors.Is(err, registration.ErrWrongState):
		code, msg = http.StatusConflict, err.Error()
	default:
		h.o.Logger.ErrorContext(r.Context(), "registration request failed", "path", r.URL.Path, "err", err)
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

var (
	errBadRequest = errors.New("bad request")
	errBadJSON    = fmt.Errorf("%w: invalid JSON body", errBadRequest)
	errTooLarge   = errors.New("request body too large")
)

// decode reads one size-limited JSON value with no unknown fields and nothing
// after it. Decoder details are logged, not returned to the caller.
func (h *regHandlers) decode(w http.ResponseWriter, r *http.Request, v any) error {
	return h.decodeBody(w, r, v, false)
}

// decodeOptional is decode, but an empty body leaves v unchanged.
func (h *regHandlers) decodeOptional(w http.ResponseWriter, r *http.Request, v any) error {
	return h.decodeBody(w, r, v, true)
}

func (h *regHandlers) decodeBody(w http.ResponseWriter, r *http.Request, v any, optional bool) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if optional && errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil && dec.Decode(&struct{}{}) != io.EOF {
		err = errors.New("trailing data after JSON value")
	}
	if err == nil {
		return nil
	}
	h.o.Logger.DebugContext(r.Context(), "rejected request body", "path", r.URL.Path, "err", err)
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return errTooLarge
	}
	return errBadJSON
}

type regHandlers struct {
	o   Options
	reg Registrar
}

func (h *regHandlers) register(w http.ResponseWriter, r *http.Request) {
	var body registerJSON
	if err := h.decode(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	f := body.Facts
	res, err := h.reg.Register(r.Context(), registration.RegisterRequest{
		Token: body.Token, Mode: parseMode(body.Mode), CSR: body.CSR, Via: RelayFrom(r.Context()),
		Facts: registration.Facts{
			Serial: f.Serial, Manufacturer: f.Manufacturer, Model: f.Model, Hostname: f.Hostname,
			MACs: f.MACs, TPMEndorsementKey: f.TPMEndorsementKey, Cluster: f.Cluster,
		},
	})
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, agentView(res))
}

func (h *regHandlers) status(w http.ResponseWriter, r *http.Request) {
	var body csrJSON
	if err := h.decode(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	res, err := h.reg.Status(r.Context(), body.CSR)
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, agentView(res))
}

func (h *regHandlers) certificate(w http.ResponseWriter, r *http.Request) {
	var body csrJSON
	if err := h.decode(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	chain, err := h.reg.Issue(r.Context(), body.CSR)
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"chain_pem": string(pki.EncodeCertsPEM(chain...))})
}

func (h *regHandlers) renew(w http.ResponseWriter, r *http.Request) {
	var body renewJSON
	if err := h.decode(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	chain, err := h.reg.Renew(r.Context(), registration.RenewRequest{CSR: body.CSR, Signature: body.Signature, Via: RelayFrom(r.Context())})
	if errors.Is(err, registration.ErrStaleKey) {
		// A valid but superseded key: a retry or a copy of the key. Worth a look.
		h.o.Logger.WarnContext(r.Context(), "renewal with a superseded key: possible copied key", "detail", err.Error())
	}
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"chain_pem": string(pki.EncodeCertsPEM(chain...))})
}

func (h *regHandlers) revokeAgent(w http.ResponseWriter, r *http.Request) {
	var body identityJSON
	if err := h.decode(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	id := &agentv1.Identity{Fleet: body.Fleet, Site: body.Site, Cluster: body.Cluster, Node: body.Node}
	if err := h.reg.RevokeAgent(r.Context(), id, principalName(r.Context())); err != nil {
		h.apiError(w, r, err)
		return
	}
	h.o.Logger.InfoContext(r.Context(), "agent revoked", "identity", registration.IdentityKey(id), "by", principalName(r.Context()))
	w.WriteHeader(http.StatusNoContent)
}

func (h *regHandlers) createToken(w http.ResponseWriter, r *http.Request) {
	var body tokenRequestJSON
	if err := h.decode(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	t := registration.Token{Fleet: body.Fleet, Site: body.Site, SiteGroup: body.SiteGroup, MaxUses: body.MaxUses}
	if body.MaxUses < 0 {
		h.apiError(w, r, errors.Join(errBadRequest, errors.New("max_uses must not be negative")))
		return
	}
	if body.ExpiresIn != "" {
		d, err := time.ParseDuration(body.ExpiresIn)
		if err != nil || d <= 0 {
			h.apiError(w, r, errors.Join(errBadRequest, errors.New("expires_in must be a positive duration such as 720h")))
			return
		}
		t.ExpiresAt = time.Now().Add(d).UTC().Truncate(time.Second)
	}
	token, stored, err := h.reg.CreateToken(r.Context(), t, body.Description)
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	resp := tokenResponseJSON{ID: stored.ID, Token: token}
	if !stored.ExpiresAt.IsZero() {
		resp.ExpiresAt = &stored.ExpiresAt
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, resp)
}

func (h *regHandlers) revokeToken(w http.ResponseWriter, r *http.Request) {
	if err := h.reg.RevokeToken(r.Context(), r.PathValue("id")); err != nil {
		h.apiError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *regHandlers) list(w http.ResponseWriter, r *http.Request) {
	status := registration.Status(r.URL.Query().Get("status"))
	if status == "" {
		status = registration.StatusPending
	}
	regs, err := h.reg.List(r.Context(), status)
	if err != nil {
		if errors.Is(err, registration.ErrWrongState) {
			err = errors.Join(errBadRequest, err)
		}
		h.apiError(w, r, err)
		return
	}
	out := make([]adminRegistrationJSON, 0, len(regs))
	for _, reg := range regs {
		out = append(out, adminView(reg))
	}
	writeJSON(w, http.StatusOK, map[string]any{"registrations": out})
}

func (h *regHandlers) approve(w http.ResponseWriter, r *http.Request) {
	// An empty body (of any transfer encoding) accepts the suggested identity.
	var body identityJSON
	if err := h.decodeOptional(w, r, &body); err != nil {
		h.apiError(w, r, err)
		return
	}
	id := &agentv1.Identity{Fleet: body.Fleet, Site: body.Site, Cluster: body.Cluster, Node: body.Node}
	res, err := h.reg.Approve(r.Context(), r.PathValue("id"), id, principalName(r.Context()))
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, adminView(res))
}

func (h *regHandlers) reject(w http.ResponseWriter, r *http.Request) {
	res, err := h.reg.Reject(r.Context(), r.PathValue("id"), principalName(r.Context()))
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, adminView(res))
}

func (h *regHandlers) importInventory(w http.ResponseWriter, r *http.Request) {
	n, err := h.reg.ImportInventory(r.Context(), http.MaxBytesReader(w, r.Body, maxInventoryBody))
	if err != nil {
		h.apiError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"imported": n})
}

func principalName(ctx context.Context) string {
	if p, ok := PrincipalFrom(ctx); ok {
		return p.Name
	}
	return "unknown"
}

// registerRegistrationRoutes adds the machine-facing (token or key
// authenticated) and admin (Authenticator) registration routes.
func registerRegistrationRoutes(o Options, route func(string, http.Handler)) {
	if o.Registrar == nil {
		return
	}
	h := registerMachineRoutes(o, route)

	// Registration isn't fleet-scoped yet: all-fleets admins only (ADR-0014).
	admin := func(pattern string, f http.HandlerFunc) {
		route(pattern, requireRole(o, rbac.Admin, requireAllFleets(f)))
	}
	admin("POST /api/v1/registration-tokens", h.createToken)
	admin("DELETE /api/v1/registration-tokens/{id}", h.revokeToken)
	admin("GET /api/v1/registrations", h.list)
	admin("POST /api/v1/registrations/{id}/approve", h.approve)
	admin("POST /api/v1/registrations/{id}/reject", h.reject)
	admin("POST /api/v1/inventory", h.importInventory)
	admin("POST /api/v1/agents/revoke", h.revokeAgent)
}

// registerMachineRoutes adds the machine-facing registration routes, the
// only ones a relayed registration stream may reach (ADR-0022).
func registerMachineRoutes(o Options, route func(string, http.Handler)) *regHandlers {
	h := &regHandlers{o: o, reg: o.Registrar}
	route("POST /v1/register", http.HandlerFunc(h.register))
	route("POST /v1/register/status", http.HandlerFunc(h.status))
	route("POST /v1/register/certificate", http.HandlerFunc(h.certificate))
	route("POST /v1/renew", http.HandlerFunc(h.renew))
	return h
}

// MachineHandler serves only the machine-facing registration routes
// (/v1/register, /v1/register/status, /v1/register/certificate and
// /v1/renew), for registration streams a site relay carries (ADR-0022):
// everything else, the admin API and the UI included, is 404. o.Registrar
// must be set.
func MachineHandler(o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	registerMachineRoutes(o, func(pattern string, h http.Handler) { mux.Handle(pattern, h) })
	return logRequests(o.Logger, mux)
}

type relayKey struct{}

// WithRelay marks a request's context as carried by a site relay: via is
// the relay tunnel's authenticated identity (ADR-0022).
func WithRelay(ctx context.Context, via *agentv1.Identity) context.Context {
	return context.WithValue(ctx, relayKey{}, via)
}

// RelayFrom is the relay a request came through, or nil for a direct one.
func RelayFrom(ctx context.Context) *agentv1.Identity {
	via, _ := ctx.Value(relayKey{}).(*agentv1.Identity)
	return via
}
