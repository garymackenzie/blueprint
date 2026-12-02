//go:build linux

package bmclink

import (
	"encoding/binary"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

func TestLinkUpMessage(t *testing.T) {
	t.Parallel()
	msgs, err := syscall.ParseNetlinkMessage(linkUpMessage(7, 42))
	if err != nil || len(msgs) != 1 {
		t.Fatalf("parse: %v %v", msgs, err)
	}
	m := msgs[0]
	if m.Header.Type != syscall.RTM_NEWLINK || m.Header.Seq != 42 || m.Header.Flags != syscall.NLM_F_REQUEST|syscall.NLM_F_ACK {
		t.Errorf("header = %+v", m.Header)
	}
	if idx := binary.NativeEndian.Uint32(m.Data[4:]); idx != 7 {
		t.Errorf("index = %d", idx)
	}
	if flags, change := binary.NativeEndian.Uint32(m.Data[8:]), binary.NativeEndian.Uint32(m.Data[12:]); flags != syscall.IFF_UP || change != syscall.IFF_UP {
		t.Errorf("flags %#x change %#x: only IFF_UP may change", flags, change)
	}
}

func TestAddAddressMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		addr      *net.IPNet
		link      bool
		valid     time.Duration
		wantScope uint8
		wantValid uint32 // 0: no cacheinfo
		wantErr   bool
	}{
		{name: "link-local forever", addr: cidr("169.254.1.2/24"), link: true, wantScope: syscall.RT_SCOPE_LINK},
		{name: "lease", addr: cidr("16.1.15.2/30"), valid: time.Hour, wantValid: 3600},
		{name: "huge lease capped", addr: cidr("16.1.15.2/30"), valid: 1 << 62, wantValid: 1<<32 - 2},
		{name: "IPv6 refused", addr: cidr("fe80::2/64"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b, err := addAddressMessage(3, tt.addr, tt.link, tt.valid, 9)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v", err)
			}
			if err != nil {
				return
			}
			msgs, err := syscall.ParseNetlinkMessage(b)
			if err != nil || len(msgs) != 1 {
				t.Fatalf("parse: %v", err)
			}
			m := msgs[0]
			if m.Header.Type != syscall.RTM_NEWADDR || m.Header.Flags&syscall.NLM_F_REPLACE == 0 {
				t.Errorf("header = %+v", m.Header)
			}
			ones, _ := tt.addr.Mask.Size()
			if m.Data[0] != syscall.AF_INET || int(m.Data[1]) != ones || m.Data[3] != tt.wantScope || binary.NativeEndian.Uint32(m.Data[4:]) != 3 {
				t.Errorf("ifaddrmsg = %v", m.Data[:8])
			}
			attrs, err := syscall.ParseNetlinkRouteAttr(&m)
			if err != nil {
				t.Fatal(err)
			}
			var gotValid uint32
			for _, a := range attrs {
				switch a.Attr.Type {
				case syscall.IFA_LOCAL, syscall.IFA_ADDRESS:
					if !net.IP(a.Value).Equal(tt.addr.IP) {
						t.Errorf("attr %d = %v", a.Attr.Type, a.Value)
					}
				case syscall.IFA_CACHEINFO:
					gotValid = binary.NativeEndian.Uint32(a.Value[4:])
				}
			}
			if gotValid != tt.wantValid {
				t.Errorf("valid lifetime = %d, want %d", gotValid, tt.wantValid)
			}
		})
	}
}

func ack(seq uint32, code int32) []byte {
	body := make([]byte, 4+syscall.SizeofNlMsghdr)
	binary.NativeEndian.PutUint32(body, uint32(code))
	return header(syscall.NLMSG_ERROR, 0, seq, body)
}

func TestParseAck(t *testing.T) {
	t.Parallel()
	if done, err := parseAck(ack(5, 0), 5); !done || err != nil {
		t.Errorf("ack: %v %v", done, err)
	}
	if done, err := parseAck(ack(5, -int32(syscall.EPERM)), 5); !done || !errors.Is(err, syscall.EPERM) {
		t.Errorf("EPERM: %v %v", done, err)
	}
	if done, _ := parseAck(ack(4, 0), 5); done {
		t.Error("another request's ack accepted")
	}
	if done, err := parseAck(header(syscall.NLMSG_ERROR, 0, 5, []byte{1, 2}), 5); !done || err == nil {
		t.Errorf("short: %v %v", done, err)
	}
	if done, err := parseAck([]byte{1, 2, 3}, 5); !done || err == nil {
		t.Errorf("garbage: %v %v", done, err)
	}
}

// TestRealNetlink sets loopback up, which it already is: it exercises the
// socket path, and without CAP_NET_ADMIN gets EPERM back as an error.
func TestRealNetlink(t *testing.T) {
	t.Parallel()
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface")
	}
	if uerr := (RouteNetlink{}).LinkUp(t.Context(), lo.Index); uerr != nil && !errors.Is(uerr, syscall.EPERM) {
		t.Errorf("LinkUp(lo) = %v", uerr)
	}
	if aerr := (RouteNetlink{}).AddAddress(t.Context(), lo.Index, cidr("fe80::5/64"), true, 0); aerr == nil {
		t.Error("an IPv6 address was accepted")
	}
	ifs, err := HostLinks{}.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, i := range ifs {
		if i.Index == lo.Index && i.Up && len(i.Addrs) > 0 {
			found = true
		}
	}
	if !found {
		t.Errorf("loopback not listed up with addresses: %+v", ifs)
	}
}

// TestDialDHCP opens the real socket on loopback: with CAP_NET_RAW and
// CAP_NET_BIND_SERVICE it works, without them it fails cleanly.
func TestDialDHCP(t *testing.T) {
	t.Parallel()
	pc, server, err := dialDHCP(hostif.NIC{Name: "lo"})
	if err != nil {
		if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) && !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("dialDHCP(lo) = %v", err)
		}
		return
	}
	defer func() { _ = pc.Close() }()
	if server.String() != "255.255.255.255:67" {
		t.Errorf("server = %s", server)
	}
	if _, _, err := dialDHCP(hostif.NIC{Name: "no-such-nic0"}); err == nil {
		t.Error("bound to a NIC that doesn't exist")
	}
}
