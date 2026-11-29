// Package ca loads the Blueprint CA that signs agent certificates (ADR-0008),
// in one of three modes:
//
//   - lab: generated on first start and kept in a directory. Easy, not for
//     production.
//   - managed: an intermediate created with `bp ca init` on an admin machine;
//     only the intermediate and its key are given to the hub.
//   - external: an intermediate signed by an enterprise CA.
//
// managed and external load the same files; the mode name records where the
// intermediate came from.
package ca

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/garymackenzie/blueprint/internal/pki"
)

// Modes.
const (
	ModeOff      = "off"
	ModeLab      = "lab"
	ModeManaged  = "managed"
	ModeExternal = "external"
)

// ErrConfig is returned for unusable CA configuration or material.
var ErrConfig = errors.New("CA configuration")

// Files in a lab CA directory.
const (
	labRootCert = "root.pem"
	labRootKey  = "root-key.pem"
	labCert     = "intermediate.pem"
	labKey      = "intermediate-key.pem"
)

// Config selects and locates the CA.
type Config struct {
	// Mode is off (or empty), lab, managed or external.
	Mode string
	// Dir holds a lab CA (created if missing).
	Dir string
	// CertFile is a PEM bundle: the intermediate first, then any CAs above it,
	// ending with the root (agents pin it, so intermediates can be rotated).
	// KeyFile is the intermediate's PKCS#8 key. Used by managed and external.
	CertFile, KeyFile string
}

// Validate checks the configuration without touching the filesystem.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeOff, "":
	case ModeLab:
		if c.Dir == "" {
			return fmt.Errorf("%w: lab mode needs a CA directory", ErrConfig)
		}
	case ModeManaged, ModeExternal:
		if c.CertFile == "" || c.KeyFile == "" {
			return fmt.Errorf("%w: %s mode needs a CA certificate file and key file", ErrConfig, c.Mode)
		}
	default:
		return fmt.Errorf("%w: unknown CA mode %q (want off, lab, managed or external)", ErrConfig, c.Mode)
	}
	return nil
}

// Load returns the configured CA, or nil when the mode is off. In lab mode it
// generates and saves a root and intermediate on first use, and renews an
// expired lab intermediate from the saved root. A CA that isn't valid at now
// is refused.
func Load(c Config, now time.Time) (*pki.CA, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	switch c.Mode {
	case ModeLab:
		return loadOrCreateLab(c.Dir, now)
	case ModeManaged, ModeExternal:
		return loadFiles(c.CertFile, c.KeyFile, now)
	default:
		return nil, nil //nolint:nilnil // off: no CA, by design
	}
}

// ErrExpired is returned (wrapped in ErrConfig) for a CA outside its validity.
var ErrExpired = errors.New("CA certificate is not valid now")

func checkValid(c *x509.Certificate, now time.Time) error {
	if now.Before(c.NotBefore) || now.After(c.NotAfter) {
		return fmt.Errorf("%w: %w: %q is valid from %s to %s",
			ErrConfig, ErrExpired, c.Subject.CommonName, c.NotBefore.Format(time.RFC3339), c.NotAfter.Format(time.RFC3339))
	}
	return nil
}

func loadFiles(certFile, keyFile string, now time.Time) (*pki.CA, error) {
	certPEM, err := os.ReadFile(certFile) //nolint:gosec // operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("%w: reading CA certificate: %w", ErrConfig, err)
	}
	keyPEM, err := os.ReadFile(keyFile) //nolint:gosec // operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("%w: reading CA key: %w", ErrConfig, err)
	}
	certs, err := pki.ParseCertsPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrConfig, certFile, err)
	}
	key, err := pki.ParseKeyPEM(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrConfig, keyFile, err)
	}
	// TLS chains stop below the root; agents are also given the root (if the
	// bundle has it) to pin at registration.
	var chain []*x509.Certificate
	var root *x509.Certificate
	for _, c := range certs[1:] {
		switch {
		case !pki.IsSelfIssued(c):
			chain = append(chain, c)
		case root == nil:
			root = c
		}
	}
	for _, c := range append([]*x509.Certificate{certs[0]}, chain...) {
		if err = checkValid(c, now); err != nil {
			return nil, err
		}
	}
	ca, err := pki.LoadCA(certs[0], key, chain)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	top := ca.Cert
	if len(chain) > 0 {
		top = chain[len(chain)-1]
	}
	if root != nil && top.CheckSignatureFrom(root) == nil {
		ca.Root = root // only a root that actually signed the top of the path
	}
	return ca, nil
}

// lockWait bounds how long a hub waits for another to finish creating a lab
// CA; a lock older than lockStale is from a crashed process and is removed.
const (
	lockWait  = 30 * time.Second
	lockStale = 2 * time.Minute
	lockFile  = ".create.lock"
)

func loadOrCreateLab(dir string, now time.Time) (*pki.CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: creating CA directory: %w", ErrConfig, err)
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	certPath, keyPath := filepath.Join(dir, labCert), filepath.Join(dir, labKey)
	_, err = os.Stat(keyPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return createLab(dir, now)
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	ca, err := loadFiles(certPath, keyPath, now)
	if errors.Is(err, ErrExpired) {
		return renewLab(dir, now)
	}
	return ca, err
}

// lockDir takes an exclusive lock file so two hubs starting on the same lab
// directory can't create two different CAs.
func lockDir(dir string) (func(), error) {
	path := filepath.Join(dir, lockFile)
	deadline := time.Now().Add(lockWait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // fixed name in the CA dir
		if err == nil {
			if closeErr := f.Close(); closeErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrConfig, closeErr)
			}
			return func() { _ = os.Remove(path) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("%w: locking CA directory: %w", ErrConfig, err)
		}
		if fi, statErr := os.Stat(path); statErr == nil && time.Since(fi.ModTime()) > lockStale {
			_ = os.Remove(path) // left by a crashed process
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: CA directory %s is locked by another hub (remove %s if none is running)", ErrConfig, dir, path)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type namedFile struct {
	name string
	data []byte
}

func createLab(dir string, now time.Time) (*pki.CA, error) {
	root, err := pki.NewRootCA("Blueprint lab root CA", pki.RootValidity, now)
	if err != nil {
		return nil, err
	}
	rootKey, err := pki.EncodeKeyPEM(root.Signer)
	if err != nil {
		return nil, err
	}
	inter, files, err := labIntermediate(root, now)
	if err != nil {
		return nil, err
	}
	// The intermediate key is written last: its presence marks a complete CA.
	files = append([]namedFile{{labRootCert, pki.EncodeCertsPEM(root.Cert)}, {labRootKey, rootKey}}, files...)
	if err = writeFiles(dir, files); err != nil {
		return nil, err
	}
	return inter, nil
}

// renewLab replaces an expired lab intermediate using the saved root, so
// agents keep trusting the hub (they trust the root, which is unchanged).
func renewLab(dir string, now time.Time) (*pki.CA, error) {
	root, err := loadFiles(filepath.Join(dir, labRootCert), filepath.Join(dir, labRootKey), now)
	if err != nil {
		return nil, fmt.Errorf("renewing lab intermediate: %w", err)
	}
	inter, files, err := labIntermediate(root, now)
	if err != nil {
		return nil, err
	}
	if err = writeFiles(dir, files); err != nil {
		return nil, err
	}
	return inter, nil
}

func labIntermediate(root *pki.CA, now time.Time) (*pki.CA, []namedFile, error) {
	inter, err := root.NewIntermediate("Blueprint lab intermediate CA", pki.IntermediateValidity, now)
	if err != nil {
		return nil, nil, err
	}
	inter.Root = root.Cert
	key, err := pki.EncodeKeyPEM(inter.Signer)
	if err != nil {
		return nil, nil, err
	}
	return inter, []namedFile{{labCert, pki.EncodeCertsPEM(inter.Cert, root.Cert)}, {labKey, key}}, nil
}

func writeFiles(dir string, files []namedFile) error {
	for _, f := range files {
		if err := writeFileAtomic(filepath.Join(dir, f.name), f.data); err != nil {
			return err
		}
	}
	// Make the renames durable before reporting success.
	d, err := os.Open(dir) //nolint:gosec // the configured CA directory
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConfig, err)
	}
	syncErr := d.Sync()
	if closeErr := d.Close(); syncErr == nil {
		syncErr = closeErr
	}
	if syncErr != nil {
		return fmt.Errorf("%w: syncing CA directory: %w", ErrConfig, syncErr)
	}
	return nil
}

// writeFileAtomic writes data with mode 0600 via a temporary file and rename,
// so a crash never leaves a half-written key.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConfig, err)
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
		return fmt.Errorf("%w: writing %s: %w", ErrConfig, path, err)
	}
	return nil
}
