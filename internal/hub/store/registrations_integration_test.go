//go:build integration

package store

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/pki"
)

func migratedRegistrations(t *testing.T) *Registrations {
	t.Helper()
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(context.Background(), pool, migs); err != nil {
		t.Fatal(err)
	}
	return &Registrations{Pool: pool}
}

func newRegService(t *testing.T, lab bool) (*registration.Service, *Registrations) {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("int", pki.IntermediateValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st := migratedRegistrations(t)
	return &registration.Service{Store: st, CA: ca, Lab: lab}, st
}

type device struct {
	t     *testing.T
	key   *ecdsa.PrivateKey
	csr   []byte
	facts registration.Facts
}

func newDevice(t *testing.T, f registration.Facts) device {
	t.Helper()
	k, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := pki.NewRegistrationCSR(k)
	if err != nil {
		t.Fatal(err)
	}
	return device{t: t, key: k, csr: csr, facts: f}
}

func (d device) register(ctx context.Context, s *registration.Service, token string) (registration.Registration, error) {
	return s.Register(ctx, registration.RegisterRequest{Token: token, Mode: agentv1.AgentMode_AGENT_MODE_NODE, CSR: d.csr, Facts: d.facts})
}

func (d device) issue(ctx context.Context, s *registration.Service, id *agentv1.Identity) error {
	d.t.Helper()
	csr, err := pki.NewCSR(d.key, id)
	if err != nil {
		d.t.Fatal(err)
	}
	_, err = s.Issue(ctx, csr)
	return err
}

func tokenUses(t *testing.T, st *Registrations, id string) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), `SELECT uses FROM registration_tokens WHERE id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRegistrationsLabFlow(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	token, tok, err := s.CreateToken(ctx, registration.Token{Fleet: "lab", Site: "bench"}, "pi image")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		d := newDevice(t, registration.Facts{Hostname: fmt.Sprintf("pi-%d", i), MACs: []string{fmt.Sprintf("dc:a6:32:00:00:0%d", i)}})
		reg, err := d.register(ctx, s, token)
		if err != nil {
			t.Fatal(err)
		}
		if reg.Status != registration.StatusApproved || reg.Identity.GetSite() != "bench" || reg.Identity.GetNode() != fmt.Sprintf("pi-%d", i) {
			t.Fatalf("lab registration: %+v", reg)
		}
		again, err := d.register(ctx, s, token)
		if err != nil || again.ID != reg.ID {
			t.Fatalf("retry: %v, %v", again.ID, err)
		}
		if err = d.issue(ctx, s, reg.Identity); err != nil {
			t.Fatal(err)
		}
		got, err := st.RegistrationByFingerprint(ctx, reg.KeyFingerprint)
		if err != nil || got.Status != registration.StatusIssued || got.Facts.MACs[0] != d.facts.MACs[0] {
			t.Fatalf("after issue: %+v, %v", got, err)
		}
	}
	if n := tokenUses(t, st, tok.ID); n != 3 {
		t.Fatalf("uses = %d, want 3", n)
	}
	var agents int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM agents a JOIN nodes n
		ON (n.fleet_id, n.site_id, n.id) = (a.fleet_id, a.site_id, a.node_id)`).Scan(&agents); err != nil || agents != 3 {
		t.Fatalf("agents with node rows = %d, %v", agents, err)
	}
}

func TestRegistrationsInventoryQueueAndDuplicates(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, false)
	token, tok, err := s.CreateToken(ctx, registration.Token{Fleet: "retail", MaxUses: 3}, "")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := registration.ParseInventoryCSV(strings.NewReader("serial,mac,fleet,site,cluster,node,site_group\n" +
		"CZJ1,,retail,store-1,,till-1,\n,aa:bb:cc:dd:ee:02,retail,store-2,edge-1,node-a,\n"))
	if err != nil {
		t.Fatal(err)
	}
	if n, importErr := st.ImportInventory(ctx, entries); importErr != nil || n != 2 {
		t.Fatalf("import = %d, %v", n, importErr)
	}
	if _, err = st.Pool.Exec(ctx, `INSERT INTO fleets (id) VALUES ('retail') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}

	bySerial := newDevice(t, registration.Facts{Serial: "czj1"})
	r1, err := bySerial.register(ctx, s, token)
	if err != nil || r1.Status != registration.StatusApproved || r1.Identity.GetNode() != "till-1" {
		t.Fatalf("serial match: %+v, %v", r1, err)
	}
	byMAC := newDevice(t, registration.Facts{MACs: []string{"AA-BB-CC-DD-EE-02"}})
	r2, err := byMAC.register(ctx, s, token)
	if err != nil || r2.Status != registration.StatusApproved || r2.Identity.GetCluster() != "edge-1" {
		t.Fatalf("mac match: %+v, %v", r2, err)
	}
	if err = byMAC.issue(ctx, s, r2.Identity); err != nil {
		t.Fatalf("issue with cluster: %v", err)
	}

	// A cloned disk (same serial, new key) is held for a human.
	clone := newDevice(t, registration.Facts{Serial: "CZJ1"})
	rc, err := clone.register(ctx, s, token)
	if err != nil || rc.Status != registration.StatusPending || !strings.Contains(rc.Reason, "already registered") {
		t.Fatalf("clone: %+v, %v", rc, err)
	}
	pending, err := st.ListRegistrations(ctx, registration.StatusPending)
	if err != nil || len(pending) != 1 || pending[0].ID != rc.ID {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if _, err := s.Reject(ctx, rc.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(ctx, rc.ID, r1.Identity, "alice"); !errors.Is(err, registration.ErrWrongState) {
		t.Fatalf("approve after reject: %v", err)
	}
	if _, err := s.Approve(ctx, "00000000-0000-0000-0000-000000000000", r1.Identity, "alice"); !errors.Is(err, registration.ErrNotFound) {
		t.Fatalf("approve unknown: %v", err)
	}

	// Use limit reached (3 uses), then revocation.
	if _, err := newDevice(t, registration.Facts{Serial: "X"}).register(ctx, s, token); !errors.Is(err, registration.ErrTokenInvalid) {
		t.Fatalf("over limit: %v", err)
	}
	if err := st.RevokeToken(ctx, tok.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeToken(ctx, tok.ID, time.Now()); !errors.Is(err, registration.ErrNotFound) {
		t.Fatalf("double revoke: %v", err)
	}
	if _, err := s.Register(ctx, registration.RegisterRequest{
		Token: mustNewToken(t), Mode: agentv1.AgentMode_AGENT_MODE_NODE,
		CSR: clone.csr, Facts: clone.facts,
	}); !errors.Is(err, registration.ErrTokenInvalid) {
		t.Fatalf("unknown token: %v", err)
	}
}

func TestRegistrationsApproveAssignsIdentity(t *testing.T) {
	ctx := context.Background()
	s, _ := newRegService(t, false)
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "retail"}, "")
	if err != nil {
		t.Fatal(err)
	}
	d := newDevice(t, registration.Facts{Serial: "S1", Hostname: "pos-01"})
	reg, err := d.register(ctx, s, token)
	if err != nil || reg.Status != registration.StatusPending || reg.Identity.GetNode() != "pos-01" {
		t.Fatalf("register: %+v, %v", reg, err)
	}
	want := &agentv1.Identity{Fleet: "retail", Site: "store-9", Node: "till-1"}
	if err = d.issue(ctx, s, want); !errors.Is(err, registration.ErrNotApproved) {
		t.Fatalf("issue while pending: %v", err)
	}
	if _, err = s.Approve(ctx, reg.ID, &agentv1.Identity{Fleet: "other", Site: "a", Node: "b"}, "bob"); !errors.Is(err, registration.ErrIdentityMismatch) {
		t.Fatalf("cross-fleet approve: %v", err)
	}
	got, err := s.Approve(ctx, reg.ID, want, "bob")
	if err != nil || got.DecidedBy != "bob" || got.Identity.String() != want.String() {
		t.Fatalf("approve: %+v, %v", got, err)
	}
	if err := d.issue(ctx, s, &agentv1.Identity{Fleet: "retail", Site: "store-9", Node: "till-2"}); !errors.Is(err, registration.ErrIdentityMismatch) {
		t.Fatalf("issue other identity: %v", err)
	}
	if err := d.issue(ctx, s, want); err != nil {
		t.Fatal(err)
	}
}

// Two clones racing must not both be auto-approved.
func TestRegistrationsConcurrentClones(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "lab"}, "")
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := newDevice(t, registration.Facts{Serial: "SAME", Hostname: fmt.Sprintf("h%d", i)})
			if _, regErr := d.register(ctx, s, token); regErr != nil {
				t.Error(regErr)
			}
		}()
	}
	wg.Wait()
	approved, err := st.ListRegistrations(ctx, registration.StatusApproved)
	if err != nil {
		t.Fatal(err)
	}
	if len(approved) != 1 {
		t.Fatalf("%d clones approved, want exactly 1", len(approved))
	}
}

func mustNewToken(t *testing.T) string {
	t.Helper()
	tok, _, _, err := registration.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestRegistrationsIdentityAndRetryRules(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "lab", Site: "bench", MaxUses: 2}, "")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.CreateToken(ctx, registration.Token{Fleet: "retail"}, "")
	if err != nil {
		t.Fatal(err)
	}

	a := newDevice(t, registration.Facts{Hostname: "edge-pi", MACs: []string{"dc:a6:32:00:00:01"}})
	ra, err := a.register(ctx, s, token)
	if err != nil || ra.Status != registration.StatusApproved {
		t.Fatalf("first: %+v, %v", ra, err)
	}
	b := newDevice(t, registration.Facts{Hostname: "edge-pi", MACs: []string{"dc:a6:32:00:00:02"}})
	rb, err := b.register(ctx, s, token)
	if err != nil || rb.Status != registration.StatusPending || !strings.Contains(rb.Reason, "already assigned") {
		t.Fatalf("same hostname: %+v, %v", rb, err)
	}

	// The token is now used up, but both machines can still retry.
	for _, d := range []device{a, b} {
		if _, err = d.register(ctx, s, token); err != nil {
			t.Fatalf("retry on used-up token: %v", err)
		}
	}
	if _, err = newDevice(t, registration.Facts{Serial: "NEW"}).register(ctx, s, token); !errors.Is(err, registration.ErrTokenInvalid) {
		t.Fatalf("new machine on used-up token: %v", err)
	}
	if _, err = a.register(ctx, s, other); !errors.Is(err, registration.ErrKeyRegistered) {
		t.Fatalf("same key, other token: %v", err)
	}

	// Approval can't hand out a taken identity, and an invalid one changes nothing.
	if _, err = s.Approve(ctx, rb.ID, ra.Identity, "admin"); !errors.Is(err, registration.ErrIdentityTaken) {
		t.Fatalf("approve taken identity: %v", err)
	}
	if _, err = s.Approve(ctx, rb.ID, &agentv1.Identity{Node: "Not_A_Label"}, "admin"); err == nil {
		t.Fatal("invalid identity approved")
	}
	if _, err = st.Registration(ctx, "not-a-uuid"); !errors.Is(err, registration.ErrNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err = st.SetDecision(ctx, "not-a-uuid", false, nil, "admin"); !errors.Is(err, registration.ErrNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	second := &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "edge-pi-2"}
	if _, err = s.Approve(ctx, rb.ID, second, "admin"); err != nil {
		t.Fatal(err)
	}

	// First issue only; a second is refused and RecordIssued can't be replayed.
	if err = a.issue(ctx, s, ra.Identity); err != nil {
		t.Fatal(err)
	}
	if err = a.issue(ctx, s, ra.Identity); !errors.Is(err, registration.ErrAlreadyIssued) {
		t.Fatalf("second issue: %v", err)
	}
	if err = st.RecordIssued(ctx, ra, "ff", time.Now()); !errors.Is(err, registration.ErrWrongState) {
		t.Fatalf("replayed RecordIssued: %v", err)
	}
	// Even if the registration checks were bypassed, the agents row isn't rebound.
	rbApproved, err := st.Registration(ctx, rb.ID)
	if err != nil {
		t.Fatal(err)
	}
	rbApproved.Identity = ra.Identity
	if err = st.RecordIssued(ctx, rbApproved, "ee", time.Now()); !errors.Is(err, registration.ErrIdentityTaken) {
		t.Fatalf("rebinding identity: %v", err)
	}
}

// Two machines racing for the same generated identity: only one gets it.
func TestRegistrationsConcurrentSameIdentity(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "lab", Site: "bench"}, "")
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := newDevice(t, registration.Facts{Hostname: "edge-pi", MACs: []string{fmt.Sprintf("dc:a6:32:00:01:%02x", i)}})
			if _, regErr := d.register(ctx, s, token); regErr != nil {
				t.Error(regErr)
			}
		}()
	}
	wg.Wait()
	approved, err := st.ListRegistrations(ctx, registration.StatusApproved)
	if err != nil {
		t.Fatal(err)
	}
	if len(approved) != 1 {
		t.Fatalf("%d machines got the same identity, want exactly 1", len(approved))
	}
}

// rotate renews with a fresh key signed by cur and returns the new key.
func rotate(ctx context.Context, t *testing.T, s *registration.Service, cur *ecdsa.PrivateKey, id *agentv1.Identity) (*ecdsa.PrivateKey, error) {
	t.Helper()
	next, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := pki.NewCSR(next, id)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := pki.SignRenewal(cur, csr)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Renew(ctx, registration.RenewRequest{CSR: csr, Signature: sig})
	return next, err
}

func TestRegistrationsRenewRevokeReplace(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "lab", Site: "ship"}, "")
	if err != nil {
		t.Fatal(err)
	}
	old := newDevice(t, registration.Facts{Hostname: "bridge-1", Serial: "OLD"})
	reg, err := old.register(ctx, s, token)
	if err != nil {
		t.Fatal(err)
	}
	if err = old.issue(ctx, s, reg.Identity); err != nil {
		t.Fatal(err)
	}
	before, err := st.AgentByIdentity(ctx, reg.Identity)
	if err != nil || len(before.PublicKey) == 0 || before.RegistrationID != reg.ID {
		t.Fatalf("agent after issue: %+v, %v", before, err)
	}

	// Renewal rotates the key; the original key is then dead.
	key, err := rotate(ctx, t, s, old.key, reg.Identity)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	after, err := st.AgentByIdentity(ctx, reg.Identity)
	if err != nil || after.KeyFingerprint == before.KeyFingerprint || after.CertSerial == before.CertSerial {
		t.Fatalf("rotation not recorded: %+v, %v", after, err)
	}
	if _, err = rotate(ctx, t, s, old.key, reg.Identity); !errors.Is(err, registration.ErrRenewalProof) {
		t.Fatalf("stale key renewed: %v", err)
	}

	// Two renewals racing with the same current key: exactly one wins.
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, raceErr := rotate(ctx, t, s, key, reg.Identity)
			results <- raceErr
		}()
	}
	wins := 0
	for range 2 {
		if raceErr := <-results; raceErr == nil {
			wins++
		} else if !errors.Is(raceErr, registration.ErrRenewalProof) {
			t.Fatalf("race loser: %v", raceErr)
		}
	}
	if wins != 1 {
		t.Fatalf("%d racing renewals won, want 1", wins)
	}
	if _, err = st.AgentByIdentity(ctx, &agentv1.Identity{Fleet: "lab", Site: "ship", Node: "nobody"}); !errors.Is(err, registration.ErrNotFound) {
		t.Fatalf("unknown agent: %v", err)
	}

	// Revoke: renewal refused, history kept, identity free for new hardware.
	if err = s.RevokeAgent(ctx, reg.Identity, "alice"); err != nil {
		t.Fatal(err)
	}
	cur, err := st.AgentByIdentity(ctx, reg.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.RecordRenewal(ctx, registration.Renewal{
		Identity: reg.Identity, OldFingerprint: cur.KeyFingerprint,
		NewFingerprint: strings.Repeat("a", 64), CertSerial: "ff", CertNotAfter: time.Now(),
	}); !errors.Is(err, registration.ErrAgentRevoked) {
		t.Fatalf("RecordRenewal on revoked agent: %v", err)
	}
	if err = s.RevokeAgent(ctx, reg.Identity, "alice"); !errors.Is(err, registration.ErrNotFound) {
		t.Fatalf("double revoke: %v", err)
	}
	if err = st.RevokeAgent(ctx, reg.Identity, "", registration.StatusIssued, "", time.Now()); !errors.Is(err, registration.ErrWrongState) {
		t.Fatalf("bad revocation status: %v", err)
	}
	var history int
	if err = st.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_revocations WHERE kind = 'revoked' AND key_fingerprint = $1`,
		cur.KeyFingerprint).Scan(&history); err != nil || history != 1 {
		t.Fatalf("revocation history: %d, %v", history, err)
	}
	if revoked, listErr := st.ListRegistrations(ctx, registration.StatusRevoked); listErr != nil || len(revoked) != 1 || revoked[0].ID != reg.ID {
		t.Fatalf("revoked registrations: %+v, %v", revoked, listErr)
	}

	replacement := newDevice(t, registration.Facts{Hostname: "bridge-1", Serial: "NEW"})
	rreg, err := replacement.register(ctx, s, token)
	if err != nil || rreg.Status != registration.StatusApproved || registration.IdentityKey(rreg.Identity) != "lab/ship//bridge-1" {
		t.Fatalf("replacement registration: %+v, %v", rreg, err)
	}
	if err = replacement.issue(ctx, s, rreg.Identity); err != nil {
		t.Fatalf("replacement issue: %v", err)
	}
	if _, err = rotate(ctx, t, s, replacement.key, rreg.Identity); err != nil {
		t.Fatalf("replacement renew: %v", err)
	}
	// The revoked machine's hardware is still flagged.
	if r, regErr := newDevice(t, registration.Facts{Hostname: "x", Serial: "OLD"}).register(ctx, s, token); regErr != nil || r.Status != registration.StatusPending {
		t.Fatalf("revoked hardware: %+v, %v", r, regErr)
	}
}

func TestRegistrationsRetireAfterMaxOffline(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	clock := time.Now()
	s.Now = func() time.Time { return clock }
	s.MaxOffline = 24 * time.Hour
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "lab", Site: "ship"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ship := newDevice(t, registration.Facts{Hostname: "bridge-2", Serial: "SHIP"})
	reg, err := ship.register(ctx, s, token)
	if err != nil {
		t.Fatal(err)
	}
	if err = ship.issue(ctx, s, reg.Identity); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(pki.AgentValidity + 48*time.Hour) // away too long
	if _, err = rotate(ctx, t, s, ship.key, reg.Identity); !errors.Is(err, registration.ErrOfflineTooLong) {
		t.Fatalf("renew beyond maxOffline: %v", err)
	}
	if retired, listErr := st.ListRegistrations(ctx, registration.StatusRetired); listErr != nil || len(retired) != 1 {
		t.Fatalf("retired: %+v, %v", retired, listErr)
	}
	var kind, histFP string
	if err = st.Pool.QueryRow(ctx, `SELECT kind, key_fingerprint FROM agent_revocations`).Scan(&kind, &histFP); err != nil ||
		kind != "retired" || histFP != reg.KeyFingerprint {
		t.Fatalf("retirement history: %q %q %v", kind, histFP, err)
	}
	// Same hardware, new key: approved automatically into the same identity.
	back := newDevice(t, registration.Facts{Hostname: "bridge-2", Serial: "SHIP"})
	again, err := back.register(ctx, s, token)
	if err != nil || again.Status != registration.StatusApproved || registration.IdentityKey(again.Identity) != registration.IdentityKey(reg.Identity) {
		t.Fatalf("re-registration: %+v, %v", again, err)
	}
	if err = back.issue(ctx, s, again.Identity); err != nil {
		t.Fatalf("re-issue: %v", err)
	}
}

// Agents issued before migration 0003 get their public key backfilled, so
// they can renew after an upgrade.
func TestMigration0003BackfillsPublicKeys(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Migrate(ctx, pool, migs[:2]); err != nil {
		t.Fatal(err)
	}
	pub := []byte{0x30, 0x01, 0x02}
	fp := strings.Repeat("b", 64)
	for _, q := range []string{
		`INSERT INTO fleets (id) VALUES ('lab')`,
		`INSERT INTO sites (fleet_id, id) VALUES ('lab', 'bench')`,
		`INSERT INTO registration_tokens (id, secret_hash, fleet_id) VALUES ('0123456789abcdef', decode(repeat('00', 32), 'hex'), 'lab')`,
	} {
		if _, err = pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var regID string
	if err = pool.QueryRow(ctx, `INSERT INTO registrations (key_fingerprint, public_key, mode, token_id, facts, status, fleet_id, site_id, node_id)
		VALUES ($1, $2, 'node', '0123456789abcdef', '{}', 'issued', 'lab', 'bench', 'pi-1') RETURNING id::text`, fp, pub).Scan(&regID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO agents (fleet_id, site_id, node_id, mode, key_fingerprint, registration_id, cert_serial, cert_not_after)
		VALUES ('lab', 'bench', 'pi-1', 'node', $1, $2::uuid, '01', now())`, fp, regID); err != nil {
		t.Fatal(err)
	}
	if _, err = Migrate(ctx, pool, migs); err != nil {
		t.Fatal(err)
	}
	a, err := (&Registrations{Pool: pool}).AgentByIdentity(ctx, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "pi-1"})
	if err != nil || !bytes.Equal(a.PublicKey, pub) {
		t.Fatalf("public key not backfilled: %x, %v", a.PublicKey, err)
	}
}

// The relay a registration arrived through is stored and read back
// (ADR-0022); a direct one has none.
func TestRegistrationsViaRelay(t *testing.T) {
	ctx := context.Background()
	s, st := newRegService(t, true)
	token, _, err := s.CreateToken(ctx, registration.Token{Fleet: "lab", Site: "ship"}, "")
	if err != nil {
		t.Fatal(err)
	}
	via := &agentv1.Identity{Fleet: "lab", Site: "ship", Cluster: "c1"}
	relayed := newDevice(t, registration.Facts{Hostname: "deck-1", Serial: "VIA1"})
	reg, err := s.Register(ctx, registration.RegisterRequest{
		Token: token, Mode: agentv1.AgentMode_AGENT_MODE_NODE, CSR: relayed.csr, Facts: relayed.facts, Via: via,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.Registration(ctx, reg.ID)
	if err != nil || got.Via != registration.IdentityKey(via) {
		t.Fatalf("relayed registration via %q, %v", got.Via, err)
	}
	direct := newDevice(t, registration.Facts{Hostname: "deck-2", Serial: "VIA2"})
	if reg, err = direct.register(ctx, s, token); err != nil {
		t.Fatal(err)
	}
	if got, err = st.Registration(ctx, reg.ID); err != nil || got.Via != "" {
		t.Fatalf("direct registration via %q, %v", got.Via, err)
	}
}
