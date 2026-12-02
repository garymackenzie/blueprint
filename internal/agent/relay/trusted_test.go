package relay

import (
	"bufio"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// trustedLAN is a fake trusted relay on the LAN: it answers the preamble
// with trusted, then serves TLS with a certificate endorsed by relay (or by
// whatever creds it is given), requiring the node's client certificate.
func trustedLAN(t *testing.T, relay tunnel.Credentials, seen chan<- *x509.Certificate) string {
	t.Helper()
	chain := make([]*x509.Certificate, 0, len(relay.Certificate.Certificate))
	for _, der := range relay.Certificate.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, c)
	}
	serving, err := pki.NewRelayServingCert(relay.Certificate.PrivateKey.(crypto.Signer), chain, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				open, err := ReadOpen(bufio.NewReader(c))
				if err != nil {
					return
				}
				trust := agentv1.RelayTrust_RELAY_TRUST_TRUSTED
				if open.GetBlindOnly() {
					trust = agentv1.RelayTrust_RELAY_TRUST_BLIND
				}
				_ = WriteReply(c, &relayv1.LanReply{Status: relayv1.LanReply_STATUS_READY, Trust: trust})
				if trust != agentv1.RelayTrust_RELAY_TRUST_TRUSTED {
					return
				}
				tc := tls.Server(c, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{serving}, ClientAuth: tls.RequireAnyClientCert})
				if tc.HandshakeContext(t.Context()) != nil {
					return
				}
				seen <- tc.ConnectionState().PeerCertificates[0]
				_, _ = tc.Write([]byte("trusted"))
			}()
		}
	}()
	return ln.Addr().String()
}

func hubTLS(node tunnel.Credentials) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		return &node.Certificate, nil
	}}
}

func TestDialTLSThroughATrustedRelay(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	node := hub.creds(nodeID, agentv1.AgentMode_AGENT_MODE_NODE)
	seen := make(chan *x509.Certificate, 1)
	addr := trustedLAN(t, hub.creds(relayID, agentv1.AgentMode_AGENT_MODE_CLUSTER), seen)
	p := newPath(addr).p
	c, err := p.DialTLS(t.Context(), "tcp", "hub.invalid:8443", hubTLS(node))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if got := <-seen; got.SerialNumber.Cmp(node.Certificate.Leaf.SerialNumber) != 0 {
		t.Fatal("relay didn't get the node's certificate")
	}
	buf := make([]byte, 7)
	if _, err = c.Read(buf); err != nil || string(buf) != "trusted" {
		t.Fatalf("read %q %v", buf, err)
	}

	// What a node refuses: a relay endorsed by a node agent, or one at
	// another site. It then goes direct (here: nowhere, so it fails).
	for name, relay := range map[string]tunnel.Credentials{
		"endorsed by a node agent": hub.creds(&agentv1.Identity{Fleet: "lab", Site: "bench", Node: "n9"}, agentv1.AgentMode_AGENT_MODE_NODE),
		"at another site":          hub.creds(&agentv1.Identity{Fleet: "lab", Site: "elsewhere", Cluster: "c"}, agentv1.AgentMode_AGENT_MODE_CLUSTER),
	} {
		t.Run(name, func(t *testing.T) {
			bad := trustedLAN(t, relay, make(chan *x509.Certificate, 1))
			p := newPath(bad).p
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if c, err := p.DialTLS(ctx, "tcp", bad, hubTLS(node)); err == nil {
				_ = c.Close()
				t.Fatal("accepted the relay")
			}
		})
	}
}
