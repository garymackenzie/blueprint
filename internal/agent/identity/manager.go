package identity

import (
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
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
		if err != nil {
			return err
		}
		m.OnIdentity(st)
		err = m.keepRenewed(ctx, st)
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
	if errors.Is(err, ErrConflict) && status.Status == "issued" {
		next, keyErr := pki.NewKey()
		if keyErr != nil {
			return State{}, keyErr
		}
		if chain, err = m.Hub.Renew(ctx, st.Key, next, id); err == nil {
			st.Key = next
		}
	}
	if err != nil {
		return State{}, err
	}
	st.Chain = chain
	if err = m.Store.Save(ctx, st); err != nil {
		return State{}, err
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
		next, err := m.renew(ctx, st)
		if err != nil {
			return err
		}
		st = next
		m.OnIdentity(st)
	}
}

// renew rotates to a new key, retrying transient failures with backoff.
func (m *Manager) renew(ctx context.Context, st State) (State, error) {
	id, _, ok := st.Identity()
	if !ok {
		return State{}, fmt.Errorf("%w: stored certificate has no identity", ErrStartOver)
	}
	wait := m.Backoff.Min
	for {
		next, err := pki.NewKey()
		if err != nil {
			return State{}, err
		}
		chain, err := m.Hub.Renew(ctx, st.Key, next, id)
		if err == nil {
			renewed := State{Key: next, Chain: chain}
			if err = m.Store.Save(ctx, renewed); err != nil {
				return State{}, err
			}
			m.Log.InfoContext(ctx, "certificate renewed", "not_after", chain[0].NotAfter)
			return renewed, nil
		}
		if errors.Is(err, ErrStartOver) {
			return State{}, err
		}
		m.Log.WarnContext(ctx, "renewal failed; retrying", "err", err, "expires", st.Chain[0].NotAfter)
		if err = m.Sleep(ctx, wait); err != nil {
			return State{}, err
		}
		wait = min(wait*2, 5*time.Minute)
	}
}
