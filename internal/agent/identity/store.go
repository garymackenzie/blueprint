// Package identity gives a bp-agent its own identity (ADR-0008): it makes a
// key that never leaves the machine, registers with the hub using the image's
// registration token and hardware facts, waits for approval, collects its
// certificate, and renews it with a new key at half its life. It recovers
// after long offline periods and starts again with a fresh key if the hub
// retired or revoked it.
//
// This package must not import hub code (CLAUDE.md invariant 6): the hub's
// HTTP API is mirrored by small local types.
package identity

import (
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// ErrNoState means nothing is stored yet (first boot).
var ErrNoState = errors.New("no stored identity")

// State is what an agent keeps across restarts. Chain is empty while a
// registration is pending: the key is saved first so a restart resumes the
// same registration instead of starting another.
type State struct {
	Key   crypto.Signer
	Chain []*x509.Certificate
	// Next is a renewal key saved before the renewal request is sent: if the
	// reply is lost, the hub may already hold Next as the current key, so the
	// agent must still have it (ADR-0008 renewal).
	Next crypto.Signer
}

// Identity returns the identity and mode in the certificate, if there is one.
func (s State) Identity() (*agentv1.Identity, agentv1.AgentMode, bool) {
	if len(s.Chain) == 0 || len(s.Chain[0].URIs) != 1 {
		return nil, agentv1.AgentMode_AGENT_MODE_UNSPECIFIED, false
	}
	id, mode, err := pki.ParseSPIFFEID(s.Chain[0].URIs[0])
	if err != nil {
		return nil, agentv1.AgentMode_AGENT_MODE_UNSPECIFIED, false
	}
	return id, mode, true
}

// KeyStore persists the agent's key and certificate chain. Implementations:
// FileStore (node agent) and, for the cluster agent, a Kubernetes Secret.
type KeyStore interface {
	Load(ctx context.Context) (State, error)
	Save(ctx context.Context, s State) error
	// Clear forgets the identity, e.g. after the hub retired or revoked it.
	Clear(ctx context.Context) error
}

// FileStore keeps key.pem (0600) and cert.pem in a directory, written
// atomically and only when they change (SD-card wear).
type FileStore struct {
	Dir string
}

const (
	keyFile  = "key.pem"
	certFile = "cert.pem"
	nextFile = "key.next.pem"
)

// Load implements KeyStore.
func (f FileStore) Load(context.Context) (State, error) {
	keyPEM, err := os.ReadFile(filepath.Join(f.Dir, keyFile))
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, ErrNoState
	}
	if err != nil {
		return State{}, fmt.Errorf("reading key: %w", err)
	}
	key, err := pki.ParseKeyPEM(keyPEM)
	if err != nil {
		return State{}, fmt.Errorf("parsing key: %w", err)
	}
	s := State{Key: key}
	certPEM, err := os.ReadFile(filepath.Join(f.Dir, certFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil // registration pending
	case err != nil:
		return State{}, fmt.Errorf("reading certificate: %w", err)
	}
	if s.Chain, err = pki.ParseCertsPEM(certPEM); err != nil {
		return State{}, fmt.Errorf("parsing certificate: %w", err)
	}
	if nextPEM, nextErr := os.ReadFile(filepath.Join(f.Dir, nextFile)); nextErr == nil {
		if s.Next, err = pki.ParseKeyPEM(nextPEM); err != nil {
			return State{}, fmt.Errorf("parsing pending renewal key: %w", err)
		}
	}
	return s, nil
}

// Save implements KeyStore. Order matters for crash safety: the pending next
// key first, then the key, then the certificate. A crash between key and
// certificate leaves the new key with the old certificate, which renews fine
// (the hub already holds the new key and the identity is unchanged).
func (f FileStore) Save(_ context.Context, s State) error {
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}
	if err := f.writeKey(nextFile, s.Next); err != nil {
		return err
	}
	if err := f.writeKey(keyFile, s.Key); err != nil {
		return err
	}
	certPath := filepath.Join(f.Dir, certFile)
	if len(s.Chain) > 0 {
		if err := writeIfChanged(certPath, pki.EncodeCertsPEM(s.Chain...)); err != nil {
			return err
		}
	} else if err := os.Remove(certPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing old certificate: %w", err)
	}
	return syncDir(f.Dir)
}

// writeKey writes a key file, or removes it when key is nil.
func (f FileStore) writeKey(name string, key crypto.Signer) error {
	path := filepath.Join(f.Dir, name)
	if key == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing %s: %w", name, err)
		}
		return nil
	}
	pemBytes, err := pki.EncodeKeyPEM(key)
	if err != nil {
		return err
	}
	return writeIfChanged(path, pemBytes)
}

// syncDir makes renames durable (SD cards can otherwise lose or reorder them).
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the agent's state directory
	if err != nil {
		return fmt.Errorf("syncing state directory: %w", err)
	}
	err = d.Sync()
	if closeErr := d.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("syncing state directory: %w", err)
	}
	return nil
}

// Clear implements KeyStore.
func (f FileStore) Clear(context.Context) error {
	for _, name := range []string{certFile, keyFile, nextFile} {
		if err := os.Remove(filepath.Join(f.Dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("clearing identity: %w", err)
		}
	}
	return nil
}

func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && string(old) == string(data) { //nolint:gosec // fixed file name in the agent's state directory
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // created 0600
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
