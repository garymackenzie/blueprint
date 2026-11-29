package pki

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Defaults from ADR-0008.
const (
	RootValidity         = 10 * 365 * 24 * time.Hour
	IntermediateValidity = 365 * 24 * time.Hour
	AgentValidity        = 7 * 24 * time.Hour
	// ClockSkew is how far NotBefore is backdated.
	ClockSkew = 5 * time.Minute
)

// Sentinel errors.
var (
	ErrInvalidCSR  = errors.New("invalid certificate request")
	ErrInvalidCert = errors.New("invalid certificate")
	ErrInvalidCA   = errors.New("invalid CA")
	ErrInvalidPEM  = errors.New("invalid PEM")
)

// NewKey generates an ECDSA P-256 private key.
func NewKey() (*ecdsa.PrivateKey, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating key: %w", err)
	}
	return k, nil
}

// Fingerprint is the hex SHA-256 of a public key's SubjectPublicKeyInfo. The hub
// records it to recognise an agent's key during offline recovery.
func Fingerprint(pub crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("encoding public key: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func requireP256(pub crypto.PublicKey) error {
	k, ok := pub.(*ecdsa.PublicKey)
	if !ok || k.Curve != elliptic.P256() {
		return errors.New("key must be ECDSA P-256")
	}
	return nil
}

// NewCSR builds a certificate request for id signed by key. The only SAN is the
// identity's SPIFFE ID.
func NewCSR(key crypto.Signer, id *agentv1.Identity) ([]byte, error) {
	u, err := SPIFFEID(id)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: u.String()},
		URIs:               []*url.URL{u},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, key)
	if err != nil {
		return nil, fmt.Errorf("creating CSR: %w", err)
	}
	return der, nil
}

// ParseCSR parses and checks a CSR from an agent: valid self-signature, P-256
// key, exactly one Blueprint SPIFFE URI SAN and no other SANs. It returns the
// request, the identity it asks for and the inferred agent mode.
func ParseCSR(der []byte) (*x509.CertificateRequest, *agentv1.Identity, agentv1.AgentMode, error) {
	none := agentv1.AgentMode_AGENT_MODE_UNSPECIFIED
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, nil, none, fmt.Errorf("%w: %w", ErrInvalidCSR, err)
	}
	if sigErr := csr.CheckSignature(); sigErr != nil {
		return nil, nil, none, fmt.Errorf("%w: bad signature: %w", ErrInvalidCSR, sigErr)
	}
	if keyErr := requireP256(csr.PublicKey); keyErr != nil {
		return nil, nil, none, fmt.Errorf("%w: %w", ErrInvalidCSR, keyErr)
	}
	if len(csr.DNSNames)+len(csr.IPAddresses)+len(csr.EmailAddresses) > 0 || len(csr.URIs) != 1 {
		return nil, nil, none, fmt.Errorf("%w: must contain exactly one URI SAN and nothing else", ErrInvalidCSR)
	}
	id, mode, err := ParseSPIFFEID(csr.URIs[0])
	if err != nil {
		return nil, nil, none, fmt.Errorf("%w: %w", ErrInvalidCSR, err)
	}
	return csr, id, mode, nil
}

// CA is a certificate authority: its certificate, a signer for its key, and the
// chain above it up to (excluding) the root.
type CA struct {
	Cert   *x509.Certificate
	Signer crypto.Signer
	// Chain holds certificates between Cert and the root, nearest first. Empty
	// for a root, or for an intermediate signed directly by the root.
	Chain []*x509.Certificate
	// Root is the self-signed root above Chain, when known. Agents are given
	// it at registration and pin it (it outlives intermediate rotation).
	Root *x509.Certificate
}

func serial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generating serial: %w", err)
	}
	return n, nil
}

// NewRootCA creates a self-signed root CA with a fresh P-256 key.
func NewRootCA(name string, validity time.Duration, now time.Time) (*CA, error) {
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: name, Organization: []string{"Blueprint"}},
		NotBefore:             now.Add(-ClockSkew),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("creating root: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parsing root: %w", err)
	}
	return &CA{Cert: cert, Signer: key}, nil
}

// NewIntermediate creates an intermediate CA signed by ca, constrained to sign
// only leaf certificates (path length 0). It never outlives ca.
func (ca *CA) NewIntermediate(name string, validity time.Duration, now time.Time) (*CA, error) {
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: name, Organization: []string{"Blueprint"}},
		NotBefore:             now.Add(-ClockSkew),
		NotAfter:              ca.capExpiry(now.Add(validity)),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Signer)
	if err != nil {
		return nil, fmt.Errorf("creating intermediate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parsing intermediate: %w", err)
	}
	chain := []*x509.Certificate{}
	if !IsSelfIssued(ca.Cert) {
		chain = append(chain, ca.Cert)
		chain = append(chain, ca.Chain...)
	}
	return &CA{Cert: cert, Signer: key, Chain: chain}, nil
}

// IsSelfIssued reports whether c names itself as issuer, i.e. is a root. It
// compares names rather than verifying the signature, so legacy roots (SHA-1
// signatures, missing extensions) that Go refuses to verify are still
// recognised and kept out of chains sent to agents.
func IsSelfIssued(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject)
}

func (ca *CA) capExpiry(t time.Time) time.Time {
	if t.After(ca.Cert.NotAfter) {
		return ca.Cert.NotAfter
	}
	return t
}

// IssueAgent signs an agent certificate for a CSR already checked by ParseCSR.
// The certificate is for client authentication only and carries the CSR's
// SPIFFE ID as its only SAN.
func (ca *CA) IssueAgent(csr *x509.CertificateRequest, validity time.Duration, now time.Time) (*x509.Certificate, error) {
	if len(csr.URIs) != 1 {
		return nil, fmt.Errorf("%w: expected one URI SAN", ErrInvalidCSR)
	}
	return ca.issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: csr.URIs[0].String()},
		URIs:        csr.URIs,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, csr.PublicKey, validity, now)
}

// IssueServer signs a TLS server certificate for the hub (ADR-0008 "blueprint"
// mode). names may be DNS names or IP addresses.
func (ca *CA) IssueServer(names []string, pub crypto.PublicKey, validity time.Duration, now time.Time) (*x509.Certificate, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: server certificate needs at least one DNS name or IP address", ErrInvalidCert)
	}
	// IP addresses go in the IP SAN (labs often reach the hub by address).
	var dnsNames []string
	var ips []net.IP
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			ips = append(ips, ip)
		} else {
			dnsNames = append(dnsNames, n)
		}
	}
	return ca.issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: names[0]},
		DNSNames:    dnsNames,
		IPAddresses: ips,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, pub, validity, now)
}

func (ca *CA) issue(tmpl *x509.Certificate, pub crypto.PublicKey, validity time.Duration, now time.Time) (*x509.Certificate, error) {
	if err := requireP256(pub); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCert, err)
	}
	if now.After(ca.Cert.NotAfter) {
		return nil, fmt.Errorf("%w: CA %q expired at %s", ErrInvalidCA, ca.Cert.Subject.CommonName, ca.Cert.NotAfter)
	}
	sn, err := serial()
	if err != nil {
		return nil, err
	}
	tmpl.SerialNumber = sn
	tmpl.NotBefore = now.Add(-ClockSkew)
	tmpl.NotAfter = ca.capExpiry(now.Add(validity))
	tmpl.BasicConstraintsValid = true
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.Signer)
	if err != nil {
		return nil, fmt.Errorf("signing certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate: %w", err)
	}
	return cert, nil
}

// ChainFor returns the certificates an agent should present with leaf: the
// leaf, the issuing CA and any CAs above it, excluding the root.
func (ca *CA) ChainFor(leaf *x509.Certificate) []*x509.Certificate {
	out := []*x509.Certificate{leaf}
	if !IsSelfIssued(ca.Cert) {
		out = append(out, ca.Cert)
	}
	return append(out, ca.Chain...)
}

// ChainWithRoot is ChainFor plus the root, when known: what the hub gives an
// agent at registration and renewal, so the agent can verify the whole path
// and pin the root (ADR-0008).
func (ca *CA) ChainWithRoot(leaf *x509.Certificate) []*x509.Certificate {
	out := ca.ChainFor(leaf)
	if ca.Root != nil && !ca.Root.Equal(out[len(out)-1]) {
		out = append(out, ca.Root)
	}
	return out
}

// LoadCA builds a CA from an existing certificate and signer, e.g. an
// intermediate signed by an enterprise CA ("external" mode). It checks the
// certificate is a CA that can sign certificates and that signer matches it.
func LoadCA(cert *x509.Certificate, signer crypto.Signer, chain []*x509.Certificate) (*CA, error) {
	if !cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("%w: certificate %q is not a signing CA", ErrInvalidCA, cert.Subject.CommonName)
	}
	want, err := Fingerprint(cert.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCA, err)
	}
	got, err := Fingerprint(signer.Public())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCA, err)
	}
	if want != got {
		return nil, fmt.Errorf("%w: key does not match certificate %q", ErrInvalidCA, cert.Subject.CommonName)
	}
	return &CA{Cert: cert, Signer: signer, Chain: chain}, nil
}

// VerifyAgent verifies an agent certificate chain against roots at time now and
// returns its identity and mode. intermediates are the certificates the agent
// presented after its leaf.
func VerifyAgent(leaf *x509.Certificate, intermediates []*x509.Certificate, roots *x509.CertPool, now time.Time) (*agentv1.Identity, agentv1.AgentMode, error) {
	none := agentv1.AgentMode_AGENT_MODE_UNSPECIFIED
	pool := x509.NewCertPool()
	for _, c := range intermediates {
		pool.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: pool,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrInvalidCert, err)
	}
	if len(leaf.URIs) != 1 || len(leaf.DNSNames)+len(leaf.IPAddresses)+len(leaf.EmailAddresses) > 0 {
		return nil, none, fmt.Errorf("%w: agent certificate must have exactly one URI SAN", ErrInvalidCert)
	}
	id, mode, err := ParseSPIFFEID(leaf.URIs[0])
	if err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrInvalidCert, err)
	}
	if err := protocol.ValidateIdentity(id, mode); err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrInvalidCert, err)
	}
	return id, mode, nil
}

// EncodeCertsPEM encodes certificates as concatenated PEM blocks.
func EncodeCertsPEM(certs ...*x509.Certificate) []byte {
	var b bytes.Buffer
	for _, c := range certs {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}) // writing to a bytes.Buffer cannot fail
	}
	return b.Bytes()
}

// ParseCertsPEM decodes one or more PEM certificates.
func ParseCertsPEM(data []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%w: unexpected block %q", ErrInvalidPEM, block.Type)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidPEM, err)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no certificates found", ErrInvalidPEM)
	}
	return out, nil
}

// EncodeKeyPEM encodes a private key as PKCS#8 PEM.
func EncodeKeyPEM(key crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encoding key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParseKeyPEM decodes a PKCS#8 PEM private key; it must be ECDSA P-256.
func ParseKeyPEM(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%w: expected a PKCS#8 PRIVATE KEY block", ErrInvalidPEM)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPEM, err)
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%w: key cannot sign", ErrInvalidPEM)
	}
	if err := requireP256(s.Public()); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPEM, err)
	}
	return s, nil
}

// RegistrationCN is the subject of a registration CSR: a proof of key
// possession sent before the machine has an identity (ADR-0008).
const RegistrationCN = "blueprint-registration"

// NewRegistrationCSR builds a CSR with no SANs whose only purpose is to prove
// the registering machine holds key.
func NewRegistrationCSR(key crypto.Signer) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: RegistrationCN},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, key)
	if err != nil {
		return nil, fmt.Errorf("creating registration CSR: %w", err)
	}
	return der, nil
}

// ParseRegistrationCSR checks a registration CSR (valid self-signature, P-256
// key, the registration subject, no SANs) and returns its public key.
func ParseRegistrationCSR(der []byte) (crypto.PublicKey, error) {
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCSR, err)
	}
	if sigErr := csr.CheckSignature(); sigErr != nil {
		return nil, fmt.Errorf("%w: bad signature: %w", ErrInvalidCSR, sigErr)
	}
	if keyErr := requireP256(csr.PublicKey); keyErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCSR, keyErr)
	}
	if csr.Subject.CommonName != RegistrationCN || len(csr.URIs)+len(csr.DNSNames)+len(csr.IPAddresses)+len(csr.EmailAddresses) > 0 {
		return nil, fmt.Errorf("%w: not a registration request", ErrInvalidCSR)
	}
	return csr.PublicKey, nil
}

// renewalContext separates renewal signatures from any other use of the key.
const renewalContext = "blueprint-renewal-v1\x00"

func renewalDigest(csrDER []byte) []byte {
	h := sha256.New()
	h.Write([]byte(renewalContext))
	h.Write(csrDER)
	return h.Sum(nil)
}

// SignRenewal signs a renewal CSR (for a new key) with the agent's current
// key, proving the request comes from the holder of the identity (ADR-0008).
func SignRenewal(current crypto.Signer, newCSR []byte) ([]byte, error) {
	sig, err := current.Sign(rand.Reader, renewalDigest(newCSR), crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("signing renewal: %w", err)
	}
	return sig, nil
}

// VerifyRenewal checks a SignRenewal signature against the agent's current
// public key (PKIX DER, as recorded at issue).
func VerifyRenewal(currentPKIX, newCSR, sig []byte) error {
	pub, err := x509.ParsePKIXPublicKey(currentPKIX)
	if err != nil {
		return fmt.Errorf("%w: recorded key: %w", ErrInvalidCSR, err)
	}
	ec, ok := pub.(*ecdsa.PublicKey)
	if !ok || !ecdsa.VerifyASN1(ec, renewalDigest(newCSR), sig) {
		return fmt.Errorf("%w: renewal signature does not match the agent's current key", ErrInvalidCSR)
	}
	return nil
}
