package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Relay serving certificates (ADR-0019 §3). Agent certificates are for
// client authentication only, so a trusted relay serves its LAN TLS with a
// short-lived self-signed certificate that carries an endorsement: the
// relay's agent certificate chain and a signature, by the relay's agent
// key, over the serving key and its expiry. A node agent accepts the relay
// only if the endorsement verifies to its own Blueprint CA and names a
// cluster agent of its fleet and site.

// RelayServerName is the TLS server name of a relay's serving certificate.
const RelayServerName = "bp-relay"

// OIDRelayEndorsement marks the endorsement extension. It sits under the
// documentation enterprise number (RFC 5612): the extension is private to
// Blueprint and is only ever read by Blueprint agents.
var OIDRelayEndorsement = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 32473, 22, 1}

const endorsementContext = "blueprint relay endorsement v1\x00"

// ErrNotEndorsed is returned for a relay serving certificate whose
// endorsement is missing or doesn't verify.
var ErrNotEndorsed = errors.New("relay certificate is not endorsed by a cluster agent of this site")

type endorsement struct {
	Chain [][]byte // the relay's agent certificate first
	Sig   []byte
}

func endorsementDigest(spki []byte, notAfter time.Time) []byte {
	h := sha256.New()
	h.Write([]byte(endorsementContext))
	h.Write(spki)
	var t [8]byte
	binary.BigEndian.PutUint64(t[:], uint64(notAfter.Unix())) //nolint:gosec // times after 1970
	h.Write(t[:])
	return h.Sum(nil)
}

// NewRelayServingCert makes a relay's serving certificate, valid for at
// most validity and never beyond the relay's own agent certificate,
// endorsed by agentKey (whose certificate chain is agentChain).
func NewRelayServingCert(agentKey crypto.Signer, agentChain []*x509.Certificate, validity time.Duration, now time.Time) (tls.Certificate, error) {
	if len(agentChain) == 0 {
		return tls.Certificate{}, errors.New("relay serving certificate: no agent certificate")
	}
	key, err := NewKey()
	if err != nil {
		return tls.Certificate{}, err
	}
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return tls.Certificate{}, err
	}
	notAfter := now.Add(validity)
	if leafEnd := agentChain[0].NotAfter; leafEnd.Before(notAfter) {
		notAfter = leafEnd
	}
	notAfter = notAfter.Truncate(time.Second)
	sig, err := agentKey.Sign(rand.Reader, endorsementDigest(spki, notAfter), crypto.SHA256)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("endorsing the relay certificate: %w", err)
	}
	e := endorsement{Sig: sig}
	for _, c := range agentChain {
		e.Chain = append(e.Chain, c.Raw)
	}
	ext, err := asn1.Marshal(e)
	if err != nil {
		return tls.Certificate{}, err
	}
	sn, err := serial()
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: RelayServerName}, DNSNames: []string{RelayServerName},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		ExtraExtensions: []pkix.Extension{{Id: OIDRelayEndorsement, Value: ext}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("creating the relay certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

// VerifyRelayServingCert checks a relay's serving certificate at now: it
// is within its validity, and its endorsement chain verifies to anchors,
// names a cluster agent, and signed this certificate's key and expiry. It
// returns the relay's identity.
func VerifyRelayServingCert(cert *x509.Certificate, anchors *x509.CertPool, now time.Time) (*agentv1.Identity, error) {
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, fmt.Errorf("%w: certificate not valid now", ErrNotEndorsed)
	}
	var raw []byte
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(OIDRelayEndorsement) {
			raw = ext.Value
		}
	}
	var e endorsement
	if rest, err := asn1.Unmarshal(raw, &e); err != nil || len(rest) > 0 || len(e.Chain) == 0 {
		return nil, fmt.Errorf("%w: no endorsement", ErrNotEndorsed)
	}
	chain := make([]*x509.Certificate, 0, len(e.Chain))
	for _, der := range e.Chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotEndorsed, err)
		}
		chain = append(chain, c)
	}
	id, mode, err := VerifyAgent(chain[0], chain[1:], anchors, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotEndorsed, err)
	}
	if mode != agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return nil, fmt.Errorf("%w: endorsed by a %v agent", ErrNotEndorsed, mode)
	}
	pub, ok := chain[0].PublicKey.(*ecdsa.PublicKey)
	if !ok || !ecdsa.VerifyASN1(pub, endorsementDigest(cert.RawSubjectPublicKeyInfo, cert.NotAfter), e.Sig) {
		return nil, fmt.Errorf("%w: bad endorsement signature", ErrNotEndorsed)
	}
	return id, nil
}

// Anchors returns the CA certificates in an agent's chain to verify other
// agents' certificates against: its intermediates, as the gateway anchors
// at the Blueprint intermediate (ADR-0009); the root only if the chain has
// no intermediate.
func Anchors(chain []*x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	added := 0
	for _, c := range chain[min(1, len(chain)):] {
		if !IsSelfIssued(c) {
			pool.AddCert(c)
			added++
		}
	}
	if added == 0 && len(chain) > 1 {
		pool.AddCert(chain[len(chain)-1])
	}
	return pool
}
