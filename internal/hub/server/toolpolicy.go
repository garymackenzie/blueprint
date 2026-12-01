package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// Tool policies (ADR-0016): which MCP tools agents offer, set by admins for
// a fleet, a site or one agent (the most specific wins), and delivered to
// agents by the hub. Anyone may read them; changing one needs admin.

// PolicyScope is where a policy applies: a fleet (Site empty), a site
// (Cluster and Node empty) or one agent.
type PolicyScope struct {
	Fleet   string `json:"fleet"`
	Site    string `json:"site,omitempty"`
	Cluster string `json:"cluster,omitempty"`
	Node    string `json:"node,omitempty"`
	Level   string `json:"level"` // fleet | site | agent
}

// PolicyView is a stored tool policy.
type PolicyView struct {
	Scope          PolicyScope `json:"scope"`
	DisabledTools  []string    `json:"disabled_tools"`
	AllowReadWrite bool        `json:"allow_read_write"`
	UpdatedBy      string      `json:"updated_by,omitempty"`
	UpdatedAt      time.Time   `json:"updated_at,omitzero"`
	// TokenID is the token that made a change (kept in the history).
	TokenID string `json:"-"`
}

// EffectivePolicyView is the policy in effect for an agent.
type EffectivePolicyView struct {
	// Policy is the most specific stored policy; nil means the default
	// (read-only tools on, read-write off).
	Policy  *PolicyView `json:"policy"`
	Source  string      `json:"source"` // fleet | site | agent | default
	Version uint64      `json:"version"`
	// WriteLocked: the site keeps read-write tools off whatever the policy
	// says (BP_MCP_NEVER_ALLOW_WRITE), as the agent reported when it last
	// connected.
	WriteLocked  bool     `json:"write_locked"`
	Capabilities []string `json:"capabilities"`
}

// ErrNoPolicy is what a PolicyStore returns when clearing a policy that
// isn't set.
var ErrNoPolicy = errors.New("no tool policy there")

// PolicyStore keeps tool policies (store.ToolPolicies, adapted).
type PolicyStore interface {
	List(ctx context.Context, fleets []string, fleet string) ([]PolicyView, error)
	Set(ctx context.Context, p PolicyView) (uint64, error)
	Clear(ctx context.Context, sc PolicyScope, by, tokenID string) (uint64, error)
	Effective(ctx context.Context, id *agentv1.Identity) (EffectivePolicyView, error)
	// Changed delivers a fleet's policies to its connected agents.
	Changed(ctx context.Context, fleet string)
}

const maxDisabledTools = 64

func registerPolicyRoutes(o Options, route func(string, http.Handler)) {
	if o.Policies == nil {
		return
	}
	h := policyHandlers{o: o}
	route("GET /api/v1/tool-policies", requireRole(o, rbac.Viewer, http.HandlerFunc(h.list)))
	route("GET /api/v1/agents/{fleet}/{site}/{cluster}/{node}/tool-policy", requireRole(o, rbac.Viewer, http.HandlerFunc(h.effective)))
	route("PUT /api/v1/tool-policies/{fleet}/{site}/{cluster}/{node}", requireRole(o, rbac.Admin, http.HandlerFunc(h.set)))
	route("DELETE /api/v1/tool-policies/{fleet}/{site}/{cluster}/{node}", requireRole(o, rbac.Admin, http.HandlerFunc(h.clear)))
}

type policyHandlers struct{ o Options }

func (h policyHandlers) internal(w http.ResponseWriter, r *http.Request, what string, err error) {
	h.o.Logger.ErrorContext(r.Context(), what, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func (h policyHandlers) list(w http.ResponseWriter, r *http.Request) {
	fleet := r.URL.Query().Get("fleet")
	if fleet != "" && !identityLabelRE.MatchString(fleet) {
		badRequest(w, "fleet must be a DNS label")
		return
	}
	ps, err := h.o.Policies.List(r.Context(), scopeOf(r).Fleets, fleet)
	if err != nil {
		h.internal(w, r, "listing tool policies", err)
		return
	}
	if ps == nil {
		ps = []PolicyView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"policies": ps})
}

func (h policyHandlers) effective(w http.ResponseWriter, r *http.Request) {
	id, ok := agentIdentity(w, r)
	if !ok {
		return
	}
	eff, err := h.o.Policies.Effective(r.Context(), id)
	if err != nil {
		h.internal(w, r, "reading an agent's tool policy", err)
		return
	}
	writeJSON(w, http.StatusOK, eff)
}

// policyScope reads the scope from the path: FLEET/-/-/- (fleet),
// FLEET/SITE/-/- (site) or FLEET/SITE/CLUSTER/NODE with "-" for an absent
// cluster or node (agent).
func policyScope(w http.ResponseWriter, r *http.Request) (PolicyScope, bool) {
	fleet, site, cluster, node := agentPath(r)
	if site == "-" {
		site = ""
	}
	sc := PolicyScope{Fleet: fleet, Site: site, Cluster: cluster, Node: node}
	valid := identityLabelRE.MatchString(fleet)
	for _, part := range []string{site, cluster, node} {
		valid = valid && (part == "" || identityLabelRE.MatchString(part))
	}
	if !valid || (site == "" && (cluster != "" || node != "")) {
		badRequest(w, "scope is FLEET/-/-/-, FLEET/SITE/-/- or FLEET/SITE/CLUSTER/NODE (- for none), in DNS labels")
		return sc, false
	}
	if !scopeOf(r).Sees(fleet) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return sc, false
	}
	switch {
	case site == "":
		sc.Level = "fleet"
	case cluster == "" && node == "":
		sc.Level = "site"
	default:
		sc.Level = "agent"
	}
	return sc, true
}

type setPolicyRequest struct {
	DisabledTools  []string `json:"disabled_tools"`
	AllowReadWrite bool     `json:"allow_read_write"`
}

func (h policyHandlers) set(w http.ResponseWriter, r *http.Request) {
	sc, ok := policyScope(w, r)
	if !ok {
		return
	}
	// Unknown fields are refused: a misspelt "disabled_tools" would store a
	// policy that switches tools back on.
	var req setPolicyRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		badRequest(w, `body must be JSON: {"disabled_tools": [...], "allow_read_write": false}, with no other fields`)
		return
	}
	if len(req.DisabledTools) > maxDisabledTools {
		badRequest(w, "too many disabled tools")
		return
	}
	for _, t := range req.DisabledTools {
		if !toolNameRE.MatchString(t) {
			badRequest(w, "tool names are lower-case letters, digits and _")
			return
		}
	}
	disabled := slices.Compact(slices.Sorted(slices.Values(req.DisabledTools)))
	if disabled == nil {
		disabled = []string{}
	}
	p, _ := PrincipalFrom(r.Context())
	view := PolicyView{Scope: sc, DisabledTools: disabled, AllowReadWrite: req.AllowReadWrite, UpdatedBy: p.Name, TokenID: p.TokenID}
	version, err := h.o.Policies.Set(r.Context(), view)
	if err != nil {
		h.internal(w, r, "setting a tool policy", err)
		return
	}
	h.changed(r, sc, version, "set", req.AllowReadWrite, p.Name)
	writeJSON(w, http.StatusOK, map[string]any{"policy": view, "version": version})
}

func (h policyHandlers) clear(w http.ResponseWriter, r *http.Request) {
	sc, ok := policyScope(w, r)
	if !ok {
		return
	}
	p, _ := PrincipalFrom(r.Context())
	version, err := h.o.Policies.Clear(r.Context(), sc, p.Name, p.TokenID)
	if errors.Is(err, ErrNoPolicy) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no tool policy there"})
		return
	}
	if err != nil {
		h.internal(w, r, "clearing a tool policy", err)
		return
	}
	h.changed(r, sc, version, "clear", false, p.Name)
	writeJSON(w, http.StatusOK, map[string]any{"version": version})
}

// changed logs a change and delivers it. Allowing read-write tools is
// logged as a warning: it is the step that matters most (each write will
// still need a signed action).
func (h policyHandlers) changed(r *http.Request, sc PolicyScope, version uint64, action string, allowRW bool, by string) {
	attrs := []any{
		"action", action, "level", sc.Level, "fleet", sc.Fleet, "site", sc.Site, "cluster", sc.Cluster, "node", sc.Node,
		"version", version, "by", by,
	}
	if allowRW {
		h.o.Logger.WarnContext(r.Context(), "tool policy allows read-write tools", attrs...)
	} else {
		h.o.Logger.InfoContext(r.Context(), "tool policy changed", attrs...)
	}
	// Deliver now (with NATS, one announcement; without, a push to this
	// replica's agents), even if the caller has gone: the change is stored.
	h.o.Policies.Changed(context.WithoutCancel(r.Context()), sc.Fleet)
}
