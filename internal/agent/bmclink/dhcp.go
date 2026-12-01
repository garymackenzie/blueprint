package bmclink

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

// DHCP message types and options (RFC 2131, RFC 2132).
const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpAck      = 5
	dhcpNak      = 6

	optSubnetMask  = 1
	optRequestedIP = 50
	optLeaseTime   = 51
	optMessageType = 53
	optServerID    = 54
	optParams      = 55
	optEnd         = 255

	bootpHeader = 236 // up to the magic cookie
)

var magicCookie = []byte{99, 130, 83, 99}

// DHCPClient gets one lease from the BMC's DHCP server on the Host
// Interface NIC: DISCOVER, OFFER, REQUEST, ACK, nothing more. The next
// collection renews it (ADR-0017).
type DHCPClient struct {
	// Wait bounds each wait for an answer (4 s if zero); Tries is how many
	// DISCOVERs are sent (3 if zero).
	Wait  time.Duration
	Tries int
	// dial opens the socket bound to the NIC and names where to send
	// (dialDHCP, a UDP socket on port 68 bound to the NIC, in production).
	dial func(nic hostif.NIC) (net.PacketConn, net.Addr, error)
}

// Acquire implements DHCP.
func (c DHCPClient) Acquire(ctx context.Context, nic hostif.NIC, service *net.IPNet) (Lease, error) {
	if len(nic.MAC) != 6 {
		return Lease{}, fmt.Errorf("%s has no Ethernet address for DHCP", nic.Name)
	}
	dial := c.dial
	if dial == nil {
		dial = dialDHCP
	}
	conn, server, err := dial(nic)
	if err != nil {
		return Lease{}, fmt.Errorf("opening a DHCP socket on %s: %w", nic.Name, err)
	}
	defer func() { _ = conn.Close() }()
	var x [4]byte
	_, _ = rand.Read(x[:])
	return c.exchange(ctx, conn, server, nic.MAC, service, binary.BigEndian.Uint32(x[:]))
}

type dhcpMessage struct {
	op     byte
	xid    uint32
	yiaddr net.IP
	chaddr net.HardwareAddr
	opts   map[byte][]byte
}

func (m dhcpMessage) msgType() byte {
	if v := m.opts[optMessageType]; len(v) == 1 {
		return v[0]
	}
	return 0
}

// encodeDHCP builds a client message, broadcast flag set (we have no
// address to receive unicast on).
func encodeDHCP(typ byte, xid uint32, mac net.HardwareAddr, requested, serverID net.IP) []byte {
	b := make([]byte, bootpHeader, bootpHeader+32)
	b[0], b[1], b[2] = 1, 1, 6 // BOOTREQUEST, Ethernet, hardware address length
	binary.BigEndian.PutUint32(b[4:], xid)
	binary.BigEndian.PutUint16(b[10:], 0x8000)
	copy(b[28:], mac)
	b = append(b, magicCookie...)
	b = append(b, optMessageType, 1, typ)
	if requested != nil {
		b = append(append(b, optRequestedIP, 4), requested.To4()...)
	}
	if serverID != nil {
		b = append(append(b, optServerID, 4), serverID.To4()...)
	}
	b = append(b, optParams, 2, optSubnetMask, optLeaseTime, optEnd)
	return b
}

var errNotDHCP = errors.New("not a DHCP reply")

func parseDHCP(b []byte) (dhcpMessage, error) {
	if len(b) < bootpHeader+4 || !bytes.Equal(b[bootpHeader:bootpHeader+4], magicCookie) || b[2] != 6 {
		return dhcpMessage{}, errNotDHCP
	}
	m := dhcpMessage{
		op: b[0], xid: binary.BigEndian.Uint32(b[4:]), yiaddr: net.IP(bytes.Clone(b[16:20])),
		chaddr: net.HardwareAddr(bytes.Clone(b[28:34])), opts: map[byte][]byte{},
	}
	for o := b[bootpHeader+4:]; len(o) > 0; {
		code := o[0]
		if code == optEnd {
			break
		}
		if code == 0 { // pad
			o = o[1:]
			continue
		}
		if len(o) < 2 || len(o) < 2+int(o[1]) {
			return dhcpMessage{}, errNotDHCP
		}
		m.opts[code] = o[2 : 2+int(o[1])]
		o = o[2+int(o[1]):]
	}
	return m, nil
}

func (c DHCPClient) exchange(ctx context.Context, conn net.PacketConn, server net.Addr, mac net.HardwareAddr, service *net.IPNet, xid uint32) (Lease, error) {
	wait, tries := c.Wait, c.Tries
	if wait <= 0 {
		wait = 4 * time.Second
	}
	if tries <= 0 {
		tries = 3
	}
	var offer dhcpMessage
	var err error
	for range tries {
		if _, err = conn.WriteTo(encodeDHCP(dhcpDiscover, xid, mac, nil, nil), server); err != nil {
			return Lease{}, fmt.Errorf("sending DHCPDISCOVER: %w", err)
		}
		offer, err = await(ctx, conn, xid, mac, wait, dhcpOffer)
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return Lease{}, fmt.Errorf("no DHCP offer: %w", err)
	}
	serverID := net.IP(offer.opts[optServerID])
	if len(serverID) != 4 {
		serverID = nil
	}
	if _, err = conn.WriteTo(encodeDHCP(dhcpRequest, xid, mac, offer.yiaddr, serverID), server); err != nil {
		return Lease{}, fmt.Errorf("sending DHCPREQUEST: %w", err)
	}
	ack, err := await(ctx, conn, xid, mac, wait, dhcpAck, dhcpNak)
	if err != nil {
		return Lease{}, fmt.Errorf("no DHCP acknowledgement: %w", err)
	}
	if ack.msgType() == dhcpNak {
		return Lease{}, errors.New("the DHCP server refused the address (DHCPNAK)")
	}
	return leaseFrom(ack, service)
}

// await reads until a reply to xid for mac of one of the types arrives;
// anything else on the link is ignored.
func await(ctx context.Context, conn net.PacketConn, xid uint32, mac net.HardwareAddr, wait time.Duration, types ...byte) (dhcpMessage, error) {
	deadline := time.Now().Add(wait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return dhcpMessage{}, fmt.Errorf("setting a deadline: %w", err)
	}
	buf := make([]byte, 1500)
	for {
		if err := ctx.Err(); err != nil {
			return dhcpMessage{}, err
		}
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			return dhcpMessage{}, err
		}
		m, err := parseDHCP(buf[:n])
		if err != nil || m.op != 2 || m.xid != xid || !bytes.Equal(m.chaddr, mac) {
			continue
		}
		for _, t := range types {
			if m.msgType() == t {
				return m, nil
			}
		}
	}
}

// leaseFrom checks the acknowledged address against the BMC's subnet.
func leaseFrom(ack dhcpMessage, service *net.IPNet) (Lease, error) {
	ip := ack.yiaddr.To4()
	if ip == nil || ip.IsUnspecified() {
		return Lease{}, errors.New("the DHCP acknowledgement has no address")
	}
	mask := service.Mask
	if m := ack.opts[optSubnetMask]; len(m) == 4 {
		mask = net.IPMask(bytes.Clone(m))
	}
	addr := &net.IPNet{IP: ip, Mask: mask}
	if !service.Contains(ip) {
		return Lease{}, fmt.Errorf("refusing %s from DHCP: not on the BMC's subnet %s", addr, service)
	}
	var valid time.Duration
	if v := ack.opts[optLeaseTime]; len(v) == 4 {
		if secs := binary.BigEndian.Uint32(v); secs != 0xffffffff {
			valid = time.Duration(secs) * time.Second
		}
	}
	return Lease{Addr: addr, Valid: valid}, nil
}
