package registration

import (
	"errors"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

const (
	node    = agentv1.AgentMode_AGENT_MODE_NODE
	cluster = agentv1.AgentMode_AGENT_MODE_CLUSTER
)

func TestTokenRoundTrip(t *testing.T) {
	t.Parallel()
	tok, id, hash, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "bpr_"+id+".") {
		t.Fatalf("token %q does not start with prefix and id %q", tok, id)
	}
	gotID, gotHash, err := ParseToken("  " + tok + "\n")
	if err != nil || gotID != id || string(gotHash) != string(hash) {
		t.Fatalf("ParseToken = %q, %v", gotID, err)
	}
	if strings.Contains(string(hash), strings.SplitN(tok, ".", 2)[1]) {
		t.Fatal("stored hash must not contain the secret")
	}
	_, id2, _, _ := NewToken()
	if id2 == id {
		t.Fatal("token ids must be random")
	}
}

func TestParseTokenRejects(t *testing.T) {
	t.Parallel()
	good, _, _, _ := NewToken()
	for _, bad := range []string{
		"",
		"bpe_0123456789abcdef.x",
		strings.Replace(good, "bpr_", "", 1),
		"bpr_0123456789abcdef",
		"bpr_0123456789ABCDEF." + strings.Repeat("a", 43),
		"bpr_0123." + strings.Repeat("a", 43),
		"bpr_0123456789abcdef." + strings.Repeat("a", 42),
		"bpr_0123456789abcdef." + strings.Repeat("*", 43),
	} {
		if _, _, err := ParseToken(bad); !errors.Is(err, ErrMalformedToken) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestTokenCheck(t *testing.T) {
	t.Parallel()
	_, _, hash, _ := NewToken()
	_, _, other, _ := NewToken()
	base := Token{SecretHash: hash}
	tests := []struct {
		name string
		tok  Token
		hash []byte
		ok   bool
	}{
		{"valid unlimited", base, hash, true},
		{"wrong secret", base, other, false},
		{"revoked", Token{SecretHash: hash, RevokedAt: now.Add(-time.Hour)}, hash, false},
		{"expired", Token{SecretHash: hash, ExpiresAt: now}, hash, false},
		{"not yet expired", Token{SecretHash: hash, ExpiresAt: now.Add(time.Second)}, hash, true},
		{"use limit reached", Token{SecretHash: hash, MaxUses: 1, Uses: 1}, hash, false},
		{"uses remaining", Token{SecretHash: hash, MaxUses: 100, Uses: 99}, hash, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.tok.Check(tt.hash, now)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
			if err != nil && !errors.Is(err, ErrTokenInvalid) {
				t.Fatalf("err = %v, want ErrTokenInvalid", err)
			}
		})
	}
}

func TestNormalizeFacts(t *testing.T) {
	t.Parallel()
	f, err := Facts{
		Serial: " czj1234abc ", Hostname: " Store42-Node1.Retail.Example ",
		MACs: []string{"AA-BB-CC-DD-EE-02", "aa:bb:cc:dd:ee:01", "aabb.ccdd.ee02"},
	}.Normalize(node)
	if err != nil {
		t.Fatal(err)
	}
	if f.Serial != "CZJ1234ABC" || f.Hostname != "store42-node1.retail.example" {
		t.Fatalf("unexpected normalisation: %+v", f)
	}
	if strings.Join(f.MACs, ",") != "aa:bb:cc:dd:ee:01,aa:bb:cc:dd:ee:02" {
		t.Fatalf("MACs not canonical/deduplicated/sorted: %v", f.MACs)
	}

	for name, bad := range map[string]struct {
		f    Facts
		mode agentv1.AgentMode
	}{
		"no serial or MAC":        {Facts{Hostname: "x"}, node},
		"bad MAC":                 {Facts{Serial: "S", MACs: []string{"zz:zz"}}, node},
		"EUI-64 MAC":              {Facts{Serial: "S", MACs: []string{"00:00:00:00:fe:80:00:00"}}, node},
		"serial too long":         {Facts{Serial: strings.Repeat("A", 65)}, node},
		"too many MACs":           {Facts{Serial: "S", MACs: make([]string, 17)}, node},
		"cluster without name":    {Facts{}, cluster},
		"cluster with bad name":   {Facts{Cluster: "Edge_1"}, cluster},
		"unspecified mode":        {Facts{Serial: "S"}, agentv1.AgentMode_AGENT_MODE_UNSPECIFIED},
		"manufacturer too long":   {Facts{Serial: "S", Manufacturer: strings.Repeat("x", 129)}, node},
		"endorsement key too big": {Facts{Serial: "S", TPMEndorsementKey: strings.Repeat("x", 4097)}, node},
	} {
		if _, err := bad.f.Normalize(bad.mode); !errors.Is(err, ErrInvalidFacts) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestNodeName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		f    Facts
		want string
	}{
		{Facts{Hostname: "store42-node1.retail.example"}, "store42-node1"},
		{Facts{Hostname: "Node_A!!"}, "node-a"},
		{Facts{Hostname: "localhost", Serial: "CZJ1234ABC"}, "n-czj1234abc"},
		{Facts{Hostname: "raspberrypi", MACs: []string{"dc:a6:32:01:02:03"}}, "n-dca632010203"},
		{Facts{Hostname: "___", Serial: "SN/12 34"}, "n-sn-12-34"},
		{Facts{Hostname: strings.Repeat("a", 80)}, strings.Repeat("a", 63)},
		{Facts{}, ""},
	}
	for _, tt := range tests {
		if got := NodeName(tt.f); got != tt.want {
			t.Errorf("NodeName(%+v) = %q, want %q", tt.f, got, tt.want)
		}
	}
}

func inv(serial, site, node string) InventoryEntry {
	return InventoryEntry{Serial: serial, Fleet: "retail", Site: site, Node: node}
}

func TestDecide(t *testing.T) {
	t.Parallel()
	facts := Facts{Serial: "CZJ1234ABC", Hostname: "pos-01", MACs: []string{"aa:bb:cc:dd:ee:01"}}
	fleetTok := Token{Fleet: "retail"}

	tests := []struct {
		name       string
		in         Inputs
		approved   bool
		wantID     string // Identity.String() fragments, checked by Contains
		wantReason string
	}{
		{
			name:     "inventory match approves with inventory names",
			in:       Inputs{Mode: node, Token: fleetTok, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "store-0042", "till-1")}},
			approved: true, wantID: `site:"store-0042"`, wantReason: "matched inventory",
		},
		{
			name:     "same identity via serial and MAC counts once",
			in:       Inputs{Mode: node, Token: fleetTok, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "s1", "n1"), {MAC: "aa:bb:cc:dd:ee:01", Fleet: "retail", Site: "s1", Node: "n1"}}},
			approved: true, wantReason: "matched inventory",
		},
		{
			name:       "conflicting inventory entries go to the queue",
			in:         Inputs{Mode: node, Token: fleetTok, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "s1", "n1"), inv("CZJ1234ABC", "s2", "n1")}},
			wantReason: "several inventory entries",
		},
		{
			name:       "duplicate hardware is never auto-approved, even with inventory and lab",
			in:         Inputs{Mode: node, Token: fleetTok, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "s1", "n1")}, Conflict: true, Lab: true},
			wantReason: "already registered",
		},
		{
			name:       "inventory in another fleet is ignored",
			in:         Inputs{Mode: node, Token: Token{Fleet: "logistics"}, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "s1", "n1")}},
			wantReason: "awaiting approval",
		},
		{
			name:   "token pinned to a site ignores inventory for other sites",
			in:     Inputs{Mode: node, Token: Token{Fleet: "retail", Site: "s9"}, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "s1", "n1")}},
			wantID: `site:"s9"`, wantReason: "awaiting approval",
		},
		{
			name:       "token site group must match",
			in:         Inputs{Mode: node, Token: Token{Fleet: "retail", SiteGroup: "eu"}, Facts: facts, Candidates: []InventoryEntry{{Serial: "CZJ1234ABC", Fleet: "retail", Site: "s1", Node: "n1", SiteGroup: "us"}}},
			wantReason: "awaiting approval",
		},
		{
			name:       "invalid inventory identity is not approved",
			in:         Inputs{Mode: node, Token: fleetTok, Facts: facts, Candidates: []InventoryEntry{inv("CZJ1234ABC", "Bad_Site", "n1")}},
			wantReason: "not a valid identity",
		},
		{
			name:   "production without inventory waits for approval, with a suggestion",
			in:     Inputs{Mode: node, Token: fleetTok, Facts: facts},
			wantID: `node:"pos-01"`, wantReason: "awaiting approval",
		},
		{
			name:     "lab mode auto-approves with generated names",
			in:       Inputs{Mode: node, Token: fleetTok, Facts: facts, Lab: true},
			approved: true, wantID: `site:"lab"`, wantReason: "lab mode",
		},
		{
			name:     "lab mode uses the token's pinned site",
			in:       Inputs{Mode: node, Token: Token{Fleet: "retail", Site: "store-7"}, Facts: facts, Lab: true},
			approved: true, wantID: `site:"store-7"`,
		},
		{
			name:     "cluster agent in lab mode",
			in:       Inputs{Mode: cluster, Token: fleetTok, Facts: Facts{Cluster: "edge-1"}, Lab: true},
			approved: true, wantID: `cluster:"edge-1"`,
		},
		{
			name:       "cluster agents never match hardware inventory",
			in:         Inputs{Mode: cluster, Token: fleetTok, Facts: Facts{Cluster: "edge-1"}, Candidates: []InventoryEntry{inv("X", "s1", "n1")}},
			wantReason: "awaiting approval",
		},
		{
			name:       "lab mode with no usable node name stays pending",
			in:         Inputs{Mode: node, Token: fleetTok, Facts: Facts{}, Lab: true},
			wantReason: "could not build a valid identity",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := Decide(tt.in)
			if d.Approved != tt.approved {
				t.Fatalf("approved = %v, want %v (%s)", d.Approved, tt.approved, d.Reason)
			}
			if tt.wantID != "" && !strings.Contains(d.Identity.String(), tt.wantID) {
				t.Fatalf("identity %v does not contain %s", d.Identity, tt.wantID)
			}
			if tt.wantReason != "" && !strings.Contains(d.Reason, tt.wantReason) {
				t.Fatalf("reason %q does not contain %q", d.Reason, tt.wantReason)
			}
		})
	}
}
