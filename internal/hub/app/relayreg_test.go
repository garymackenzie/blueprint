package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// hubCert returns a TLS configuration for "hub.test" and the pool that
// trusts it.
func hubCert(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := root.IssueServer([]string{"hub.test"}, key.Public(), time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root.Cert)
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}}}, pool
}

func TestRegistrationBackendChoice(t *testing.T) {
	t.Parallel()
	hubTLS, _ := hubCert(t)
	log := slog.New(slog.DiscardHandler)
	if b, serve := registrationBackend(config.Tunnel{RelayRegistrationUpstream: "ingress:443"}, hubTLS, log); serve != nil {
		t.Fatalf("upstream set: serve mode chosen")
	} else if _, ok := b.(forwardRegistration); !ok {
		t.Fatalf("upstream set: backend %T", b)
	}
	if b, serve := registrationBackend(config.Tunnel{}, hubTLS, log); serve == nil || b != serve {
		t.Fatalf("hub certificate: backend %T", b)
	}
	if b, serve := registrationBackend(config.Tunnel{}, nil, log); b != nil || serve != nil {
		t.Fatalf("TLS in front, no upstream: backend %T", b)
	}
}

// The serve backend speaks the hub's TLS (no client certificate) and tells
// the handler which relay carried the request.
func TestServeRegistration(t *testing.T) {
	t.Parallel()
	hubTLS, roots := hubCert(t)
	rr := newRelayRegistration(hubTLS, slog.New(slog.DiscardHandler))
	rr.setHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, server.RelayFrom(r.Context()).GetSite())
	}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rr.run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	via := gateway.Conn{Identity: &agentv1.Identity{Fleet: "lab", Site: "ship", Cluster: "c1"}}
	hc := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			agent, stream := net.Pipe()
			rr.ServeRegistration(ctx, stream, via)
			return agent, nil
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://hub.test/v1/register", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ship" {
		t.Fatalf("handler saw relay site %q, want ship", body)
	}
}

func TestForwardRegistration(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() { // the ingress: echoes one connection
		c, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()
	via := gateway.Conn{Identity: &agentv1.Identity{Fleet: "lab", Site: "ship"}}
	f := forwardRegistration{addr: ln.Addr().String(), log: slog.New(slog.DiscardHandler)}
	agent, stream := net.Pipe()
	served := make(chan struct{})
	go func() { defer close(served); f.ServeRegistration(t.Context(), stream, via) }()
	if _, err = agent.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err = io.ReadFull(agent, got); err != nil || string(got) != "hello" {
		t.Fatalf("through the upstream: %q, %v", got, err)
	}
	_ = agent.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("forward didn't end with the stream")
	}

	// An unreachable upstream closes the stream at once.
	_ = ln.Close()
	f.addr = ln.Addr().String()
	agent, stream = net.Pipe()
	go f.ServeRegistration(t.Context(), stream, via)
	_ = agent.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err = agent.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("unreachable upstream: read %v, want EOF", err)
	}
}
