// Package hostif finds a BMC's Redfish Host Interface (DMTF DSP0270) from the
// host's SMBIOS table (ADR-0017): the type 42 "Management Controller Host
// Interface" record says which NIC links the host to its BMC (iDRAC's USB
// NIC, iLO's virtual NIC), where the Redfish service listens, and how the
// host side gets its address.
//
// Parsing is pure; Read reads the SMBIOS table through
// an fs.FS rooted at "/", so it is tested with fixture trees.
package hostif

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"strconv"
	"unicode/utf16"
)

// DMITable is the raw SMBIOS structure table, relative to "/" (root-only).
const DMITable = "sys/firmware/dmi/tables/DMI"

// Errors Read returns.
var (
	// ErrNoSMBIOS means the machine has no SMBIOS table at all: a Raspberry
	// Pi or another device-tree machine, which has no BMC.
	ErrNoSMBIOS = errors.New("no SMBIOS table")
	// ErrNoHostInterface means the table has no Redfish Host Interface.
	ErrNoHostInterface = errors.New("no Redfish host interface in SMBIOS")
	// ErrMalformed means the table couldn't be parsed.
	ErrMalformed = errors.New("malformed SMBIOS table")
)

// SMBIOS type 42 constants (DSP0134 §7.43, DSP0270 §8).
const (
	typeHostInterface  = 42
	typeEndOfTable     = 127
	ifTypeNetwork      = 0x40
	protoRedfishOverIP = 0x04
	devUSB             = 0x02
	devPCI             = 0x03
	devUSBv2           = 0x04
	devPCIv2           = 0x05
	devOEMFirst        = 0x80
	redfishRecordMin   = 91
	characteristicCred = 1 << 0 // credential bootstrapping via IPMI is supported
)

// AssignType is how an address is assigned (DSP0270 "Host IP Assignment
// Type" and "Redfish Service IP Discovery Type").
type AssignType = uint8

// Assignment types.
const (
	AssignUnknown      AssignType = 0
	AssignStatic       AssignType = 1
	AssignDHCP         AssignType = 2
	AssignAuto         AssignType = 3 // link-local auto-configuration
	AssignHostSelected AssignType = 4
)

// Device kinds.
const (
	KindUSB = "usb"
	KindPCI = "pci"
	KindOEM = "oem"
)

// Device identifies the host-side NIC of a host interface.
type Device struct {
	Type uint8  `json:"type"`
	Kind string `json:"kind"`
	// VendorID and ProductID are the USB vendor and product, or the PCI
	// vendor and device.
	VendorID          uint16 `json:"vendorId,omitempty"`
	ProductID         uint16 `json:"productId,omitempty"`
	SubsystemVendorID uint16 `json:"subsystemVendorId,omitempty"`
	SubsystemID       uint16 `json:"subsystemId,omitempty"`
	// Serial is a USB v1 descriptor's serial number.
	Serial string `json:"serial,omitempty"`
	// MAC is in v2 descriptors only.
	MAC net.HardwareAddr `json:"mac,omitempty"`
	// CredentialBootstrapping says the BMC can issue host credentials
	// over IPMI (DSP0270 1.3; ADR-0017's planned next step).
	CredentialBootstrapping bool   `json:"credentialBootstrapping,omitempty"`
	VendorIANA              uint32 `json:"vendorIana,omitempty"`
}

// Redfish is a "Redfish over IP" protocol record.
type Redfish struct {
	ServiceUUID string     `json:"serviceUuid"`
	HostAssign  AssignType `json:"hostAssign"`
	// HostIP and HostMask are the host side's address, if the record gives
	// one (static assignment).
	HostIP      net.IP     `json:"hostIp,omitempty"`
	HostMask    net.IPMask `json:"hostMask,omitempty"`
	ServiceIP   net.IP     `json:"serviceIp,omitempty"`
	ServiceMask net.IPMask `json:"serviceMask,omitempty"`
	Port        uint16     `json:"port,omitempty"`
	VLAN        uint32     `json:"vlan,omitempty"`
	Hostname    string     `json:"hostname,omitempty"`
}

// HostInterface is one network host interface and its Redfish records.
type HostInterface struct {
	Device  Device    `json:"device"`
	Redfish []Redfish `json:"redfish,omitempty"`
}

// Read reads and parses the host's SMBIOS table and returns the network host
// interfaces that carry a Redfish service.
func Read(root fs.FS) ([]HostInterface, error) {
	b, err := fs.ReadFile(root, DMITable)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoSMBIOS
	}
	if err != nil {
		return nil, fmt.Errorf("reading the SMBIOS table: %w", err)
	}
	all, err := Parse(b)
	if err != nil {
		return nil, err
	}
	var out []HostInterface
	for _, hi := range all {
		if len(hi.Redfish) > 0 {
			out = append(out, hi)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoHostInterface
	}
	return out, nil
}

// Parse returns the network host interfaces (type 42, interface type 0x40)
// in a raw SMBIOS structure table.
func Parse(table []byte) ([]HostInterface, error) {
	var out []HostInterface
	for off := 0; off+4 <= len(table); {
		typ, length := table[off], int(table[off+1])
		if length < 4 || off+length > len(table) {
			return nil, fmt.Errorf("%w: structure at offset %d has length %d", ErrMalformed, off, length)
		}
		formatted := table[off : off+length]
		// The string set ends with a double NUL (two NULs if there are none).
		end := bytes.Index(table[off+length:], []byte{0, 0})
		if end < 0 {
			return nil, fmt.Errorf("%w: unterminated strings at offset %d", ErrMalformed, off)
		}
		if typ == typeEndOfTable {
			break
		}
		if typ == typeHostInterface {
			hi, ok, err := parseType42(formatted)
			if err != nil {
				return nil, fmt.Errorf("%w: type 42 at offset %d: %w", ErrMalformed, off, err)
			}
			if ok {
				out = append(out, hi)
			}
		}
		off += length + end + 2
	}
	return out, nil
}

func parseType42(f []byte) (HostInterface, bool, error) {
	if len(f) < 6 || f[4] != ifTypeNetwork {
		return HostInterface{}, false, nil // KCS, SMBus and other non-network interfaces
	}
	n := int(f[5])
	if len(f) < 6+n+1 {
		return HostInterface{}, false, errors.New("interface data overruns the structure")
	}
	dev, err := parseDevice(f[6 : 6+n])
	if err != nil {
		return HostInterface{}, false, err
	}
	hi := HostInterface{Device: dev}
	count, rest := int(f[6+n]), f[6+n+1:]
	for range count {
		if len(rest) < 2 || len(rest) < 2+int(rest[1]) {
			return HostInterface{}, false, errors.New("protocol record overruns the structure")
		}
		proto, data := rest[0], rest[2:2+int(rest[1])]
		rest = rest[2+int(rest[1]):]
		if proto != protoRedfishOverIP {
			continue
		}
		r, err := parseRedfish(data)
		if err != nil {
			return HostInterface{}, false, err
		}
		hi.Redfish = append(hi.Redfish, r)
	}
	return hi, true, nil
}

func parseDevice(d []byte) (Device, error) {
	if len(d) == 0 {
		return Device{}, errors.New("no device type")
	}
	le := binary.LittleEndian
	dev := Device{Type: d[0]}
	short := fmt.Errorf("device descriptor type %#x too short (%d bytes)", d[0], len(d))
	switch {
	case d[0] == devUSB:
		if len(d) < 6 {
			return Device{}, short
		}
		dev.Kind, dev.VendorID, dev.ProductID = KindUSB, le.Uint16(d[1:]), le.Uint16(d[3:])
		if n := int(d[5]); n > 0 && len(d) >= 6+n {
			dev.Serial = usbString(d[6 : 6+n])
		}
	case d[0] == devPCI:
		if len(d) < 9 {
			return Device{}, short
		}
		dev.Kind, dev.VendorID, dev.ProductID = KindPCI, le.Uint16(d[1:]), le.Uint16(d[3:])
		dev.SubsystemVendorID, dev.SubsystemID = le.Uint16(d[5:]), le.Uint16(d[7:])
	case d[0] == devUSBv2:
		// Length, VID, PID, serial string index, MAC, characteristics, credential handle.
		if len(d) < 17 {
			return Device{}, short
		}
		dev.Kind, dev.VendorID, dev.ProductID = KindUSB, le.Uint16(d[2:]), le.Uint16(d[4:])
		dev.MAC = net.HardwareAddr(bytes.Clone(d[7:13]))
		dev.CredentialBootstrapping = le.Uint16(d[13:])&characteristicCred != 0
	case d[0] == devPCIv2:
		// Length, VID, DID, SVID, SSID, MAC, segment, bus, dev/fn, characteristics, credential handle.
		if len(d) < 24 {
			return Device{}, short
		}
		dev.Kind, dev.VendorID, dev.ProductID = KindPCI, le.Uint16(d[2:]), le.Uint16(d[4:])
		dev.SubsystemVendorID, dev.SubsystemID = le.Uint16(d[6:]), le.Uint16(d[8:])
		dev.MAC = net.HardwareAddr(bytes.Clone(d[10:16]))
		dev.CredentialBootstrapping = le.Uint16(d[20:])&characteristicCred != 0
	case d[0] >= devOEMFirst:
		if len(d) < 5 {
			return Device{}, short
		}
		dev.Kind, dev.VendorIANA = KindOEM, le.Uint32(d[1:])
	}
	return dev, nil
}

// usbString decodes a USB string descriptor (bLength, bDescriptorType 3,
// UTF-16LE).
func usbString(b []byte) string {
	if len(b) < 2 || b[1] != 3 {
		return ""
	}
	n := min(int(b[0]), len(b))
	u := make([]uint16, 0, (n-2)/2)
	for i := 2; i+1 < n; i += 2 {
		u = append(u, binary.LittleEndian.Uint16(b[i:]))
	}
	return string(utf16.Decode(u))
}

func parseRedfish(d []byte) (Redfish, error) {
	if len(d) < redfishRecordMin {
		return Redfish{}, fmt.Errorf("redfish over IP record too short (%d bytes)", len(d))
	}
	r := Redfish{
		ServiceUUID: smbiosUUID(d[0:16]),
		HostAssign:  d[16],
		Port:        binary.LittleEndian.Uint16(d[84:]),
		VLAN:        binary.LittleEndian.Uint32(d[86:]),
	}
	r.HostIP, r.HostMask = address(d[17], d[18:34], d[34:50])
	r.ServiceIP, r.ServiceMask = address(d[51], d[52:68], d[68:84])
	if n := int(d[90]); n > 0 && len(d) >= redfishRecordMin+n {
		r.Hostname = string(d[redfishRecordMin : redfishRecordMin+n])
	}
	return r, nil
}

// address decodes an address and mask in a format (1 IPv4, 2 IPv6); all-zero
// values are absent.
func address(format byte, ip, mask []byte) (net.IP, net.IPMask) {
	var a net.IP
	var m net.IPMask
	switch format {
	case 1:
		a, m = net.IP(bytes.Clone(ip[:4])), net.IPMask(bytes.Clone(mask[:4]))
	case 2:
		a, m = net.IP(bytes.Clone(ip)), net.IPMask(bytes.Clone(mask))
	default:
		return nil, nil
	}
	if a.IsUnspecified() {
		a = nil
	}
	if ones, _ := m.Size(); ones == 0 {
		m = nil
	}
	return a, m
}

// smbiosUUID formats an SMBIOS UUID: the first three fields are little-endian.
func smbiosUUID(b []byte) string {
	le := binary.LittleEndian
	return fmt.Sprintf("%08x-%04x-%04x-%x-%x", le.Uint32(b[0:]), le.Uint16(b[4:]), le.Uint16(b[6:]), b[8:10], b[10:16])
}

// Endpoint is the Redfish service's base URL; zone is the host-side NIC's
// name, needed for an IPv6 link-local address. Empty if the record has no
// address.
func (r Redfish) Endpoint(zone string) string {
	if r.ServiceIP == nil {
		return ""
	}
	host := r.ServiceIP.String()
	if r.ServiceIP.To4() == nil {
		if r.ServiceIP.IsLinkLocalUnicast() && zone != "" {
			host += "%25" + zone // a zone in a URL is percent-encoded (RFC 6874)
		}
		host = "[" + host + "]"
	}
	if r.Port != 0 && r.Port != 443 {
		host += ":" + strconv.Itoa(int(r.Port))
	}
	return "https://" + host
}

// ServiceNet is the subnet of the Redfish service's address: its mask, or
// for a link-local address without one the link-local range, or else the
// address alone. Nil if the record has no address.
func (r Redfish) ServiceNet() *net.IPNet {
	ip := r.ServiceIP
	if ip == nil {
		return nil
	}
	bits := 128
	if v4 := ip.To4(); v4 != nil {
		ip, bits = v4, 32
	}
	mask := r.ServiceMask
	if len(mask)*8 != bits {
		switch {
		case ip.IsLinkLocalUnicast() && bits == 32:
			mask = net.CIDRMask(16, 32)
		case ip.IsLinkLocalUnicast():
			mask = net.CIDRMask(64, 128)
		default:
			mask = net.CIDRMask(bits, bits)
		}
	}
	return &net.IPNet{IP: ip.Mask(mask), Mask: mask}
}
