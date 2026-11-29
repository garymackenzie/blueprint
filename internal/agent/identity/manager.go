package identity

import (
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

type cryptoSigner = crypto.Signer

// Hub is the part of the hub API the manager uses (implemented by *Client).
type Hub interface {
	Register(ctx context.Context, token string, mode agentv1.AgentMode, key crypto.Signer, facts Facts) (Status, error)
	Status(ctx context.Context, key crypto.Signer) (Status, error)
	Certificate(ctx context.Context, key crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error)
	Renew(ctx context.Context, current, next crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error)
}

// Backoff bounds how often the agent contacts the hub while waiting: polling
// starts at Min and doubles to Max (ADR-0008: at most about once a minute).
type Backoff struct {
	Min, Max time.Duration
}

// Manager obtains and keeps the agent's identity.
type Manager struct {
	Store KeyStore
	Hub   Hub
	Mode  agentv1.AgentMode
	// Token is the registration token; only needed until the agent has an
	// identity, and never written to disk.
	Token string
	Facts func() Facts
	// OnIdentity is called whenever a new certificate is ready.
	OnIdentity func(State)
	Log        *slog.Logger
	Backoff    Backoff
	Now        func() time.Time
	// Sleep waits d or until ctx ends (replaceable in tests).
	Sleep func(ctx context.Context, d time.Duration) error
}

// ErrNoToken means the agent has no identity and no registration token.
var ErrNoToken = errors.New("no identity yet and no registration token (set BP_REGISTRATION_TOKEN)")

func (m *Manager) defaults() {
	if m.Backoff.Min <= 0 {
		m.Backoff.Min = 5 * time.Second
	}
	if m.Backoff.Max <= 0 {
		m.Backoff.Max = time.Minute
	}
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.Sleep == nil {
		m.Sleep = sleep
	}
	if m.Log == nil {
		m.Log = slog.New(slog.DiscardHandler)
	}
	if m.Facts == nil {
		m.Facts = func() Facts { return Facts{} }
	}
	if m.OnIdentity == nil {
		m.OnIdentity = func(State) {}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Run obtains an identity (registering if needed) and keeps renewing it until
// ctx ends. It returns only on ctx cancellation or an unrecoverable error.
func (m *Manager) Run(ctx context.Context) error {
	m.defaults()
	for {
		st, err := m.obtain(ctx)
		if err == nil {
			m.OnIdentity(st)
			err = m.keepRenewed(ctx, st)
		}
		if !errors.Is(err, ErrStartOver) {
			return err
		}
		m.Log.WarnContext(ctx, "hub no longer accepts this agent's key; registering again with a new key", "err", err)
		if err = m.Store.Clear(ctx); err != nil {
			return err
		}
	}
}

// obtain returns a state with a certificate: from the store, or by registering.
func (m *Manager) obtain(ctx context.Context) (State, error) {
	st, err := m.Store.Load(ctx)
	switch {
	case err == nil && len(st.Chain) > 0:
		return st, nil
	case err == nil: // key saved, registration pending
	case errors.Is(err, ErrNoState):
		if m.Token == "" {
			return State{}, ErrNoToken
		}
		key, keyErr := pki.NewKey()
		if keyErr != nil {
			return State{}, keyErr
		}
		st = State{Key: key}
		// Save the key before registering, so a restart resumes this registration.
		if err = m.Store.Save(ctx, st); err != nil {
			return State{}, err
		}
	default:
		return State{}, err
	}
	return m.register(ctx, st)
}

// register sends (or resends; it is idempotent for the same key) the
// registration, waits for approval and collects the certificate.
func (m *Manager) register(ctx context.Context, st State) (State, error) {
	wait := m.Backoff.Min
	registered := false
	for {
		status, err := m.poll(ctx, st, &registered)
		if err == nil {
			switch status.Status {
			case "approved", "issued":
				done, doneErr := m.collect(ctx, st, status)
				if doneErr == nil {
					return done, nil
				}
				if errors.Is(doneErr, ErrStartOver) {
					return State{}, doneErr
				}
				err = doneErr
			case "rejected", "revoked", "retired":
				m.Log.ErrorContext(ctx, "registration refused by the hub; an administrator must act",
					"status", status.Status, "message", status.Message)
				wait = m.Backoff.Max
			default:
				m.Log.InfoContext(ctx, "waiting for approval", "status", status.Status, "message", status.Message)
			}
		}
		if err != nil && ctx.Err() == nil {
			m.Log.WarnContext(ctx, "registration step failed; retrying", "err", err)
		}
		if err = m.Sleep(ctx, wait); err != nil {
			return State{}, err
		}
		wait = min(wait*2, m.Backoff.Max)
	}
}

// poll registers (first time, or again if the hub lost it) or checks status.
func (m *Manager) poll(ctx context.Context, st State, registered *bool) (Status, error) {
	if !*registered {
		if m.Token == "" {
			return Status{}, ErrNoToken
		}
		status, err := m.Hub.Register(ctx, m.Token, m.Mode, st.Key, m.Facts())
		*registered = err == nil
		return status, err
	}
	status, err := m.Hub.Status(ctx, st.Key)
	if errors.Is(err, ErrNotRegistered) {
		*registered = false // the hub lost it (e.g. restored database): register again
	}
	return status, err
}

// collect gets the first certificate. If the hub already issued it (we crashed
// before saving), the saved key renews instead.
func (m *Manager) collect(ctx context.Context, st State, status Status) (State, error) {
	id := status.AssignedIdentity()
	if id == nil {
		return State{}, fmt.Errorf("%w: approved without an identity", ErrHub)
	}
	chain, err := m.Hub.Certificate(ctx, st.Key, id)
	switch {
	case errors.Is(err, ErrConflict) && status.Status == "issued":
		// Issued before but never saved (crash): renew with the saved key.
		renewed, renewErr := m.renew(ctx, st, id)
		if renewErr != nil {
			return State{}, renewErr
		}
		st, chain = renewed, renewed.Chain
	case err != nil:
		return State{}, err
	default:
		if err = checkChain(chain, st.Key, id, anchor(st.Chain), m.Now()); err != nil {
			return State{}, err
		}
		st.Chain = chain
		if err = m.Store.Save(ctx, st); err != nil {
			return State{}, err
		}
	}
	m.Log.InfoContext(ctx, "identity issued", "fleet", id.GetFleet(), "site", id.GetSite(),
		"cluster", id.GetCluster(), "node", id.GetNode(), "not_after", chain[0].NotAfter)
	return st, nil
}

// keepRenewed renews at half the certificate's life, with a new key each time.
// Failures are retried with backoff; the hub accepts recovery after expiry up
// to its maxOffline. It returns ErrStartOver when the hub refuses the key.
func (m *Manager) keepRenewed(ctx context.Context, st State) error {
	for {
		leaf := st.Chain[0]
		renewAt := leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) / 2)
		if d := renewAt.Sub(m.Now()); d > 0 {
			if err := m.Sleep(ctx, d); err != nil {
				return err
			}
		}
		id, _, ok := st.Identity()
		if !ok {
			return fmt.Errorf("%w: stored certificate has no identity", ErrStartOver)
		}
		next, err := m.renew(ctx, st, id)
		if err != nil {
			return err
		}
		st = next
		m.OnIdentity(st)
	}
}

// renew rotates to a new key, retrying transient failures with backoff. The
// next key is saved before the request: if the reply is lost, the hub may
// already hold it, so a refused retry is attempted once more proving the
// saved next key instead (ADR-0008 renewal).
func (m *Manager) renew(ctx context.Context, st State, id *agentv1.Identity) (State, error) {
	wait := m.Backoff.Min
	promoted := false
	for {
		if st.Next == nil {
			next, err := pki.NewKey()
			if err != nil {
				return State{}, err
			}
			st.Next = next
			if err = m.Store.Save(ctx, st); err != nil {
				return State{}, err
			}
		}
		chain, err := m.Hub.Renew(ctx, st.Key, st.Next, id)
		if err == nil {
			var renewed State
			if renewed, err = m.acceptRenewal(ctx, st, chain, id); err == nil || errors.Is(err, ErrRootChanged) {
				return renewed, err // done, or retrying can't help
			}
		}
		if errors.Is(err, ErrStartOver) && !promoted {
			// Perhaps an earlier reply was lost and the hub already moved to Next.
			promoted = true
			st = State{Key: st.Next, Chain: st.Chain}
			continue
		}
		if errors.Is(err, ErrStartOver) {
			return State{}, err
		}
		m.Log.WarnContext(ctx, "renewal failed; retrying", "err", err)
		if err = m.Sleep(ctx, wait); err != nil {
			return State{}, err
		}
		wait = min(wait*2, 5*time.Minute)
	}
}

// anchor is the last certificate of a chain: the hub's root (hubs send it
// since ADR-0008's pinning), or its CA for chains saved before that. Nil for
// none.
func anchor(chain []*x509.Certificate) *x509.Certificate {
	if len(chain) == 0 {
		return nil
	}
	return chain[len(chain)-1]
}

// acceptRenewal checks a renewed chain for st.Next and saves it.
func (m *Manager) acceptRenewal(ctx context.Context, st State, chain []*x509.Certificate, id *agentv1.Identity) (State, error) {
	if err := checkChain(chain, st.Next, id, anchor(st.Chain), m.Now()); err != nil {
		return State{}, err
	}
	renewed := State{Key: st.Next, Chain: chain}
	if err := m.Store.Save(ctx, renewed); err != nil {
		return State{}, err
	}
	m.Log.InfoContext(ctx, "certificate renewed", "not_after", chain[0].NotAfter)
	return renewed, nil
}

// checkChain makes sure the hub returned a certificate for the key we hold
// and the identity we asked for, and that the chain is exactly one path:
// each certificate signed by the next. Its last certificate is the anchor the
// tunnel trusts for the gateway, so it is pinned: once an agent has a chain,
// the previous anchor must still appear in any new one. A tampered reply
// (e.g. over a lab's plain http) can't add or swap a root, while a rotated
// intermediate under the same root is fine. A new root needs
// re-registration (ErrRootChanged).
func checkChain(chain []*x509.Certificate, key crypto.Signer, id *agentv1.Identity, pinned *x509.Certificate, now time.Time) error {
	if len(chain) < 2 {
		return fmt.Errorf("%w: certificate chain must include the CA", ErrHub)
	}
	want, err := pki.Fingerprint(key.Public())
	if err != nil {
		return err
	}
	got, err := pki.Fingerprint(chain[0].PublicKey)
	if err != nil || got != want {
		return fmt.Errorf("%w: certificate is not for this agent's key", ErrHub)
	}
	for i := 0; i < len(chain)-1; i++ {
		if err = chain[i].CheckSignatureFrom(chain[i+1]); err != nil {
			return fmt.Errorf("%w: certificate chain is not a single path (certificate %d): %w", ErrHub, i, err)
		}
	}
	root := chain[len(chain)-1]
	if pinned != nil && !slices.ContainsFunc(chain[1:], pinned.Equal) {
		return ErrRootChanged
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	gotID, _, err := pki.VerifyAgent(chain[0], chain[1:len(chain)-1], roots, now)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHub, err)
	}
	if gotID.GetFleet() != id.GetFleet() || gotID.GetSite() != id.GetSite() ||
		gotID.GetCluster() != id.GetCluster() || gotID.GetNode() != id.GetNode() {
		return fmt.Errorf("%w: certificate is not for the requested identity", ErrHub)
	}
	return nil
}
