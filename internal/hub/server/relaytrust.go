package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// Site relay trust mode per fleet (ADR-0019): "blind" (default) or
// "trusted", where a cluster agent relay vouches for its site's agents.
// Viewers may read it; only an admin of the fleet may change it, and every
// change is recorded.

// RelayTrustView is a fleet's trust mode.
type RelayTrustView struct {
	Fleet     string            `json:"fleet"`
	Trust     string            `json:"trust"` // blind | trusted
	UpdatedBy string            `json:"updated_by,omitempty"`
	UpdatedAt time.Time         `json:"updated_at,omitzero"`
	History   []TrustChangeView `json:"history,omitempty"`
}

// TrustChangeView is one recorded change.
type TrustChangeView struct {
	At        time.Time `json:"at"`
	Trust     string    `json:"trust"`
	ChangedBy string    `json:"changed_by"`
}

// ErrTrustUnavailable is what a RelayTrustStore returns when trusted mode
// can't be turned on (site relays aren't decided consistently across hub
// replicas).
var ErrTrustUnavailable = errors.New("trusted relays need one consistent relay per site: run the hub with NATS")

// RelayTrustStore keeps fleets' trust modes and applies changes.
type RelayTrustStore interface {
	List(ctx context.Context, fleets []string) ([]RelayTrustView, error)
	// Get returns the fleet's mode (blind if never set) and its history.
	Get(ctx context.Context, fleet string) (RelayTrustView, error)
	Set(ctx context.Context, fleet, trust, by, tokenID string) error
}

func registerRelayTrustRoutes(o Options, route func(string, http.Handler)) {
	if o.RelayTrust == nil {
		return
	}
	h := trustHandlers{o: o}
	route("GET /api/v1/relay-trust", requireRole(o, rbac.Viewer, http.HandlerFunc(h.list)))
	route("GET /api/v1/relay-trust/{fleet}", requireRole(o, rbac.Viewer, http.HandlerFunc(h.get)))
	route("PUT /api/v1/relay-trust/{fleet}", requireRole(o, rbac.Admin, http.HandlerFunc(h.set)))
}

type trustHandlers struct{ o Options }

func (h trustHandlers) internal(w http.ResponseWriter, r *http.Request, what string, err error) {
	h.o.Logger.ErrorContext(r.Context(), what, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func (h trustHandlers) list(w http.ResponseWriter, r *http.Request) {
	ts, err := h.o.RelayTrust.List(r.Context(), scopeOf(r).Fleets)
	if err != nil {
		h.internal(w, r, "listing relay trust", err)
		return
	}
	if ts == nil {
		ts = []RelayTrustView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"fleets": ts, "default": "blind"})
}

// fleet reads and checks the {fleet} path value; false if the response is
// written.
func (h trustHandlers) fleet(w http.ResponseWriter, r *http.Request) (string, bool) {
	fleet := r.PathValue("fleet")
	if !identityLabelRE.MatchString(fleet) {
		badRequest(w, "fleet must be a DNS label")
		return "", false
	}
	if !scopeOf(r).Sees(fleet) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return "", false
	}
	return fleet, true
}

func (h trustHandlers) get(w http.ResponseWriter, r *http.Request) {
	fleet, ok := h.fleet(w, r)
	if !ok {
		return
	}
	t, err := h.o.RelayTrust.Get(r.Context(), fleet)
	if err != nil {
		h.internal(w, r, "reading relay trust", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h trustHandlers) set(w http.ResponseWriter, r *http.Request) {
	fleet, ok := h.fleet(w, r)
	if !ok {
		return
	}
	var req struct {
		Trust string `json:"trust"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || (req.Trust != "blind" && req.Trust != "trusted") {
		badRequest(w, `body must be JSON: {"trust": "blind"} or {"trust": "trusted"}, with no other fields`)
		return
	}
	p, _ := PrincipalFrom(r.Context())
	err := h.o.RelayTrust.Set(r.Context(), fleet, req.Trust, p.Name, p.TokenID)
	if errors.Is(err, ErrTrustUnavailable) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		h.internal(w, r, "setting relay trust", err)
		return
	}
	attrs := []any{"fleet", fleet, "trust", req.Trust, "by", p.Name}
	if req.Trust == "trusted" {
		// The step that matters: relays may now speak for their site's agents.
		h.o.Logger.WarnContext(r.Context(), "fleet relays are now trusted to vouch for their site's agents", attrs...)
	} else {
		h.o.Logger.InfoContext(r.Context(), "fleet relays are blind", attrs...)
	}
	writeJSON(w, http.StatusOK, RelayTrustView{Fleet: fleet, Trust: req.Trust, UpdatedBy: p.Name})
}
