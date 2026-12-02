package hostif

import (
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
)

// Fixtures are built from DSP0134 (SMBIOS 3.x, type 42) and DSP0270 (Redfish
// Host Interface) layouts. The vendor IDs and addresses are modelled on what
// Dell's iDRAC USB NIC and HPE's iLO virtual NIC publish; real tables are
// checked by hand on lab hardware.

// structure is one SMBIOS structure: formatted area plus string set.
func structure(typ byte, handle uint16, body []byte, strs ...string) []byte {
	b := []byte{typ, byte(4 + len(body)), 0, 0}
	binary.LittleEndian.PutUint16(b[2:], handle)
	b = append(b, body...)
	if len(strs) == 0 {
		return append(b, 0, 0)
	}
	for _, s := range strs {
		b = append(append(b, s...), 0)
	}
	return append(b, 0)
}

func ip16(s string) []byte {
	out := make([]byte, 16)
	ip := net.ParseIP(s)
	if v4 := ip.To4(); v4 != nil {
		copy(out, v4)
	} else {
		copy(out, ip)
	}
	return out
}

type redfishRec struct {
	hostAssign, hostFmt byte
	hostIP, hostMask    string
	svcAssign, svcFmt   byte
	svcIP, svcMask      string
	port                uint16
	vlan                uint32
	hostname            string
}

func (r redfishRec) bytes() []byte {
	uuid := []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	d := append([]byte{}, uuid...)
	d = append(d, r.hostAssign, r.hostFmt)
	d = append(d, ip16(r.hostIP)...)
	d = append(d, ip16(r.hostMask)...)
	d = append(d, r.svcAssign, r.svcFmt)
	d = append(d, ip16(r.svcIP)...)
	d = append(d, ip16(r.svcMask)...)
	d = binary.LittleEndian.AppendUint16(d, r.port)
	d = binary.LittleEndian.AppendUint32(d, r.vlan)
	d = append(d, byte(len(r.hostname)))
	d = append(d, r.hostname...)
	return append([]byte{protoRedfishOverIP, byte(len(d))}, d...)
}

func type42(ifData []byte, records ...[]byte) []byte {
	body := []byte{ifTypeNetwork, byte(len(ifData))}
	body = append(body, ifData...)
	body = append(body, byte(len(records)))
	for _, r := range records {
		body = append(body, r...)
	}
	return structure(42, 0x2a00, body)
}

func le16(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

var (
	bios      = structure(0, 0, make([]byte, 0x14), "Dell Inc.", "2.4.4")
	end       = structure(127, 0xffff, nil)
	idrac     = cat([]byte{devUSB}, le16(0x413c), le16(0xa102), []byte{6, 6, 3}, []byte{'X', 0, '1', 0})
	staticRec = redfishRec{
		hostAssign: AssignStatic, hostFmt: 1, hostIP: "169.254.1.2", hostMask: "255.255.255.0",
		svcAssign: AssignStatic, svcFmt: 1, svcIP: "169.254.1.1", svcMask: "255.255.255.0", port: 443,
	}
	iloMAC  = net.HardwareAddr{0x0a, 0x94, 0xef, 0x12, 0x34, 0x56}
	ilo     = cat([]byte{devUSBv2, 17}, le16(0x03f0), le16(0x2927), []byte{0}, iloMAC, le16(1), le16(0x2b00))
	dhcpRec = redfishRec{
		hostAssign: AssignDHCP, hostFmt: 1, hostIP: "0.0.0.0", hostMask: "0.0.0.0",
		svcAssign: AssignStatic, svcFmt: 1, svcIP: "16.1.15.1", svcMask: "255.255.255.252", port: 443, hostname: "ilo.local",
	}
	pciMAC  = net.HardwareAddr{0x02, 0, 0, 0, 0, 1}
	pciV2   = cat([]byte{devPCIv2, 24}, le16(0x8086), le16(0x1533), le16(0x15d9), le16(0x1533), pciMAC, le16(0), []byte{3, 0}, le16(0), le16(0))
	ipv6Rec = redfishRec{
		hostAssign: AssignAuto, hostFmt: 2, hostIP: "::", hostMask: "::",
		svcAssign: AssignStatic, svcFmt: 2, svcIP: "fe80::1", svcMask: "ffff:ffff:ffff:ffff::", port: 8443, vlan: 0,
	}
)

func TestParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		dmi     []byte
		want    []HostInterface
		wantErr bool
	}{
		{name: "no type 42", dmi: cat(bios, end), want: nil},
		{
			name: "iDRAC-style USB NIC, static host address",
			dmi:  cat(bios, type42(idrac, staticRec.bytes()), end),
			want: []HostInterface{{
				Device: Device{Type: devUSB, Kind: KindUSB, VendorID: 0x413c, ProductID: 0xa102, Serial: "X1"},
				Redfish: []Redfish{{
					ServiceUUID: "00112233-4455-6677-8899-aabbccddeeff",
					HostAssign:  AssignStatic, HostIP: net.ParseIP("169.254.1.2").To4(), HostMask: net.CIDRMask(24, 32),
					ServiceIP: net.ParseIP("169.254.1.1").To4(), ServiceMask: net.CIDRMask(24, 32), Port: 443,
				}},
			}},
		},
		{
			name: "iLO-style USB v2 NIC with MAC and credential bootstrapping, DHCP",
			dmi:  cat(type42(ilo, dhcpRec.bytes()), end),
			want: []HostInterface{{
				Device: Device{Type: devUSBv2, Kind: KindUSB, VendorID: 0x03f0, ProductID: 0x2927, MAC: iloMAC, CredentialBootstrapping: true},
				Redfish: []Redfish{{
					ServiceUUID: "00112233-4455-6677-8899-aabbccddeeff",
					HostAssign:  AssignDHCP, ServiceIP: net.ParseIP("16.1.15.1").To4(), ServiceMask: net.CIDRMask(30, 32),
					Port: 443, Hostname: "ilo.local",
				}},
			}},
		},
		{
			name: "PCI v2 NIC, IPv6 link-local service",
			dmi:  cat(type42(pciV2, ipv6Rec.bytes()), end),
			want: []HostInterface{{
				Device: Device{Type: devPCIv2, Kind: KindPCI, VendorID: 0x8086, ProductID: 0x1533, SubsystemVendorID: 0x15d9, SubsystemID: 0x1533, MAC: pciMAC},
				Redfish: []Redfish{{
					ServiceUUID: "00112233-4455-6677-8899-aabbccddeeff",
					HostAssign:  AssignAuto, ServiceIP: net.ParseIP("fe80::1"), ServiceMask: net.CIDRMask(64, 128), Port: 8443,
				}},
			}},
		},
		{
			name: "PCI v1 NIC; other protocol records and a KCS interface skipped",
			dmi: cat(
				structure(42, 1, []byte{0x02, 0, 0}), // KCS, not a network host interface
				type42(cat([]byte{devPCI}, le16(0x14e4), le16(0x165f), le16(0x1028), le16(0x0639)), []byte{0x02, 1, 0}, staticRec.bytes()),
				end),
			want: []HostInterface{{
				Device:  Device{Type: devPCI, Kind: KindPCI, VendorID: 0x14e4, ProductID: 0x165f, SubsystemVendorID: 0x1028, SubsystemID: 0x0639},
				Redfish: []Redfish{{ServiceUUID: "00112233-4455-6677-8899-aabbccddeeff", HostAssign: AssignStatic, HostIP: net.ParseIP("169.254.1.2").To4(), HostMask: net.CIDRMask(24, 32), ServiceIP: net.ParseIP("169.254.1.1").To4(), ServiceMask: net.CIDRMask(24, 32), Port: 443}},
			}},
		},
		{
			name: "OEM device, no Redfish record",
			dmi:  cat(type42([]byte{0x80, 0x00, 0x00, 0x02, 0xa2}), end),
			want: []HostInterface{{Device: Device{Type: 0x80, Kind: KindOEM, VendorIANA: 0xa2020000}}},
		},
		{name: "stops at end of table", dmi: cat(end, type42(idrac, staticRec.bytes())), want: nil},
		{name: "structure length below header", dmi: []byte{42, 2, 0, 0, 0, 0}, wantErr: true},
		{name: "structure overruns table", dmi: []byte{42, 40, 0, 0, 1}, wantErr: true},
		{name: "unterminated strings", dmi: append(structure(1, 0, nil, "x")[:5], 'y'), wantErr: true},
		{name: "truncated interface data", dmi: cat(structure(42, 1, []byte{ifTypeNetwork, 9, devUSB}), end), wantErr: true},
		{name: "truncated protocol record", dmi: cat(type42(idrac, []byte{protoRedfishOverIP, 91, 0}), end), wantErr: true},
		{name: "short Redfish record", dmi: cat(type42(idrac, []byte{protoRedfishOverIP, 2, 0, 0}), end), wantErr: true},
		{name: "short USB descriptor", dmi: cat(type42([]byte{devUSB, 0x3c}), end), wantErr: true},
		{name: "short USB v2 descriptor", dmi: cat(type42([]byte{devUSBv2, 17, 0}), end), wantErr: true},
		{name: "short PCI descriptor", dmi: cat(type42([]byte{devPCI, 1, 2}), end), wantErr: true},
		{name: "short PCI v2 descriptor", dmi: cat(type42([]byte{devPCIv2, 24, 0}), end), wantErr: true},
		{name: "short OEM descriptor", dmi: cat(type42([]byte{0x80, 1}), end), wantErr: true},
		{name: "empty interface data", dmi: cat(type42(nil), end), wantErr: true},
		{name: "missing protocol count", dmi: cat(structure(42, 1, cat([]byte{ifTypeNetwork, 9, devPCI}, make([]byte, 8))), end), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Parse(tt.dmi)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Parse() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrMalformed) {
				t.Errorf("error %v is not ErrMalformed", err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Parse() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		root    fstest.MapFS
		want    int
		wantErr error
	}{
		{name: "no SMBIOS (Raspberry Pi)", root: fstest.MapFS{}, wantErr: ErrNoSMBIOS},
		{name: "table present, no host interface", root: fstest.MapFS{DMITable: {Data: cat(bios, end)}}, wantErr: ErrNoHostInterface},
		{name: "network host interface without Redfish", root: fstest.MapFS{DMITable: {Data: cat(type42(idrac), end)}}, wantErr: ErrNoHostInterface},
		{name: "malformed", root: fstest.MapFS{DMITable: {Data: []byte{42, 2, 0, 0, 0, 0}}}, wantErr: ErrMalformed},
		{name: "found", root: fstest.MapFS{DMITable: {Data: cat(bios, type42(idrac, staticRec.bytes()), end)}}, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Read(tt.root)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Read() error = %v, want %v", err, tt.wantErr)
			}
			if len(got) != tt.want {
				t.Errorf("Read() = %d interfaces, want %d", len(got), tt.want)
			}
		})
	}
}

func TestRedfishEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		r    Redfish
		want string
	}{
		{"IPv4", Redfish{ServiceIP: net.ParseIP("169.254.1.1"), Port: 443}, "https://169.254.1.1"},
		{"IPv4 other port", Redfish{ServiceIP: net.ParseIP("16.1.15.1"), Port: 8443}, "https://16.1.15.1:8443"},
		{"IPv6 link-local needs a zone", Redfish{ServiceIP: net.ParseIP("fe80::1"), Port: 443}, "https://[fe80::1%25usb0]"},
		{"no port means 443", Redfish{ServiceIP: net.ParseIP("169.254.1.1")}, "https://169.254.1.1"},
		{"no address", Redfish{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.r.Endpoint("usb0"); got != tt.want {
				t.Errorf("Endpoint() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestServiceSubnet(t *testing.T) {
	t.Parallel()
	r := Redfish{ServiceIP: net.ParseIP("16.1.15.1").To4(), ServiceMask: net.CIDRMask(30, 32)}
	if got := r.ServiceNet().String(); got != "16.1.15.0/30" {
		t.Errorf("ServiceNet() = %s", got)
	}
	if (Redfish{}).ServiceNet() != nil {
		t.Error("ServiceNet() of no address should be nil")
	}
	noMask := Redfish{ServiceIP: net.ParseIP("169.254.1.1").To4()}
	if got := noMask.ServiceNet().String(); got != "169.254.0.0/16" {
		t.Errorf("ServiceNet() without a mask = %s, want the link-local /16", got)
	}
}

// FuzzParse checks that no table, however broken, makes Parse panic: the
// table comes from firmware, not from us.
func FuzzParse(f *testing.F) {
	f.Add(cat(bios, type42(idrac, staticRec.bytes()), end))
	f.Add(cat(type42(ilo, dhcpRec.bytes()), end))
	f.Add(cat(type42(pciV2, ipv6Rec.bytes()), end))
	f.Fuzz(func(_ *testing.T, b []byte) {
		_, _ = Parse(b)
	})
}
