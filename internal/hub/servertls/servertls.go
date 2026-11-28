// Package servertls builds the TLS configuration for the hub's own (server)
// certificate, in one of the ADR-0008 modes:
//
//   - off: plain HTTP (dev stack, or TLS terminated by an ingress).
//   - blueprint: the hub issues its own server certificate from the Blueprint
//     CA and renews it well before expiry. Agents trust the Blueprint root.
//   - letsencrypt: public certificates via ACME (TLS-ALPN-01 on the HTTPS
//     port, so the hub must be reachable on 443 at its DNS names). For labs
//     with a public DNS name: agents trust the system roots.
//   - provided: a certificate and key from files (for example from
//     cert-manager), re-read when they change.
package servertls

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/garymackenzie/blueprint/internal/pki"
)

// Modes.
const (
	ModeOff         = "off"
	ModeBlueprint   = "blueprint"
	ModeLetsEncrypt = "letsencrypt"
	ModeProvided    = "provided"
)

// ErrConfig is returned for unusable TLS configuration or material.
var ErrConfig = errors.New("TLS configuration")

// Server certificates issued by the Blueprint CA last serverValidity and are
// replaced once less than a third of that remains.
const serverValidity = 30 * 24 * time.Hour

// Config selects and locates the server certificate.
type Config struct {
	// Mode is off (or empty), blueprint, letsencrypt or provided.
	Mode string
	// Hostnames the certificate covers (blueprint, letsencrypt).
	Hostnames []string
	// CacheDir keeps ACME account and certificates (letsencrypt).
	CacheDir string
	// Email is the ACME contact (letsencrypt, optional).
	Email string
	// CertFile and KeyFile are PEM files (provided).
	CertFile, KeyFile string
}

// Validate checks the configuration without touching the filesystem.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeOff, "":
	case ModeBlueprint, ModeLetsEncrypt:
		if len(c.Hostnames) == 0 {
			return fmt.Errorf("%w: %s mode needs at least one hostname", ErrConfig, c.Mode)
		}
		if c.Mode == ModeLetsEncrypt && c.CacheDir == "" {
			return fmt.Errorf("%w: letsencrypt mode needs a cache directory", ErrConfig)
		}
	case ModeProvided:
		if c.CertFile == "" || c.KeyFile == "" {
			return fmt.Errorf("%w: provided mode needs a certificate file and key file", ErrConfig)
		}
	default:
		return fmt.Errorf("%w: unknown TLS mode %q (want off, blueprint, letsencrypt or provided)", ErrConfig, c.Mode)
	}
	return nil
}

// Build returns the server TLS configuration, or nil when the mode is off.
// ca is required for blueprint mode. now is the clock (time.Now in production).
func Build(c Config, ca *pki.CA, now func() time.Time, log *slog.Logger) (*tls.Config, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	var get func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	var nextProtos []string
	switch c.Mode {
	case ModeBlueprint:
		if ca == nil {
			return nil, fmt.Errorf("%w: blueprint TLS mode needs the agent CA (set a CA mode)", ErrConfig)
		}
		s := &selfIssued{ca: ca, hosts: c.Hostnames, now: now, log: log}
		if _, err := s.get(nil); err != nil {
			return nil, err
		}
		get = s.get
	case ModeLetsEncrypt:
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(c.Hostnames...),
			Cache:      autocert.DirCache(c.CacheDir),
			Email:      c.Email,
		}
		get = m.GetCertificate
		nextProtos = []string{"acme-tls/1"}
	case ModeProvided:
		f := &fileCert{certFile: c.CertFile, keyFile: c.KeyFile, now: now, log: log}
		if _, err := f.get(nil); err != nil {
			return nil, err
		}
		get = f.get
	default:
		return nil, nil //nolint:nilnil // off: no TLS, by design
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: get,
		NextProtos:     append([]string{"h2", "http/1.1"}, nextProtos...),
	}, nil
}

// selfIssued issues and renews a server certificate from the Blueprint CA.
type selfIssued struct {
	ca    *pki.CA
	hosts []string
	now   func() time.Time

	mu      sync.Mutex
	cert    *tls.Certificate
	renewAt time.Time
	log     *slog.Logger
}

func (s *selfIssued) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.cert != nil && now.Before(s.renewAt) {
		return s.cert, nil
	}
	key, err := pki.NewKey()
	if err != nil {
		return nil, err
	}
	leaf, err := s.ca.IssueServer(s.hosts, key.Public(), serverValidity, now)
	if err != nil {
		return nil, fmt.Errorf("issuing hub server certificate: %w", err)
	}
	chain := s.ca.ChainFor(leaf)
	c := &tls.Certificate{PrivateKey: key, Leaf: leaf}
	for _, crt := range chain {
		c.Certificate = append(c.Certificate, crt.Raw)
	}
	// Renew after two thirds of the lifetime actually issued (the CA caps it
	// at its own expiry), and never more often than every minute.
	life := leaf.NotAfter.Sub(leaf.NotBefore)
	s.cert, s.renewAt = c, leaf.NotBefore.Add(life*2/3)
	if minNext := now.Add(time.Minute); s.renewAt.Before(minNext) {
		s.renewAt = minNext
	}
	if life < serverValidity && s.log != nil {
		s.log.Warn("agent CA expires soon: hub server certificate is short-lived; rotate the intermediate",
			"ca_not_after", s.ca.Cert.NotAfter)
	}
	return c, nil
}

// fileCert serves a certificate from files and re-reads them when they
// change (checked at most once a minute), so cert-manager rotation needs no
// restart. A bad new pair is logged and the previous one kept.
type fileCert struct {
	certFile, keyFile string
	now               func() time.Time
	log               *slog.Logger

	mu        sync.Mutex
	cert      *tls.Certificate
	raw       []byte
	checkedAt time.Time
}

func (f *fileCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if f.cert != nil && now.Sub(f.checkedAt) < time.Minute {
		return f.cert, nil
	}
	f.checkedAt = now
	certPEM, err := os.ReadFile(f.certFile)
	if err == nil {
		var keyPEM []byte
		if keyPEM, err = os.ReadFile(f.keyFile); err == nil {
			raw := append(append([]byte{}, certPEM...), keyPEM...)
			if f.cert != nil && bytes.Equal(raw, f.raw) {
				return f.cert, nil
			}
			var c tls.Certificate
			if c, err = tls.X509KeyPair(certPEM, keyPEM); err == nil {
				f.cert, f.raw = &c, raw
				return f.cert, nil
			}
		}
	}
	if f.cert == nil {
		return nil, fmt.Errorf("%w: loading %s and %s: %w", ErrConfig, f.certFile, f.keyFile, err)
	}
	if f.log != nil {
		f.log.Warn("could not reload hub certificate; keeping the previous one", "err", err)
	}
	return f.cert, nil
}
