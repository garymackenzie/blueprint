package ca

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func TestValidate(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		c  Config
		ok bool
	}{
		{Config{Mode: ModeOff}, true},
		{Config{Mode: ModeLab, Dir: "/x"}, true},
		{Config{Mode: ModeLab}, false},
		{Config{Mode: ModeManaged, CertFile: "c", KeyFile: "k"}, true},
		{Config{Mode: ModeExternal, CertFile: "c"}, false},
		{Config{Mode: ""}, true},
		{Config{Mode: "acme"}, false},
	} {
		if err := tt.c.Validate(); (err == nil) != tt.ok {
			t.Errorf("%+v: err = %v", tt.c, err)
		}
	}
}

func TestOff(t *testing.T) {
	t.Parallel()
	ca, err := Load(Config{Mode: ModeOff}, now)
	if err != nil || ca != nil {
		t.Fatalf("off = %v, %v", ca, err)
	}
	if _, err = Load(Config{Mode: "bogus"}, now); !errors.Is(err, ErrConfig) {
		t.Fatalf("bogus mode: %v", err)
	}
}

func TestLabCreatesOnceAndReloads(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ca")
	first, err := Load(Config{Mode: ModeLab, Dir: dir}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{labRootCert, labRootKey, labCert, labKey} {
		fi, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v, want 0600", name, fi.Mode().Perm())
		}
	}
	second, err := Load(Config{Mode: ModeLab, Dir: dir}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !first.Cert.Equal(second.Cert) {
		t.Fatal("restart generated a new CA; agents would stop trusting the hub")
	}
	if len(second.Chain) != 0 {
		t.Fatalf("root must not be in the presented chain: %d certs", len(second.Chain))
	}
	// Agents are given the root to pin, after a restart too.
	if first.Root == nil || second.Root == nil || !first.Root.Equal(second.Root) || second.Cert.CheckSignatureFrom(second.Root) != nil {
		t.Fatal("lab CA does not know its root")
	}
	// Certificates issued after a restart verify against the saved root.
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	id := &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "pi-1"}
	der, err := pki.NewCSR(key, id)
	if err != nil {
		t.Fatal(err)
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := second.IssueAgent(csr, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	rootPEM, err := os.ReadFile(filepath.Join(dir, labRootCert))
	if err != nil {
		t.Fatal(err)
	}
	roots, err := pki.ParseCertsPEM(rootPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(roots[0])
	chain := second.ChainFor(leaf)
	if _, _, err = pki.VerifyAgent(chain[0], chain[1:], pool, now); err != nil {
		t.Fatalf("issued cert doesn't verify against the lab root: %v", err)
	}
}

func writePEM(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestManagedAndExternalFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	enterpriseRoot, err := pki.NewRootCA("Enterprise root", pki.RootValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	issuing, err := enterpriseRoot.NewIntermediate("Enterprise issuing", pki.IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	// An enterprise issuing CA with path length 0 can't sign a further CA, so for
	// external mode the Blueprint intermediate is signed by the enterprise root.
	inter, err := enterpriseRoot.NewIntermediate("Blueprint intermediate", pki.IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	key, err := pki.EncodeKeyPEM(inter.Signer)
	if err != nil {
		t.Fatal(err)
	}
	certFile := writePEM(t, dir, "ca.pem", pki.EncodeCertsPEM(inter.Cert, enterpriseRoot.Cert))
	keyFile := writePEM(t, dir, "ca-key.pem", key)

	for _, mode := range []string{ModeManaged, ModeExternal} {
		ca, loadErr := Load(Config{Mode: mode, CertFile: certFile, KeyFile: keyFile}, now)
		if loadErr != nil {
			t.Fatalf("%s: %v", mode, loadErr)
		}
		if !ca.Cert.Equal(inter.Cert) || len(ca.Chain) != 0 {
			t.Fatalf("%s: wrong CA or root left in chain (%d)", mode, len(ca.Chain))
		}
	}

	// Intermediates above the Blueprint CA are kept in the chain.
	withMid := writePEM(t, dir, "mid.pem", pki.EncodeCertsPEM(inter.Cert, issuing.Cert, enterpriseRoot.Cert))
	ca, err := Load(Config{Mode: ModeExternal, CertFile: withMid, KeyFile: keyFile}, now)
	if err != nil || len(ca.Chain) != 1 || !ca.Chain[0].Equal(issuing.Cert) {
		t.Fatalf("chain = %v, %v", ca, err)
	}

	otherKey, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	otherPEM, err := pki.EncodeKeyPEM(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := inter.IssueServer([]string{"hub.example"}, leafKey.Public(), time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]Config{
		"wrong key":        {Mode: ModeManaged, CertFile: certFile, KeyFile: writePEM(t, dir, "other.pem", otherPEM)},
		"not a CA":         {Mode: ModeManaged, CertFile: writePEM(t, dir, "leaf.pem", pki.EncodeCertsPEM(leaf)), KeyFile: keyFile},
		"missing cert":     {Mode: ModeManaged, CertFile: filepath.Join(dir, "nope"), KeyFile: keyFile},
		"missing key":      {Mode: ModeManaged, CertFile: certFile, KeyFile: filepath.Join(dir, "nope")},
		"garbage cert":     {Mode: ModeManaged, CertFile: writePEM(t, dir, "g.pem", []byte("x")), KeyFile: keyFile},
		"cert in key file": {Mode: ModeManaged, CertFile: certFile, KeyFile: certFile},
	} {
		if _, loadErr := Load(c, now); !errors.Is(loadErr, ErrConfig) {
			t.Errorf("%s: err = %v", name, loadErr)
		}
	}
}

func TestLabUnusableDirectory(t *testing.T) {
	t.Parallel()
	file := writePEM(t, t.TempDir(), "file", []byte("x"))
	if _, err := Load(Config{Mode: ModeLab, Dir: filepath.Join(file, "ca")}, now); !errors.Is(err, ErrConfig) {
		t.Fatalf("err = %v", err)
	}
}

func TestExpiredCAIsRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := pki.NewRootCA("root", pki.RootValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := root.NewIntermediate("inter", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	key, err := pki.EncodeKeyPEM(inter.Signer)
	if err != nil {
		t.Fatal(err)
	}
	c := Config{Mode: ModeManaged, CertFile: writePEM(t, dir, "c.pem", pki.EncodeCertsPEM(inter.Cert)), KeyFile: writePEM(t, dir, "k.pem", key)}
	if _, err = Load(c, now); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for name, at := range map[string]time.Time{"expired": now.Add(2 * time.Hour), "not yet valid": now.Add(-time.Hour)} {
		if _, err = Load(c, at); !errors.Is(err, ErrExpired) || !errors.Is(err, ErrConfig) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestLabRenewsExpiredIntermediate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := Load(Config{Mode: ModeLab, Dir: dir}, now)
	if err != nil {
		t.Fatal(err)
	}
	later := first.Cert.NotAfter.Add(time.Hour)
	renewed, err := Load(Config{Mode: ModeLab, Dir: dir}, later)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Cert.Equal(first.Cert) || !later.Before(renewed.Cert.NotAfter) {
		t.Fatal("expired lab intermediate was not renewed")
	}
	if !bytes.Equal(renewed.Cert.RawIssuer, first.Cert.RawIssuer) || renewed.Cert.CheckSignatureFrom(first.Cert) == nil {
		t.Fatal("renewal must keep the same root and use a new key")
	}
	if renewed.Root == nil || !renewed.Root.Equal(first.Root) {
		t.Fatal("renewed intermediate must carry the same root (agents pin it)")
	}
	again, err := Load(Config{Mode: ModeLab, Dir: dir}, later)
	if err != nil || !again.Cert.Equal(renewed.Cert) {
		t.Fatalf("renewed CA not persisted: %v", err)
	}
}

func TestLabConcurrentStartsAgree(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const n = 6
	results := make(chan *x509.Certificate, n)
	errs := make(chan error, n)
	for range n {
		go func() {
			ca, err := Load(Config{Mode: ModeLab, Dir: dir}, now)
			if err != nil {
				errs <- err
				return
			}
			results <- ca.Cert
		}()
	}
	var first *x509.Certificate
	for range n {
		select {
		case err := <-errs:
			t.Fatal(err)
		case c := <-results:
			if first == nil {
				first = c
			} else if !c.Equal(first) {
				t.Fatal("concurrent starts created different CAs")
			}
		}
	}
}

func TestLabStaleLockIsCleared(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lock := filepath.Join(dir, lockFile)
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-lockStale - time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Config{Mode: ModeLab, Dir: dir}, now); err != nil {
		t.Fatalf("stale lock not cleared: %v", err)
	}
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock left behind: %v", err)
	}
}

// A legacy-style root (no CA extensions, so Go won't verify its self-signature)
// is still recognised as a root and never sent to agents.
func TestLegacyRootDroppedFromChain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inter, err := pki.NewRootCA("x", pki.RootValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	blueprint, err := inter.NewIntermediate("Blueprint", pki.IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	legacyKey, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Legacy root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, legacyKey.Public(), legacyKey)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.CheckSignatureFrom(legacy) == nil {
		t.Fatal("test root should not verify as a CA")
	}
	key, err := pki.EncodeKeyPEM(blueprint.Signer)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := Load(Config{
		Mode: ModeExternal, CertFile: writePEM(t, dir, "c.pem", pki.EncodeCertsPEM(blueprint.Cert, legacy)),
		KeyFile: writePEM(t, dir, "k.pem", key),
	}, now)
	if err != nil || len(ca.Chain) != 0 {
		t.Fatalf("legacy root kept in chain: %v, %v", ca, err)
	}
	if ca.Root != nil {
		t.Fatal("a root that didn't sign the CA must not be given to agents")
	}
	// The real root in the bundle is kept for agents to pin.
	ca, err = Load(Config{
		Mode: ModeExternal, CertFile: writePEM(t, dir, "c2.pem", pki.EncodeCertsPEM(blueprint.Cert, inter.Cert)),
		KeyFile: writePEM(t, dir, "k.pem", key),
	}, now)
	if err != nil || ca.Root == nil || !ca.Root.Equal(inter.Cert) {
		t.Fatalf("bundle root not kept: %v", err)
	}
}

func TestLabRenewalNeedsRootKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := Load(Config{Mode: ModeLab, Dir: dir}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(dir, labRootKey)); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(Config{Mode: ModeLab, Dir: dir}, first.Cert.NotAfter.Add(time.Hour)); !errors.Is(err, ErrConfig) {
		t.Fatalf("renewal without root key: %v", err)
	}
}

func TestLabDirectoryIsAFile(t *testing.T) {
	t.Parallel()
	file := writePEM(t, t.TempDir(), "notadir", []byte("x"))
	if _, err := Load(Config{Mode: ModeLab, Dir: file}, now); !errors.Is(err, ErrConfig) {
		t.Fatalf("err = %v", err)
	}
}

// A hub that finds the lock held waits for the other hub to finish, then loads
// the CA it created (deterministic, rather than relying on concurrent starts).
func TestLabWaitsForLockHolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	created, err := Load(Config{Mode: ModeLab, Dir: dir}, now)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, lockFile)
	if err = os.WriteFile(lock, nil, 0o600); err != nil { // another hub holds the lock
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.Remove(lock)
		close(released)
	}()
	start := time.Now()
	got, err := Load(Config{Mode: ModeLab, Dir: dir}, now)
	<-released
	if err != nil || !got.Cert.Equal(created.Cert) {
		t.Fatalf("after waiting: %v", err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("did not wait for the lock holder")
	}
}
