// Package redfish is a minimal, read-only Redfish client for the node
// agent's BMC helper (ADR-0017): GETs only, JSON decoded into the caller's
// types, every response capped, redirects kept on the same host, no proxy,
// and TLS that either verifies a configured CA or pin, or accepts the BMC's
// self-signed certificate and reports its public-key fingerprint.
package redfish

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Defaults.
const (
	// MaxBody caps one response (a Dell BIOS attribute list is ~100 KiB).
	MaxBody = 4 << 20
	// DefaultTimeout bounds one request; BMCs take seconds.
	DefaultTimeout = 20 * time.Second
	// Root is the Redfish service root.
	Root = "/redfish/v1"
)

// Errors Get returns (wrapped).
var (
	ErrUnauthorized = errors.New("redfish: unauthorized")
	ErrNotFound     = errors.New("redfish: not found")
	ErrTLSVerify    = errors.New("redfish: BMC certificate not trusted")
	ErrTooLarge     = errors.New("redfish: response too large")
	ErrBadPath      = errors.New("redfish: path outside the service")
)

// StatusError is an unexpected HTTP status (5xx while the BMC is busy, say).
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("redfish: HTTP %d", e.Code) }

// Config configures a Client.
type Config struct {
	// Endpoint is the service's base URL, https://host[:port].
	Endpoint string
	// Username and Password, if set, are sent with HTTP Basic auth: no
	// session is left on the BMC if the caller dies.
	Username, Password string
	// RootCAs, if set, must verify the BMC's certificate chain (the
	// address is an IP, so names aren't checked). PinSHA256, if set, is the
	// hex SHA-256 of the certificate's SubjectPublicKeyInfo and must match.
	// With neither, any certificate is accepted and its fingerprint
	// recorded (SPKI): the caller allows that only on the Host Interface.
	RootCAs   *x509.CertPool
	PinSHA256 string
	// Timeout bounds one request (DefaultTimeout if zero).
	Timeout time.Duration
}

// Client does GETs against one Redfish service. Safe for concurrent use.
type Client struct {
	base *url.URL
	cfg  Config
	http *http.Client
	mu   sync.Mutex
	spki string
}

// New returns a Client for cfg.
func New(cfg Config) (*Client, error) {
	base, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || (base.Path != "" && base.Path != "/") {
		return nil, fmt.Errorf("redfish: endpoint %q must be https://host[:port]", cfg.Endpoint)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	c := &Client{base: base, cfg: cfg}
	tr := &http.Transport{
		Proxy:                 nil, // never through HTTPS_PROXY: the request carries the BMC password
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
		MaxIdleConns:          2,
		IdleConnTimeout:       30 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Verification is done by verify: BMC certificates are self-signed
			// and issued for names, not the link-local address we dial.
			InsecureSkipVerify: true, //nolint:gosec // verify checks the CA or pin, or records the fingerprint (ADR-0017)
			VerifyConnection:   c.verify,
		},
	}
	c.http = &http.Client{Transport: tr, Timeout: cfg.Timeout, CheckRedirect: c.checkRedirect}
	return c, nil
}

// SPKI is the hex SHA-256 of the BMC certificate's public key, as seen on
// the last connection ("" before the first).
func (c *Client) SPKI() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spki
}

// Close drops idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) verify(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return fmt.Errorf("%w: no certificate", ErrTLSVerify)
	}
	leaf := cs.PeerCertificates[0]
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	fp := hex.EncodeToString(sum[:])
	c.mu.Lock()
	c.spki = fp
	c.mu.Unlock()
	if c.cfg.PinSHA256 != "" && !strings.EqualFold(c.cfg.PinSHA256, fp) {
		return fmt.Errorf("%w: public key %s does not match the pin", ErrTLSVerify, fp)
	}
	if c.cfg.RootCAs != nil {
		inter := x509.NewCertPool()
		for _, ic := range cs.PeerCertificates[1:] {
			inter.AddCert(ic)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: c.cfg.RootCAs, Intermediates: inter}); err != nil {
			return fmt.Errorf("%w: %w", ErrTLSVerify, err)
		}
	}
	return nil
}

func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 {
		return errors.New("redfish: too many redirects")
	}
	if req.URL.Scheme != c.base.Scheme || req.URL.Host != c.base.Host {
		return fmt.Errorf("%w: redirect to %s", ErrBadPath, req.URL.Redacted())
	}
	return nil
}

// Get fetches ref, a service path such as an "@odata.id" value
// ("/redfish/v1/Systems/1", with an optional query), and decodes the JSON
// response into v.
func (c *Client) Get(ctx context.Context, ref string, v any) error {
	u, err := c.resolve(ref)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return fmt.Errorf("redfish: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	if c.cfg.Username != "" {
		req.SetBasicAuth(c.cfg.Username, c.cfg.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("redfish: GET %s: %w", ref, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: GET %s: HTTP %d", ErrUnauthorized, ref, resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: GET %s", ErrNotFound, ref)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("GET %s: %w", ref, &StatusError{Code: resp.StatusCode})
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody+1))
	if err != nil {
		return fmt.Errorf("redfish: GET %s: reading: %w", ref, err)
	}
	if len(body) > MaxBody {
		return fmt.Errorf("%w: GET %s: over %d bytes", ErrTooLarge, ref, MaxBody)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("redfish: GET %s: decoding: %w", ref, err)
	}
	return nil
}

// resolve turns a service path into a URL on the endpoint, refusing
// anything that would leave it (absolute URLs, "..", other prefixes): the
// paths come from the BMC's own responses.
func (c *Client) resolve(ref string) (string, error) {
	p, q, _ := strings.Cut(ref, "?")
	if (p != Root && !strings.HasPrefix(p, Root+"/")) || strings.Contains(p, "..") || strings.ContainsAny(p, "\\#") {
		return "", fmt.Errorf("%w: %q", ErrBadPath, ref)
	}
	u := *c.base
	u.Path = p
	u.RawQuery = q
	return u.String(), nil
}
