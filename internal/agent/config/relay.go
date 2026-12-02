package config

import (
	"flag"
	"fmt"
	"net"
	"strconv"
	"time"
)

// Relay configures the site relay (ADR-0019).
type Relay struct {
	// Direct turns the relay off: always connect to the hub directly
	// (BP_RELAY_MODE=direct; the default is auto).
	Direct bool
	// Addr lists relay addresses ("host:port") tried before those the hub
	// advertises.
	Addr []string
	// Eligible lets this agent be the site's relay (default true; a node
	// agent listens only while the hub has made it the relay).
	Eligible bool
	// Listen is the relay's LAN listen address (default ":8444").
	Listen string
	// Advertise is what the hub tells node agents to dial; empty: this
	// host's addresses with the listen port.
	Advertise []string
	// MaxStreams bounds the node agents a relay carries (default 64).
	MaxStreams int
	// ProbeInterval is how often a directly connected agent checks whether
	// the relay is back (default 1m).
	ProbeInterval time.Duration
	// MDNS finds the relay on the LAN by mDNS when none is configured or
	// named by the hub, and announces this agent's relay (default true).
	MDNS bool
	// TrustNever refuses trusted relays: this agent is only ever carried
	// end to end, never vouched for (BP_RELAY_TRUST=never; default allow).
	TrustNever bool
}

// relayRaw holds the relay settings as given, until validated.
type relayRaw struct {
	mode, eligible, maxStreams, probe, mdns, trust string
}

func (c *Config) relayFlags(fs *flag.FlagSet, envOr func(key, def string) string) *relayRaw {
	r := &relayRaw{
		mode: envOr("BP_RELAY_MODE", "auto"), eligible: envOr("BP_RELAY_ELIGIBLE", "true"),
		maxStreams: envOr("BP_RELAY_MAX_STREAMS", "64"), probe: envOr("BP_RELAY_PROBE_INTERVAL", "1m"),
		mdns: envOr("BP_RELAY_MDNS", "true"), trust: envOr("BP_RELAY_TRUST", "allow"),
	}
	fs.StringVar(&r.trust, "relay-trust", r.trust, "allow: a trusted site relay may vouch for this agent; never: only blind relays [BP_RELAY_TRUST]")
	fs.StringVar(&r.mdns, "relay-mdns", r.mdns, "find and announce the site relay by mDNS on the LAN [BP_RELAY_MDNS]")
	c.Relay.Addr = splitList(envOr("BP_RELAY_ADDR", ""))
	c.Relay.Advertise = splitList(envOr("BP_RELAY_ADVERTISE", ""))
	fs.StringVar(&r.mode, "relay-mode", r.mode, "auto: use the site relay when there is one; direct: always connect to the hub [BP_RELAY_MODE]")
	fs.Func("relay-addr", "comma-separated relay addresses (host:port), tried before the hub's [BP_RELAY_ADDR]", func(v string) error {
		c.Relay.Addr = splitList(v)
		return nil
	})
	fs.StringVar(&r.eligible, "relay-eligible", r.eligible, "this agent may become the site relay [BP_RELAY_ELIGIBLE]")
	fs.StringVar(&c.Relay.Listen, "relay-listen", envOr("BP_RELAY_LISTEN", ":8444"), "the relay's LAN listen address [BP_RELAY_LISTEN]")
	fs.Func("relay-advertise", "comma-separated addresses node agents should dial for this relay; default this host's [BP_RELAY_ADVERTISE]", func(v string) error {
		c.Relay.Advertise = splitList(v)
		return nil
	})
	fs.StringVar(&r.maxStreams, "relay-max-streams", r.maxStreams, "most node agents the relay carries [BP_RELAY_MAX_STREAMS]")
	fs.StringVar(&r.probe, "relay-probe-interval", r.probe, "how often a direct agent checks whether the relay is back [BP_RELAY_PROBE_INTERVAL]")
	return r
}

func (c *Config) applyRelay(r *relayRaw) error {
	switch r.mode {
	case "auto":
	case "direct":
		c.Relay.Direct = true
	default:
		return fmt.Errorf("%w: BP_RELAY_MODE must be auto or direct, got %q", ErrInvalid, r.mode)
	}
	var err error
	switch r.trust {
	case "allow":
	case "never":
		c.Relay.TrustNever = true
	default:
		return fmt.Errorf("%w: BP_RELAY_TRUST must be allow or never, got %q", ErrInvalid, r.trust)
	}
	if c.Relay.MDNS, err = strconv.ParseBool(r.mdns); err != nil {
		return fmt.Errorf("%w: BP_RELAY_MDNS must be true or false, got %q", ErrInvalid, r.mdns)
	}
	if c.Relay.Eligible, err = strconv.ParseBool(r.eligible); err != nil {
		return fmt.Errorf("%w: BP_RELAY_ELIGIBLE must be true or false, got %q", ErrInvalid, r.eligible)
	}
	if c.Relay.MaxStreams, err = strconv.Atoi(r.maxStreams); err != nil || c.Relay.MaxStreams < 1 || c.Relay.MaxStreams > 1024 {
		return fmt.Errorf("%w: BP_RELAY_MAX_STREAMS must be 1..1024, got %q", ErrInvalid, r.maxStreams)
	}
	if c.Relay.ProbeInterval, err = time.ParseDuration(r.probe); err != nil || c.Relay.ProbeInterval < 5*time.Second {
		return fmt.Errorf("%w: BP_RELAY_PROBE_INTERVAL must be a duration of at least 5s, got %q", ErrInvalid, r.probe)
	}
	for _, a := range append(append([]string{c.Relay.Listen}, c.Relay.Addr...), c.Relay.Advertise...) {
		if _, port, err := net.SplitHostPort(a); err != nil || port == "" {
			return fmt.Errorf("%w: relay address %q must be host:port", ErrInvalid, a)
		}
	}
	return nil
}

func (c *Config) applyLeader(raw string) error {
	var err error
	if c.LeaderElection, err = strconv.ParseBool(raw); err != nil {
		return fmt.Errorf("%w: BP_LEADER_ELECTION must be true or false, got %q", ErrInvalid, raw)
	}
	return nil
}
