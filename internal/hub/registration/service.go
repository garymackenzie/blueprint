package registration

import (
	"context"
	"crypto/x509"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Status of a registration.
type Status string

// Registration statuses.
const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
	StatusRejected Status = "rejected"
	StatusIssued   Status = "issued"
	// StatusRevoked: an admin revoked the agent issued from this registration.
	// Its identity is free for a replacement; its hardware still counts as
	// registered, so the same machine needs a human to approve it again.
	StatusRevoked Status = "revoked"
	// StatusRetired: the agent stayed offline beyond MaxOffline. Its identity
	// and hardware are free, so the same machine re-registers normally.
	StatusRetired Status = "retired"
)

// DefaultMaxOffline is how long after its certificate expires an agent may
// still renew with its registered key (ADR-0008: ships can be away for weeks).
const DefaultMaxOffline = 90 * 24 * time.Hour

// Sentinel errors returned by the service.
var (
	ErrNotFound         = errors.New("registration not found")
	ErrNotApproved      = errors.New("registration is not approved")
	ErrRejected         = errors.New("registration was rejected")
	ErrIdentityMismatch = errors.New("requested identity does not match the assigned identity")
	ErrBadInventory     = errors.New("invalid inventory file")
	ErrWrongState       = errors.New("registration is not in the required state")
	ErrKeyRegistered    = errors.New("key is already registered with a different token")
	ErrIdentityTaken    = errors.New("identity is already assigned to another machine")
	ErrAlreadyIssued    = errors.New("certificate already issued: renew or recover instead")
	ErrAgentRevoked     = errors.New("agent was revoked")
	ErrOfflineTooLong   = errors.New("agent was offline longer than allowed: register again with a new key")
	ErrRenewalProof     = errors.New("renewal is not signed by the agent's current key")
	// ErrStaleKey (which is also ErrRenewalProof) means the request was signed
	// by a key that was current but another renewal replaced it first: either
	// a retry or a copy of the key. Worth an alert.
	ErrStaleKey = fmt.Errorf("%w: another renewal already replaced the key", ErrRenewalProof)
	ErrKeyReuse = errors.New("renewal needs a new key")
	// ErrMisdirected means a request came through a site relay that may not
	// carry it: a token for another fleet or site, or a renewal for an
	// identity at another site (ADR-0022). The agent should try another way;
	// it is never a reason to discard its identity.
	ErrMisdirected = errors.New("request is not for this relay's fleet and site")
)

// Agent is an issued identity bound to one key.
type Agent struct {
	Identity       *agentv1.Identity
	Mode           agentv1.AgentMode
	KeyFingerprint string
	PublicKey      []byte // PKIX DER of the current key
	RegistrationID string
	CertSerial     string
	CertNotAfter   time.Time
	RevokedAt      time.Time // zero if not revoked
}

// Renewal is a renewed certificate replacing an agent's key.
type Renewal struct {
	Identity       *agentv1.Identity
	OldFingerprint string
	NewFingerprint string
	NewPublicKey   []byte
	CertSerial     string
	CertNotAfter   time.Time
}

// Registration is a machine's request to join and its outcome.
type Registration struct {
	ID             string
	KeyFingerprint string
	PublicKey      []byte // PKIX DER
	Mode           agentv1.AgentMode
	TokenID        string
	Facts          Facts
	Status         Status
	Reason         string
	// Identity is a suggestion while pending and authoritative once approved.
	Identity  *agentv1.Identity
	DecidedBy string
	CreatedAt time.Time
	// Via is the site relay the registration arrived through (IdentityKey),
	// or empty for a direct one: a hint for the admin, not proof (ADR-0022).
	Via string
}

// NewRegistration is what the store needs to record a first-time registration.
type NewRegistration struct {
	KeyFingerprint string
	PublicKey      []byte
	Mode           agentv1.AgentMode
	Facts          Facts
	// Via is the relay it arrived through (IdentityKey), or empty.
	Via string
}

// DecideFunc applies policy inside the store's transaction.
type DecideFunc func(tok Token, candidates []InventoryEntry, conflict bool) Decision

// CheckFunc validates the token inside the store's transaction. retry is true
// when the key already has a registration under this token.
type CheckFunc func(tok Token, retry bool) error

// Store persists tokens, registrations, inventory and issued agents.
//
// Register must be atomic and serialised per key, per token, per hardware
// serial/MAC and per identity:
//   - If the key already has a registration: under a different token return
//     ErrKeyRegistered; otherwise call check(tok, true) and return it unchanged
//     without consuming a use.
//   - Otherwise call check(tok, false), gather inventory candidates and
//     hardware conflicts (same serial or MAC under another non-rejected key),
//     call decide; if it approves an identity already assigned to another key,
//     apply HoldTakenIdentity; insert, and count the use.
//
// SetDecision acts only on pending registrations (ErrWrongState otherwise),
// approves only within the registration's fleet (ErrIdentityMismatch) and only
// an identity not assigned to another key (ErrIdentityTaken).
//
// RecordIssued acts only on approved registrations (ErrWrongState) and never
// rebinds an identity held by another key (ErrIdentityTaken).
type Store interface {
	CreateToken(ctx context.Context, t Token, description string) error
	RevokeToken(ctx context.Context, id string, at time.Time) error
	Register(ctx context.Context, tokenID string, check CheckFunc, r NewRegistration, decide DecideFunc) (Registration, error)
	Registration(ctx context.Context, id string) (Registration, error)
	RegistrationByFingerprint(ctx context.Context, fingerprint string) (Registration, error)
	ListRegistrations(ctx context.Context, status Status) ([]Registration, error)
	SetDecision(ctx context.Context, id string, approve bool, identity *agentv1.Identity, by string) (Registration, error)
	RecordIssued(ctx context.Context, reg Registration, certSerial string, notAfter time.Time) error
	ImportInventory(ctx context.Context, entries []InventoryEntry) (int, error)

	// AgentByIdentity returns the agent holding an identity (ErrNotFound).
	AgentByIdentity(ctx context.Context, identity *agentv1.Identity) (Agent, error)
	// RecordRenewal moves an agent to its new key and certificate, only if it
	// still holds OldFingerprint and isn't revoked (ErrAgentRevoked, or
	// ErrStaleKey when another renewal already moved the key on).
	RecordRenewal(ctx context.Context, r Renewal) error
	// RevokeAgent revokes the agent holding an identity, records it in the
	// revocation history, and sets its registration to status (StatusRevoked
	// or StatusRetired), freeing the identity (ErrNotFound if none). A
	// non-empty keyFingerprint restricts it to that current key.
	RevokeAgent(ctx context.Context, identity *agentv1.Identity, keyFingerprint string, status Status, reason string, at time.Time) error
}

// Service implements registration and first issuance (ADR-0008).
type Service struct {
	Store Store
	CA    *pki.CA
	// Lab auto-approves registrations not otherwise decided.
	Lab bool
	// Validity of issued agent certificates (default pki.AgentValidity).
	Validity time.Duration
	// MaxOffline is how long after expiry a certificate may still be renewed
	// (default DefaultMaxOffline).
	MaxOffline time.Duration
	Now        func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// CreateToken creates a registration token and returns the full token string,
// shown to the admin exactly once.
func (s *Service) CreateToken(ctx context.Context, t Token, description string) (string, Token, error) {
	if !labelRE.MatchString(t.Fleet) || (t.Site != "" && !labelRE.MatchString(t.Site)) {
		return "", Token{}, fmt.Errorf("%w: fleet and site must be DNS-1123 labels", ErrInvalidFacts)
	}
	tok, id, hash, err := NewToken()
	if err != nil {
		return "", Token{}, err
	}
	t.ID, t.SecretHash, t.Uses = id, hash, 0
	if err := s.Store.CreateToken(ctx, t, description); err != nil {
		return "", Token{}, fmt.Errorf("storing token: %w", err)
	}
	return tok, t, nil
}

// RegisterRequest is what a machine sends on first boot.
type RegisterRequest struct {
	Token string
	Mode  agentv1.AgentMode
	// CSR is a registration CSR (pki.NewRegistrationCSR) proving key possession.
	CSR   []byte
	Facts Facts
	// Via is the authenticated site relay that carried the request, or nil
	// for a direct one (ADR-0022).
	Via *agentv1.Identity
}

// Register records a machine's request to join and applies policy. Calling it
// again with the same key returns the existing registration unchanged.
func (s *Service) Register(ctx context.Context, req RegisterRequest) (Registration, error) {
	id, hash, err := ParseToken(req.Token)
	if err != nil {
		return Registration{}, ErrTokenInvalid
	}
	pub, err := pki.ParseRegistrationCSR(req.CSR)
	if err != nil {
		return Registration{}, err
	}
	facts, err := req.Facts.Normalize(req.Mode)
	if err != nil {
		return Registration{}, err
	}
	fp, err := pki.Fingerprint(pub)
	if err != nil {
		return Registration{}, err
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return Registration{}, fmt.Errorf("encoding public key: %w", err)
	}
	now := s.now()
	via := ""
	if req.Via != nil {
		via = IdentityKey(req.Via)
	}
	return s.Store.Register(ctx, id,
		func(t Token, retry bool) error {
			var err error
			if retry {
				err = t.VerifySecret(hash)
			} else {
				err = t.Check(hash, now)
			}
			if err != nil {
				return err
			}
			// Only after the secret: nothing about the token is revealed.
			return relayMayCarry(t, req.Via)
		},
		NewRegistration{KeyFingerprint: fp, PublicKey: der, Mode: req.Mode, Facts: facts, Via: via},
		func(t Token, candidates []InventoryEntry, conflict bool) Decision {
			return Decide(Inputs{Mode: req.Mode, Token: t, Facts: facts, Candidates: candidates, Conflict: conflict, Lab: s.Lab})
		})
}

// Status returns the registration for the key that signed csr (a registration
// CSR), so only the machine holding the key can poll it.
func (s *Service) Status(ctx context.Context, csr []byte) (Registration, error) {
	pub, err := pki.ParseRegistrationCSR(csr)
	if err != nil {
		return Registration{}, err
	}
	fp, err := pki.Fingerprint(pub)
	if err != nil {
		return Registration{}, err
	}
	return s.Store.RegistrationByFingerprint(ctx, fp)
}

// Issue signs the first certificate for an approved registration. csr must be
// an identity CSR for exactly the assigned identity, signed by the registered
// key. Once issued, certificates come only from renewal or key-pinned recovery,
// which check revocation and maxOffline.
func (s *Service) Issue(ctx context.Context, csrDER []byte) ([]*x509.Certificate, error) {
	csr, id, mode, err := pki.ParseCSR(csrDER)
	if err != nil {
		return nil, err
	}
	fp, err := pki.Fingerprint(csr.PublicKey)
	if err != nil {
		return nil, err
	}
	reg, err := s.Store.RegistrationByFingerprint(ctx, fp)
	if err != nil {
		return nil, err
	}
	switch reg.Status {
	case StatusRejected:
		return nil, ErrRejected
	case StatusPending:
		return nil, ErrNotApproved
	case StatusIssued:
		return nil, ErrAlreadyIssued
	case StatusRevoked, StatusRetired:
		return nil, ErrAgentRevoked
	case StatusApproved:
	}
	if mode != reg.Mode || IdentityKey(id) != IdentityKey(reg.Identity) {
		return nil, ErrIdentityMismatch
	}
	cert, err := s.CA.IssueAgent(csr, s.validity(), s.now())
	if err != nil {
		return nil, err
	}
	if err := s.Store.RecordIssued(ctx, reg, cert.SerialNumber.Text(16), cert.NotAfter); err != nil {
		return nil, fmt.Errorf("recording issued certificate: %w", err)
	}
	return s.CA.ChainWithRoot(cert), nil
}

func (s *Service) validity() time.Duration {
	if s.Validity > 0 {
		return s.Validity
	}
	return pki.AgentValidity
}

// RenewRequest is an agent asking for a certificate for a new key.
type RenewRequest struct {
	// CSR is an identity CSR for exactly the agent's identity, for a new key.
	CSR []byte
	// Signature is pki.SignRenewal(currentKey, CSR).
	Signature []byte
	// Via is the authenticated site relay that carried the request, or nil.
	Via *agentv1.Identity
}

// relayMayCarry checks a registration token against the relay that carried
// it: the token's fleet must be the relay's, and its site, if it has one,
// the relay's site (ADR-0022).
func relayMayCarry(t Token, via *agentv1.Identity) error {
	if via == nil {
		return nil
	}
	if t.Fleet != via.GetFleet() || (t.Site != "" && t.Site != via.GetSite()) {
		return ErrMisdirected
	}
	return nil
}

// Renew rotates an agent to a new key with a fresh certificate (ADR-0008). The
// request must be signed by the agent's current key, so a copied key only
// works until the real agent next renews. It serves routine renewal and
// recovery after a long time offline, as long as the agent isn't revoked and
// its last certificate expired no more than MaxOffline ago; beyond that the
// agent is retired so the machine can register again.
func (s *Service) Renew(ctx context.Context, req RenewRequest) ([]*x509.Certificate, error) {
	csr, id, mode, err := pki.ParseCSR(req.CSR)
	if err != nil {
		return nil, err
	}
	newFP, err := pki.Fingerprint(csr.PublicKey)
	if err != nil {
		return nil, err
	}
	newPub, err := x509.MarshalPKIXPublicKey(csr.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("encoding public key: %w", err)
	}
	// A relay carries renewals for its own site only, as it carries tunnels
	// (ADR-0019). Checked on the request alone, before any lookup, so it
	// doesn't reveal which identities exist.
	if req.Via != nil && (id.GetFleet() != req.Via.GetFleet() || id.GetSite() != req.Via.GetSite()) {
		return nil, ErrMisdirected
	}
	agent, err := s.Store.AgentByIdentity(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrRenewalProof // same answer as a bad signature: don't reveal which identities exist
	}
	if err != nil {
		return nil, err
	}
	// Check the proof first: nothing about the agent is revealed without it.
	if pki.VerifyRenewal(agent.PublicKey, req.CSR, req.Signature) != nil {
		return nil, ErrRenewalProof
	}
	if !agent.RevokedAt.IsZero() {
		return nil, ErrAgentRevoked
	}
	if mode != agent.Mode {
		return nil, ErrIdentityMismatch
	}
	if newFP == agent.KeyFingerprint {
		return nil, ErrKeyReuse
	}
	maxOffline := s.MaxOffline
	if maxOffline <= 0 {
		maxOffline = DefaultMaxOffline
	}
	now := s.now()
	if now.After(agent.CertNotAfter.Add(maxOffline)) {
		reason := "offline beyond max offline (certificate expired " + agent.CertNotAfter.Format(time.RFC3339) + ")"
		if err = s.Store.RevokeAgent(ctx, agent.Identity, agent.KeyFingerprint, StatusRetired, reason, now); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("retiring agent: %w", err)
		}
		return nil, ErrOfflineTooLong
	}
	cert, err := s.CA.IssueAgent(csr, s.validity(), now)
	if err != nil {
		return nil, err
	}
	if err = s.Store.RecordRenewal(ctx, Renewal{
		Identity: agent.Identity, OldFingerprint: agent.KeyFingerprint, NewFingerprint: newFP, NewPublicKey: newPub,
		CertSerial: cert.SerialNumber.Text(16), CertNotAfter: cert.NotAfter,
	}); err != nil {
		if errors.Is(err, ErrStaleKey) {
			return nil, fmt.Errorf("%w (identity %s, key %s)", ErrStaleKey, IdentityKey(agent.Identity), agent.KeyFingerprint)
		}
		return nil, fmt.Errorf("recording renewed certificate: %w", err)
	}
	return s.CA.ChainWithRoot(cert), nil
}

// RevokeAgent revokes the agent holding identity: it can no longer renew, and
// the identity becomes free for a replacement machine to be approved into.
func (s *Service) RevokeAgent(ctx context.Context, identity *agentv1.Identity, by string) error {
	return s.Store.RevokeAgent(ctx, identity, "", StatusRevoked, "revoked by "+by, s.now())
}

// Approve assigns an identity to a pending registration. Empty fields of
// identity are taken from the registration's suggestion (the fleet always
// defaults to the registration's), so approving with no identity accepts the
// suggestion. The result is validated for the registration's mode before
// anything is stored.
func (s *Service) Approve(ctx context.Context, id string, identity *agentv1.Identity, by string) (Registration, error) {
	reg, err := s.Store.Registration(ctx, id)
	if err != nil {
		return Registration{}, err
	}
	identity = withDefaults(identity, reg.Identity)
	if err := protocol.ValidateIdentity(identity, reg.Mode); err != nil {
		return Registration{}, err
	}
	return s.Store.SetDecision(ctx, id, true, identity, by)
}

func withDefaults(id, suggested *agentv1.Identity) *agentv1.Identity {
	pick := func(v, def string) string {
		if v != "" {
			return v
		}
		return def
	}
	return &agentv1.Identity{
		Fleet:   pick(id.GetFleet(), suggested.GetFleet()),
		Site:    pick(id.GetSite(), suggested.GetSite()),
		Cluster: pick(id.GetCluster(), suggested.GetCluster()),
		Node:    pick(id.GetNode(), suggested.GetNode()),
	}
}

// Reject refuses a pending registration.
func (s *Service) Reject(ctx context.Context, id, by string) (Registration, error) {
	return s.Store.SetDecision(ctx, id, false, nil, by)
}

// ParseInventoryCSV reads a manifest with header
// serial,mac,fleet,site,cluster,node,site_group (cluster and site_group may be
// empty; at least one of serial or mac). Every row's identity is validated.
func ParseInventoryCSV(r io.Reader) ([]InventoryEntry, error) {
	cr := csv.NewReader(r)
	cr.TrimLeadingSpace = true
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("%w: reading header: %w", ErrBadInventory, err)
	}
	want := []string{"serial", "mac", "fleet", "site", "cluster", "node", "site_group"}
	if strings.Join(header, ",") != strings.Join(want, ",") {
		return nil, fmt.Errorf("%w: header must be %s", ErrBadInventory, strings.Join(want, ","))
	}
	var out []InventoryEntry
	for line := 2; ; line++ {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrBadInventory, line, err)
		}
		e := InventoryEntry{
			Serial: strings.ToUpper(strings.TrimSpace(rec[0])), Fleet: rec[2], Site: rec[3],
			Cluster: rec[4], Node: rec[5], SiteGroup: strings.TrimSpace(rec[6]),
		}
		if m := strings.TrimSpace(rec[1]); m != "" {
			hw, err := net.ParseMAC(m)
			if err != nil || len(hw) != 6 {
				return nil, fmt.Errorf("%w: line %d: bad MAC %q", ErrBadInventory, line, m)
			}
			e.MAC = hw.String()
		}
		if e.Serial == "" && e.MAC == "" {
			return nil, fmt.Errorf("%w: line %d: serial or mac is required", ErrBadInventory, line)
		}
		if err := protocol.ValidateIdentity(e.identity(), agentv1.AgentMode_AGENT_MODE_NODE); err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrBadInventory, line, err)
		}
		out = append(out, e)
	}
	return out, nil
}

// RevokeToken stops a token being used for new registrations.
func (s *Service) RevokeToken(ctx context.Context, id string) error {
	return s.Store.RevokeToken(ctx, id, s.now())
}

// List returns registrations with a status, oldest first.
func (s *Service) List(ctx context.Context, status Status) ([]Registration, error) {
	switch status {
	case StatusPending, StatusApproved, StatusRejected, StatusIssued, StatusRevoked, StatusRetired:
	default:
		return nil, fmt.Errorf("%w: unknown status %q", ErrWrongState, status)
	}
	return s.Store.ListRegistrations(ctx, status)
}

// ImportInventory parses and stores a manifest CSV (see ParseInventoryCSV).
// Nothing is stored unless every row is valid.
func (s *Service) ImportInventory(ctx context.Context, r io.Reader) (int, error) {
	entries, err := ParseInventoryCSV(r)
	if err != nil {
		return 0, err
	}
	return s.Store.ImportInventory(ctx, entries)
}
