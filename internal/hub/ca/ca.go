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
	// CertFile is a PEM bundle: the intermediate first, then any CAs above it.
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
// generates and saves a root and intermediate on first use.
func Load(c Config, now time.Time) (*pki.CA, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	switch c.Mode {
	case ModeLab:
		return loadOrCreateLab(c.Dir, now)
	case ModeManaged, ModeExternal:
		return loadFiles(c.CertFile, c.KeyFile)
	default:
		return nil, nil //nolint:nilnil // off: no CA, by design
	}
}

func loadFiles(certFile, keyFile string) (*pki.CA, error) {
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
	// Agents are given the chain up to, not including, a root.
	var chain []*x509.Certificate
	for _, c := range certs[1:] {
		if !selfSigned(c) {
			chain = append(chain, c)
		}
	}
	ca, err := pki.LoadCA(certs[0], key, chain)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	return ca, nil
}

func selfSigned(c *x509.Certificate) bool {
	return c.CheckSignatureFrom(c) == nil
}

func loadOrCreateLab(dir string, now time.Time) (*pki.CA, error) {
	certPath, keyPath := filepath.Join(dir, labCert), filepath.Join(dir, labKey)
	_, err := os.Stat(keyPath)
	switch {
	case err == nil:
		return loadFiles(certPath, keyPath)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w: %w", ErrConfig, err)
	}

	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: creating CA directory: %w", ErrConfig, err)
	}
	root, err := pki.NewRootCA("Blueprint lab root CA", pki.RootValidity, now)
	if err != nil {
		return nil, err
	}
	inter, err := root.NewIntermediate("Blueprint lab intermediate CA", pki.IntermediateValidity, now)
	if err != nil {
		return nil, err
	}
	rootKey, err := pki.EncodeKeyPEM(root.Signer)
	if err != nil {
		return nil, err
	}
	interKey, err := pki.EncodeKeyPEM(inter.Signer)
	if err != nil {
		return nil, err
	}
	// The intermediate key is written last: its presence marks a complete CA.
	for _, f := range []struct {
		name string
		data []byte
	}{
		{labRootCert, pki.EncodeCertsPEM(root.Cert)},
		{labRootKey, rootKey},
		{labCert, pki.EncodeCertsPEM(inter.Cert, root.Cert)},
		{labKey, interKey},
	} {
		if err = writeFileAtomic(filepath.Join(dir, f.name), f.data); err != nil {
			return nil, err
		}
	}
	return inter, nil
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
