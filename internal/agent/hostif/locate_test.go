package hostif

import (
	"errors"
	"net"
	"testing"
	"testing/fstest"
)

func nic(root fstest.MapFS, name, index, mac, uevent string) {
	dir := netDir + "/" + name + "/"
	root[dir+"ifindex"] = &fstest.MapFile{Data: []byte(index + "\n")}
	if mac != "" {
		root[dir+"address"] = &fstest.MapFile{Data: []byte(mac + "\n")}
	}
	if uevent != "" {
		root[dir+"device/uevent"] = &fstest.MapFile{Data: []byte(uevent)}
	}
}

func TestFindNIC(t *testing.T) {
	t.Parallel()
	host := func() fstest.MapFS {
		root := fstest.MapFS{}
		nic(root, "lo", "1", "00:00:00:00:00:00", "")
		nic(root, "eth0", "2", "52:54:00:aa:bb:cc", "DRIVER=igb\nPCI_CLASS=20000\nPCI_ID=8086:1521\nPCI_SUBSYS_ID=15D9:1521\n")
		nic(root, "idrac", "3", "4c:d9:8f:00:00:01", "DEVTYPE=usb_interface\nDRIVER=cdc_ether\nPRODUCT=413c/a102/0\nTYPE=2/0/0\n")
		nic(root, "usb0", "4", "0a:94:ef:12:34:56", "DEVTYPE=usb_interface\nPRODUCT=3f0/2927/100\n")
		nic(root, "broken", "x", "", "")
		return root
	}
	twins := host()
	nic(twins, "eth1", "5", "52:54:00:aa:bb:cd", "PCI_ID=8086:1521\nPCI_SUBSYS_ID=15d9:1521\n")
	tests := []struct {
		name    string
		root    fstest.MapFS
		dev     Device
		want    string
		wantErr bool
	}{
		{name: "USB by vendor and product", root: host(), dev: Device{Kind: KindUSB, VendorID: 0x413c, ProductID: 0xa102}, want: "idrac"},
		{name: "USB v2 by MAC", root: host(), dev: Device{Kind: KindUSB, VendorID: 0xffff, MAC: net.HardwareAddr{0x0a, 0x94, 0xef, 0x12, 0x34, 0x56}}, want: "usb0"},
		{name: "MAC not present falls back to IDs", root: host(), dev: Device{Kind: KindUSB, VendorID: 0x03f0, ProductID: 0x2927, MAC: net.HardwareAddr{1, 2, 3, 4, 5, 6}}, want: "usb0"},
		{name: "PCI with subsystem", root: host(), dev: Device{Kind: KindPCI, VendorID: 0x8086, ProductID: 0x1521, SubsystemVendorID: 0x15d9, SubsystemID: 0x1521}, want: "eth0"},
		{name: "PCI without subsystem", root: host(), dev: Device{Kind: KindPCI, VendorID: 0x8086, ProductID: 0x1521}, want: "eth0"},
		{name: "PCI subsystem differs", root: host(), dev: Device{Kind: KindPCI, VendorID: 0x8086, ProductID: 0x1521, SubsystemVendorID: 0x1028}, wantErr: true},
		{name: "no match", root: host(), dev: Device{Kind: KindUSB, VendorID: 0x1234, ProductID: 0x5678}, wantErr: true},
		{name: "OEM descriptors can't be matched", root: host(), dev: Device{Kind: KindOEM}, wantErr: true},
		{name: "two identical NICs without a MAC is ambiguous", root: twins, dev: Device{Kind: KindPCI, VendorID: 0x8086, ProductID: 0x1521}, wantErr: true},
		{name: "no sysfs", root: fstest.MapFS{}, dev: Device{Kind: KindUSB}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := FindNIC(tt.root, tt.dev)
			if (err != nil) != tt.wantErr {
				t.Fatalf("FindNIC() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				if tt.root[netDir+"/eth0/ifindex"] != nil && !errors.Is(err, ErrNICNotFound) {
					t.Errorf("error %v is not ErrNICNotFound", err)
				}
				return
			}
			if got.Name != tt.want {
				t.Errorf("FindNIC() = %q, want %q", got.Name, tt.want)
			}
			if got.Index == 0 || got.MAC == nil {
				t.Errorf("FindNIC() = %+v, want index and MAC", got)
			}
		})
	}
}
