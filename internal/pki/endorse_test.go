package pki

import (
	"crypto"
	"crypto/x509"
	"errors"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

func issueAgentFor(t *testing.T, ca *CA, id *agentv1.Identity, validity time.Duration) (crypto.Signer, []*x509.Certificate) {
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
	leaf, err := ca.IssueAgent(csr, validity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return key, ca.ChainWithRoot(leaf)
}

func TestRelayServingCert(t *testing.T) {
	t.Parallel()
	now := time.Now()
	root, err := NewRootCA("root", RootValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("inter", IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := root.NewIntermediate("other", IntermediateValidity, now)
	relayID := &agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "edge"}
	key, chain := issueAgentFor(t, ca, relayID, time.Hour)
	_, nodeChain := issueAgentFor(t, ca, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "n1"}, time.Hour)
	anchors := Anchors(nodeChain)

	cert, err := NewRelayServingCert(key, chain, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if !cert.Leaf.NotAfter.Equal(chain[0].NotAfter.Truncate(time.Second)) || cert.Leaf.DNSNames[0] != RelayServerName {
		t.Fatalf("serving cert outlives the agent cert or lacks its name: %v %v", cert.Leaf.NotAfter, cert.Leaf.DNSNames)
	}
	id, err := VerifyRelayServingCert(cert.Leaf, anchors, now)
	if err != nil || id.GetCluster() != "edge" {
		t.Fatalf("verify: %v %v", id, err)
	}

	// What a node must refuse.
	nodeKey, nodeAgentChain := issueAgentFor(t, ca, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "n2"}, time.Hour)
	byNode, _ := NewRelayServingCert(nodeKey, nodeAgentChain, time.Hour, now)
	otherKey, otherChain := issueAgentFor(t, other, relayID, time.Hour)
	foreign, _ := NewRelayServingCert(otherKey, otherChain, time.Hour, now)
	stolenKey, _ := NewKey()
	forged, _ := NewRelayServingCert(stolenKey, chain, time.Hour, now) // someone else's chain, own key
	plain, _ := root.IssueServer([]string{RelayServerName}, stolenKey.Public(), time.Hour, now)
	for name, tc := range map[string]struct {
		cert *x509.Certificate
		at   time.Time
	}{
		"endorsed by a node agent":           {byNode.Leaf, now},
		"endorsed under another CA":          {foreign.Leaf, now},
		"a chain it doesn't hold the key of": {forged.Leaf, now},
		"no endorsement":                     {plain, now},
		"expired":                            {cert.Leaf, now.Add(2 * time.Hour)},
	} {
		if _, err := VerifyRelayServingCert(tc.cert, anchors, tc.at); !errors.Is(err, ErrNotEndorsed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := NewRelayServingCert(key, nil, time.Hour, now); err == nil {
		t.Fatal("no chain accepted")
	}
	// Anchors: the intermediate, not the root; the root when that's all.
	if _, err := chain[0].Verify(x509.VerifyOptions{Roots: anchors, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("anchors don't verify a sibling: %v", err)
	}
	if _, err := otherChain[0].Verify(x509.VerifyOptions{Roots: anchors, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err == nil {
		t.Fatal("anchors trust another intermediate under the same root")
	}
	if Anchors([]*x509.Certificate{chain[0], root.Cert}) == nil {
		t.Fatal("no anchors from a leaf and root")
	}
}
