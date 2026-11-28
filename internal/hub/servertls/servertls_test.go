package servertls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/pki"
)

var start = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func testCA(t *testing.T) (*pki.CA, *x509.CertPool) {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, start)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := root.NewIntermediate("inter", pki.IntermediateValidity, start)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root.Cert)
	return inter, pool
}

// handshake runs a real TLS handshake against cfg and returns the leaf the
// client saw, verified against roots for serverName at time at.
func handshake(t *testing.T, cfg *tls.Config, roots *x509.CertPool, serverName string, at time.Time) (*x509.Certificate, error) {
	t.Helper()
	cliConn, srvConn := net.Pipe()
	defer func() { _ = cliConn.Close(); _ = srvConn.Close() }()
	srv := tls.Server(srvConn, cfg)
	errc := make(chan error, 1)
	ctx := t.Context()
	go func() { errc <- srv.HandshakeContext(ctx) }()
	cli := tls.Client(cliConn, &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12, Time: func() time.Time { return at }})
	err := cli.HandshakeContext(ctx)
	if err != nil {
		_ = srvConn.Close()
		if srvErr := <-errc; srvErr == nil {
			t.Log("server handshake succeeded although the client refused")
		}
		return nil, err
	}
	if srvErr := <-errc; srvErr != nil {
		return nil, srvErr
	}
	return cli.ConnectionState().PeerCertificates[0], nil
}

func TestValidate(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		c  Config
		ok bool
	}{
		{Config{}, true},
		{Config{Mode: ModeOff}, true},
		{Config{Mode: ModeBlueprint, Hostnames: []string{"hub"}}, true},
		{Config{Mode: ModeBlueprint}, false},
		{Config{Mode: ModeLetsEncrypt, Hostnames: []string{"hub.example.com"}, CacheDir: "/x"}, true},
		{Config{Mode: ModeLetsEncrypt, Hostnames: []string{"hub.example.com"}}, false},
		{Config{Mode: ModeProvided, CertFile: "c", KeyFile: "k"}, true},
		{Config{Mode: ModeProvided, CertFile: "c"}, false},
		{Config{Mode: "acme"}, false},
	} {
		if err := tt.c.Validate(); (err == nil) != tt.ok {
			t.Errorf("%+v: err = %v", tt.c, err)
		}
	}
	if cfg, err := Build(Config{}, nil, time.Now, nil); cfg != nil || err != nil {
		t.Fatalf("off: %v, %v", cfg, err)
	}
	if _, err := Build(Config{Mode: "acme"}, nil, time.Now, nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("bad mode: %v", err)
	}
}

func TestBlueprintModeIssuesAndRenews(t *testing.T) {
	t.Parallel()
	ca, roots := testCA(t)
	clock := start
	cfg, err := Build(Config{Mode: ModeBlueprint, Hostnames: []string{"hub.lab", "10.0.0.5"}}, ca, func() time.Time { return clock }, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := handshake(t, cfg, roots, "hub.lab", clock)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if _, err = handshake(t, cfg, roots, "10.0.0.5", clock); err != nil {
		t.Fatalf("IP SAN: %v", err)
	}
	if _, err = handshake(t, cfg, roots, "other.lab", clock); err == nil {
		t.Fatal("certificate accepted for a name it doesn't cover")
	}
	// Before the renewal point the same certificate is served; after it, a new one.
	clock = start.Add(serverValidity / 2)
	same, err := handshake(t, cfg, roots, "hub.lab", clock)
	if err != nil || !same.Equal(first) {
		t.Fatalf("renewed too early: %v", err)
	}
	clock = first.NotAfter.Add(-serverValidity/3 + time.Minute)
	renewed, err := handshake(t, cfg, roots, "hub.lab", clock)
	if err != nil || renewed.Equal(first) {
		t.Fatalf("not renewed: %v", err)
	}
	if !slices.Contains(renewed.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		t.Fatal("server certificate lacks serverAuth")
	}
	if _, err = Build(Config{Mode: ModeBlueprint, Hostnames: []string{"hub"}}, nil, time.Now, nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("blueprint without CA: %v", err)
	}
}

func writePair(t *testing.T, ca *pki.CA, dir, host string) (string, string) {
	t.Helper()
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssueServer([]string{host}, key.Public(), time.Hour, start)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := pki.EncodeKeyPEM(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err = os.WriteFile(certFile, pki.EncodeCertsPEM(ca.ChainFor(leaf)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestProvidedModeReloads(t *testing.T) {
	t.Parallel()
	ca, roots := testCA(t)
	dir := t.TempDir()
	certFile, keyFile := writePair(t, ca, dir, "hub.example.com")
	clock := start
	cfg, err := Build(Config{Mode: ModeProvided, CertFile: certFile, KeyFile: keyFile}, nil, func() time.Time { return clock }, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := handshake(t, cfg, roots, "hub.example.com", clock)
	if err != nil {
		t.Fatal(err)
	}
	// cert-manager rotates the files: picked up within a minute, no restart.
	writePair(t, ca, dir, "hub.example.com")
	clock = clock.Add(2 * time.Minute)
	rotated, err := handshake(t, cfg, roots, "hub.example.com", clock)
	if err != nil || rotated.Equal(first) {
		t.Fatalf("rotation not picked up: %v", err)
	}
	// A broken update keeps serving the last good pair.
	if err = os.WriteFile(keyFile, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(2 * time.Minute)
	kept, err := handshake(t, cfg, roots, "hub.example.com", clock)
	if err != nil || !kept.Equal(rotated) {
		t.Fatalf("broken update: %v", err)
	}
	// Unreadable files at start are a configuration error.
	if _, err = Build(Config{Mode: ModeProvided, CertFile: filepath.Join(dir, "nope"), KeyFile: keyFile}, nil, time.Now, nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("missing files: %v", err)
	}
}

func TestLetsEncryptModeConfig(t *testing.T) {
	t.Parallel()
	cfg, err := Build(Config{Mode: ModeLetsEncrypt, Hostnames: []string{"hub.example.com"}, CacheDir: t.TempDir()}, nil, time.Now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GetCertificate == nil || !slices.Contains(cfg.NextProtos, "acme-tls/1") {
		t.Fatalf("letsencrypt config lacks ACME TLS-ALPN support: %+v", cfg.NextProtos)
	}
	// Names outside the allow-list never trigger an ACME order.
	if _, err = cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "evil.example.com"}); err == nil {
		t.Fatal("certificate requested for a host not in the allow-list")
	}
}

// Near the CA's expiry, certificates are short (capped at the CA) and must
// still be reused rather than reissued on every handshake.
func TestBlueprintModeNearCAExpiry(t *testing.T) {
	t.Parallel()
	root, err := pki.NewRootCA("root", pki.RootValidity, start)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := root.NewIntermediate("inter", 5*24*time.Hour, start) // expires in 5 days
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root.Cert)
	clock := start
	cfg, err := Build(Config{Mode: ModeBlueprint, Hostnames: []string{"hub.lab"}}, inter, func() time.Time { return clock }, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := handshake(t, cfg, roots, "hub.lab", clock)
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Hour)
	again, err := handshake(t, cfg, roots, "hub.lab", clock)
	if err != nil || !again.Equal(first) {
		t.Fatalf("reissued on every handshake near CA expiry: %v", err)
	}
	clock = first.NotBefore.Add(first.NotAfter.Sub(first.NotBefore)*2/3 + time.Minute)
	if later, laterErr := handshake(t, cfg, roots, "hub.lab", clock); laterErr != nil || later.Equal(first) {
		t.Fatalf("not renewed after two thirds of its life: %v", laterErr)
	}
}
