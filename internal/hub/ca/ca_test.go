package ca

import (
	"crypto/x509"
	"errors"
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
