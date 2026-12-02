package bmclink

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

// reply builds a server message for a request.
func reply(req dhcpMessage, typ byte, yiaddr string, opts ...[]byte) []byte {
	b := make([]byte, bootpHeader)
	b[0], b[1], b[2] = 2, 1, 6
	binary.BigEndian.PutUint32(b[4:], req.xid)
	copy(b[16:], net.ParseIP(yiaddr).To4())
	copy(b[28:], req.chaddr)
	b = append(b, magicCookie...)
	b = append(b, optMessageType, 1, typ, 0) // with a pad
	for _, o := range opts {
		b = append(b, o...)
	}
	return append(b, optEnd)
}

func opt(code byte, v ...byte) []byte { return append([]byte{code, byte(len(v))}, v...) }

// bmcServer is a fake BMC DHCP server on loopback: answer gets each request
// and returns the packets to send back.
func bmcServer(t *testing.T, answer func(req dhcpMessage) [][]byte) net.Addr {
	t.Helper()
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req, err := parseDHCP(buf[:n])
			if err != nil || req.op != 1 {
				continue
			}
			for _, p := range answer(req) {
				_, _ = pc.WriteTo(p, from)
			}
		}
	}()
	return pc.LocalAddr()
}

var (
	iloNet  = &net.IPNet{IP: net.IPv4(16, 1, 15, 0).To4(), Mask: net.CIDRMask(30, 32)}
	bmcID   = opt(optServerID, 16, 1, 15, 1)
	mask30  = opt(optSubnetMask, 255, 255, 255, 252)
	hour    = opt(optLeaseTime, 0, 0, 0x0e, 0x10)
	forever = opt(optLeaseTime, 0xff, 0xff, 0xff, 0xff)
)

// normal offers .2 and acknowledges a request for it from the server it
// names.
func normal(lease []byte) func(dhcpMessage) [][]byte {
	return func(req dhcpMessage) [][]byte {
		switch req.msgType() {
		case dhcpDiscover:
			return [][]byte{reply(req, dhcpOffer, "16.1.15.2", bmcID, mask30)}
		case dhcpRequest:
			if net.IP(req.opts[optRequestedIP]).Equal(net.IPv4(16, 1, 15, 2)) && net.IP(req.opts[optServerID]).Equal(net.IPv4(16, 1, 15, 1)) {
				return [][]byte{reply(req, dhcpAck, "16.1.15.2", bmcID, mask30, lease)}
			}
			return [][]byte{reply(req, dhcpNak, "0.0.0.0")}
		}
		return nil
	}
}

func TestDHCPExchange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		answer  func(dhcpMessage) [][]byte
		want    string
		valid   time.Duration
		wantErr string
	}{
		{name: "lease", answer: normal(hour), want: "16.1.15.2/30", valid: time.Hour},
		{name: "infinite lease", answer: normal(forever), want: "16.1.15.2/30"},
		{name: "no lease time", answer: normal(nil), want: "16.1.15.2/30"},
		{
			name: "noise ignored: other client, other xid, BOOTREQUEST, garbage",
			answer: func(req dhcpMessage) [][]byte {
				other := req
				other.chaddr = net.HardwareAddr{9, 9, 9, 9, 9, 9}
				wrongXID := req
				wrongXID.xid++
				noise := [][]byte{reply(other, dhcpOffer, "16.1.15.2"), reply(wrongXID, dhcpOffer, "16.1.15.2"), []byte("garbage"), encodeDHCP(dhcpDiscover, req.xid, req.chaddr, nil, nil)}
				return append(noise, normal(hour)(req)...)
			},
			want: "16.1.15.2/30", valid: time.Hour,
		},
		{
			name: "no mask in the ack uses the BMC's subnet; no server ID",
			answer: func(req dhcpMessage) [][]byte {
				typ := byte(dhcpOffer)
				if req.msgType() == dhcpRequest {
					typ = dhcpAck
				}
				return [][]byte{reply(req, typ, "16.1.15.2")}
			},
			want: "16.1.15.2/30",
		},
		{name: "NAK", answer: func(req dhcpMessage) [][]byte {
			if req.msgType() == dhcpDiscover {
				return [][]byte{reply(req, dhcpOffer, "16.1.15.2")} // no server ID: the request won't match
			}
			return normal(hour)(req)
		}, wantErr: "DHCPNAK"},
		{name: "no offer", answer: func(dhcpMessage) [][]byte { return nil }, wantErr: "no DHCP offer"},
		{name: "no ack", answer: func(req dhcpMessage) [][]byte {
			if req.msgType() == dhcpDiscover {
				return normal(hour)(req)
			}
			return nil
		}, wantErr: "no DHCP acknowledgement"},
		{name: "address off the BMC's subnet", answer: func(req dhcpMessage) [][]byte {
			typ := byte(dhcpOffer)
			if req.msgType() == dhcpRequest {
				typ = dhcpAck
			}
			return [][]byte{reply(req, typ, "10.0.0.7", opt(optSubnetMask, 255, 0, 0, 0))}
		}, wantErr: "refusing"},
		{name: "no address", answer: func(req dhcpMessage) [][]byte {
			typ := byte(dhcpOffer)
			if req.msgType() == dhcpRequest {
				typ = dhcpAck
			}
			return [][]byte{reply(req, typ, "0.0.0.0")}
		}, wantErr: "no address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := bmcServer(t, tt.answer)
			c := DHCPClient{Wait: 300 * time.Millisecond, Tries: 2, dial: func(hostif.NIC) (net.PacketConn, net.Addr, error) {
				pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
				return pc, server, err
			}}
			l, err := c.Acquire(t.Context(), hostif.NIC{Name: "usb0", MAC: mac}, iloNet)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Acquire() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if l.Addr.String() != tt.want || l.Valid != tt.valid {
				t.Errorf("Acquire() = %s %v, want %s %v", l.Addr, l.Valid, tt.want, tt.valid)
			}
		})
	}
}

func TestDHCPAcquireErrors(t *testing.T) {
	t.Parallel()
	if _, err := (DHCPClient{}).Acquire(t.Context(), hostif.NIC{Name: "x"}, iloNet); err == nil {
		t.Error("a NIC without a MAC was accepted")
	}
	failing := DHCPClient{dial: func(hostif.NIC) (net.PacketConn, net.Addr, error) { return nil, nil, errors.New("EPERM") }}
	if _, err := failing.Acquire(t.Context(), hostif.NIC{Name: "x", MAC: mac}, iloNet); err == nil || !strings.Contains(err.Error(), "EPERM") {
		t.Errorf("dial error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	quiet := bmcServer(t, func(dhcpMessage) [][]byte { return nil })
	c := DHCPClient{dial: func(hostif.NIC) (net.PacketConn, net.Addr, error) {
		pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
		return pc, quiet, err
	}}
	if _, err := c.Acquire(ctx, hostif.NIC{Name: "x", MAC: mac}, iloNet); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestParseDHCP(t *testing.T) {
	t.Parallel()
	req := dhcpMessage{xid: 1, chaddr: mac}
	good := reply(req, dhcpOffer, "16.1.15.2", bmcID)
	if m, err := parseDHCP(good); err != nil || m.msgType() != dhcpOffer {
		t.Errorf("parse = %+v, %v", m, err)
	}
	for name, b := range map[string][]byte{
		"short":            good[:100],
		"no cookie":        append(append([]byte{}, good[:bootpHeader]...), 1, 2, 3, 4),
		"truncated option": append(append([]byte{}, good[:len(good)-1]...), optServerID, 9, 1),
	} {
		if _, err := parseDHCP(b); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	if m, _ := parseDHCP(append(append([]byte{}, good[:bootpHeader+4]...), optMessageType, 2, 1, 2)); m.msgType() != 0 {
		t.Error("a two-byte message type was accepted")
	}
}
