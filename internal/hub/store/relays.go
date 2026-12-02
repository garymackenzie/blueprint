package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Agent paths (ADR-0019).
const (
	PathDirect  = "direct"
	PathRelayed = "relayed" // the agent's own tunnel, end to end through a relay
	PathVouched = "vouched" // a trusted relay vouched for it
)

// SiteRelay is a site's relay assignment as stored for the UI and API.
type SiteRelay struct {
	Relay  *agentv1.Identity // nil: no relay
	Mode   agentv1.AgentMode
	Trust  string // blind | trusted
	Epoch  uint64
	Since  time.Time
	LostAt time.Time
}

// Relays records site relays and how agents reach the hub.
type Relays struct{ Pool *pgxpool.Pool }

// SetPath records how an agent reached the hub when it connected: path is
// PathDirect, PathRelayed or PathVouched, via the relay (nil if direct).
func (r *Relays) SetPath(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, path string, via *agentv1.Identity) error {
	var viaKey *string
	if via != nil {
		k := AgentKey(via)
		viaKey = &k
	}
	_, err := r.Pool.Exec(ctx, `INSERT INTO agent_state (agent_id, fleet_id, site_id, cluster_id, node_id, mode, path, via_agent_id)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8)
		ON CONFLICT (agent_id) DO UPDATE SET path = EXCLUDED.path, via_agent_id = EXCLUDED.via_agent_id`,
		AgentKey(id), id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), modeName(mode), path, viaKey)
	if err != nil {
		return fmt.Errorf("recording agent path: %w", err)
	}
	return nil
}

// SetSiteRelay records a site's relay assignment, unless a newer one is
// already stored.
func (r *Relays) SetSiteRelay(ctx context.Context, fleet, site string, sr SiteRelay) error {
	var relay *string
	if sr.Relay != nil {
		k := AgentKey(sr.Relay)
		relay = &k
	}
	var lost *time.Time
	if !sr.LostAt.IsZero() {
		lost = &sr.LostAt
	}
	mode := ""
	if sr.Relay != nil {
		mode = modeName(sr.Mode)
	}
	_, err := r.Pool.Exec(ctx, `INSERT INTO site_relays (fleet_id, site_id, relay_agent_id, relay_mode, trust, epoch, since, lost_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (fleet_id, site_id) DO UPDATE SET relay_agent_id = EXCLUDED.relay_agent_id, relay_mode = EXCLUDED.relay_mode,
		  trust = EXCLUDED.trust, epoch = EXCLUDED.epoch, since = EXCLUDED.since, lost_at = EXCLUDED.lost_at, updated_at = now()
		WHERE site_relays.epoch <= EXCLUDED.epoch`,
		fleet, site, relay, mode, sr.Trust, int64(sr.Epoch), sr.Since, lost) //nolint:gosec // epochs are unix milliseconds
	if err != nil {
		return fmt.Errorf("recording site relay: %w", err)
	}
	return nil
}
