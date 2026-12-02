package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
)

// Registrations is the Postgres implementation of registration.Store.
//
// Lock order inside Register (always the same, so transactions can't
// deadlock): key fingerprint, token row, hardware keys (sorted), identity.
type Registrations struct {
	Pool *pgxpool.Pool
}

var _ registration.Store = (*Registrations)(nil)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func modeName(m agentv1.AgentMode) string {
	if m == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return "cluster"
	}
	return "node"
}

func modeFromName(s string) agentv1.AgentMode {
	if s == "cluster" {
		return agentv1.AgentMode_AGENT_MODE_CLUSTER
	}
	return agentv1.AgentMode_AGENT_MODE_NODE
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// advisoryLock takes a transaction-scoped lock on a string key.
func advisoryLock(ctx context.Context, tx pgx.Tx, key string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "bp:"+key); err != nil {
		return fmt.Errorf("taking lock %q: %w", key, err)
	}
	return nil
}

// CreateToken stores a token, creating its fleet if needed.
func (r *Registrations) CreateToken(ctx context.Context, t registration.Token, description string) error {
	err := pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO fleets (id) VALUES ($1) ON CONFLICT DO NOTHING`, t.Fleet); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO registration_tokens
			(id, secret_hash, fleet_id, site_id, site_group, max_uses, description, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			t.ID, t.SecretHash, t.Fleet, nullIfEmpty(t.Site), nullIfEmpty(t.SiteGroup), t.MaxUses, description, nullTime(t.ExpiresAt))
		return err
	})
	if err != nil {
		return fmt.Errorf("creating token: %w", err)
	}
	return nil
}

// RevokeToken revokes a token. Registrations already made are unaffected.
func (r *Registrations) RevokeToken(ctx context.Context, id string, at time.Time) error {
	tag, err := r.Pool.Exec(ctx, `UPDATE registration_tokens SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, id, at)
	if err != nil {
		return fmt.Errorf("revoking token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return registration.ErrNotFound
	}
	return nil
}

const regColumns = `id::text, key_fingerprint, public_key, mode, token_id, facts, status::text, reason,
	fleet_id, COALESCE(site_id,''), COALESCE(cluster_id,''), COALESCE(node_id,''), COALESCE(decided_by,''), created_at, COALESCE(via_relay,'')`

func scanRegistration(row pgx.Row) (registration.Registration, error) {
	var (
		reg                            registration.Registration
		mode, status                   string
		facts                          []byte
		fleet, site, clusterID, nodeID string
	)
	if err := row.Scan(&reg.ID, &reg.KeyFingerprint, &reg.PublicKey, &mode, &reg.TokenID, &facts, &status, &reg.Reason,
		&fleet, &site, &clusterID, &nodeID, &reg.DecidedBy, &reg.CreatedAt, &reg.Via); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return reg, registration.ErrNotFound
		}
		return reg, fmt.Errorf("reading registration: %w", err)
	}
	reg.Mode = modeFromName(mode)
	reg.Status = registration.Status(status)
	reg.Identity = &agentv1.Identity{Fleet: fleet, Site: site, Cluster: clusterID, Node: nodeID}
	if err := json.Unmarshal(facts, &reg.Facts); err != nil {
		return reg, fmt.Errorf("decoding facts: %w", err)
	}
	return reg, nil
}

// Register implements registration.Store.Register (see its contract).
func (r *Registrations) Register(ctx context.Context, tokenID string, check registration.CheckFunc,
	nr registration.NewRegistration, decide registration.DecideFunc,
) (registration.Registration, error) {
	if nr.Facts.MACs == nil {
		nr.Facts.MACs = []string{} // NULL would never match and violates NOT NULL
	}
	var out registration.Registration
	err := pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		// Serialise concurrent first registrations of the same key.
		if err := advisoryLock(ctx, tx, "key:"+nr.KeyFingerprint); err != nil {
			return err
		}
		existing, err := scanRegistration(tx.QueryRow(ctx, `SELECT `+regColumns+` FROM registrations WHERE key_fingerprint = $1`, nr.KeyFingerprint))
		retry := err == nil
		if err != nil && !errors.Is(err, registration.ErrNotFound) {
			return err
		}
		tok, err := lockToken(ctx, tx, tokenID)
		if err != nil {
			return err
		}
		if retry && existing.TokenID != tokenID {
			return registration.ErrKeyRegistered
		}
		if err = check(tok, retry); err != nil {
			return err
		}
		if retry {
			out = existing // idempotent: no changes, no token use consumed
			return nil
		}
		out, err = r.registerNew(ctx, tx, tok, nr, decide)
		return err
	})
	return out, err
}

func (r *Registrations) registerNew(ctx context.Context, tx pgx.Tx, tok registration.Token,
	nr registration.NewRegistration, decide registration.DecideFunc,
) (registration.Registration, error) {
	if err := lockHardware(ctx, tx, nr.Facts); err != nil {
		return registration.Registration{}, err
	}
	candidates, err := inventoryCandidates(ctx, tx, nr.Facts)
	if err != nil {
		return registration.Registration{}, err
	}
	var conflict bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM registrations
		WHERE key_fingerprint <> $1 AND status NOT IN ('rejected', 'retired')
		  AND (($2 <> '' AND serial = $2) OR macs && $3::macaddr[]))`,
		nr.KeyFingerprint, nr.Facts.Serial, nr.Facts.MACs).Scan(&conflict); err != nil {
		return registration.Registration{}, fmt.Errorf("checking for duplicate hardware: %w", err)
	}
	d := decide(tok, candidates, conflict)
	if d.Approved {
		taken, takenErr := lockAndCheckIdentity(ctx, tx, d.Identity, nr.KeyFingerprint)
		if takenErr != nil {
			return registration.Registration{}, takenErr
		}
		if taken {
			d = registration.HoldTakenIdentity(d)
		}
	}
	reg, err := insertRegistration(ctx, tx, tok, nr, d)
	if err != nil {
		return registration.Registration{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE registration_tokens SET uses = uses + 1 WHERE id = $1`, tok.ID); err != nil {
		return registration.Registration{}, fmt.Errorf("counting token use: %w", err)
	}
	return reg, nil
}

func lockToken(ctx context.Context, tx pgx.Tx, id string) (registration.Token, error) {
	var (
		tok              registration.Token
		expires, revoked *time.Time
	)
	err := tx.QueryRow(ctx, `SELECT id, secret_hash, fleet_id, COALESCE(site_id,''), COALESCE(site_group,''),
		max_uses, uses, expires_at, revoked_at FROM registration_tokens WHERE id = $1 FOR UPDATE`, id).
		Scan(&tok.ID, &tok.SecretHash, &tok.Fleet, &tok.Site, &tok.SiteGroup, &tok.MaxUses, &tok.Uses, &expires, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return tok, registration.ErrTokenInvalid
	}
	if err != nil {
		return tok, fmt.Errorf("locking token: %w", err)
	}
	if expires != nil {
		tok.ExpiresAt = *expires
	}
	if revoked != nil {
		tok.RevokedAt = *revoked
	}
	return tok, nil
}

// lockHardware serialises registrations for the same hardware so two clones
// can't both pass the duplicate check concurrently. Keys are sorted so
// overlapping sets can't deadlock.
func lockHardware(ctx context.Context, tx pgx.Tx, f registration.Facts) error {
	keys := make([]string, 0, len(f.MACs)+1)
	for _, m := range f.MACs {
		keys = append(keys, "mac:"+m)
	}
	if f.Serial != "" {
		keys = append(keys, "serial:"+f.Serial)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := advisoryLock(ctx, tx, k); err != nil {
			return err
		}
	}
	return nil
}

// lockAndCheckIdentity locks an identity and reports whether a different key
// already holds it (approved or issued registration, or an agent record).
func lockAndCheckIdentity(ctx context.Context, tx pgx.Tx, id *agentv1.Identity, fp string) (bool, error) {
	if err := advisoryLock(ctx, tx, "identity:"+registration.IdentityKey(id)); err != nil {
		return false, err
	}
	var taken bool
	err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM registrations WHERE key_fingerprint <> $1 AND status IN ('approved', 'issued')
			AND fleet_id = $2 AND COALESCE(site_id,'') = $3 AND COALESCE(cluster_id,'') = $4 AND COALESCE(node_id,'') = $5)
		OR EXISTS (SELECT 1 FROM agents WHERE key_fingerprint <> $1 AND revoked_at IS NULL
			AND fleet_id = $2 AND site_id = $3 AND cluster_id = $4 AND node_id = $5)`,
		fp, id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode()).Scan(&taken)
	if err != nil {
		return false, fmt.Errorf("checking identity is free: %w", err)
	}
	return taken, nil
}

func inventoryCandidates(ctx context.Context, tx pgx.Tx, f registration.Facts) ([]registration.InventoryEntry, error) {
	rows, err := tx.Query(ctx, `SELECT fleet_id, COALESCE(site_group,''), site_id, COALESCE(cluster_id,''), node_id,
		COALESCE(serial,''), COALESCE(mac::text,'') FROM inventory
		WHERE ($1 <> '' AND serial = $1) OR mac = ANY($2::macaddr[])`, f.Serial, f.MACs)
	if err != nil {
		return nil, fmt.Errorf("querying inventory: %w", err)
	}
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (registration.InventoryEntry, error) {
		var e registration.InventoryEntry
		scanErr := row.Scan(&e.Fleet, &e.SiteGroup, &e.Site, &e.Cluster, &e.Node, &e.Serial, &e.MAC)
		return e, scanErr
	})
	if err != nil {
		return nil, fmt.Errorf("reading inventory: %w", err)
	}
	return entries, nil
}

func insertRegistration(ctx context.Context, tx pgx.Tx, tok registration.Token, nr registration.NewRegistration, d registration.Decision) (registration.Registration, error) {
	status, decidedBy := registration.StatusPending, any(nil)
	if d.Approved {
		status, decidedBy = registration.StatusApproved, "policy"
	}
	id := d.Identity
	if id == nil {
		id = &agentv1.Identity{Fleet: tok.Fleet}
	}
	facts, err := json.Marshal(nr.Facts)
	if err != nil {
		return registration.Registration{}, fmt.Errorf("encoding facts: %w", err)
	}
	return scanRegistration(tx.QueryRow(ctx, `INSERT INTO registrations
		(key_fingerprint, public_key, mode, token_id, serial, macs, facts, status, reason, fleet_id, site_id, cluster_id, node_id, decided_by, via_relay)
		VALUES ($1,$2,$3,$4,$5,$6::macaddr[],$7,$8::registration_status,$9,$10,$11,$12,$13,$14,$15)
		RETURNING `+regColumns,
		nr.KeyFingerprint, nr.PublicKey, modeName(nr.Mode), tok.ID, nullIfEmpty(nr.Facts.Serial), nr.Facts.MACs, facts,
		string(status), d.Reason, tok.Fleet, nullIfEmpty(id.GetSite()), nullIfEmpty(id.GetCluster()), nullIfEmpty(id.GetNode()), decidedBy, nullIfEmpty(nr.Via)))
}

// Registration looks up a registration by ID.
func (r *Registrations) Registration(ctx context.Context, id string) (registration.Registration, error) {
	if !uuidRE.MatchString(id) {
		return registration.Registration{}, registration.ErrNotFound
	}
	return scanRegistration(r.Pool.QueryRow(ctx, `SELECT `+regColumns+` FROM registrations WHERE id = $1::uuid`, id))
}

// RegistrationByFingerprint looks up a registration by key fingerprint and
// records that the machine was seen.
func (r *Registrations) RegistrationByFingerprint(ctx context.Context, fp string) (registration.Registration, error) {
	return scanRegistration(r.Pool.QueryRow(ctx, `UPDATE registrations SET last_seen_at = now()
		WHERE key_fingerprint = $1 RETURNING `+regColumns, fp))
}

// ListRegistrations lists registrations with a status, oldest first.
func (r *Registrations) ListRegistrations(ctx context.Context, status registration.Status) ([]registration.Registration, error) {
	rows, err := r.Pool.Query(ctx, `SELECT `+regColumns+` FROM registrations WHERE status = $1::registration_status ORDER BY created_at`, string(status))
	if err != nil {
		return nil, fmt.Errorf("listing registrations: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (registration.Registration, error) {
		return scanRegistration(row)
	})
}

// SetDecision implements registration.Store.SetDecision (see its contract).
func (r *Registrations) SetDecision(ctx context.Context, id string, approve bool, identity *agentv1.Identity, by string) (registration.Registration, error) {
	if !uuidRE.MatchString(id) {
		return registration.Registration{}, registration.ErrNotFound
	}
	var out registration.Registration
	err := pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		cur, err := scanRegistration(tx.QueryRow(ctx, `SELECT `+regColumns+` FROM registrations WHERE id = $1::uuid FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if cur.Status != registration.StatusPending {
			return registration.ErrWrongState
		}
		status, reason := registration.StatusRejected, "rejected by "+by
		next := cur.Identity
		if approve {
			if identity.GetFleet() != cur.Identity.GetFleet() {
				return fmt.Errorf("%w: identity must be in fleet %q", registration.ErrIdentityMismatch, cur.Identity.GetFleet())
			}
			taken, takenErr := lockAndCheckIdentity(ctx, tx, identity, cur.KeyFingerprint)
			if takenErr != nil {
				return takenErr
			}
			if taken {
				return registration.ErrIdentityTaken
			}
			status, reason, next = registration.StatusApproved, "approved by "+by, identity
		}
		out, err = scanRegistration(tx.QueryRow(ctx, `UPDATE registrations SET status = $2::registration_status, reason = $3,
			site_id = $4, cluster_id = $5, node_id = $6, decided_by = $7, updated_at = now()
			WHERE id = $1::uuid RETURNING `+regColumns,
			id, string(status), reason, nullIfEmpty(next.GetSite()), nullIfEmpty(next.GetCluster()), nullIfEmpty(next.GetNode()), by))
		return err
	})
	return out, err
}

// stmt is one statement in a transaction batch.
type stmt struct {
	sql  string
	args []any
}

// RecordIssued implements registration.Store.RecordIssued (see its contract),
// creating site, cluster and node inventory rows as needed.
func (r *Registrations) RecordIssued(ctx context.Context, reg registration.Registration, certSerial string, notAfter time.Time) error {
	id := reg.Identity
	stmts := []stmt{
		{`INSERT INTO fleets (id) VALUES ($1) ON CONFLICT DO NOTHING`, []any{id.GetFleet()}},
		{`INSERT INTO sites (fleet_id, id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, []any{id.GetFleet(), id.GetSite()}},
	}
	if id.GetCluster() != "" {
		stmts = append(stmts, stmt{
			`INSERT INTO clusters (fleet_id, site_id, id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`,
			[]any{id.GetFleet(), id.GetSite(), id.GetCluster()},
		})
	}
	if reg.Mode == agentv1.AgentMode_AGENT_MODE_NODE {
		stmts = append(stmts, stmt{
			`INSERT INTO nodes (fleet_id, site_id, id, cluster_id) VALUES ($1,$2,$3,$4)
			ON CONFLICT (fleet_id, site_id, id) DO UPDATE SET cluster_id = EXCLUDED.cluster_id`,
			[]any{id.GetFleet(), id.GetSite(), id.GetNode(), nullIfEmpty(id.GetCluster())},
		})
	}
	err := pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE registrations SET status = 'issued', updated_at = now()
			WHERE id = $1::uuid AND status = 'approved'`, reg.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return registration.ErrWrongState
		}
		for _, s := range stmts {
			if _, err = tx.Exec(ctx, s.sql, s.args...); err != nil {
				return err
			}
		}
		// Never rebind an identity held by a different key.
		tag, err = tx.Exec(ctx, `INSERT INTO agents
			(fleet_id, site_id, cluster_id, node_id, mode, key_fingerprint, public_key, registration_id, cert_serial, cert_not_after)
			VALUES ($1,$2,$3,$4,$5,$6,$10,$7::uuid,$8,$9)
			ON CONFLICT (fleet_id, site_id, cluster_id, node_id) DO UPDATE SET
				key_fingerprint = EXCLUDED.key_fingerprint, public_key = EXCLUDED.public_key, mode = EXCLUDED.mode,
				registration_id = EXCLUDED.registration_id, cert_serial = EXCLUDED.cert_serial,
				cert_not_after = EXCLUDED.cert_not_after, revoked_at = NULL, updated_at = now()
			WHERE agents.key_fingerprint = EXCLUDED.key_fingerprint OR agents.revoked_at IS NOT NULL`,
			id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), modeName(reg.Mode), reg.KeyFingerprint, reg.ID, certSerial, notAfter,
			reg.PublicKey)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return registration.ErrIdentityTaken
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("recording issued identity: %w", err)
	}
	return nil
}

// AgentByIdentity implements registration.Store.AgentByIdentity.
func (r *Registrations) AgentByIdentity(ctx context.Context, id *agentv1.Identity) (registration.Agent, error) {
	a := registration.Agent{Identity: &agentv1.Identity{Fleet: id.GetFleet(), Site: id.GetSite(), Cluster: id.GetCluster(), Node: id.GetNode()}}
	var (
		mode    string
		regID   *string
		revoked *time.Time
	)
	err := r.Pool.QueryRow(ctx, `SELECT mode, key_fingerprint, COALESCE(public_key, ''::bytea), registration_id::text,
		cert_serial, cert_not_after, revoked_at FROM agents
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3 AND node_id = $4`,
		id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode()).
		Scan(&mode, &a.KeyFingerprint, &a.PublicKey, &regID, &a.CertSerial, &a.CertNotAfter, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, registration.ErrNotFound
	}
	if err != nil {
		return a, fmt.Errorf("reading agent: %w", err)
	}
	a.Mode = modeFromName(mode)
	if regID != nil {
		a.RegistrationID = *regID
	}
	if revoked != nil {
		a.RevokedAt = *revoked
	}
	return a, nil
}

// RecordRenewal implements registration.Store.RecordRenewal. The update is a
// compare-and-set on the old key, so of two racing renewals (say, the real
// agent and a copy of its key) exactly one wins and the other's key is dead.
func (r *Registrations) RecordRenewal(ctx context.Context, rn registration.Renewal) error {
	id := rn.Identity
	tag, err := r.Pool.Exec(ctx, `UPDATE agents SET key_fingerprint = $6, public_key = $7, cert_serial = $8,
		cert_not_after = $9, updated_at = now()
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3 AND node_id = $4
		  AND key_fingerprint = $5 AND revoked_at IS NULL`,
		id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), rn.OldFingerprint,
		rn.NewFingerprint, rn.NewPublicKey, rn.CertSerial, rn.CertNotAfter)
	if err != nil {
		return fmt.Errorf("recording renewal: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	cur, err := r.AgentByIdentity(ctx, id)
	if err != nil {
		return err
	}
	if !cur.RevokedAt.IsZero() {
		return registration.ErrAgentRevoked
	}
	return registration.ErrStaleKey // the key moved on: another renewal won
}

// RevokeAgent implements registration.Store.RevokeAgent.
func (r *Registrations) RevokeAgent(ctx context.Context, id *agentv1.Identity, keyFP string, status registration.Status, reason string, at time.Time) error {
	if status != registration.StatusRevoked && status != registration.StatusRetired {
		return fmt.Errorf("%w: revocation status %q", registration.ErrWrongState, status)
	}
	return pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		var (
			fp, serial string
			regID      *string
		)
		err := tx.QueryRow(ctx, `UPDATE agents SET revoked_at = $5, updated_at = now()
			WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3 AND node_id = $4 AND revoked_at IS NULL
			  AND ($6 = '' OR key_fingerprint = $6)
			RETURNING key_fingerprint, cert_serial, registration_id::text`,
			id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), at, keyFP).Scan(&fp, &serial, &regID)
		if errors.Is(err, pgx.ErrNoRows) {
			return registration.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("revoking agent: %w", err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO agent_revocations
			(fleet_id, site_id, cluster_id, node_id, key_fingerprint, cert_serial, registration_id, kind, reason, revoked_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7::uuid,$8,$9,$10)`,
			id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), fp, serial, regID, string(status), reason, at); err != nil {
			return fmt.Errorf("recording revocation: %w", err)
		}
		if regID != nil {
			if _, err = tx.Exec(ctx, `UPDATE registrations SET status = $2::registration_status, reason = $3, updated_at = now()
				WHERE id = $1::uuid`, *regID, string(status), reason); err != nil {
				return fmt.Errorf("updating registration: %w", err)
			}
		}
		return nil
	})
}

// ImportInventory adds manifest entries in one transaction.
func (r *Registrations) ImportInventory(ctx context.Context, entries []registration.InventoryEntry) (int, error) {
	err := pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		for i, e := range entries {
			if _, err := tx.Exec(ctx, `INSERT INTO inventory (fleet_id, site_group, site_id, cluster_id, node_id, serial, mac)
				VALUES ($1,$2,$3,$4,$5,$6,$7::macaddr)`,
				e.Fleet, nullIfEmpty(e.SiteGroup), e.Site, nullIfEmpty(e.Cluster), e.Node, nullIfEmpty(e.Serial), nullIfEmpty(e.MAC)); err != nil {
				return fmt.Errorf("entry %d: %w", i+1, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("importing inventory: %w", err)
	}
	return len(entries), nil
}
