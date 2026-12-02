//go:build linux

package bmclink

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"

	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

func setupDHCPSocket(fd int, nic string) error {
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		return fmt.Errorf("SO_REUSEADDR: %w", err)
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1); err != nil {
		return fmt.Errorf("SO_BROADCAST: %w", err)
	}
	if err := syscall.SetsockoptString(fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, nic); err != nil {
		return fmt.Errorf("binding to %s: %w", nic, err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 68}); err != nil {
		return fmt.Errorf("binding port 68: %w", err)
	}
	return nil
}

// dialDHCP opens a UDP socket on port 68 bound to the NIC (SO_BINDTODEVICE,
// CAP_NET_RAW), so the exchange happens on that link only, and returns the
// limited broadcast address to send to.
func dialDHCP(nic hostif.NIC) (net.PacketConn, net.Addr, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, syscall.IPPROTO_UDP)
	if err != nil {
		return nil, nil, fmt.Errorf("socket: %w", err)
	}
	if err = setupDHCPSocket(fd, nic.Name); err != nil {
		_ = syscall.Close(fd)
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), "dhcp-"+nic.Name)
	pc, err := net.FilePacketConn(f)
	cerr := f.Close() // FilePacketConn dups the descriptor
	if err != nil || cerr != nil {
		if pc != nil {
			_ = pc.Close()
		}
		return nil, nil, fmt.Errorf("wrapping the DHCP socket: %w", errors.Join(err, cerr))
	}
	return pc, &net.UDPAddr{IP: net.IPv4bcast, Port: 67}, nil
}
