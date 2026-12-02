package hostif

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"path"
	"strconv"
	"strings"
)

// netDir lists the host's network interfaces, relative to "/".
const netDir = "sys/class/net"

// ErrNICNotFound means no network interface matches the host interface's
// device descriptor (the BMC's USB NIC can be turned off in its settings).
var ErrNICNotFound = errors.New("host interface NIC not found")

// NIC is the host-side network interface of a host interface.
type NIC struct {
	Name  string           `json:"name"`
	Index int              `json:"index"`
	MAC   net.HardwareAddr `json:"mac,omitempty"`
}

// FindNIC finds the network interface a device descriptor names: by MAC if
// the descriptor has one (v2), otherwise by its USB or PCI IDs from the
// interface's device uevent. Two interfaces matching by IDs alone (the same
// NIC model twice) is an error: the wrong one could be configured.
func FindNIC(root fs.FS, d Device) (NIC, error) {
	entries, err := fs.ReadDir(root, netDir)
	if err != nil {
		return NIC{}, fmt.Errorf("listing network interfaces: %w", err)
	}
	var byID []NIC
	for _, e := range entries {
		nic, ok := readNIC(root, e.Name())
		if !ok {
			continue
		}
		if d.MAC != nil && bytes.Equal(nic.MAC, d.MAC) {
			return nic, nil
		}
		if matchesIDs(root, e.Name(), d) {
			byID = append(byID, nic)
		}
	}
	switch len(byID) {
	case 0:
		return NIC{}, fmt.Errorf("%w (%s)", ErrNICNotFound, describe(d))
	case 1:
		return byID[0], nil
	default:
		return NIC{}, fmt.Errorf("%w: %d interfaces match %s and the descriptor has no MAC", ErrNICNotFound, len(byID), describe(d))
	}
}

func readNIC(root fs.FS, name string) (NIC, bool) {
	dir := path.Join(netDir, name)
	idx, err := readTrim(root, path.Join(dir, "ifindex"))
	if err != nil {
		return NIC{}, false
	}
	i, err := strconv.Atoi(idx)
	if err != nil {
		return NIC{}, false
	}
	nic := NIC{Name: name, Index: i}
	if a, err := readTrim(root, path.Join(dir, "address")); err == nil {
		nic.MAC, _ = net.ParseMAC(a) // an interface without a MAC (tun) matches by IDs only
	}
	return nic, true
}

// matchesIDs compares the interface's device uevent with the descriptor:
// PRODUCT=<vid>/<pid>/<bcd> for a USB interface, PCI_ID and PCI_SUBSYS_ID
// for a PCI function (hex, either case).
func matchesIDs(root fs.FS, name string, d Device) bool {
	uevent, err := fs.ReadFile(root, path.Join(netDir, name, "device", "uevent"))
	if err != nil {
		return false
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(uevent), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			vars[k] = strings.ToLower(v)
		}
	}
	switch d.Kind {
	case KindUSB:
		parts := strings.Split(vars["PRODUCT"], "/")
		return len(parts) >= 2 && hexIs(parts[0], d.VendorID) && hexIs(parts[1], d.ProductID)
	case KindPCI:
		id := fmt.Sprintf("%04x:%04x", d.VendorID, d.ProductID)
		if vars["PCI_ID"] != id {
			return false
		}
		sub := vars["PCI_SUBSYS_ID"]
		return (d.SubsystemVendorID == 0 && d.SubsystemID == 0) || sub == fmt.Sprintf("%04x:%04x", d.SubsystemVendorID, d.SubsystemID)
	}
	return false
}

func hexIs(s string, v uint16) bool {
	n, err := strconv.ParseUint(s, 16, 16)
	return err == nil && uint16(n) == v
}

func describe(d Device) string {
	if d.MAC != nil {
		return d.Kind + " " + d.MAC.String()
	}
	return fmt.Sprintf("%s %04x:%04x", d.Kind, d.VendorID, d.ProductID)
}

func readTrim(root fs.FS, name string) (string, error) {
	b, err := fs.ReadFile(root, name)
	return strings.TrimSpace(string(b)), err
}
