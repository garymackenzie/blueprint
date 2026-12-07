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
	"strconv"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Hardware is a server model with its firmware components.
type Hardware struct {
	Vendor   string
	Model    string
	BMC      string // empty when there is no BMC (e.g. Raspberry Pi)
	Firmware []Component
}

// Component is one firmware item, keyed and classed as the node agent's
// firmware driver for the vendor reports it (ADR-0017).
type Component struct {
	Key, ID, Name, Version, Previous, Class string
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
		{Key: "System ROM @ System Board", ID: "2", Name: "System ROM", Version: "U54 v2.42 (03/12/2026)", Previous: "U54 v2.40 (11/20/2025)", Class: "bios"},
		{Key: "iLO 6 @ System Board", ID: "1", Name: "iLO 6", Version: "1.68 Jun 05 2026", Class: "bmc"},
		{Key: "System Programmable Logic Device @ System Board", ID: "4", Name: "System Programmable Logic Device", Version: "0x0D", Class: "cpld"},
		{Key: "HPE Ethernet 10/25Gb 2-port SFP28 BCM57414 OCP3 Adapter @ OCP 3.0 Slot 10", ID: "8", Name: "HPE Ethernet 10/25Gb 2-port SFP28 BCM57414 OCP3 Adapter", Version: "228.1.111.0", Class: "nic"},
		{Key: "HPE MR416i-o Gen11 @ Slot 3", ID: "9", Name: "HPE MR416i-o Gen11", Version: "52.26.3-5379", Class: "storage-controller"},
		{Key: "HPE 960GB SATA 6G Mixed Use SSD @ Slot 3 Port 1 Box 1 Bay 1", ID: "10", Name: "HPE 960GB SATA 6G Mixed Use SSD", Version: "HPG3", Class: "drive"},
		{Key: "Power Supply Firmware @ Bay 1", ID: "6", Name: "Power Supply Firmware", Version: "1.00", Class: "psu"},
		{Key: "Power Supply Firmware @ Bay 2", ID: "7", Name: "Power Supply Firmware", Version: "1.00", Class: "psu"},
	}},
	{Vendor: "Dell", Model: "PowerEdge R660", BMC: "iDRAC 9", Firmware: []Component{
		{Key: "159", ID: "Installed-159-2.4.4", Name: "BIOS", Version: "2.4.4", Previous: "2.3.1", Class: "bios"},
		{Key: "25227__iDRAC.Embedded.1-1", ID: "Installed-25227-7.10.70.00__iDRAC.Embedded.1-1", Name: "Integrated Dell Remote Access Controller", Version: "7.10.70.00", Class: "bmc"},
		{Key: "28897__CPLD.Embedded.1", ID: "Installed-28897-1.1.1__CPLD.Embedded.1", Name: "System CPLD", Version: "1.1.1", Class: "cpld"},
		{Key: "101548__NIC.Integrated.1-1-1", ID: "Installed-101548-23.0.4__NIC.Integrated.1-1-1", Name: "Broadcom Adv. Dual 25Gb Ethernet", Version: "23.0.4", Class: "nic"},
		{Key: "103108__RAID.SL.1-1", ID: "Installed-103108-52.26.0-5179__RAID.SL.1-1", Name: "PERC H755 Front", Version: "52.26.0-5179", Class: "storage-controller"},
		{Key: "104291__Disk.Bay.0", ID: "Installed-104291-XCV1DL69__Disk.Bay.0", Name: "SSDSC2KG960G8R", Version: "XCV1DL69", Class: "drive"},
		{Key: "0__PSU.Slot.1", ID: "Installed-0-00.1D.7D__PSU.Slot.1", Name: "PWR SPLY,800W,RDNT,LTON", Version: "00.1D.7D", Class: "psu"},
		{Key: "0__PSU.Slot.2", ID: "Installed-0-00.1D.7D__PSU.Slot.2", Name: "PWR SPLY,800W,RDNT,LTON", Version: "00.1D.7D", Class: "psu"},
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
	// Place is where the site is (a real city, nudged), for the UI's map.
	Place Place
	seed  uint64
	// shared is what the fleet's agents report identically; nil shares nothing.
	shared *shared
	// clean turns off the demo drift (FleetOptions.Clean).
	clean bool
}

// Place is a site's location.
type Place struct {
	City, Region string
	Lat, Lon     float64
}

// places are cities simulated sites are spread across (edge fleets: retail,
// ships in port, factories), so the UI's map looks like a real fleet.
var places = []Place{
	{"London", "europe", 51.51, -0.13},
	{"Manchester", "europe", 53.48, -2.24},
	{"Edinburgh", "europe", 55.95, -3.19},
	{"Dublin", "europe", 53.35, -6.26},
	{"Paris", "europe", 48.86, 2.35},
	{"Lyon", "europe", 45.76, 4.84},
	{"Madrid", "europe", 40.42, -3.70},
	{"Lisbon", "europe", 38.72, -9.14},
	{"Amsterdam", "europe", 52.37, 4.90},
	{"Hamburg", "europe", 53.55, 9.99},
	{"Munich", "europe", 48.14, 11.58},
	{"Milan", "europe", 45.46, 9.19},
	{"Stockholm", "europe", 59.33, 18.07},
	{"Oslo", "europe", 59.91, 10.75},
	{"Warsaw", "europe", 52.23, 21.01},
	{"Rotterdam", "europe", 51.92, 4.48},
	{"New York", "americas", 40.71, -74.01},
	{"Boston", "americas", 42.36, -71.06},
	{"Chicago", "americas", 41.88, -87.63},
	{"Houston", "americas", 29.76, -95.37},
	{"Denver", "americas", 39.74, -104.99},
	{"Seattle", "americas", 47.61, -122.33},
	{"San Francisco", "americas", 37.77, -122.42},
	{"Toronto", "americas", 43.65, -79.38},
	{"Mexico City", "americas", 19.43, -99.13},
	{"São Paulo", "americas", -23.55, -46.63},
	{"Buenos Aires", "americas", -34.60, -58.38},
	{"Santiago", "americas", -33.45, -70.67},
	{"Dubai", "middle-east", 25.20, 55.27},
	{"Johannesburg", "africa", -26.20, 28.05},
	{"Lagos", "africa", 6.52, 3.38},
	{"Nairobi", "africa", -1.29, 36.82},
	{"Mumbai", "asia", 19.08, 72.88},
	{"Bangalore", "asia", 12.97, 77.59},
	{"Singapore", "asia", 1.35, 103.82},
	{"Tokyo", "asia", 35.68, 139.69},
	{"Osaka", "asia", 34.69, 135.50},
	{"Seoul", "asia", 37.57, 126.98},
	{"Shanghai", "asia", 31.23, 121.47},
	{"Sydney", "oceania", -33.87, 151.21},
	{"Melbourne", "oceania", -37.81, 144.96},
	{"Auckland", "oceania", -36.85, 174.76},
}

// Labels are the site's labels in the hub: its place (lat/lon put it on the
// UI's map), hardware, Kubernetes distribution and node count, and
// source=sim, which desired state selects on to tell simulated sites from
// real ones in the dev fleet (#37).
func (s *Site) Labels() map[string]string {
	return map[string]string{
		"lat": strconv.FormatFloat(s.Place.Lat, 'f', 3, 64), "lon": strconv.FormatFloat(s.Place.Lon, 'f', 3, 64),
		"city": s.Place.City, "region": s.Place.Region, "hardware": s.Profile.Hardware.Vendor, "k8s": s.Profile.K8s,
		"nodes": strconv.Itoa(len(s.NodeNames)), "source": "sim",
	}
}

// Fleet is a deterministic set of sites.
type Fleet struct {
	Name  string
	Sites []*Site
}

// FleetOptions change what a fleet's sites report.
type FleetOptions struct {
	// Clean turns off the demo drift: no site runs the previous BIOS, has
	// Secure Boot off or is behind on updates. Drift scenarios (#37) start
	// from a clean fleet; the demo keeps the drift so it has something to show.
	Clean bool
}

// NewFleet generates n sites named site-0001… for fleet, from seed, with
// the demo drift.
func NewFleet(fleet string, n int, seed uint64) *Fleet {
	return NewFleetWith(fleet, n, seed, FleetOptions{})
}

// NewFleetWith is NewFleet with options. The options change no site's
// profile, name or place: the same seed gives the same sites either way.
func NewFleetWith(fleet string, n int, seed uint64, opts FleetOptions) *Fleet {
	f := &Fleet{Name: fleet, Sites: make([]*Site, 0, n)}
	sh := newShared()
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
		place := places[r.IntN(len(places))]
		place.Lat += (r.Float64() - 0.5) * 1.6 // a few tens of km around the city
		place.Lon += (r.Float64() - 0.5) * 1.6
		site := &Site{
			Fleet: fleet, Name: name, Cluster: "edge-1",
			Profile: Profile{
				Hardware: hw, OS: osv.name, OSVersion: osv.version, Kernel: osv.kernel,
				K8s: dist.dist, K8sVersion: dist.version, CNI: "cilium", Nodes: nodes,
			},
			Place:  place,
			seed:   seed ^ (s << 20),
			shared: sh,
			clean:  opts.Clean,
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
	agents := []*Agent{newAgent(s, agentv1.AgentMode_AGENT_MODE_CLUSTER, -1, s.seed)}
	for i := range s.NodeNames {
		agents = append(agents, newAgent(s, agentv1.AgentMode_AGENT_MODE_NODE, i, s.seed+uint64(i)+1))
	}
	return agents
}
