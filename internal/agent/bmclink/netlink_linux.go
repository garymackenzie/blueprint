//go:build linux

package bmclink

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"sync/atomic"
	"syscall"
	"time"
)

// RouteNetlink changes links and addresses over NETLINK_ROUTE with the
// standard library's syscall package (no dependency, ADR-0017).
type RouteNetlink struct{}

var nlSeq atomic.Uint32

// LinkUp implements Netlink: RTM_NEWLINK with IFF_UP in the change mask, so
// no other flag is touched.
func (RouteNetlink) LinkUp(ctx context.Context, index int) error {
	return request(ctx, linkUpMessage(index, nlSeq.Add(1)))
}

// AddAddress implements Netlink: RTM_NEWADDR, replacing an existing one so a
// renewed lease refreshes its lifetime.
func (RouteNetlink) AddAddress(ctx context.Context, index int, addr *net.IPNet, linkScope bool, valid time.Duration) error {
	msg, err := addAddressMessage(index, addr, linkScope, valid, nlSeq.Add(1))
	if err != nil {
		return err
	}
	return request(ctx, msg)
}

func header(typ, flags uint16, seq uint32, body []byte) []byte {
	b := make([]byte, syscall.SizeofNlMsghdr, syscall.SizeofNlMsghdr+len(body))
	binary.NativeEndian.PutUint32(b[0:], uint32(syscall.SizeofNlMsghdr+len(body))) //nolint:gosec // a few dozen bytes
	binary.NativeEndian.PutUint16(b[4:], typ)
	binary.NativeEndian.PutUint16(b[6:], flags)
	binary.NativeEndian.PutUint32(b[8:], seq)
	return append(b, body...)
}

func linkUpMessage(index int, seq uint32) []byte {
	body := make([]byte, syscall.SizeofIfInfomsg)
	body[0] = syscall.AF_UNSPEC
	binary.NativeEndian.PutUint32(body[4:], uint32(index))   //nolint:gosec // an interface index
	binary.NativeEndian.PutUint32(body[8:], syscall.IFF_UP)  // flags
	binary.NativeEndian.PutUint32(body[12:], syscall.IFF_UP) // change mask: only IFF_UP
	return header(syscall.RTM_NEWLINK, syscall.NLM_F_REQUEST|syscall.NLM_F_ACK, seq, body)
}

func attr(typ uint16, data []byte) []byte {
	n := 4 + len(data)
	b := make([]byte, 4, (n+3)&^3)
	binary.NativeEndian.PutUint16(b[0:], uint16(n)) //nolint:gosec // a few bytes
	binary.NativeEndian.PutUint16(b[2:], typ)
	b = append(b, data...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func addAddressMessage(index int, addr *net.IPNet, linkScope bool, valid time.Duration, seq uint32) ([]byte, error) {
	ip := addr.IP.To4()
	ones, bits := addr.Mask.Size()
	if ip == nil || bits != 32 {
		return nil, fmt.Errorf("not an IPv4 address: %s", addr)
	}
	body := make([]byte, syscall.SizeofIfAddrmsg)
	body[0], body[1] = syscall.AF_INET, byte(ones) //nolint:gosec // a prefix length, 0-32
	if linkScope {
		body[3] = syscall.RT_SCOPE_LINK
	}
	binary.NativeEndian.PutUint32(body[4:], uint32(index)) //nolint:gosec // an interface index
	body = append(body, attr(syscall.IFA_LOCAL, ip)...)
	body = append(body, attr(syscall.IFA_ADDRESS, ip)...)
	if valid > 0 {
		secs := uint32(math.MaxUint32 - 1)
		if s := valid / time.Second; s < time.Duration(secs) {
			secs = uint32(s) //nolint:gosec // checked against MaxUint32 above
		}
		ci := make([]byte, 16) // ifa_cacheinfo: preferred, valid, cstamp, tstamp
		binary.NativeEndian.PutUint32(ci[0:], secs)
		binary.NativeEndian.PutUint32(ci[4:], secs)
		body = append(body, attr(syscall.IFA_CACHEINFO, ci)...)
	}
	flags := uint16(syscall.NLM_F_REQUEST | syscall.NLM_F_ACK | syscall.NLM_F_CREATE | syscall.NLM_F_REPLACE)
	return header(syscall.RTM_NEWADDR, flags, seq, body), nil
}

// request sends one message and waits for its acknowledgement.
func request(ctx context.Context, msg []byte) error {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("netlink socket: %w", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return fmt.Errorf("netlink bind: %w", err)
	}
	tv := syscall.NsecToTimeval(int64(5 * time.Second))
	if dl, ok := ctx.Deadline(); ok {
		tv = syscall.NsecToTimeval(max(int64(time.Until(dl)), int64(time.Millisecond)))
	}
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		return fmt.Errorf("netlink timeout: %w", err)
	}
	if err := syscall.Sendto(fd, msg, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return fmt.Errorf("netlink send: %w", err)
	}
	seq := binary.NativeEndian.Uint32(msg[8:])
	buf := make([]byte, 8192)
	for {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			return fmt.Errorf("netlink receive: %w", err)
		}
		done, err := parseAck(buf[:n], seq)
		if done {
			return err
		}
	}
}

// parseAck finds the acknowledgement for seq: done with nil on success, the
// errno otherwise.
func parseAck(b []byte, seq uint32) (bool, error) {
	msgs, err := syscall.ParseNetlinkMessage(b)
	if err != nil {
		return true, fmt.Errorf("netlink reply: %w", err)
	}
	if len(msgs) == 0 {
		return true, errors.New("netlink reply: no message")
	}
	for _, m := range msgs {
		if m.Header.Seq != seq || m.Header.Type != syscall.NLMSG_ERROR {
			continue
		}
		if len(m.Data) < 4 {
			return true, errors.New("netlink reply: short error message")
		}
		if code := int32(binary.NativeEndian.Uint32(m.Data)); code != 0 { //nolint:gosec // errno, as the kernel sends it
			return true, syscall.Errno(-code) //nolint:gosec // the kernel sends a negative errno
		}
		return true, nil
	}
	return false, nil
}

// HostLinks reads interfaces with the net package (unprivileged netlink).
type HostLinks struct{}

// Interfaces implements Links.
func (HostLinks) Interfaces() ([]Iface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("listing interfaces: %w", err)
	}
	out := make([]Iface, 0, len(ifs))
	for _, i := range ifs {
		addrs, err := i.Addrs()
		if err != nil {
			return nil, fmt.Errorf("addresses of %s: %w", i.Name, err)
		}
		it := Iface{Index: i.Index, Name: i.Name, Up: i.Flags&net.FlagUp != 0}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				it.Addrs = append(it.Addrs, n)
			}
		}
		out = append(out, it)
	}
	return out, nil
}
