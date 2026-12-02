package bmclink

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

// rec is a Redfish-over-IP record for the test table.
type rec struct {
	assign           byte
	host, hostMask   string
	service, svcMask string
	vlan             uint32
}

var mac = net.HardwareAddr{0x4c, 0xd9, 0x8f, 0, 0, 1}

// table builds an SMBIOS table: one USB v2 host interface (413c:a102 with
// mac) and r.
func table(r rec) []byte {
	d := make([]byte, 91)
	d[16] = r.assign
	put := func(off int, ip, mask string) byte {
		a := net.ParseIP(ip)
		if a == nil {
			return 0
		}
		if v4 := a.To4(); v4 != nil {
			copy(d[off:], v4)
			if m := net.ParseIP(mask); m != nil {
				copy(d[off+16:], m.To4())
			}
			return 1
		}
		copy(d[off:], a)
		if m := net.ParseIP(mask); m != nil {
			copy(d[off+16:], m)
		}
		return 2
	}
	d[17] = put(18, r.host, r.hostMask)
	d[51] = put(52, r.service, r.svcMask)
	binary.LittleEndian.PutUint16(d[84:], 443)
	binary.LittleEndian.PutUint32(d[86:], r.vlan)
	dev := append([]byte{0x04, 17, 0x3c, 0x41, 0x02, 0xa1, 0}, mac...)
	dev = append(dev, 0, 0, 0, 0)
	body := append([]byte{0x40, byte(len(dev))}, dev...)
	body = append(body, 1, 0x04, byte(len(d)))
	body = append(body, d...)
	t := append([]byte{42, byte(4 + len(body)), 0, 0}, body...)
	return append(t, 0, 0, 127, 4, 0, 0, 0, 0)
}

// host is a filesystem with the table and the USB NIC "idrac" (index 3).
func host(r rec, extra map[string]string) fstest.MapFS {
	root := fstest.MapFS{
		hostif.DMITable:                     {Data: table(r)},
		"sys/class/net/idrac/ifindex":       {Data: []byte("3\n")},
		"sys/class/net/idrac/address":       {Data: []byte(mac.String() + "\n")},
		"sys/class/net/idrac/device/uevent": {Data: []byte("PRODUCT=413c/a102/0\n")},
	}
	for k, v := range extra {
		root[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return root
}

type fakeLinks struct {
	ifaces []Iface
	err    error
}

func (f fakeLinks) Interfaces() ([]Iface, error) { return f.ifaces, f.err }

type fakeNetlink struct {
	calls   []string
	upErr   error
	addrErr error
}

func (f *fakeNetlink) LinkUp(_ context.Context, index int) error {
	f.calls = append(f.calls, "up "+itoa(index))
	return f.upErr
}

func (f *fakeNetlink) AddAddress(_ context.Context, index int, addr *net.IPNet, linkScope bool, valid time.Duration) error {
	scope := "global"
	if linkScope {
		scope = "link"
	}
	f.calls = append(f.calls, "addr "+itoa(index)+" "+addr.String()+" "+scope+" "+valid.String())
	return f.addrErr
}

func itoa(i int) string { return string(rune('0' + i)) }

type fakeDHCP struct {
	lease Lease
	err   error
}

func (f fakeDHCP) Acquire(context.Context, hostif.NIC, *net.IPNet) (Lease, error) {
	return f.lease, f.err
}

func cidr(s string) *net.IPNet {
	ip, n, _ := net.ParseCIDR(s)
	n.IP = ip
	return n
}

var (
	idracStatic = rec{assign: hostif.AssignStatic, host: "169.254.1.2", hostMask: "255.255.255.0", service: "169.254.1.1", svcMask: "255.255.255.0"}
	iloStatic   = rec{assign: hostif.AssignStatic, host: "16.1.15.2", hostMask: "255.255.255.252", service: "16.1.15.1", svcMask: "255.255.255.252"}
	iloDHCP     = rec{assign: hostif.AssignDHCP, service: "16.1.15.1", svcMask: "255.255.255.252"}
	autoLL      = rec{assign: hostif.AssignAuto, service: "169.254.0.1"}
	v6          = rec{assign: hostif.AssignAuto, service: "fe80::1", svcMask: "ffff:ffff:ffff:ffff::"}
	down        = Iface{Index: 3, Name: "idrac"}
	eth0        = Iface{Index: 2, Name: "eth0", Up: true, Addrs: []*net.IPNet{cidr("192.168.1.10/24")}}
)

func TestEnsure(t *testing.T) {
	t.Parallel()
	llAddr := (&net.IPNet{IP: linkLocal(mac, net.ParseIP("169.254.0.1")), Mask: net.CIDRMask(16, 32)}).String()
	tests := []struct {
		name    string
		env     map[string]string
		root    fstest.MapFS
		links   fakeLinks
		nl      fakeNetlink
		dhcp    DHCP
		state   string
		manager string
		address string
		calls   []string
		msg     string
	}{
		{name: "off", env: map[string]string{"BP_BMC_CONFIGURE_LINK": "off"}, root: host(idracStatic, nil), state: StateDisabled},
		{name: "bad setting", env: map[string]string{"BP_BMC_CONFIGURE_LINK": "yes"}, root: host(idracStatic, nil), state: StateFailed},
		{name: "relay access", env: map[string]string{"BP_BMC_ACCESS": "relay"}, root: host(idracStatic, nil), state: StateDisabled},
		{name: "Raspberry Pi", root: fstest.MapFS{}, state: StateNotApplicable},
		{name: "no host interface", root: fstest.MapFS{hostif.DMITable: {Data: []byte{127, 4, 0, 0, 0, 0}}}, state: StateNotApplicable},
		{name: "malformed SMBIOS", root: fstest.MapFS{hostif.DMITable: {Data: []byte{42, 2, 0, 0, 0, 0}}}, state: StateFailed},
		{name: "record without a service address", root: host(rec{assign: hostif.AssignDHCP}, nil), state: StateFailed},
		{name: "NIC missing (Host Interface off in the BMC)", root: fstest.MapFS{hostif.DMITable: {Data: table(idracStatic)}, "sys/class/net/lo/ifindex": {Data: []byte("1")}}, state: StateNotFound, msg: "turned on"},
		{name: "VLAN", root: host(rec{assign: hostif.AssignStatic, host: "169.254.1.2", service: "169.254.1.1", vlan: 7}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed, msg: "VLAN 7"},
		{name: "listing fails", root: host(idracStatic, nil), links: fakeLinks{err: errors.New("boom")}, state: StateFailed},
		{name: "NIC gone from the kernel", root: host(idracStatic, nil), links: fakeLinks{ifaces: []Iface{eth0}}, state: StateNotFound},
		{
			name: "already configured, even if NetworkManager manages it", root: host(idracStatic, map[string]string{"run/NetworkManager/devices/3": "[device]\nmanaged=true\n"}),
			links: fakeLinks{ifaces: []Iface{eth0, {Index: 3, Name: "idrac", Up: true, Addrs: []*net.IPNet{cidr("169.254.1.2/24")}}}},
			state: StateAlready, address: "169.254.1.2/24",
		},
		{name: "NetworkManager manages it", root: host(idracStatic, map[string]string{"run/NetworkManager/devices/3": "[device]\nmanaged=true\n"}), links: fakeLinks{ifaces: []Iface{down}}, state: StateManaged, manager: "NetworkManager"},
		{name: "NetworkManager hasn't seen it yet", root: host(idracStatic, map[string]string{"run/NetworkManager/devices/2": "managed=true"}), links: fakeLinks{ifaces: []Iface{down}}, state: StateManaged, manager: "NetworkManager"},
		{
			name: "NetworkManager leaves it unmanaged", root: host(idracStatic, map[string]string{"run/NetworkManager/devices/3": "[device]\nmanaged=false\n"}),
			links: fakeLinks{ifaces: []Iface{eth0, down}}, state: StateConfigured, address: "169.254.1.2/24",
			calls: []string{"up 3", "addr 3 169.254.1.2/24 link 0s"},
		},
		{name: "wicked manages it", root: host(idracStatic, map[string]string{"etc/sysconfig/network/ifcfg-idrac": "BOOTPROTO=dhcp\n"}), links: fakeLinks{ifaces: []Iface{down}}, state: StateManaged, manager: "wicked"},
		{name: "systemd-networkd manages it", root: host(idracStatic, map[string]string{"run/systemd/netif/links/3": "ADMIN_STATE=configured\n"}), links: fakeLinks{ifaces: []Iface{down}}, state: StateManaged, manager: "systemd-networkd"},
		{
			name: "systemd-networkd leaves it unmanaged", root: host(idracStatic, map[string]string{"run/systemd/netif/links/3": "ADMIN_STATE=unmanaged\n"}),
			links: fakeLinks{ifaces: []Iface{down}}, state: StateConfigured, calls: []string{"up 3", "addr 3 169.254.1.2/24 link 0s"},
		},
		{name: "iLO static", root: host(iloStatic, nil), links: fakeLinks{ifaces: []Iface{eth0, down}}, state: StateConfigured, address: "16.1.15.2/30", calls: []string{"up 3", "addr 3 16.1.15.2/30 global 0s"}},
		{name: "static without a host mask uses the BMC's", root: host(rec{assign: hostif.AssignStatic, host: "16.1.15.2", service: "16.1.15.1", svcMask: "255.255.255.252"}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateConfigured, address: "16.1.15.2/30"},
		{name: "auto-configure: stable link-local", root: host(autoLL, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateConfigured, address: llAddr, calls: []string{"up 3", "addr 3 " + llAddr + " link 0s"}},
		{
			name: "DHCP", root: host(iloDHCP, nil), links: fakeLinks{ifaces: []Iface{down}}, dhcp: fakeDHCP{lease: Lease{Addr: cidr("16.1.15.2/30"), Valid: time.Hour}},
			state: StateConfigured, address: "16.1.15.2/30", calls: []string{"up 3", "addr 3 16.1.15.2/30 global 1h0m0s"},
		},
		{name: "DHCP not available", root: host(iloDHCP, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed, calls: []string{"up 3"}},
		{name: "DHCP fails", root: host(iloDHCP, nil), links: fakeLinks{ifaces: []Iface{down}}, dhcp: fakeDHCP{err: errors.New("no offer")}, state: StateFailed, msg: "no offer"},
		{name: "DHCP lease off the BMC's subnet", root: host(iloDHCP, nil), links: fakeLinks{ifaces: []Iface{down}}, dhcp: fakeDHCP{lease: Lease{Addr: cidr("10.0.0.5/24")}}, state: StateFailed, msg: "refusing"},
		{name: "host address off the BMC's subnet", root: host(rec{assign: hostif.AssignStatic, host: "10.0.0.2", hostMask: "255.255.255.0", service: "16.1.15.1"}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed, msg: "refusing", calls: nil},
		{name: "subnet wider than a /16", root: host(rec{assign: hostif.AssignStatic, host: "16.1.15.2", hostMask: "255.0.0.0", service: "16.1.15.1"}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed, msg: "wider"},
		{name: "host address is the BMC's", root: host(rec{assign: hostif.AssignStatic, host: "16.1.15.1", hostMask: "255.255.255.252", service: "16.1.15.1"}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed},
		{name: "static without a host address", root: host(rec{assign: hostif.AssignStatic, service: "16.1.15.1"}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed},
		{name: "unknown assignment, routable BMC, no host address", root: host(rec{assign: hostif.AssignUnknown, service: "16.1.15.1"}, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateFailed},
		{
			name: "subnet already on another interface", root: host(autoLL, nil),
			links: fakeLinks{ifaces: []Iface{{Index: 2, Name: "eth0", Up: true, Addrs: []*net.IPNet{cidr("169.254.77.7/16")}}, down}}, state: StateFailed, msg: "eth0",
		},
		{name: "link up fails", root: host(idracStatic, nil), links: fakeLinks{ifaces: []Iface{down}}, nl: fakeNetlink{upErr: errors.New("EPERM")}, state: StateFailed, msg: "EPERM"},
		{name: "DHCP link up fails", root: host(iloDHCP, nil), links: fakeLinks{ifaces: []Iface{down}}, nl: fakeNetlink{upErr: errors.New("EPERM")}, state: StateFailed},
		{name: "address fails", root: host(idracStatic, nil), links: fakeLinks{ifaces: []Iface{down}}, nl: fakeNetlink{addrErr: errors.New("EEXIST")}, state: StateFailed, msg: "EEXIST"},
		{name: "IPv6 link-local: link up only", root: host(v6, nil), links: fakeLinks{ifaces: []Iface{down}}, state: StateConfigured, calls: []string{"up 3"}},
		{name: "IPv6 link-local: already up", root: host(v6, nil), links: fakeLinks{ifaces: []Iface{{Index: 3, Name: "idrac", Up: true}}}, state: StateAlready},
		{name: "IPv6 link up fails", root: host(v6, nil), links: fakeLinks{ifaces: []Iface{down}}, nl: fakeNetlink{upErr: errors.New("EPERM")}, state: StateFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			nl := tt.nl
			src := Sources{Root: tt.root, Getenv: func(k string) string { return tt.env[k] }, Links: tt.links, Netlink: &nl, DHCP: tt.dhcp}
			l := Ensure(t.Context(), src)
			if l.State != tt.state || l.Manager != tt.manager || (tt.address != "" && l.Address != tt.address) || !strings.Contains(l.Message, tt.msg) {
				t.Errorf("Ensure() = %+v, want state %s manager %q address %q message ~%q", l, tt.state, tt.manager, tt.address, tt.msg)
			}
			if tt.calls != nil && strings.Join(nl.calls, "; ") != strings.Join(tt.calls, "; ") {
				t.Errorf("netlink calls = %q, want %q", nl.calls, tt.calls)
			}
			if (tt.state == StateManaged || tt.state == StateAlready || tt.state == StateDisabled || tt.state == StateNotApplicable) && len(nl.calls) > 0 {
				t.Errorf("changed the host although it shouldn't: %q", nl.calls)
			}
			if strings.HasPrefix(tt.name, "host address off") && len(nl.calls) > 0 {
				t.Errorf("link set up before the address was validated: %q", nl.calls)
			}
		})
	}
}

func TestLinkLocal(t *testing.T) {
	t.Parallel()
	a := linkLocal(mac, net.ParseIP("169.254.0.1"))
	if !a.IsLinkLocalUnicast() || a[2] == 0 || a[2] == 255 || !a.Equal(linkLocal(mac, net.ParseIP("169.254.0.1"))) {
		t.Errorf("linkLocal = %s", a)
	}
	if b := linkLocal(mac, a); b.Equal(a) {
		t.Errorf("linkLocal chose the BMC's own address %s", b)
	}
}
