package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// PolicyScope is where a tool policy applies: a fleet (Site empty), a site
// (Cluster and Node empty) or one agent.
type PolicyScope struct {
	Fleet, Site, Cluster, Node string
}

// Level names the scope: fleet, site or agent.
func (s PolicyScope) Level() string {
	switch {
	case s.Site == "":
		return "fleet"
	case s.Cluster == "" && s.Node == "":
		return "site"
	}
	return "agent"
}

// ToolPolicy is a stored tool policy.
type ToolPolicy struct {
	Scope          PolicyScope
	DisabledTools  []string
	AllowReadWrite bool
	UpdatedBy      string
	UpdatedAt      time.Time
	// TokenID is the API token that made the change (history only).
	TokenID string
}

// EffectivePolicy is the policy in effect for an agent.
type EffectivePolicy struct {
	// Policy is the most specific stored policy, or nil for the default
	// (read-only tools on).
	Policy *ToolPolicy
	// Version is the hub-wide change counter.
	Version uint64
}

// ErrNoPolicy is returned when clearing a policy that isn't set.
var ErrNoPolicy = errors.New("no tool policy there")

// ToolPolicies stores tool policies.
type ToolPolicies struct {
	Pool *pgxpool.Pool
}

// Set stores the policy for p.Scope and returns the new version.
func (s *ToolPolicies) Set(ctx context.Context, p ToolPolicy) (uint64, error) {
	disabled := p.DisabledTools
	if disabled == nil {
		disabled = []string{}
	}
	sc := p.Scope
	var version uint64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tool_policies (fleet, site, cluster, node, disabled_tools, allow_read_write, updated_by, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now())
			ON CONFLICT (fleet, site, cluster, node) DO UPDATE
			SET disabled_tools = EXCLUDED.disabled_tools, allow_read_write = EXCLUDED.allow_read_write,
			    updated_by = EXCLUDED.updated_by, updated_at = now()`,
			sc.Fleet, sc.Site, sc.Cluster, sc.Node, disabled, p.AllowReadWrite, p.UpdatedBy); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO tool_policy_changes (fleet, site, cluster, node, action, disabled_tools, allow_read_write, changed_by, token_id)
			VALUES ($1, $2, $3, $4, 'set', $5, $6, $7, $8) RETURNING version`,
			sc.Fleet, sc.Site, sc.Cluster, sc.Node, disabled, p.AllowReadWrite, p.UpdatedBy, nullIfEmpty(p.TokenID)).Scan(&version)
	})
	if err != nil {
		return 0, fmt.Errorf("setting tool policy: %w", err)
	}
	return version, nil
}

// Clear removes the policy for sc (what's above it then applies) and
// returns the new version.
func (s *ToolPolicies) Clear(ctx context.Context, sc PolicyScope, by, tokenID string) (uint64, error) {
	var version uint64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM tool_policies WHERE fleet = $1 AND site = $2 AND cluster = $3 AND node = $4`,
			sc.Fleet, sc.Site, sc.Cluster, sc.Node)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNoPolicy
		}
		return tx.QueryRow(ctx, `INSERT INTO tool_policy_changes (fleet, site, cluster, node, action, changed_by, token_id)
			VALUES ($1, $2, $3, $4, 'clear', $5, $6) RETURNING version`, sc.Fleet, sc.Site, sc.Cluster, sc.Node, by, nullIfEmpty(tokenID)).Scan(&version)
	})
	if errors.Is(err, ErrNoPolicy) {
		return 0, err
	}
	if err != nil {
		return 0, fmt.Errorf("clearing tool policy: %w", err)
	}
	return version, nil
}

// List returns the stored policies in fleets (nil: all), optionally one
// fleet, ordered by scope.
func (s *ToolPolicies) List(ctx context.Context, fleets []string, fleet string) ([]ToolPolicy, error) {
	var scope any
	if fleets != nil {
		scope = fleets
	}
	rows, err := s.Pool.Query(ctx, `SELECT fleet, site, cluster, node, disabled_tools, allow_read_write, updated_by, updated_at
		FROM tool_policies WHERE ($1::text[] IS NULL OR fleet = ANY($1)) AND ($2 = '' OR fleet = $2)
		ORDER BY fleet, site, cluster, node`, scope, fleet)
	if err != nil {
		return nil, fmt.Errorf("listing tool policies: %w", err)
	}
	defer rows.Close()
	var out []ToolPolicy
	for rows.Next() {
		var p ToolPolicy
		if err = rows.Scan(&p.Scope.Fleet, &p.Scope.Site, &p.Scope.Cluster, &p.Scope.Node, &p.DisabledTools, &p.AllowReadWrite, &p.UpdatedBy, &p.UpdatedAt); err != nil {
			return nil, fmt.Errorf("reading tool policy: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Effective returns the policy in effect for an agent: its own, else its
// site's, else its fleet's, else the default; with the current version. One
// statement, so the policy and version are read consistently.
func (s *ToolPolicies) Effective(ctx context.Context, id *agentv1.Identity) (EffectivePolicy, error) {
	ps, version, err := s.read(ctx, `AND (site = '' OR (site = $2 AND ((cluster = '' AND node = '') OR (cluster = $3 AND node = $4))))`,
		id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode())
	if err != nil {
		return EffectivePolicy{}, err
	}
	return EffectivePolicy{Policy: ResolvePolicy(ps, id), Version: version}, nil
}

// Fleet returns all of a fleet's policies and the current version, read
// together, to work out many agents' policies at once (ResolvePolicy).
func (s *ToolPolicies) Fleet(ctx context.Context, fleet string) ([]ToolPolicy, uint64, error) {
	return s.read(ctx, "", fleet)
}

// read returns a fleet's policies matching extra, and the version, in one
// statement.
func (s *ToolPolicies) read(ctx context.Context, extra string, args ...any) ([]ToolPolicy, uint64, error) {
	rows, err := s.Pool.Query(ctx, `WITH v AS (SELECT coalesce(max(version), 0) AS version FROM tool_policy_changes)
		SELECT v.version, p.fleet, p.site, p.cluster, p.node, p.disabled_tools, p.allow_read_write, p.updated_by, p.updated_at
		  FROM v LEFT JOIN tool_policies p ON p.fleet = $1 `+extra, args...) // extra is a constant from this file
	if err != nil {
		return nil, 0, fmt.Errorf("reading tool policies: %w", err)
	}
	defer rows.Close()
	var (
		out     []ToolPolicy
		version uint64
	)
	for rows.Next() {
		var (
			p                          ToolPolicy
			fleet, site, cluster, node *string
			disabled                   []string
			allowRW                    *bool
			by                         *string
			at                         *time.Time
		)
		if err = rows.Scan(&version, &fleet, &site, &cluster, &node, &disabled, &allowRW, &by, &at); err != nil {
			return nil, 0, fmt.Errorf("reading tool policy: %w", err)
		}
		if fleet == nil {
			continue // no policies: just the version
		}
		p.Scope = PolicyScope{Fleet: *fleet, Site: *site, Cluster: *cluster, Node: *node}
		p.DisabledTools, p.AllowReadWrite, p.UpdatedBy, p.UpdatedAt = disabled, *allowRW, *by, *at
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("reading tool policies: %w", err)
	}
	return out, version, nil
}

// ResolvePolicy picks the policy in effect for id from its fleet's
// policies: the agent's own, else its site's, else the fleet's; nil for
// the default.
func ResolvePolicy(ps []ToolPolicy, id *agentv1.Identity) *ToolPolicy {
	var best *ToolPolicy
	rank := -1
	for i := range ps {
		p := &ps[i]
		sc := p.Scope
		r := -1
		switch {
		case sc.Fleet != id.GetFleet():
		case sc.Site == "":
			r = 0
		case sc.Site != id.GetSite():
		case sc.Cluster == "" && sc.Node == "":
			r = 1
		case sc.Cluster == id.GetCluster() && sc.Node == id.GetNode():
			r = 2
		}
		if r > rank {
			best, rank = p, r
		}
	}
	return best
}

// SetCapabilities records what an agent said it can do when it connected.
func (s *ToolPolicies) SetCapabilities(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, caps []string) error {
	if caps == nil {
		caps = []string{}
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO agent_state (agent_id, fleet_id, site_id, cluster_id, node_id, mode, capabilities)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7)
		ON CONFLICT (agent_id) DO UPDATE SET capabilities = EXCLUDED.capabilities`,
		AgentKey(id), id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), modeName(mode), caps)
	if err != nil {
		return fmt.Errorf("recording agent capabilities: %w", err)
	}
	return nil
}

// Capabilities returns what an agent said it can do when it last connected
// (nil if it never has).
func (s *ToolPolicies) Capabilities(ctx context.Context, id *agentv1.Identity) ([]string, error) {
	var caps []string
	err := s.Pool.QueryRow(ctx, `SELECT capabilities FROM agent_state WHERE agent_id = $1`, AgentKey(id)).Scan(&caps)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading agent capabilities: %w", err)
	}
	return caps, nil
}
