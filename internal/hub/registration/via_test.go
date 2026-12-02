package registration

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// Requests carried by a site relay (ADR-0022).
func TestRelayedRegistration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newService(t, true)
	fleetToken := mustCreateToken(ctx, t, s, Token{Fleet: "lab"})
	siteToken := mustCreateToken(ctx, t, s, Token{Fleet: "lab", Site: "ship"})
	relay := &agentv1.Identity{Fleet: "lab", Site: "ship", Cluster: "c1"}
	tests := []struct {
		name  string
		token string
		via   *agentv1.Identity
		want  error
	}{
		{"direct", fleetToken, nil, nil},
		{"fleet token through a relay of its fleet", fleetToken, relay, nil},
		{"site token through its site's relay", siteToken, relay, nil},
		{"through another fleet's relay", fleetToken, &agentv1.Identity{Fleet: "prod", Site: "ship"}, ErrMisdirected},
		{"site token through another site's relay", siteToken, &agentv1.Identity{Fleet: "lab", Site: "dock"}, ErrMisdirected},
		// A bad secret is a bad token whatever the relay: the fleet check
		// comes only after the secret, so it reveals nothing about tokens.
		{"bad secret through another fleet's relay", fleetToken[:len(fleetToken)-2] + "xx", &agentv1.Identity{Fleet: "prod"}, ErrTokenInvalid},
	}
	for i, tt := range tests {
		m := newMachine(t, Facts{Hostname: fmt.Sprintf("n%d", i), Serial: fmt.Sprintf("V%d", i)})
		reg, err := s.Register(ctx, RegisterRequest{Token: tt.token, Mode: m.mode, CSR: m.regCSR(t), Facts: m.facts, Via: tt.via})
		if !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
			continue
		}
		want := ""
		if tt.via != nil {
			want = IdentityKey(tt.via)
		}
		if err == nil && reg.Via != want {
			t.Errorf("%s: via %q recorded, want %q", tt.name, reg.Via, want)
		}
	}
	// A retry by the same key through a misdirecting relay is refused too.
	m := newMachine(t, Facts{Hostname: "retry", Serial: "R1"})
	if _, err := m.register(ctx, t, s, siteToken); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register(ctx, RegisterRequest{
		Token: siteToken, Mode: m.mode, CSR: m.regCSR(t), Facts: m.facts,
		Via: &agentv1.Identity{Fleet: "lab", Site: "dock"},
	}); !errors.Is(err, ErrMisdirected) {
		t.Fatalf("retry through another site's relay: %v", err)
	}
}

func TestRelayedRenewal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clock := now
	s := &Service{Store: newMemStore(), CA: testCA(t), Lab: true, MaxOffline: 30 * 24 * time.Hour, Now: func() time.Time { return clock }}
	token := mustCreateToken(ctx, t, s, Token{Fleet: "lab", Site: "ship"})
	m := newMachine(t, Facts{Hostname: "bridge-1", Serial: "S1"})
	reg, err := m.register(ctx, t, s, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.issue(ctx, t, s, reg.Identity); err != nil {
		t.Fatal(err)
	}
	renew := func(key, next crypto.Signer, id, via *agentv1.Identity) error {
		csr, cerr := pki.NewCSR(next, id)
		if cerr != nil {
			t.Fatal(cerr)
		}
		sig, serr := pki.SignRenewal(key, csr)
		if serr != nil {
			t.Fatal(serr)
		}
		_, rerr := s.Renew(ctx, RenewRequest{CSR: csr, Signature: sig, Via: via})
		return rerr
	}
	stranger, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	// Another site's identity is misdirected whether or not it exists, and
	// before any lookup: nothing is revealed.
	unknown := &agentv1.Identity{Fleet: "lab", Site: "ship", Node: "nobody"}
	for _, id := range []*agentv1.Identity{reg.Identity, unknown} {
		if err = renew(stranger, stranger, id, &agentv1.Identity{Fleet: "lab", Site: "dock"}); !errors.Is(err, ErrMisdirected) {
			t.Fatalf("renewal of %v through another site's relay: %v", id, err)
		}
	}
	// Recovery after expiry (within MaxOffline) works through the site's relay.
	clock = now.Add(20 * 24 * time.Hour)
	next, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = renew(m.key, next, reg.Identity, &agentv1.Identity{Fleet: "lab", Site: "ship", Cluster: "c1"}); err != nil {
		t.Fatalf("recovery through the site's relay: %v", err)
	}
}
