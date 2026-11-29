package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net"
	"net/url"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

var t0 = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

const (
	modeNode    = agentv1.AgentMode_AGENT_MODE_NODE
	modeCluster = agentv1.AgentMode_AGENT_MODE_CLUSTER
)

func nodeID() *agentv1.Identity {
	return &agentv1.Identity{Fleet: "retail", Site: "store-0042", Cluster: "edge-1", Node: "node-a"}
}

// testPKI returns a root and an intermediate CA.
func testPKI(t *testing.T) (*CA, *CA) {
	t.Helper()
	root, err := NewRootCA("Blueprint Test Root", RootValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := root.NewIntermediate("Blueprint Test Intermediate", IntermediateValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	return root, inter
}

func pool(cas ...*CA) *x509.CertPool {
	p := x509.NewCertPool()
	for _, c := range cas {
		p.AddCert(c.Cert)
	}
	return p
}

func issueFor(t *testing.T, ca *CA, id *agentv1.Identity) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	der, err := NewCSR(key, id)
	if err != nil {
		t.Fatal(err)
	}
	csr, _, _, err := ParseCSR(der)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.IssueAgent(csr, AgentValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func TestSPIFFERoundTrip(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		id   *agentv1.Identity
		want string
		mode agentv1.AgentMode
	}{
		{"node agent", nodeID(), "spiffe://blueprint/retail/store-0042/edge-1/node-a", modeNode},
		{"cluster agent", &agentv1.Identity{Fleet: "retail", Site: "store-0042", Cluster: "edge-1"}, "spiffe://blueprint/retail/store-0042/edge-1/_", modeCluster},
		{"day-0 node agent", &agentv1.Identity{Fleet: "retail", Site: "store-0042", Node: "node-a"}, "spiffe://blueprint/retail/store-0042/_/node-a", modeNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, err := SPIFFEID(tt.id)
			if err != nil || u.String() != tt.want {
				t.Fatalf("SPIFFEID = %v, %v; want %s", u, err, tt.want)
			}
			id, mode, err := ParseSPIFFEID(u)
			if err != nil || mode != tt.mode || id.String() != tt.id.String() {
				t.Fatalf("ParseSPIFFEID = %v %v %v", id, mode, err)
			}
		})
	}
	if _, err := SPIFFEID(&agentv1.Identity{Fleet: "f"}); !errors.Is(err, ErrInvalidSPIFFEID) {
		t.Fatalf("missing site: %v", err)
	}
	if _, err := SPIFFEID(nil); !errors.Is(err, ErrInvalidSPIFFEID) {
		t.Fatalf("nil identity: %v", err)
	}
}

func TestParseSPIFFEIDRejects(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://blueprint/a/b/c/d",
		"spiffe://example.org/a/b/c/d",
		"spiffe://blueprint/a/b/c",
		"spiffe://blueprint/a/b/c/d/e",
		"spiffe://blueprint/Retail/b/c/_",
		"spiffe://blueprint/a/b/_/_",
		"spiffe://user@blueprint/a/b/c/_",
		"spiffe://blueprint/a/b/c/_?x=1",
		"spiffe://blueprint/a/b/c/_#frag",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := ParseSPIFFEID(u); !errors.Is(err, ErrInvalidSPIFFEID) {
			t.Errorf("%s: err = %v, want ErrInvalidSPIFFEID", raw, err)
		}
	}
	if _, _, err := ParseSPIFFEID(nil); !errors.Is(err, ErrInvalidSPIFFEID) {
		t.Error("nil URL accepted")
	}
}

func TestParseCSR(t *testing.T) {
	t.Parallel()
	key, _ := NewKey()
	good, err := NewCSR(key, nodeID())
	if err != nil {
		t.Fatal(err)
	}
	csr, id, mode, err := ParseCSR(good)
	if err != nil || mode != modeNode || id.GetNode() != "node-a" || csr == nil {
		t.Fatalf("good CSR rejected: %v", err)
	}

	spiffe, _ := SPIFFEID(nodeID())
	other, _ := url.Parse("spiffe://blueprint/retail/store-0042/edge-1/node-b")
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	mk := func(k any, tmpl *x509.CertificateRequest) []byte {
		der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, k)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	tampered := append([]byte{}, good...)
	tampered[len(tampered)-5] ^= 0xff

	tests := map[string][]byte{
		"garbage":            []byte("not a csr"),
		"tampered signature": tampered,
		"RSA key":            mk(rsaKey, &x509.CertificateRequest{URIs: []*url.URL{spiffe}}),
		"P-384 key":          mk(p384, &x509.CertificateRequest{URIs: []*url.URL{spiffe}}),
		"extra DNS SAN":      mk(key, &x509.CertificateRequest{URIs: []*url.URL{spiffe}, DNSNames: []string{"evil.example"}}),
		"extra IP SAN":       mk(key, &x509.CertificateRequest{URIs: []*url.URL{spiffe}, IPAddresses: []net.IP{net.ParseIP("10.0.0.1")}}),
		"two URIs":           mk(key, &x509.CertificateRequest{URIs: []*url.URL{spiffe, other}}),
		"no URI":             mk(key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "x"}}),
		"foreign trust":      mk(key, &x509.CertificateRequest{URIs: []*url.URL{{Scheme: "spiffe", Host: "evil.org", Path: "/a/b/c/d"}}}),
	}
	for name, der := range tests {
		if _, _, _, err := ParseCSR(der); !errors.Is(err, ErrInvalidCSR) {
			t.Errorf("%s: err = %v, want ErrInvalidCSR", name, err)
		}
	}
	if _, err := NewCSR(key, &agentv1.Identity{}); err == nil {
		t.Error("NewCSR should reject an empty identity")
	}
}

func TestIssueAndVerifyAgent(t *testing.T) {
	t.Parallel()
	root, inter := testPKI(t)
	cert, _ := issueFor(t, inter, nodeID())

	if cert.NotAfter.Sub(t0) != AgentValidity || t0.Sub(cert.NotBefore) != ClockSkew {
		t.Fatalf("validity %s..%s", cert.NotBefore, cert.NotAfter)
	}
	if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || cert.IsCA {
		t.Fatal("agent certificate must be a client-auth-only leaf")
	}
	chain := inter.ChainFor(cert)
	if len(chain) != 2 {
		t.Fatalf("chain length %d, want leaf + intermediate", len(chain))
	}

	tests := []struct {
		name    string
		at      time.Time
		roots   *x509.CertPool
		wantErr bool
	}{
		{"valid now", t0, pool(root), false},
		{"tolerates 4m clock skew", t0.Add(-4 * time.Minute), pool(root), false},
		{"before skew window", t0.Add(-6 * time.Minute), pool(root), true},
		{"just before expiry", t0.Add(AgentValidity - time.Second), pool(root), false},
		{"expired", t0.Add(AgentValidity + time.Second), pool(root), true},
		{"untrusted root", t0, x509.NewCertPool(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			id, mode, err := VerifyAgent(cert, chain[1:], tt.roots, tt.at)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && (mode != modeNode || id.GetSite() != "store-0042") {
				t.Fatalf("identity %v mode %v", id, mode)
			}
			if err != nil && !errors.Is(err, ErrInvalidCert) {
				t.Fatalf("err = %v, want ErrInvalidCert", err)
			}
		})
	}
}

func TestVerifyAgentRejectsWrongCertificates(t *testing.T) {
	t.Parallel()
	root, inter := testPKI(t)
	otherRoot, otherInter := testPKI(t)

	foreign, _ := issueFor(t, otherInter, nodeID())
	if _, _, err := VerifyAgent(foreign, []*x509.Certificate{otherInter.Cert}, pool(root), t0); err == nil {
		t.Fatal("certificate from another CA accepted")
	}

	key, _ := NewKey()
	server, err := inter.IssueServer([]string{"hub.example.com"}, key.Public(), AgentValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, verr := VerifyAgent(server, []*x509.Certificate{inter.Cert}, pool(root), t0); verr == nil {
		t.Fatal("server certificate accepted as an agent certificate")
	}

	// A leaf signed directly with the right chain but a non-Blueprint URI.
	bad, err := inter.issue(&x509.Certificate{
		URIs:        []*url.URL{{Scheme: "spiffe", Host: "evil.org", Path: "/a/b/c/d"}},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:    x509.KeyUsageDigitalSignature,
	}, key.Public(), AgentValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, verr := VerifyAgent(bad, []*x509.Certificate{inter.Cert}, pool(root), t0); verr == nil {
		t.Fatal("foreign SPIFFE ID accepted")
	}

	// A leaf with an extra DNS SAN.
	extra, err := inter.issue(&x509.Certificate{
		URIs:        bad.URIs[:0:0],
		DNSNames:    []string{"x.example"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, key.Public(), AgentValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyAgent(extra, []*x509.Certificate{inter.Cert}, pool(root), t0); err == nil {
		t.Fatal("certificate without exactly one URI SAN accepted")
	}

	// The identity a cluster agent may claim: a cluster agent cert must still be valid.
	cl, _ := issueFor(t, inter, &agentv1.Identity{Fleet: "retail", Site: "s", Cluster: "c"})
	if _, mode, err := VerifyAgent(cl, []*x509.Certificate{inter.Cert}, pool(root), t0); err != nil || mode != modeCluster {
		t.Fatalf("cluster agent rejected: %v %v", mode, err)
	}
	_ = otherRoot
}

func TestIntermediateIsPathLengthZero(t *testing.T) {
	t.Parallel()
	root, inter := testPKI(t)
	sub, err := inter.NewIntermediate("rogue sub-CA", IntermediateValidity, t0)
	if err != nil {
		t.Fatal(err) // creation succeeds; verification must fail
	}
	leaf, _ := issueFor(t, sub, nodeID())
	if _, _, err := VerifyAgent(leaf, sub.ChainFor(leaf)[1:], pool(root), t0); err == nil {
		t.Fatal("intermediate must not be able to create working sub-CAs (path length 0)")
	}
}

func TestExpiryIsCappedByIssuer(t *testing.T) {
	t.Parallel()
	root, err := NewRootCA("short root", 48*time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := root.NewIntermediate("inter", IntermediateValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !inter.Cert.NotAfter.Equal(root.Cert.NotAfter) {
		t.Fatalf("intermediate outlives root: %s > %s", inter.Cert.NotAfter, root.Cert.NotAfter)
	}
	leaf, _ := issueFor(t, inter, nodeID())
	if leaf.NotAfter.After(inter.Cert.NotAfter) {
		t.Fatal("leaf outlives its issuer")
	}

	key, _ := NewKey()
	der, _ := NewCSR(key, nodeID())
	csr, _, _, _ := ParseCSR(der)
	if _, err := inter.IssueAgent(csr, AgentValidity, t0.Add(72*time.Hour)); !errors.Is(err, ErrInvalidCA) {
		t.Fatalf("issuing from an expired CA: err = %v, want ErrInvalidCA", err)
	}
}

func TestExternalEnterpriseCA(t *testing.T) {
	t.Parallel()
	// Enterprise root signs the Blueprint intermediate (the admin brings the
	// intermediate's certificate and key); agents chain up to the enterprise root.
	entRoot, err := NewRootCA("Corp Root", RootValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := NewKey()
	sn, _ := serial()
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: "Blueprint (Corp-signed)"},
		NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(IntermediateValidity),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, entRoot.Cert, &key.PublicKey, entRoot.Signer)
	if err != nil {
		t.Fatal(err)
	}
	bpCert, _ := x509.ParseCertificate(der)

	bp, err := LoadCA(bpCert, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := issueFor(t, bp, nodeID())
	if _, _, err := VerifyAgent(leaf, bp.ChainFor(leaf)[1:], pool(entRoot), t0); err != nil {
		t.Fatalf("agent under an enterprise-signed intermediate rejected: %v", err)
	}

	other, _ := NewKey()
	if _, err := LoadCA(bpCert, other, nil); !errors.Is(err, ErrInvalidCA) {
		t.Fatalf("mismatched key: err = %v", err)
	}
	if _, err := LoadCA(leaf, key, nil); !errors.Is(err, ErrInvalidCA) {
		t.Fatalf("leaf loaded as CA: err = %v", err)
	}
}

func TestIssueServer(t *testing.T) {
	t.Parallel()
	root, inter := testPKI(t)
	key, _ := NewKey()
	cert, err := inter.IssueServer([]string{"hub.example.com", "hub"}, key.Public(), 90*24*time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	p := x509.NewCertPool()
	p.AddCert(inter.Cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool(root), Intermediates: p, DNSName: "hub.example.com", CurrentTime: t0}); err != nil {
		t.Fatalf("server cert does not verify: %v", err)
	}
	if _, err := inter.IssueServer(nil, key.Public(), time.Hour, t0); !errors.Is(err, ErrInvalidCert) {
		t.Fatalf("no DNS names: %v", err)
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := inter.IssueServer([]string{"x"}, rsaKey.Public(), time.Hour, t0); !errors.Is(err, ErrInvalidCert) {
		t.Fatalf("RSA key: %v", err)
	}
}

func TestPEMRoundTripsAndErrors(t *testing.T) {
	t.Parallel()
	root, inter := testPKI(t)
	leaf, key := issueFor(t, inter, nodeID())

	certs, err := ParseCertsPEM(EncodeCertsPEM(leaf, inter.Cert, root.Cert))
	if err != nil || len(certs) != 3 || !certs[0].Equal(leaf) {
		t.Fatalf("cert round trip: %d %v", len(certs), err)
	}
	keyPEM, err := EncodeKeyPEM(key)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseKeyPEM(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := Fingerprint(key.Public())
	b, _ := Fingerprint(back.Public())
	if a != b || len(a) != 64 {
		t.Fatalf("fingerprints differ or wrong length: %s %s", a, b)
	}

	if _, err := ParseCertsPEM([]byte("nothing")); !errors.Is(err, ErrInvalidPEM) {
		t.Errorf("empty: %v", err)
	}
	if _, err := ParseCertsPEM(keyPEM); !errors.Is(err, ErrInvalidPEM) {
		t.Errorf("key as cert: %v", err)
	}
	if _, err := ParseKeyPEM([]byte("nothing")); !errors.Is(err, ErrInvalidPEM) {
		t.Errorf("no key: %v", err)
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsaPEM, _ := EncodeKeyPEM(rsaKey)
	if _, err := ParseKeyPEM(rsaPEM); !errors.Is(err, ErrInvalidPEM) {
		t.Errorf("RSA key accepted: %v", err)
	}
	if _, err := Fingerprint(struct{}{}); err == nil {
		t.Error("fingerprint of a non-key should fail")
	}
	corruptCert := []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")
	if _, err := ParseCertsPEM(corruptCert); !errors.Is(err, ErrInvalidPEM) {
		t.Errorf("corrupt cert: %v", err)
	}
	corruptKey := []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n")
	if _, err := ParseKeyPEM(corruptKey); !errors.Is(err, ErrInvalidPEM) {
		t.Errorf("corrupt key: %v", err)
	}
}

func TestIssueAgentRequiresOneURI(t *testing.T) {
	t.Parallel()
	_, inter := testPKI(t)
	key, _ := NewKey()
	if _, err := inter.IssueAgent(&x509.CertificateRequest{PublicKey: key.Public()}, AgentValidity, t0); !errors.Is(err, ErrInvalidCSR) {
		t.Fatalf("CSR without URI: %v", err)
	}
}

func TestLoadCARejectsUnencodableKeys(t *testing.T) {
	t.Parallel()
	_, inter := testPKI(t)
	broken := *inter.Cert
	broken.PublicKey = struct{}{}
	if _, err := LoadCA(&broken, inter.Signer, nil); !errors.Is(err, ErrInvalidCA) {
		t.Fatalf("unencodable cert key: %v", err)
	}
}

func TestRegistrationCSR(t *testing.T) {
	t.Parallel()
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := NewKey()
	fatal(err)
	der, err := NewRegistrationCSR(key)
	fatal(err)
	pub, err := ParseRegistrationCSR(der)
	fatal(err)
	a, err := Fingerprint(pub)
	fatal(err)
	b, err := Fingerprint(key.Public())
	fatal(err)
	if a != b {
		t.Fatal("registration CSR key does not match")
	}
	// An identity CSR is not a registration CSR, and vice versa.
	idCSR, err := NewCSR(key, nodeID())
	fatal(err)
	if _, err = ParseRegistrationCSR(idCSR); !errors.Is(err, ErrInvalidCSR) {
		t.Fatalf("identity CSR accepted as registration: %v", err)
	}
	if _, _, _, err = ParseCSR(der); !errors.Is(err, ErrInvalidCSR) {
		t.Fatalf("registration CSR accepted as identity CSR: %v", err)
	}
	tampered := append([]byte{}, der...)
	tampered[len(tampered)-5] ^= 0xff
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	fatal(err)
	rsaDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: RegistrationCN}}, rsaKey)
	fatal(err)
	wrongCN, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "x"}}, key)
	fatal(err)
	for name, bad := range map[string][]byte{"garbage": []byte("x"), "tampered": tampered, "rsa": rsaDER, "wrong CN": wrongCN} {
		if _, err := ParseRegistrationCSR(bad); !errors.Is(err, ErrInvalidCSR) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestRenewalSignature(t *testing.T) {
	t.Parallel()
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cur, err := NewKey()
	fatal(err)
	next, err := NewKey()
	fatal(err)
	csr, err := NewCSR(next, nodeID())
	fatal(err)
	sig, err := SignRenewal(cur, csr)
	fatal(err)
	curPKIX, err := x509.MarshalPKIXPublicKey(cur.Public())
	fatal(err)
	nextPKIX, err := x509.MarshalPKIXPublicKey(next.Public())
	fatal(err)
	if err = VerifyRenewal(curPKIX, csr, sig); err != nil {
		t.Fatalf("valid renewal: %v", err)
	}
	otherCSR, err := NewCSR(cur, nodeID())
	fatal(err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	fatal(err)
	rsaPKIX, err := x509.MarshalPKIXPublicKey(rsaKey.Public())
	fatal(err)
	// A plain ECDSA signature over the CSR (no renewal context) must not verify.
	digest := sha256.Sum256(csr)
	raw, err := ecdsa.SignASN1(rand.Reader, cur, digest[:])
	fatal(err)
	for name, tt := range map[string]struct{ pub, csr, sig []byte }{
		"signed by another key":   {nextPKIX, csr, sig},
		"signature for other CSR": {curPKIX, otherCSR, sig},
		"no context separator":    {curPKIX, csr, raw},
		"garbage recorded key":    {[]byte("x"), csr, sig},
		"non-ECDSA recorded key":  {rsaPKIX, csr, sig},
		"empty signature":         {curPKIX, csr, nil},
	} {
		if err := VerifyRenewal(tt.pub, tt.csr, tt.sig); !errors.Is(err, ErrInvalidCSR) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestChainWithRoot(t *testing.T) {
	t.Parallel()
	now := time.Now()
	root, err := NewRootCA("root", RootValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := root.NewIntermediate("inter", IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := inter.ChainWithRoot(inter.Cert); len(got) != 2 {
		t.Fatalf("without a known root: %d certificates", len(got))
	}
	inter.Root = root.Cert
	got := inter.ChainWithRoot(inter.Cert)
	if len(got) != 3 || !got[2].Equal(root.Cert) {
		t.Fatalf("with the root: %d certificates", len(got))
	}
	// A root CA issuing directly: the root appears once.
	root.Root = root.Cert
	if got = root.ChainWithRoot(root.Cert); len(got) != 1 {
		t.Fatalf("root issuing directly: %d certificates", len(got))
	}
}
