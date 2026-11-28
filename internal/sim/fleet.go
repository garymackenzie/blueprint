// Package sim generates a deterministic synthetic fleet for development, load
// tests and drift scenarios: realistic per-site hardware, OS, firmware and
// Kubernetes state, emitted as agent protocol frames (ADR-0007).
//
// The same (fleet, sites, seed) always produces the same fleet, so tests and
// bug reports are reproducible. It is NOT a security boundary: it uses a fast,
// non-cryptographic RNG on purpose.
package sim

import (
	"fmt"
	"math/rand/v2"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Hardware is a server model with its firmware components.
type Hardware struct {
	Vendor   string
	Model    string
	BMC      string // empty when there is no BMC (e.g. Raspberry Pi)
	Firmware []Component
}

// Component is one firmware item, shaped like a Redfish SoftwareInventory member.
type Component struct {
	ID, Name, Version string
}

// Profile describes what runs at a site.
type Profile struct {
	Hardware   Hardware
	OS         string // "sle-micro" or "sles"
	OSVersion  string
	Kernel     string
	K8s        string // "rke2" or "k3s"
	K8sVersion string
	CNI        string
	Nodes      int
}

var hardware = []Hardware{
	{Vendor: "HPE", Model: "ProLiant DL360 Gen11", BMC: "iLO 6", Firmware: []Component{
		{ID: "BIOS", Name: "System ROM", Version: "U54 v2.42 (03/12/2026)"},
		{ID: "iLO", Name: "iLO 6", Version: "1.68"},
		{ID: "NIC.1", Name: "HPE Ethernet 10/25Gb 2-port SFP28", Version: "22.41.1000"},
		{ID: "RAID.1", Name: "HPE MR416i-o Gen11", Version: "52.26.3-5379"},
	}},
	{Vendor: "Dell", Model: "PowerEdge R660", BMC: "iDRAC 9", Firmware: []Component{
		{ID: "BIOS", Name: "BIOS", Version: "2.4.4"},
		{ID: "iDRAC", Name: "Integrated Dell Remote Access Controller", Version: "7.10.70.00"},
		{ID: "NIC.1", Name: "Broadcom Adv. Dual 25Gb Ethernet", Version: "23.0.4"},
		{ID: "RAID.1", Name: "PERC H755 Front", Version: "52.26.0-5179"},
	}},
	{Vendor: "Raspberry Pi", Model: "Raspberry Pi 5 Model B", Firmware: nil},
}

var oses = []struct{ name, version, kernel string }{
	{"sle-micro", "6.1", "6.4.0-150600.23.53-default"},
	{"sles", "16.1", "6.12.0-160000.9-default"},
}

var k8s = []struct{ dist, version string }{
	{"rke2", "v1.33.6+rke2r1"},
	{"k3s", "v1.33.6+k3s1"},
}

// Site is one simulated edge site: a single cluster with 1–3 nodes.
type Site struct {
	Fleet, Name, Cluster string
	Profile              Profile
	NodeNames            []string
	seed                 uint64
}

// Fleet is a deterministic set of sites.
type Fleet struct {
	Name  string
	Sites []*Site
}

// NewFleet generates n sites named site-0001… for fleet, from seed.
func NewFleet(fleet string, n int, seed uint64) *Fleet {
	f := &Fleet{Name: fleet, Sites: make([]*Site, 0, n)}
	for i := range n {
		s := uint64(i) + 1
		r := rand.New(rand.NewPCG(seed, s)) //nolint:gosec // deterministic test data, not security
		hw := hardware[r.IntN(len(hardware))]
		osv := oses[r.IntN(len(oses))]
		dist := k8s[r.IntN(len(k8s))]
		if hw.Vendor == "Raspberry Pi" {
			dist = k8s[1] // Pis run K3s
		}
		nodes := 1 + r.IntN(3)
		name := fmt.Sprintf("site-%04d", i+1)
		site := &Site{
			Fleet: fleet, Name: name, Cluster: "edge-1",
			Profile: Profile{
				Hardware: hw, OS: osv.name, OSVersion: osv.version, Kernel: osv.kernel,
				K8s: dist.dist, K8sVersion: dist.version, CNI: "cilium", Nodes: nodes,
			},
			seed: seed ^ (s << 20),
		}
		for j := range nodes {
			site.NodeNames = append(site.NodeNames, fmt.Sprintf("node-%d", j+1))
		}
		f.Sites = append(f.Sites, site)
	}
	return f
}

// Agents returns the site's agents: one cluster agent plus one node agent per node.
func (s *Site) Agents() []*Agent {
	agents := []*Agent{newAgent(s, agentv1.AgentMode_AGENT_MODE_CLUSTER, "", s.seed)}
	for i, n := range s.NodeNames {
		agents = append(agents, newAgent(s, agentv1.AgentMode_AGENT_MODE_NODE, n, s.seed+uint64(i)+1))
	}
	return agents
}
