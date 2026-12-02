//go:build integration

package fwinv

import (
	"os"
	"testing"

	"github.com/garymackenzie/blueprint/internal/agent/redfish"
)

// TestDMTFMockupServer runs Collect against DMTF's own Redfish Mockup
// Server (scripts/redfish-mockup.sh, the CI job "redfish-mockup"), which
// serves public-rackmount1 with real $expand handling over TLS.
func TestDMTFMockupServer(t *testing.T) {
	url := os.Getenv("BP_REDFISH_MOCKUP_URL")
	if url == "" {
		t.Skip("set BP_REDFISH_MOCKUP_URL to a running DMTF Redfish Mockup Server (make redfish-mockup)")
	}
	c, err := redfish.New(redfish.Config{Endpoint: url, Username: "ro", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := Collect(t.Context(), c, "38947555-7742-3448-3784-823347823834")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status.State != StateAvailable || r.Status.Driver != "generic" || r.Status.Model != "3500" {
		t.Errorf("status = %+v", r.Status)
	}
	if len(r.Components) < 3 {
		t.Errorf("components = %+v, want BMC, BIOS and storage at least", r.Components)
	}
	if r.BIOS == nil || r.BIOS.SecureBoot == nil || r.BIOS.PowerProfile.Normalized != PowerPerformance || !r.BIOS.PendingChanges {
		t.Errorf("BIOS = %+v", r.BIOS)
	}
	if _, leaked := r.BIOS.Attributes["AdminPhone"]; leaked {
		t.Error("an attribute outside the allowlist was reported")
	}
	if c.SPKI() == "" {
		t.Error("no certificate fingerprint recorded")
	}
	rs, err := r.Resources()
	if err != nil || len(rs) != len(r.Components)+2 {
		t.Errorf("Resources() = %d, %v", len(rs), err)
	}
}
