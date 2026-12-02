package natsbus

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

// authFiles writes a self-signed CA, a client certificate and key, a creds
// file and an nkey seed into a temporary directory.
func authFiles(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "bp-hub"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	write("ca.crt", certPEM)
	write("tls.crt", certPEM)
	write("tls.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	write("garbage.pem", []byte("not a certificate"))

	user, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := user.Seed()
	if err != nil {
		t.Fatal(err)
	}
	write("hub.nk", seed)
	// The JWT is only read at connect time; the format is what matters here.
	write("hub.creds", []byte("-----BEGIN NATS USER JWT-----\neyJ0eXAiOiJKV1QifQ.e30.sig\n------END NATS USER JWT------\n\n"+
		"-----BEGIN USER NKEY SEED-----\n"+string(seed)+"\n------END USER NKEY SEED------\n"))
	return dir
}

func TestAuthOptions(t *testing.T) {
	t.Parallel()
	dir := authFiles(t)
	f := func(name string) string { return filepath.Join(dir, name) }
	tests := []struct {
		name    string
		auth    AuthConfig
		check   func(t *testing.T, o *nats.Options)
		wantErr string
	}{
		{
			name: "none: plain connection, the hub's own inbox prefix",
			check: func(t *testing.T, o *nats.Options) {
				if o.Secure || o.UserJWT != nil || o.Nkey != "" {
					t.Errorf("unexpected security options: secure=%v jwt=%v nkey=%q", o.Secure, o.UserJWT != nil, o.Nkey)
				}
			},
		},
		{
			name: "creds file",
			auth: AuthConfig{Creds: f("hub.creds")},
			check: func(t *testing.T, o *nats.Options) {
				if o.UserJWT == nil || o.SignatureCB == nil {
					t.Error("creds not used")
				}
			},
		},
		{
			name: "nkey seed",
			auth: AuthConfig{NKey: f("hub.nk")},
			check: func(t *testing.T, o *nats.Options) {
				if !strings.HasPrefix(o.Nkey, "U") || o.SignatureCB == nil {
					t.Errorf("nkey not used: %q", o.Nkey)
				}
			},
		},
		{
			name: "custom CA",
			auth: AuthConfig{CA: f("ca.crt")},
			check: func(t *testing.T, o *nats.Options) {
				if !o.Secure || o.RootCAsCB == nil || o.TLSCertCB != nil {
					t.Error("CA not used, or a client certificate without one given")
				}
			},
		},
		{
			name: "mutual TLS",
			auth: AuthConfig{CA: f("ca.crt"), Cert: f("tls.crt"), Key: f("tls.key")},
			check: func(t *testing.T, o *nats.Options) {
				if !o.Secure || o.RootCAsCB == nil || o.TLSCertCB == nil {
					t.Error("client certificate not used")
				}
			},
		},
		{name: "creds and nkey", auth: AuthConfig{Creds: f("hub.creds"), NKey: f("hub.nk")}, wantErr: "not both"},
		{name: "certificate without key", auth: AuthConfig{Cert: f("tls.crt")}, wantErr: "together"},
		{name: "missing nkey seed", auth: AuthConfig{NKey: f("missing.nk")}, wantErr: "nkey"},
		{name: "unreadable CA", auth: AuthConfig{CA: f("garbage.pem")}, wantErr: "root certificate"},
		{name: "unreadable client certificate", auth: AuthConfig{Cert: f("garbage.pem"), Key: f("tls.key")}, wantErr: "client certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts, err := tt.auth.natsOptions()
			o := nats.GetDefaultOptions()
			for _, opt := range opts {
				if err != nil {
					break
				}
				err = opt(&o)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one mentioning %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if o.InboxPrefix != InboxPrefix || !o.IgnoreAuthErrorAbort {
				t.Errorf("inbox prefix %q, ignore auth error abort %v", o.InboxPrefix, o.IgnoreAuthErrorAbort)
			}
			tt.check(t, &o)
		})
	}
}
