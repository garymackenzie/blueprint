package redfish

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/redfish/redfishtest"
)

func spkiOf(t *testing.T, s *httptest.Server) string {
	t.Helper()
	sum := sha256.Sum256(s.Certificate().RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func TestNew(t *testing.T) {
	t.Parallel()
	for _, ep := range []string{"http://169.254.1.1", "https://", "https://u:p@169.254.1.1", "https://169.254.1.1/redfish/v1", "://x"} {
		if _, err := New(Config{Endpoint: ep}); err == nil {
			t.Errorf("New(%q) = nil error, want one", ep)
		}
	}
	for _, ep := range []string{"https://169.254.1.1", "https://169.254.1.1/", "https://[fe80::1%25usb0]:8443"} {
		if _, err := New(Config{Endpoint: ep}); err != nil {
			t.Errorf("New(%q) = %v", ep, err)
		}
	}
}

func TestGet(t *testing.T) {
	t.Parallel()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/redfish/v1", func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); ok && (u != "ro" || p != "pw") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("OData-Version") != "4.0" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"Vendor":"Dell","RedfishVersion":"1.17.0"}`))
	})
	mux.HandleFunc("/redfish/v1/auth", func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("/redfish/v1/forbidden", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/redfish/v1/busy", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	mux.HandleFunc("/redfish/v1/big", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`"` + strings.Repeat("x", MaxBody) + `"`))
	})
	mux.HandleFunc("/redfish/v1/notjson", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`<html>`)) })
	mux.HandleFunc("/redfish/v1/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/redfish/v1", http.StatusFound) })
	mux.HandleFunc("/redfish/v1/away", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/redfish/v1", http.StatusFound)
	})
	mux.HandleFunc("/redfish/v1/loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/redfish/v1/loop", http.StatusFound)
	})
	mux.HandleFunc("/redfish/v1/query", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Vendor":"` + r.URL.RawQuery + `"}`))
	})
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	other := httptest.NewUnstartedServer(http.NotFoundHandler())
	other.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
	other.StartTLS()
	t.Cleanup(other.Close)
	otherPool := x509.NewCertPool()
	otherPool.AddCert(other.Certificate())

	tests := []struct {
		name       string
		cfg        Config
		ref        string
		wantVendor string
		wantErr    error
		wantStatus int
		wantAny    bool // any error will do
	}{
		{name: "accepts a self-signed certificate", ref: "/redfish/v1", wantVendor: "Dell"},
		{name: "basic auth", cfg: Config{Username: "ro", Password: "pw"}, ref: "/redfish/v1/auth"},
		{name: "wrong password", cfg: Config{Username: "ro", Password: "nope"}, ref: "/redfish/v1", wantErr: ErrUnauthorized},
		{name: "no credentials", ref: "/redfish/v1/auth", wantErr: ErrUnauthorized},
		{name: "forbidden", ref: "/redfish/v1/forbidden", wantErr: ErrUnauthorized},
		{name: "not found", ref: "/redfish/v1/nothing", wantErr: ErrNotFound},
		{name: "busy", ref: "/redfish/v1/busy", wantStatus: http.StatusServiceUnavailable},
		{name: "too large", ref: "/redfish/v1/big", wantErr: ErrTooLarge},
		{name: "not JSON", ref: "/redfish/v1/notjson", wantAny: true},
		{name: "query passes through", ref: "/redfish/v1/query?$expand=.($levels=1)", wantVendor: "$expand=.($levels=1)"},
		{name: "same-host redirect followed", ref: "/redfish/v1/moved", wantVendor: "Dell"},
		{name: "redirect to another host refused", ref: "/redfish/v1/away", wantErr: ErrBadPath},
		{name: "redirect loop stopped", ref: "/redfish/v1/loop", wantAny: true},
		{name: "absolute URL refused", ref: "https://example.com/redfish/v1", wantErr: ErrBadPath},
		{name: "dot-dot refused", ref: "/redfish/v1/../../etc", wantErr: ErrBadPath},
		{name: "outside the service refused", ref: "/redfishy", wantErr: ErrBadPath},
		{name: "pin matches", cfg: Config{PinSHA256: strings.ToUpper(spkiOf(t, srv))}, ref: "/redfish/v1", wantVendor: "Dell"},
		{name: "pin mismatch", cfg: Config{PinSHA256: spkiOf(t, other)}, ref: "/redfish/v1", wantErr: ErrTLSVerify},
		{name: "CA verifies", cfg: Config{RootCAs: pool}, ref: "/redfish/v1", wantVendor: "Dell"},
		{name: "wrong CA", cfg: Config{RootCAs: otherPool}, ref: "/redfish/v1", wantErr: ErrTLSVerify},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := tt.cfg
			cfg.Endpoint = srv.URL
			c, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			var got struct{ Vendor string }
			err = c.Get(t.Context(), tt.ref, &got)
			var se *StatusError
			switch {
			case tt.wantStatus != 0:
				if !errors.As(err, &se) || se.Code != tt.wantStatus {
					t.Fatalf("Get() error = %v, want HTTP %d", err, tt.wantStatus)
				}
				return
			case tt.wantAny:
				if err == nil {
					t.Fatal("Get() = nil error, want one")
				}
				return
			case !errors.Is(err, tt.wantErr):
				t.Fatalf("Get() error = %v, want %v", err, tt.wantErr)
			}
			if got.Vendor != tt.wantVendor {
				t.Errorf("Vendor = %q, want %q", got.Vendor, tt.wantVendor)
			}
			if tt.wantErr == nil && c.SPKI() != spkiOf(t, srv) {
				t.Errorf("SPKI() = %q, want the server's", c.SPKI())
			}
		})
	}
}

// selfSigned is a certificate with its own key (httptest's servers all
// share one).
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "idrac"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// The BMC password must never go through a proxy from the environment.
func TestGetIgnoresProxy(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	c, err := New(Config{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), Root, &struct{}{}); err != nil {
		t.Fatalf("Get() = %v, want it to bypass the proxy", err)
	}
}

func TestGetCancelled(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	c, err := New(Config{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Get(ctx, Root, &struct{}{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get() = %v, want context.Canceled", err)
	}
}

func TestMockupServer(t *testing.T) {
	t.Parallel()
	mockup := fstest.MapFS{
		"redfish/v1/index.json":             {Data: []byte(`{"ProtocolFeaturesSupported":{"ExpandQuery":{"Levels":true}},"Systems":{"@odata.id":"/redfish/v1/Systems"}}`)},
		"redfish/v1/Systems/index.json":     {Data: []byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1"},{"@odata.id":"/redfish/v1/Systems/gone"}]}`)},
		"redfish/v1/Systems/1/index.json":   {Data: []byte(`{"Id":"1","Model":"R660"}`)},
		"redfish/v1/Systems/bad/index.json": {Data: []byte(`{`)},
	}
	type members struct {
		Members []struct {
			ID    string `json:"Id"`
			OData string `json:"@odata.id"`
		}
	}
	for _, noExpand := range []bool{false, true} {
		s := redfishtest.New(t, mockup, redfishtest.Options{Username: "ro", Password: "pw", NoExpand: noExpand})
		c, err := New(Config{Endpoint: s.URL, Username: "ro", Password: "pw"})
		if err != nil {
			t.Fatal(err)
		}
		var root struct{ ProtocolFeaturesSupported *struct{} }
		if err := c.Get(t.Context(), Root, &root); err != nil {
			t.Fatal(err)
		}
		if (root.ProtocolFeaturesSupported == nil) != noExpand {
			t.Errorf("noExpand=%v: ProtocolFeaturesSupported = %v", noExpand, root.ProtocolFeaturesSupported)
		}
		var m members
		if err := c.Get(t.Context(), "/redfish/v1/Systems?$expand=.($levels=1)", &m); err != nil {
			t.Fatal(err)
		}
		if expanded := m.Members[0].ID == "1"; expanded == noExpand {
			t.Errorf("noExpand=%v: members = %+v", noExpand, m.Members)
		}
		if err := c.Get(t.Context(), "/redfish/v1/Systems/bad", &m); !errors.Is(err, ErrNotFound) {
			t.Errorf("unparsable mockup file: %v, want not found", err)
		}
		noAuth, _ := New(Config{Endpoint: s.URL})
		if err := noAuth.Get(t.Context(), "/redfish/v1/Systems", &m); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("without credentials: %v", err)
		}
		if s.Requests.Load() < 4 {
			t.Errorf("Requests = %d", s.Requests.Load())
		}
	}
}
