package registration

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// memStore is a hand-written in-memory Store used to test the Service. The
// Postgres implementation is tested against the same behaviour in
// internal/hub/store.
type memStore struct {
	mu        sync.Mutex
	tokens    map[string]*Token
	regs      []*Registration
	inventory []InventoryEntry
	issued    map[string]string // registration ID -> cert serial
	agents    map[string]*Agent // IdentityKey -> agent (one row per identity, like Postgres)
	revoked   []string          // revocation history: "identity fingerprint status"
	failIssue error
}

func newMemStore() *memStore {
	return &memStore{tokens: map[string]*Token{}, issued: map[string]string{}, agents: map[string]*Agent{}}
}

func (m *memStore) CreateToken(_ context.Context, t Token, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[t.ID] = &t
	return nil
}

func (m *memStore) RevokeToken(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok {
		return ErrNotFound
	}
	t.RevokedAt = at
	return nil
}

func (m *memStore) identityTaken(id *agentv1.Identity, fp string) bool {
	for _, r := range m.regs {
		if r.KeyFingerprint != fp && (r.Status == StatusApproved || r.Status == StatusIssued) && IdentityKey(r.Identity) == IdentityKey(id) {
			return true
		}
	}
	a, ok := m.agents[IdentityKey(id)]
	return ok && a.KeyFingerprint != fp && a.RevokedAt.IsZero()
}

func (m *memStore) Register(_ context.Context, tokenID string, check CheckFunc, nr NewRegistration, decide DecideFunc) (Registration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[tokenID]
	if !ok {
		return Registration{}, ErrTokenInvalid
	}
	for _, r := range m.regs {
		if r.KeyFingerprint == nr.KeyFingerprint {
			if r.TokenID != tokenID {
				return Registration{}, ErrKeyRegistered
			}
			if err := check(*t, true); err != nil {
				return Registration{}, err
			}
			return *r, nil
		}
	}
	if err := check(*t, false); err != nil {
		return Registration{}, err
	}
	hw := func(serial string, macs []string) bool {
		if serial != "" && serial == nr.Facts.Serial {
			return true
		}
		for _, mac := range macs {
			if slices.Contains(nr.Facts.MACs, mac) {
				return true
			}
		}
		return false
	}
	var cands []InventoryEntry
	for _, e := range m.inventory {
		if hw(e.Serial, []string{e.MAC}) {
			cands = append(cands, e)
		}
	}
	conflict := false
	for _, r := range m.regs {
		if r.Status != StatusRejected && r.Status != StatusRetired && hw(r.Facts.Serial, r.Facts.MACs) {
			conflict = true
		}
	}
	d := decide(*t, cands, conflict)
	if d.Approved && m.identityTaken(d.Identity, nr.KeyFingerprint) {
		d = HoldTakenIdentity(d)
	}
	status := StatusPending
	if d.Approved {
		status = StatusApproved
	}
	id := d.Identity
	if id == nil {
		id = &agentv1.Identity{Fleet: t.Fleet}
	}
	r := &Registration{
		ID: fmt.Sprintf("r%d", len(m.regs)+1), KeyFingerprint: nr.KeyFingerprint, PublicKey: nr.PublicKey,
		Mode: nr.Mode, TokenID: t.ID, Facts: nr.Facts, Status: status, Reason: d.Reason, Identity: id, Via: nr.Via,
	}
	m.regs = append(m.regs, r)
	t.Uses++
	return *r, nil
}

func (m *memStore) Registration(_ context.Context, id string) (Registration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.regs {
		if r.ID == id {
			return *r, nil
		}
	}
	return Registration{}, ErrNotFound
}

func (m *memStore) RegistrationByFingerprint(_ context.Context, fp string) (Registration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.regs {
		if r.KeyFingerprint == fp {
			return *r, nil
		}
	}
	return Registration{}, ErrNotFound
}

func (m *memStore) ListRegistrations(_ context.Context, s Status) ([]Registration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Registration
	for _, r := range m.regs {
		if r.Status == s {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (m *memStore) SetDecision(_ context.Context, id string, approve bool, identity *agentv1.Identity, by string) (Registration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.regs {
		if r.ID != id {
			continue
		}
		if r.Status != StatusPending {
			return Registration{}, ErrWrongState
		}
		r.DecidedBy = by
		if !approve {
			r.Status = StatusRejected
			return *r, nil
		}
		if identity.GetFleet() != r.Identity.GetFleet() {
			return Registration{}, ErrIdentityMismatch
		}
		if m.identityTaken(identity, r.KeyFingerprint) {
			return Registration{}, ErrIdentityTaken
		}
		r.Status, r.Identity = StatusApproved, identity
		return *r, nil
	}
	return Registration{}, ErrNotFound
}

func (m *memStore) RecordIssued(_ context.Context, reg Registration, serial string, notAfter time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failIssue != nil {
		return m.failIssue
	}
	for _, r := range m.regs {
		if r.ID != reg.ID {
			continue
		}
		if r.Status != StatusApproved {
			return ErrWrongState
		}
		key := IdentityKey(reg.Identity)
		if a, ok := m.agents[key]; ok && a.KeyFingerprint != reg.KeyFingerprint && a.RevokedAt.IsZero() {
			return ErrIdentityTaken
		}
		r.Status = StatusIssued
		m.issued[reg.ID] = serial
		// Rebinds a revoked row, as the Postgres upsert does.
		m.agents[key] = &Agent{
			Identity: reg.Identity, Mode: reg.Mode, KeyFingerprint: reg.KeyFingerprint, PublicKey: reg.PublicKey,
			RegistrationID: reg.ID, CertSerial: serial, CertNotAfter: notAfter,
		}
		return nil
	}
	return ErrNotFound
}

func (m *memStore) AgentByIdentity(_ context.Context, id *agentv1.Identity) (Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[IdentityKey(id)]
	if !ok {
		return Agent{}, ErrNotFound
	}
	return *a, nil
}

func (m *memStore) RecordRenewal(_ context.Context, rn Renewal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[IdentityKey(rn.Identity)]
	switch {
	case !ok:
		return ErrNotFound
	case !a.RevokedAt.IsZero():
		return ErrAgentRevoked
	case a.KeyFingerprint != rn.OldFingerprint:
		return ErrStaleKey
	}
	a.KeyFingerprint, a.PublicKey, a.CertSerial, a.CertNotAfter = rn.NewFingerprint, rn.NewPublicKey, rn.CertSerial, rn.CertNotAfter
	return nil
}

func (m *memStore) RevokeAgent(_ context.Context, id *agentv1.Identity, keyFP string, status Status, _ string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[IdentityKey(id)]
	if !ok || !a.RevokedAt.IsZero() || (keyFP != "" && a.KeyFingerprint != keyFP) {
		return ErrNotFound
	}
	a.RevokedAt = at
	m.revoked = append(m.revoked, IdentityKey(id)+" "+a.KeyFingerprint+" "+string(status))
	for _, r := range m.regs {
		if r.ID == a.RegistrationID {
			r.Status = status
		}
	}
	return nil
}

func (m *memStore) ImportInventory(_ context.Context, e []InventoryEntry) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inventory = append(m.inventory, e...)
	return len(e), nil
}

func testCA(t *testing.T) *pki.CA {
	t.Helper()
	root, err := pki.NewRootCA("test root", pki.RootValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("test intermediate", pki.IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// machine is a booting device: its own key, the shared token and its facts.
type machine struct {
	key   *ecdsa.PrivateKey
	facts Facts
	mode  agentv1.AgentMode
}

func newMachine(t *testing.T, facts Facts) machine {
	t.Helper()
	k, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return machine{key: k, facts: facts, mode: node}
}

func (m machine) regCSR(t *testing.T) []byte {
	t.Helper()
	csr, err := pki.NewRegistrationCSR(m.key)
	if err != nil {
		t.Fatal(err)
	}
	return csr
}

func (m machine) register(ctx context.Context, t *testing.T, s *Service, token string) (Registration, error) {
	t.Helper()
	return s.Register(ctx, RegisterRequest{Token: token, Mode: m.mode, CSR: m.regCSR(t), Facts: m.facts})
}

func (m machine) issue(ctx context.Context, t *testing.T, s *Service, id *agentv1.Identity) ([]*x509.Certificate, error) {
	t.Helper()
	csr, err := pki.NewCSR(m.key, id)
	if err != nil {
		t.Fatal(err)
	}
	return s.Issue(ctx, csr)
}

func newService(t *testing.T, lab bool) (*Service, *memStore) {
	t.Helper()
	st := newMemStore()
	return &Service{Store: st, CA: testCA(t), Lab: lab, Now: func() time.Time { return now }}, st
}

func TestServiceLabFlowOneImageManyMachines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newService(t, true)
	token, tok, err := s.CreateToken(ctx, Token{Fleet: "lab", Site: "bench"}, "image v1")
	if err != nil {
		t.Fatal(err)
	}
	if tok.ID == "" || len(tok.SecretHash) != 32 || strings.Contains(token, string(tok.SecretHash)) {
		t.Fatalf("unexpected token record %+v", tok)
	}

	// The same token on three machines yields three distinct identities.
	seen := map[string]bool{}
	for i := range 3 {
		m := newMachine(t, Facts{Hostname: fmt.Sprintf("pi-%d", i), MACs: []string{fmt.Sprintf("dc:a6:32:00:00:0%d", i)}})
		reg, err := m.register(ctx, t, s, token)
		if err != nil {
			t.Fatal(err)
		}
		if reg.Status != StatusApproved {
			t.Fatalf("lab registration status %s (%s)", reg.Status, reg.Reason)
		}
		chain, err := m.issue(ctx, t, s, reg.Identity)
		if err != nil {
			t.Fatal(err)
		}
		if len(chain) < 2 {
			t.Fatalf("chain length %d, want leaf + intermediate", len(chain))
		}
		id := reg.Identity.String()
		if seen[id] {
			t.Fatalf("identity %s issued twice", id)
		}
		seen[id] = true

		// A second first-issue is refused: renewal and recovery check revocation.
		if _, err = m.issue(ctx, t, s, reg.Identity); !errors.Is(err, ErrAlreadyIssued) {
			t.Fatalf("re-issue: %v, want ErrAlreadyIssued", err)
		}
		// Retrying registration with the same key returns it unchanged.
		again, err := m.register(ctx, t, s, token)
		if err != nil || again.ID != reg.ID {
			t.Fatalf("retry = %v, %v; want same registration", again.ID, err)
		}
	}
	if st.tokens[tok.ID].Uses != 3 {
		t.Fatalf("token uses = %d, want 3 (retries must not count)", st.tokens[tok.ID].Uses)
	}
}

func TestServiceProductionQueueAndApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newService(t, false)
	token, _, err := s.CreateToken(ctx, Token{Fleet: "retail"}, "")
	if err != nil {
		t.Fatal(err)
	}
	m := newMachine(t, Facts{Serial: "czj1", Hostname: "pos-01"})
	reg, err := m.register(ctx, t, s, token)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Status != StatusPending {
		t.Fatalf("status %s, want pending", reg.Status)
	}

	// Only the key holder can poll.
	if got, statusErr := s.Status(ctx, m.regCSR(t)); statusErr != nil || got.ID != reg.ID {
		t.Fatalf("Status = %v, %v", got.ID, statusErr)
	}
	if _, err = s.Status(ctx, newMachine(t, Facts{}).regCSR(t)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger Status err = %v, want ErrNotFound", err)
	}

	// The token alone never yields a certificate in production.
	want := &agentv1.Identity{Fleet: "retail", Site: "store-0042", Node: "till-1"}
	if _, err = m.issue(ctx, t, s, want); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("issue while pending: %v, want ErrNotApproved", err)
	}

	if _, err = s.Approve(ctx, reg.ID, &agentv1.Identity{Fleet: "other", Site: "s", Node: "n"}, "admin"); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("approve into another fleet: %v", err)
	}
	if _, err = s.Approve(ctx, reg.ID, want, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Approve(ctx, reg.ID, want, "admin"); !errors.Is(err, ErrWrongState) {
		t.Fatalf("double approve: %v, want ErrWrongState", err)
	}

	// The CSR must ask for exactly the assigned identity.
	if _, err = m.issue(ctx, t, s, &agentv1.Identity{Fleet: "retail", Site: "store-0042", Node: "till-2"}); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("issue for another identity: %v", err)
	}
	// Another key cannot collect this registration's certificate.
	if _, err = newMachine(t, Facts{}).issue(ctx, t, s, want); !errors.Is(err, ErrNotFound) {
		t.Fatalf("issue with an unregistered key: %v", err)
	}
	chain, err := m.issue(ctx, t, s, want)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := pki.VerifyAgent(chain[0], chain[1:], rootPool(chain), now)
	if err != nil || id.String() != want.String() {
		t.Fatalf("VerifyAgent = %v, %v", id, err)
	}
}

func rootPool(chain []*x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(chain[len(chain)-1])
	return p
}

func TestServiceRejectAndInventory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newService(t, false)
	token, tok, err := s.CreateToken(ctx, Token{Fleet: "retail"}, "")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := ParseInventoryCSV(strings.NewReader(
		"serial,mac,fleet,site,cluster,node,site_group\nCZJ1,,retail,store-1,,till-1,eu\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ImportInventory(ctx, entries); err != nil {
		t.Fatal(err)
	}

	good := newMachine(t, Facts{Serial: "czj1"})
	reg, err := good.register(ctx, t, s, token)
	if err != nil || reg.Status != StatusApproved || reg.Identity.GetSite() != "store-1" {
		t.Fatalf("inventory match: %+v, %v", reg, err)
	}

	// A clone with the same serial but a different key is held and rejected.
	clone := newMachine(t, Facts{Serial: "CZJ1"})
	creg, err := clone.register(ctx, t, s, token)
	if err != nil || creg.Status != StatusPending || !strings.Contains(creg.Reason, "already registered") {
		t.Fatalf("clone: %+v, %v", creg, err)
	}
	if _, err := s.Reject(ctx, creg.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := clone.issue(ctx, t, s, reg.Identity); !errors.Is(err, ErrRejected) {
		t.Fatalf("issue after reject: %v, want ErrRejected", err)
	}

	// Revoked tokens stop new registrations.
	if err := st.RevokeToken(ctx, tok.ID, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := newMachine(t, Facts{Serial: "X"}).register(ctx, t, s, token); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("revoked token: %v", err)
	}
}

func TestServiceRegisterRejectsBadInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newService(t, true)
	token := mustCreateToken(ctx, t, s, Token{Fleet: "lab"})
	m := newMachine(t, Facts{Serial: "S1"})
	idCSR, err := pki.NewCSR(m.key, &agentv1.Identity{Fleet: "lab", Site: "a", Node: "b"})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		req  RegisterRequest
		want error
	}{
		{"malformed token", RegisterRequest{Token: "nope", Mode: node, CSR: m.regCSR(t), Facts: m.facts}, ErrTokenInvalid},
		{"unknown token", RegisterRequest{Token: mustToken(t), Mode: node, CSR: m.regCSR(t), Facts: m.facts}, ErrTokenInvalid},
		{"wrong secret", RegisterRequest{Token: token[:len(token)-2] + "AA", Mode: node, CSR: m.regCSR(t), Facts: m.facts}, ErrTokenInvalid},
		{"bad facts", RegisterRequest{Token: token, Mode: node, CSR: m.regCSR(t)}, ErrInvalidFacts},
	}
	for _, tt := range tests {
		if _, err := s.Register(ctx, tt.req); !errors.Is(err, tt.want) {
			t.Errorf("%s: err = %v, want %v", tt.name, err, tt.want)
		}
	}
	// An identity CSR is not a registration CSR, and garbage is not a CSR.
	for name, csr := range map[string][]byte{"identity CSR": idCSR, "garbage": []byte("x")} {
		if _, err := s.Register(ctx, RegisterRequest{Token: token, Mode: node, CSR: csr, Facts: m.facts}); err == nil {
			t.Errorf("%s accepted for registration", name)
		}
		if _, err := s.Status(ctx, csr); err == nil {
			t.Errorf("%s accepted for status", name)
		}
	}
	if _, err := s.Issue(ctx, []byte("x")); err == nil {
		t.Error("garbage accepted for issue")
	}
	if _, _, err := s.CreateToken(ctx, Token{Fleet: "Bad_Fleet"}, ""); !errors.Is(err, ErrInvalidFacts) {
		t.Errorf("bad fleet: %v", err)
	}
}

func TestServiceIssueRecordFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newService(t, true)
	token := mustCreateToken(ctx, t, s, Token{Fleet: "lab"})
	m := newMachine(t, Facts{Serial: "S1"})
	reg, err := m.register(ctx, t, s, token)
	if err != nil {
		t.Fatal(err)
	}
	st.failIssue = errors.New("db down")
	if _, err := m.issue(ctx, t, s, reg.Identity); err == nil {
		t.Fatal("issue must fail when the certificate can't be recorded")
	}
}

func mustToken(t *testing.T) string {
	t.Helper()
	tok, _, _, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestParseInventoryCSV(t *testing.T) {
	t.Parallel()
	got, err := ParseInventoryCSV(strings.NewReader("serial,mac,fleet,site,cluster,node,site_group\n" +
		" czj1 , AA-BB-CC-DD-EE-01 ,retail,store-1,edge-1,till-1,\n" +
		",aa:bb:cc:dd:ee:02,retail,store-2,,till-1, eu \n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Serial != "CZJ1" || got[0].MAC != "aa:bb:cc:dd:ee:01" || got[0].Cluster != "edge-1" || got[1].SiteGroup != "eu" {
		t.Fatalf("parsed %+v", got)
	}

	const hdr = "serial,mac,fleet,site,cluster,node,site_group\n"
	for name, in := range map[string]string{
		"empty":            "",
		"wrong header":     "serial,mac\n",
		"short row":        hdr + "a,b\n",
		"bad mac":          hdr + "S,zz,retail,s,,n,\n",
		"no serial or mac": hdr + ",,retail,s,,n,\n",
		"bad identity":     hdr + "S,,retail,Bad_Site,,n,\n",
	} {
		if _, err := ParseInventoryCSV(strings.NewReader(in)); !errors.Is(err, ErrBadInventory) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func mustCreateToken(ctx context.Context, t *testing.T, s *Service, tok Token) string {
	t.Helper()
	token, _, err := s.CreateToken(ctx, tok, "")
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestServiceRegistrationReviewFixes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("retry works after a single-use token is used up", func(t *testing.T) {
		t.Parallel()
		s, _ := newService(t, false)
		token := mustCreateToken(ctx, t, s, Token{Fleet: "retail", MaxUses: 1})
		m := newMachine(t, Facts{Serial: "S1"})
		first, err := m.register(ctx, t, s, token)
		if err != nil {
			t.Fatal(err)
		}
		again, err := m.register(ctx, t, s, token)
		if err != nil || again.ID != first.ID {
			t.Fatalf("retry = %v, %v", again.ID, err)
		}
		// A retry still needs the right secret.
		bad := token[:len(token)-2] + "AA"
		if bad == token {
			bad = token[:len(token)-2] + "BB"
		}
		if _, err = m.register(ctx, t, s, bad); !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("retry with wrong secret: %v", err)
		}
		if _, err = newMachine(t, Facts{Serial: "S2"}).register(ctx, t, s, token); !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("new machine on used-up token: %v", err)
		}
	})

	t.Run("a key registered under one token can't be reused with another", func(t *testing.T) {
		t.Parallel()
		s, _ := newService(t, true)
		a := mustCreateToken(ctx, t, s, Token{Fleet: "lab"})
		b := mustCreateToken(ctx, t, s, Token{Fleet: "retail"})
		m := newMachine(t, Facts{Serial: "S1"})
		if _, err := m.register(ctx, t, s, a); err != nil {
			t.Fatal(err)
		}
		if _, err := m.register(ctx, t, s, b); !errors.Is(err, ErrKeyRegistered) {
			t.Fatalf("err = %v, want ErrKeyRegistered", err)
		}
	})

	t.Run("two machines with the same hostname don't share an identity", func(t *testing.T) {
		t.Parallel()
		s, _ := newService(t, true)
		token := mustCreateToken(ctx, t, s, Token{Fleet: "lab", Site: "bench"})
		first, err := newMachine(t, Facts{Hostname: "edge-pi", MACs: []string{"dc:a6:32:00:00:01"}}).register(ctx, t, s, token)
		if err != nil || first.Status != StatusApproved {
			t.Fatalf("first: %+v, %v", first, err)
		}
		second, err := newMachine(t, Facts{Hostname: "edge-pi", MACs: []string{"dc:a6:32:00:00:02"}}).register(ctx, t, s, token)
		if err != nil || second.Status != StatusPending || !strings.Contains(second.Reason, "already assigned") {
			t.Fatalf("second: %+v, %v", second, err)
		}
		if _, err = s.Approve(ctx, second.ID, first.Identity, "admin"); !errors.Is(err, ErrIdentityTaken) {
			t.Fatalf("approve into a taken identity: %v", err)
		}
		if _, err = s.Approve(ctx, second.ID, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "edge-pi-2"}, "admin"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an invalid approval is refused without changing state", func(t *testing.T) {
		t.Parallel()
		s, _ := newService(t, false)
		token := mustCreateToken(ctx, t, s, Token{Fleet: "retail"})
		reg, err := newMachine(t, Facts{Serial: "S1"}).register(ctx, t, s, token)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Approve(ctx, reg.ID, &agentv1.Identity{Fleet: "retail", Node: "Till_1"}, "admin"); err == nil {
			t.Fatal("invalid identity approved")
		}
		if _, err = s.Approve(ctx, reg.ID, &agentv1.Identity{Fleet: "retail", Site: "s1", Node: "till-1"}, "admin"); err != nil {
			t.Fatalf("corrected approval: %v", err)
		}
		if _, err = s.Approve(ctx, "missing", &agentv1.Identity{Fleet: "retail", Site: "s1", Node: "till-1"}, "admin"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown registration: %v", err)
		}
	})
}

func TestServiceAdminHelpers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newService(t, false)
	token, tok, err := s.CreateToken(ctx, Token{Fleet: "retail"}, "")
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.ImportInventory(ctx, strings.NewReader("serial,mac,fleet,site,cluster,node,site_group\nS1,,retail,s1,,n1,\n"))
	if err != nil || n != 1 || len(st.inventory) != 1 {
		t.Fatalf("import = %d, %v", n, err)
	}
	if _, err = s.ImportInventory(ctx, strings.NewReader("bad")); !errors.Is(err, ErrBadInventory) {
		t.Fatalf("bad import: %v", err)
	}
	if _, err = newMachine(t, Facts{Serial: "S2"}).register(ctx, t, s, token); err != nil {
		t.Fatal(err)
	}
	pending, err := s.List(ctx, StatusPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("list = %v, %v", pending, err)
	}
	if _, err = s.List(ctx, "bogus"); !errors.Is(err, ErrWrongState) {
		t.Fatalf("bogus status: %v", err)
	}
	if err = s.RevokeToken(ctx, tok.ID); err != nil || st.tokens[tok.ID].RevokedAt.IsZero() {
		t.Fatalf("revoke: %v", err)
	}
}

func TestServiceApproveUsesSuggestion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newService(t, false)
	token := mustCreateToken(ctx, t, s, Token{Fleet: "retail", Site: "store-7"})
	reg, err := newMachine(t, Facts{Serial: "S1", Hostname: "till-3"}).register(ctx, t, s, token)
	if err != nil || reg.Status != StatusPending {
		t.Fatalf("register: %+v, %v", reg, err)
	}
	// No identity: accept the suggestion (fleet, pinned site, hostname).
	got, err := s.Approve(ctx, reg.ID, nil, "admin")
	if err != nil || IdentityKey(got.Identity) != "retail/store-7//till-3" {
		t.Fatalf("approve with suggestion: %v, %v", got.Identity, err)
	}

	reg2, err := newMachine(t, Facts{Serial: "S2", Hostname: "till-4"}).register(ctx, t, s, token)
	if err != nil {
		t.Fatal(err)
	}
	// Given fields override the suggestion; the fleet still defaults.
	got, err = s.Approve(ctx, reg2.ID, &agentv1.Identity{Node: "back-office"}, "admin")
	if err != nil || IdentityKey(got.Identity) != "retail/store-7//back-office" {
		t.Fatalf("approve with override: %v, %v", got.Identity, err)
	}
}

// renewer is an agent's current key; renew rotates it like the real agent.
type renewer struct {
	t   *testing.T
	s   *Service
	key *ecdsa.PrivateKey
	id  *agentv1.Identity
}

// renew asks for a certificate for a fresh key, signed with the current key,
// and switches to the new key on success.
func (r *renewer) renew(ctx context.Context) ([]*x509.Certificate, error) {
	r.t.Helper()
	next, err := pki.NewKey()
	if err != nil {
		r.t.Fatal(err)
	}
	csr, err := pki.NewCSR(next, r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	sig, err := pki.SignRenewal(r.key, csr)
	if err != nil {
		r.t.Fatal(err)
	}
	chain, err := r.s.Renew(ctx, RenewRequest{CSR: csr, Signature: sig})
	if err == nil {
		r.key = next
	}
	return chain, err
}

func TestServiceRenewAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clock := now
	st := newMemStore()
	s := &Service{Store: st, CA: testCA(t), Lab: true, MaxOffline: 30 * 24 * time.Hour, Now: func() time.Time { return clock }}
	token := mustCreateToken(ctx, t, s, Token{Fleet: "lab", Site: "ship"})
	m := newMachine(t, Facts{Hostname: "bridge-1", Serial: "S1"})
	reg, err := m.register(ctx, t, s, token)
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.issue(ctx, t, s, reg.Identity)
	if err != nil {
		t.Fatal(err)
	}
	agent := &renewer{t: t, s: s, key: m.key, id: reg.Identity}

	// Routine renewal rotates the key.
	clock = now.Add(5 * 24 * time.Hour)
	second, err := agent.renew(ctx)
	if err != nil || !second[0].NotAfter.After(first[0].NotAfter) {
		t.Fatalf("renew: %v", err)
	}
	if agent.key == m.key {
		t.Fatal("renewal must rotate the key")
	}
	// The original key is now stale: a copy of it can't renew any more.
	stolen := &renewer{t: t, s: s, key: m.key, id: reg.Identity}
	if _, err = stolen.renew(ctx); !errors.Is(err, ErrRenewalProof) {
		t.Fatalf("stale key renewed: %v", err)
	}
	// Retirement never touches a key other than the one it verified.
	if err = st.RevokeAgent(ctx, reg.Identity, m.KeyFingerprintForTest(t), StatusRetired, "", clock); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retire with a stale key: %v", err)
	}
	// Reusing the current key for the "new" one is refused.
	csr, err := pki.NewCSR(agent.key, reg.Identity)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := pki.SignRenewal(agent.key, csr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Renew(ctx, RenewRequest{CSR: csr, Signature: sig}); !errors.Is(err, ErrKeyReuse) {
		t.Fatalf("same key: %v", err)
	}
	// A node agent can't renew into a cluster-agent certificate.
	clusterKey, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	clusterCSR, err := pki.NewCSR(clusterKey, &agentv1.Identity{Fleet: "lab", Site: "ship", Cluster: "bridge-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Renew(ctx, RenewRequest{CSR: clusterCSR, Signature: sig}); !errors.Is(err, ErrRenewalProof) {
		t.Fatalf("other identity/mode: %v", err)
	}
	// Signature over a different CSR, wrong identity, unknown identity, garbage.
	other, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	otherCSR, err := pki.NewCSR(other, reg.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Renew(ctx, RenewRequest{CSR: otherCSR, Signature: sig}); !errors.Is(err, ErrRenewalProof) {
		t.Fatalf("signature for another CSR: %v", err)
	}
	unknown := &renewer{t: t, s: s, key: agent.key, id: &agentv1.Identity{Fleet: "lab", Site: "ship", Node: "nobody"}}
	if _, err = unknown.renew(ctx); !errors.Is(err, ErrRenewalProof) {
		t.Fatalf("unknown identity: %v", err)
	}
	if _, err = s.Renew(ctx, RenewRequest{CSR: []byte("x")}); err == nil {
		t.Fatal("garbage CSR accepted")
	}

	// Back after 3 weeks at sea, certificate long expired but within maxOffline.
	clock = second[0].NotAfter.Add(21 * 24 * time.Hour)
	third, err := agent.renew(ctx)
	if err != nil {
		t.Fatalf("recovery within maxOffline: %v", err)
	}
	// Beyond maxOffline: refused, and the agent is retired so the same machine
	// registers again and is approved automatically (lab mode here).
	clock = third[0].NotAfter.Add(31 * 24 * time.Hour)
	if _, err = agent.renew(ctx); !errors.Is(err, ErrOfflineTooLong) {
		t.Fatalf("beyond maxOffline: %v", err)
	}
	if got, listErr := s.List(ctx, StatusRetired); listErr != nil || len(got) != 1 {
		t.Fatalf("retired: %v, %v", got, listErr)
	}
	again := newMachine(t, Facts{Hostname: "bridge-1", Serial: "S1"}) // same hardware, new key
	areg, err := again.register(ctx, t, s, token)
	if err != nil || areg.Status != StatusApproved || IdentityKey(areg.Identity) != IdentityKey(reg.Identity) {
		t.Fatalf("re-registration after retirement: %+v, %v", areg, err)
	}
	if _, err = again.issue(ctx, t, s, areg.Identity); err != nil {
		t.Fatalf("re-issue after retirement: %v", err)
	}
	if _, err = m.issue(ctx, t, s, reg.Identity); !errors.Is(err, ErrAgentRevoked) {
		t.Fatalf("retired registration issue: %v", err)
	}
}

func TestServiceRevokeAndReplace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newService(t, true)
	token := mustCreateToken(ctx, t, s, Token{Fleet: "lab", Site: "bench"})
	old := newMachine(t, Facts{Hostname: "pi-1", Serial: "OLD"})
	reg, err := old.register(ctx, t, s, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.issue(ctx, t, s, reg.Identity); err != nil {
		t.Fatal(err)
	}
	agent := &renewer{t: t, s: s, key: old.key, id: reg.Identity}
	if _, err = agent.renew(ctx); err != nil { // the revoked row's key differs from the registration's
		t.Fatal(err)
	}
	if err = s.RevokeAgent(ctx, reg.Identity, "alice"); err != nil {
		t.Fatal(err)
	}
	if len(st.revoked) != 1 {
		t.Fatalf("revocation not recorded: %v", st.revoked)
	}
	if _, err = agent.renew(ctx); !errors.Is(err, ErrAgentRevoked) {
		t.Fatalf("renew after revoke: %v", err)
	}
	if err = s.RevokeAgent(ctx, reg.Identity, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double revoke: %v", err)
	}
	if got, _ := s.List(ctx, StatusRevoked); len(got) != 1 || got[0].ID != reg.ID {
		t.Fatalf("revoked registration: %v", got)
	}
	// New hardware takes the identity automatically; the old hardware would be
	// held as a duplicate (admin revocation keeps it flagged).
	replacement := newMachine(t, Facts{Hostname: "pi-1", Serial: "NEW"})
	rreg, err := replacement.register(ctx, t, s, token)
	if err != nil || rreg.Status != StatusApproved || IdentityKey(rreg.Identity) != IdentityKey(reg.Identity) {
		t.Fatalf("replacement: %+v, %v", rreg, err)
	}
	if _, err = replacement.issue(ctx, t, s, rreg.Identity); err != nil {
		t.Fatalf("replacement issue: %v", err)
	}
	reimaged := newMachine(t, Facts{Hostname: "pi-9", Serial: "OLD"})
	if r, regErr := reimaged.register(ctx, t, s, token); regErr != nil || r.Status != StatusPending {
		t.Fatalf("revoked hardware re-registering should be held: %+v, %v", r, regErr)
	}
}

// KeyFingerprintForTest is the fingerprint of the machine's original key.
func (m machine) KeyFingerprintForTest(t *testing.T) string {
	t.Helper()
	fp, err := pki.Fingerprint(m.key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return fp
}
