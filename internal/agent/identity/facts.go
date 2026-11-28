package identity

import (
	"io/fs"
	"net"
	"sort"
	"strings"
)

// Facts are what a registering machine reports about itself (mirrors the hub's
// registration facts). The hub treats them as untrusted input.
type Facts struct {
	Serial       string   `json:"serial,omitempty"`
	Manufacturer string   `json:"manufacturer,omitempty"`
	Model        string   `json:"model,omitempty"`
	Hostname     string   `json:"hostname,omitempty"`
	MACs         []string `json:"macs,omitempty"`
	Cluster      string   `json:"cluster,omitempty"`
}

// Interface is the part of net.Interface facts collection needs.
type Interface struct {
	Name  string
	MAC   net.HardwareAddr
	Flags net.Flags
}

// FactSources are where facts come from, injectable for tests. Root is the
// host filesystem ("/" via os.DirFS in production).
type FactSources struct {
	Root       fs.FS
	Hostname   func() (string, error)
	Interfaces func() ([]Interface, error)
}

// Virtual interfaces whose MACs change or are shared between machines.
var virtualPrefixes = []string{"lo", "veth", "docker", "br-", "virbr", "cni", "flannel", "cali", "cilium", "vxlan", "tun", "tap", "wg", "kube", "vnet", "dummy"}

// placeholder values firmware ships when nothing was set at the factory.
var placeholders = map[string]bool{
	"": true, "0": true, "none": true, "not specified": true, "to be filled by o.e.m.": true,
	"default string": true, "system serial number": true, "0123456789": true, "n/a": true,
}

// CollectFacts reads the serial, maker and model (DMI on PCs and servers, the
// device tree on Raspberry Pi and other ARM boards), physical MAC addresses and
// the hostname. Missing sources are skipped: the hub needs a serial or a MAC.
func CollectFacts(src FactSources) Facts {
	var f Facts
	read := func(paths ...string) string {
		for _, p := range paths {
			b, err := fs.ReadFile(src.Root, p)
			if err != nil {
				continue
			}
			v := strings.TrimSpace(strings.TrimRight(string(b), "\x00\n"))
			if !placeholders[strings.ToLower(v)] {
				return v
			}
		}
		return ""
	}
	// run/bp-agent/dmi-serial is the root-only DMI serial copied by the systemd
	// unit for the unprivileged agent.
	f.Serial = read("run/bp-agent/dmi-serial", "sys/class/dmi/id/product_serial", "proc/device-tree/serial-number",
		"sys/firmware/devicetree/base/serial-number")
	f.Manufacturer = read("sys/class/dmi/id/sys_vendor")
	f.Model = read("sys/class/dmi/id/product_name", "proc/device-tree/model", "sys/firmware/devicetree/base/model")
	if src.Hostname != nil {
		if h, err := src.Hostname(); err == nil {
			f.Hostname = h
		}
	}
	if src.Interfaces != nil {
		if ifs, err := src.Interfaces(); err == nil {
			f.MACs = physicalMACs(ifs)
		}
	}
	return f
}

func physicalMACs(ifs []Interface) []string {
	seen := map[string]bool{}
	for _, i := range ifs {
		if len(i.MAC) != 6 || i.Flags&net.FlagLoopback != 0 || isVirtual(i.Name) {
			continue
		}
		if i.MAC[0]&0x02 != 0 { // locally administered: random or virtual
			continue
		}
		seen[i.MAC.String()] = true
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}

func isVirtual(name string) bool {
	for _, p := range virtualPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// SystemInterfaces lists the host's network interfaces.
func SystemInterfaces() ([]Interface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]Interface, 0, len(ifs))
	for _, i := range ifs {
		out = append(out, Interface{Name: i.Name, MAC: i.HardwareAddr, Flags: i.Flags})
	}
	return out, nil
}
