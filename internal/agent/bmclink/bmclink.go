// Package bmclink is the node agent's link helper (`bp-agent bmc-link`,
// ADR-0017): it brings up the host side of the BMC's Redfish Host Interface
// when nothing else has, so the BMC helper can reach the BMC.
//
// It does the minimum, and only on the NIC that SMBIOS type 42 names: link
// up and one address on the BMC's subnet (static from the record, a stable
// link-local address, or a DHCP lease from the BMC). It leaves a NIC alone
// if it is already configured or NetworkManager, wicked or systemd-networkd
// manages it; it never touches another interface, adds no route beyond
// that subnet's own and never touches the default route. systemd runs it
// per connection with CAP_NET_ADMIN and no credentials; it takes no input.
package bmclink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

// DefaultSocket is where systemd listens for the helper (bp-agent-bmc-link.socket).
const DefaultSocket = "/run/bp-agent-bmc-link.sock"

// ReportVersion is the version of the Report format.
const ReportVersion = 1

// Link states (fwinv.Link.State).
const (
	StateAlready       = "already-configured"
	StateConfigured    = "configured"
	StateManaged       = "managed-elsewhere"
	StateDisabled      = "disabled"
	StateNotApplicable = "not-applicable" // no SMBIOS or no Redfish host interface
	StateNotFound      = "not-found"      // the record names a NIC the host doesn't have
	StateFailed        = "failed"
)

// minPrefix is the widest subnet the helper will put on the NIC: the IPv4
// link-local /16. A record claiming more would route traffic for other
// networks into the BMC.
const minPrefix = 16

// Report is what the helper hands the agent.
type Report struct {
	Version int        `json:"version"`
	Link    fwinv.Link `json:"link"`
}

// Iface is a network interface's current state.
type Iface struct {
	Index int
	Name  string
	Up    bool
	Addrs []*net.IPNet
}

// Links reads the host's interfaces (net.Interfaces in production).
type Links interface {
	Interfaces() ([]Iface, error)
}

// Netlink makes the helper's only changes to the host.
type Netlink interface {
	// LinkUp sets the interface administratively up.
	LinkUp(ctx context.Context, index int) error
	// AddAddress adds (or refreshes) an IPv4 address; valid 0 is forever.
	AddAddress(ctx context.Context, index int, addr *net.IPNet, linkScope bool, valid time.Duration) error
}

// Lease is an address a DHCP server gave the host.
type Lease struct {
	Addr  *net.IPNet
	Valid time.Duration // 0: infinite
}

// DHCP gets a lease on the NIC, on the BMC's subnet.
type DHCP interface {
	Acquire(ctx context.Context, nic hostif.NIC, service *net.IPNet) (Lease, error)
}

// Sources are what the helper reads and changes.
type Sources struct {
	Root    fs.FS // the host filesystem: SMBIOS, sysfs, network managers' state
	Getenv  func(string) string
	Links   Links
	Netlink Netlink
	DHCP    DHCP // nil: DHCP host interfaces fail
}

// Ensure brings the Host Interface link up if it needs to and may, and says
// what it found and did.
func Ensure(ctx context.Context, src Sources) fwinv.Link {
	switch v := strings.TrimSpace(src.Getenv("BP_BMC_CONFIGURE_LINK")); v {
	case "", "auto":
	case "off":
		return fwinv.Link{State: StateDisabled, Message: "BP_BMC_CONFIGURE_LINK=off"}
	default:
		return fwinv.Link{State: StateFailed, Message: fmt.Sprintf("BP_BMC_CONFIGURE_LINK must be auto or off, got %q", v)}
	}
	switch strings.TrimSpace(src.Getenv("BP_BMC_ACCESS")) {
	case "off", "relay":
		return fwinv.Link{State: StateDisabled, Message: "BP_BMC_ACCESS doesn't use the Host Interface"}
	}
	his, err := hostif.Read(src.Root)
	if errors.Is(err, hostif.ErrNoSMBIOS) || errors.Is(err, hostif.ErrNoHostInterface) {
		return fwinv.Link{State: StateNotApplicable, Message: err.Error()}
	}
	if err != nil {
		return fwinv.Link{State: StateFailed, Message: err.Error()}
	}
	hi, rec, ok := pick(his)
	if !ok {
		return fwinv.Link{State: StateFailed, Message: "the Redfish host interface record has no service address"}
	}
	nic, err := hostif.FindNIC(src.Root, hi.Device)
	if err != nil {
		return fwinv.Link{State: StateNotFound, Message: err.Error() + ": is the Host Interface turned on in the BMC?"}
	}
	l := ensure(ctx, src, nic, rec)
	l.Interface = nic.Name
	return l
}

// pick chooses the first record with a service address.
func pick(his []hostif.HostInterface) (hostif.HostInterface, hostif.Redfish, bool) {
	for _, hi := range his {
		for _, r := range hi.Redfish {
			if r.ServiceIP != nil {
				return hi, r, true
			}
		}
	}
	return hostif.HostInterface{}, hostif.Redfish{}, false
}

func ensure(ctx context.Context, src Sources, nic hostif.NIC, rec hostif.Redfish) fwinv.Link {
	if rec.VLAN != 0 {
		return fwinv.Link{State: StateFailed, Message: fmt.Sprintf("the host interface uses VLAN %d, which isn't supported yet", rec.VLAN)}
	}
	ifaces, err := src.Links.Interfaces()
	if err != nil {
		return fwinv.Link{State: StateFailed, Message: "listing interfaces: " + err.Error()}
	}
	cur, ok := find(ifaces, nic.Index)
	if !ok {
		return fwinv.Link{State: StateNotFound, Message: "the host interface NIC disappeared"}
	}
	svc := rec.ServiceNet()
	v6 := rec.ServiceIP.To4() == nil
	if a := addrIn(cur.Addrs, svc); cur.Up && (v6 || a != nil) {
		l := fwinv.Link{State: StateAlready}
		if a != nil {
			l.Address = a.String()
		}
		return l
	}
	if m := manager(src.Root, nic); m != "" {
		return fwinv.Link{State: StateManaged, Manager: m, Message: m + " manages " + nic.Name + "; Blueprint leaves it alone"}
	}
	if v6 {
		// The kernel adds the IPv6 link-local address once the link is up.
		if uerr := src.Netlink.LinkUp(ctx, nic.Index); uerr != nil {
			return fwinv.Link{State: StateFailed, Message: "setting the link up: " + uerr.Error()}
		}
		return fwinv.Link{State: StateConfigured}
	}
	// Decide the address before changing anything, unless only the BMC's
	// DHCP server can say, which needs the link up.
	dhcp := rec.HostAssign == hostif.AssignDHCP
	if dhcp {
		if uerr := src.Netlink.LinkUp(ctx, nic.Index); uerr != nil {
			return fwinv.Link{State: StateFailed, Message: "setting the link up: " + uerr.Error()}
		}
	}
	addr, valid, err := hostAddress(ctx, src.DHCP, rec, nic, svc)
	if err != nil {
		return fwinv.Link{State: StateFailed, Message: err.Error()}
	}
	if other := overlap(ifaces, nic.Index, addr); other != "" {
		return fwinv.Link{State: StateFailed, Message: fmt.Sprintf("%s overlaps an address on %s; not adding it", addr, other)}
	}
	if !dhcp {
		if uerr := src.Netlink.LinkUp(ctx, nic.Index); uerr != nil {
			return fwinv.Link{State: StateFailed, Message: "setting the link up: " + uerr.Error()}
		}
	}
	if err := src.Netlink.AddAddress(ctx, nic.Index, addr, addr.IP.IsLinkLocalUnicast(), valid); err != nil {
		return fwinv.Link{State: StateFailed, Message: "adding " + addr.String() + ": " + err.Error()}
	}
	return fwinv.Link{State: StateConfigured, Address: addr.String()}
}

func find(ifaces []Iface, index int) (Iface, bool) {
	for _, i := range ifaces {
		if i.Index == index {
			return i, true
		}
	}
	return Iface{}, false
}

func addrIn(addrs []*net.IPNet, n *net.IPNet) *net.IPNet {
	for _, a := range addrs {
		if a.IP.To4() != nil && n.Contains(a.IP) {
			return a
		}
	}
	return nil
}

// overlap names another interface with an address on addr's subnet: adding
// it would make two routes for one network.
func overlap(ifaces []Iface, index int, addr *net.IPNet) string {
	subnet := &net.IPNet{IP: addr.IP.Mask(addr.Mask), Mask: addr.Mask}
	for _, i := range ifaces {
		if i.Index == index {
			continue
		}
		for _, a := range i.Addrs {
			if subnet.Contains(a.IP) || a.Contains(addr.IP) {
				return i.Name
			}
		}
	}
	return ""
}

// hostAddress decides the host side's address from the record's
// assignment type, refusing anything wider than minPrefix or not on the
// BMC's subnet.
func hostAddress(ctx context.Context, dhcp DHCP, rec hostif.Redfish, nic hostif.NIC, svc *net.IPNet) (*net.IPNet, time.Duration, error) {
	var addr *net.IPNet
	var valid time.Duration
	switch {
	case rec.HostAssign == hostif.AssignDHCP:
		if dhcp == nil {
			return nil, 0, errors.New("the host interface uses DHCP, which this helper can't do")
		}
		lease, err := dhcp.Acquire(ctx, nic, svc)
		if err != nil {
			return nil, 0, fmt.Errorf("DHCP from the BMC: %w", err)
		}
		addr, valid = lease.Addr, lease.Valid
	case rec.HostAssign == hostif.AssignStatic || (rec.HostIP != nil && !rec.ServiceIP.IsLinkLocalUnicast()):
		if rec.HostIP == nil || rec.HostIP.To4() == nil {
			return nil, 0, errors.New("the host interface record gives no IPv4 host address")
		}
		mask := rec.HostMask
		if len(mask) != net.IPv4len {
			mask = svc.Mask
		}
		addr = &net.IPNet{IP: rec.HostIP.To4(), Mask: mask}
	case rec.ServiceIP.IsLinkLocalUnicast():
		addr = &net.IPNet{IP: linkLocal(nic.MAC, rec.ServiceIP), Mask: net.CIDRMask(16, 32)}
	default:
		return nil, 0, fmt.Errorf("can't choose a host address: assignment type %d and a BMC at %s", rec.HostAssign, rec.ServiceIP)
	}
	if ones, _ := addr.Mask.Size(); ones < minPrefix {
		return nil, 0, fmt.Errorf("refusing %s: wider than a /%d", addr, minPrefix)
	}
	subnet := &net.IPNet{IP: addr.IP.Mask(addr.Mask), Mask: addr.Mask}
	if !subnet.Contains(rec.ServiceIP) || addr.IP.Equal(rec.ServiceIP) {
		return nil, 0, fmt.Errorf("refusing %s: not a host address on the BMC's subnet (%s)", addr, rec.ServiceIP)
	}
	return addr, valid, nil
}

// linkLocal is a stable IPv4 link-local address for a NIC (RFC 3927's range,
// 169.254.1.0-169.254.254.255), never the BMC's own.
func linkLocal(mac net.HardwareAddr, bmc net.IP) net.IP {
	h := fnv.New32a()
	_, _ = h.Write(mac)
	v := h.Sum32()
	ip := net.IPv4(169, 254, byte(1+v%254), byte(v>>8&0xff)).To4()
	if ip.Equal(bmc.To4()) {
		ip[3] ^= 1
	}
	return ip
}

// manager names the network manager that manages the NIC, if one does.
func manager(root fs.FS, nic hostif.NIC) string {
	idx := strconv.Itoa(nic.Index)
	if _, err := fs.Stat(root, "run/NetworkManager"); err == nil {
		// NetworkManager records each device it knows; one it hasn't
		// recorded yet it will likely take (its default policy).
		b, err := fs.ReadFile(root, "run/NetworkManager/devices/"+idx)
		if err != nil || !bytes.Contains(b, []byte("managed=false")) {
			return "NetworkManager"
		}
	}
	if _, err := fs.Stat(root, "etc/sysconfig/network/ifcfg-"+nic.Name); err == nil {
		return "wicked"
	}
	if b, err := fs.ReadFile(root, "run/systemd/netif/links/"+idx); err == nil &&
		bytes.Contains(b, []byte("ADMIN_STATE=")) && !bytes.Contains(b, []byte("ADMIN_STATE=unmanaged")) {
		return "systemd-networkd"
	}
	return ""
}

// Serve is the helper: it writes its report to w as JSON.
func Serve(ctx context.Context, w io.Writer, src Sources) error {
	if err := json.NewEncoder(w).Encode(Report{Version: ReportVersion, Link: Ensure(ctx, src)}); err != nil {
		return fmt.Errorf("writing the link report: %w", err)
	}
	return nil
}
