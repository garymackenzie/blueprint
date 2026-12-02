//go:build !linux

package bmclink

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/hostif"
)

// errUnsupported: the link helper is Linux-only, like the node agent's units.
var errUnsupported = errors.New("bringing up the Host Interface needs Linux")

// RouteNetlink is Linux-only.
type RouteNetlink struct{}

// LinkUp implements Netlink.
func (RouteNetlink) LinkUp(context.Context, int) error { return errUnsupported }

// AddAddress implements Netlink.
func (RouteNetlink) AddAddress(context.Context, int, *net.IPNet, bool, time.Duration) error {
	return errUnsupported
}

// HostLinks is Linux-only.
type HostLinks struct{}

// Interfaces implements Links.
func (HostLinks) Interfaces() ([]Iface, error) { return nil, errUnsupported }

func dialDHCP(hostif.NIC) (net.PacketConn, net.Addr, error) { return nil, nil, errUnsupported }
