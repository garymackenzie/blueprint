// Package config loads bp-agent configuration for the node and cluster modes
// from flags and BP_* environment variables (flag > environment > default).
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// ErrInvalid is returned when configuration is missing or malformed.
var ErrInvalid = errors.New("invalid configuration")

// Config is the complete bp-agent configuration for one mode.
type Config struct {
	Mode     agentv1.AgentMode
	Identity *agentv1.Identity
	// HubURL is the hub's address for machines (registration now, the tunnel
	// from #20). A ws(s)://host/tunnel form is accepted for compatibility.
	HubURL string
	// TunnelURLOverride is the gateway address; empty derives it from HubURL
	// (wss://<hub host>:8443/v1/tunnel).
	TunnelURLOverride string
	// RegistrationToken lets a machine with no identity register (ADR-0008).
	// Never written to disk.
	RegistrationToken string
	// StateDir keeps the agent's key and certificate (node agent).
	StateDir string
	// IdentitySecret is the Secret in the agent's namespace holding the cluster
	// agent's key and certificate.
	IdentitySecret string
	// HubCAFile, if set, is the only root trusted for the hub's certificate
	// ("blueprint" TLS mode); otherwise the system roots are used.
	HubCAFile string
	// AllowInsecureHub permits a plain http:// hub URL to another machine.
	// Labs only: the registration token travels unencrypted, and the agent
	// trusts the root of whichever hub answers its first registration.
	AllowInsecureHub bool
	// WatchExclude names kinds the cluster agent doesn't watch (ConfigMap,
	// Pod, ...; the default watches everything in observe.DefaultKinds).
	WatchExclude []string
	// InventoryInterval is how often the node agent collects its OS
	// inventory; ManagedPaths are the files it reports by hash (nil: the
	// default list, osinv.DefaultManagedPaths).
	InventoryInterval time.Duration
	ManagedPaths      []string
	// PrivSocket is the privileged helper's socket (ADR-0013); empty turns
	// the helper off. Without a socket there, the agent reads what it may.
	PrivSocket string
	// FirmwareInterval is how often the node agent reads its firmware
	// inventory, BMCSocket the BMC helper's socket (ADR-0017; empty turns
	// it off and the firmware layer reports "not available").
	FirmwareInterval time.Duration
	BMCSocket        string
	// BMCLinkSocket is the link helper's socket (ADR-0017), asked to bring
	// up the Host Interface before each firmware read; empty turns it off.
	BMCLinkSocket string
	// MCPNeverAllowWrite is the site's local lock (ADR-0016): read-write MCP
	// tools stay off even if the hub's tool policy allows them.
	MCPNeverAllowWrite bool
	// Relay configures the site relay (ADR-0019).
	Relay Relay
	// LeaderElection makes the cluster agent's replicas elect one leader
	// with the Lease LeaseName in PodNamespace (default: the pod's own);
	// only the leader connects to the hub. PodName names this replica.
	LeaderElection        bool
	LeaseName             string
	PodName, PodNamespace string
	// HTTPAddr serves /healthz, /readyz and /metrics.
	HTTPAddr  string
	LogLevel  string
	LogFormat string
	// LogRate and LogBurst bound log volume (records per second / burst size).
	LogRate  float64
	LogBurst int
}

// Load parses args for mode. hostname supplies the default node name for node
// mode (lower-cased; it must still be a valid DNS-1123 label).
func Load(mode agentv1.AgentMode, args []string, getenv func(string) string, hostname func() (string, error)) (Config, error) {
	envOr := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}

	var name string
	defaultAddr := ":9090"
	switch mode {
	case agentv1.AgentMode_AGENT_MODE_NODE:
		name = "bp-agent node"
		// The node agent runs on the host network: don't expose metrics beyond loopback by default.
		defaultAddr = "127.0.0.1:9090"
	case agentv1.AgentMode_AGENT_MODE_CLUSTER:
		name = "bp-agent cluster"
	default:
		return Config{}, fmt.Errorf("%w: unknown mode %v", ErrInvalid, mode)
	}

	c := Config{Mode: mode, Identity: &agentv1.Identity{}}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.Identity.Fleet, "fleet", envOr("BP_FLEET", ""), "fleet name [BP_FLEET]")
	fs.StringVar(&c.Identity.Site, "site", envOr("BP_SITE", ""), "site name [BP_SITE]")
	fs.StringVar(&c.Identity.Cluster, "cluster", envOr("BP_CLUSTER", ""), "cluster name; optional for a node agent before it joins a cluster [BP_CLUSTER]")
	if mode == agentv1.AgentMode_AGENT_MODE_NODE {
		fs.StringVar(&c.Identity.Node, "node", envOr("BP_NODE", ""), "node name; defaults to the lower-cased hostname [BP_NODE]")
	}
	fs.StringVar(&c.HubURL, "hub-url", envOr("BP_HUB_URL", ""), "hub address, e.g. https://hub.example.com [BP_HUB_URL]")
	fs.StringVar(&c.TunnelURLOverride, "tunnel-url", envOr("BP_TUNNEL_URL", ""), "hub tunnel address; default wss://<hub host>:8443/v1/tunnel [BP_TUNNEL_URL]")
	fs.StringVar(&c.RegistrationToken, "registration-token", envOr("BP_REGISTRATION_TOKEN", ""), "registration token for first boot [BP_REGISTRATION_TOKEN]")
	fs.StringVar(&c.HubCAFile, "hub-ca", envOr("BP_HUB_CA", ""), "PEM bundle trusted for the hub certificate, instead of the system roots [BP_HUB_CA]")
	insecure := envOr("BP_ALLOW_INSECURE_HUB", "false")
	neverWrite := envOr("BP_MCP_NEVER_ALLOW_WRITE", "false")
	fs.StringVar(&neverWrite, "mcp-never-allow-write", neverWrite, "keep read-write MCP tools off whatever the hub's tool policy says [BP_MCP_NEVER_ALLOW_WRITE]")
	var interval, fwInterval string // node mode only
	leader := "false"               // cluster mode only
	fs.StringVar(&insecure, "allow-insecure-hub", insecure, "lab only: allow a plain http:// hub URL; the registration token travels unencrypted [BP_ALLOW_INSECURE_HUB]")
	if mode == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		fs.StringVar(&c.IdentitySecret, "identity-secret", envOr("BP_IDENTITY_SECRET", "bp-agent-identity"), "Secret holding the agent's key and certificate [BP_IDENTITY_SECRET]")
		fs.Func("watch-exclude", "comma-separated kinds not to watch, e.g. ConfigMap,Pod [BP_WATCH_EXCLUDE]", func(v string) error {
			c.WatchExclude = splitList(v)
			return nil
		})
		c.WatchExclude = splitList(envOr("BP_WATCH_EXCLUDE", ""))
		leader = envOr("BP_LEADER_ELECTION", "false")
		fs.StringVar(&leader, "leader-election", leader, "elect one leader among the cluster agent's replicas with a Lease [BP_LEADER_ELECTION]")
		fs.StringVar(&c.LeaseName, "lease-name", envOr("BP_LEASE_NAME", "bp-agent-relay"), "the leader election Lease [BP_LEASE_NAME]")
		c.PodName, c.PodNamespace = getenv("BP_POD_NAME"), getenv("BP_POD_NAMESPACE")
	}
	if mode == agentv1.AgentMode_AGENT_MODE_NODE {
		fs.StringVar(&c.StateDir, "state-dir", envOr("BP_STATE_DIR", "/var/lib/blueprint/identity"), "where the agent keeps its key and certificate [BP_STATE_DIR]")
		fs.StringVar(&interval, "inventory-interval", envOr("BP_INVENTORY_INTERVAL", "5m"), "how often to collect the OS inventory, at least 1m [BP_INVENTORY_INTERVAL]")
		c.ManagedPaths = splitList(envOr("BP_MANAGED_PATHS", ""))
		fs.StringVar(&c.PrivSocket, "priv-socket", envOr("BP_PRIV_SOCKET", "/run/bp-agent-priv.sock"), "privileged helper socket; empty disables it [BP_PRIV_SOCKET]")
		fs.StringVar(&fwInterval, "firmware-interval", envOr("BP_FIRMWARE_INTERVAL", "6h"), "how often to read the firmware inventory from the BMC, at least 10m [BP_FIRMWARE_INTERVAL]")
		fs.StringVar(&c.BMCSocket, "bmc-socket", envOr("BP_BMC_SOCKET", "/run/bp-agent-bmc.sock"), "BMC helper socket; empty disables firmware inventory [BP_BMC_SOCKET]")
		fs.StringVar(&c.BMCLinkSocket, "bmc-link-socket", envOr("BP_BMC_LINK_SOCKET", "/run/bp-agent-bmc-link.sock"), "link helper socket, which brings up the BMC's Host Interface; empty disables it [BP_BMC_LINK_SOCKET]")
		fs.Func("managed-paths", "comma-separated files (globs) reported by hash, e.g. /etc/chrony.conf,/etc/sysctl.d/*.conf [BP_MANAGED_PATHS]", func(v string) error {
			c.ManagedPaths = splitList(v)
			return nil
		})
	}
	relay := c.relayFlags(fs, envOr)
	fs.StringVar(&c.HTTPAddr, "http-addr", envOr("BP_HTTP_ADDR", defaultAddr), "listen address for health and metrics [BP_HTTP_ADDR]")
	fs.StringVar(&c.LogLevel, "log-level", envOr("BP_LOG_LEVEL", "info"), "debug|info|warn|error [BP_LOG_LEVEL]")
	fs.StringVar(&c.LogFormat, "log-format", envOr("BP_LOG_FORMAT", "json"), "json|text [BP_LOG_FORMAT]")
	fs.Float64Var(&c.LogRate, "log-rate", 5, "max log records per second (errors are never dropped)")
	fs.IntVar(&c.LogBurst, "log-burst", 50, "log burst size")

	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("%w: unexpected arguments %v", ErrInvalid, fs.Args())
	}
	var err error
	if c.AllowInsecureHub, err = strconv.ParseBool(insecure); err != nil {
		return Config{}, fmt.Errorf("%w: BP_ALLOW_INSECURE_HUB must be true or false, got %q", ErrInvalid, insecure)
	}
	if c.MCPNeverAllowWrite, err = strconv.ParseBool(neverWrite); err != nil {
		return Config{}, fmt.Errorf("%w: BP_MCP_NEVER_ALLOW_WRITE must be true or false, got %q", ErrInvalid, neverWrite)
	}
	if err = errors.Join(c.applyInventory(interval, fwInterval), c.applyRelay(relay), c.applyLeader(leader)); err != nil {
		return Config{}, err
	}

	if mode == agentv1.AgentMode_AGENT_MODE_NODE && c.Identity.Node == "" {
		h, err := hostname()
		if err != nil && c.HubURL == "" {
			return Config{}, fmt.Errorf("%w: no --node given and hostname unavailable: %w", ErrInvalid, err)
		}
		if err == nil {
			c.Identity.Node = strings.ToLower(strings.SplitN(h, ".", 2)[0])
		}
	}

	// With a hub, the identity comes from registration; the flags are optional
	// (and only label the agent until it has its certificate).
	if err := protocol.ValidateIdentity(c.Identity, mode); err != nil && c.HubURL == "" {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if c.RegistrationToken != "" && c.HubURL == "" {
		return Config{}, fmt.Errorf("%w: a registration token needs a hub URL", ErrInvalid)
	}
	if c.HTTPAddr == "" {
		return Config{}, fmt.Errorf("%w: http address is required", ErrInvalid)
	}
	if c.LogRate <= 0 || c.LogBurst < 1 {
		return Config{}, fmt.Errorf("%w: log rate and burst must be positive", ErrInvalid)
	}
	return c, nil
}

// RegistrationURL turns HubURL into the base for the registration API:
// ws:// and wss:// become http:// and https://, and a trailing /tunnel path
// (the old tunnel-URL form) is dropped.
func (c Config) RegistrationURL() (string, error) {
	u, err := url.Parse(c.HubURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: hub URL %q is not a URL", ErrInvalid, c.HubURL)
	}
	switch u.Scheme {
	case "http", "https":
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("%w: hub URL must be http(s) or ws(s), got %q", ErrInvalid, u.Scheme)
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/tunnel")
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/"), nil
}

// TunnelURL is the gateway address (ADR-0009): BP_TUNNEL_URL, or the hub's
// host on port 8443 with path /v1/tunnel.
func (c Config) TunnelURL() (string, error) {
	raw := c.TunnelURLOverride
	if raw == "" {
		base, err := url.Parse(c.HubURL)
		if err != nil || base.Hostname() == "" {
			return "", fmt.Errorf("%w: hub URL %q is not a URL", ErrInvalid, c.HubURL)
		}
		return "wss://" + net.JoinHostPort(base.Hostname(), "8443") + "/v1/tunnel", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "wss" && u.Scheme != "https") {
		return "", fmt.Errorf("%w: tunnel URL must be wss://host:port/v1/tunnel, got %q", ErrInvalid, raw)
	}
	u.Scheme = "wss"
	return u.String(), nil
}

// splitList splits a comma-separated list, dropping empty items.
func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// applyInventory validates the node agent's OS and firmware inventory
// settings.
func (c *Config) applyInventory(interval, fwInterval string) error {
	if fwInterval != "" {
		d, err := time.ParseDuration(fwInterval)
		if err != nil || d < 10*time.Minute {
			return fmt.Errorf("%w: the firmware interval must be a duration of at least 10m, got %q", ErrInvalid, fwInterval)
		}
		c.FirmwareInterval = d
	}
	if interval != "" {
		d, err := time.ParseDuration(interval)
		if err != nil || d < time.Minute {
			return fmt.Errorf("%w: the inventory interval must be a duration of at least 1m, got %q", ErrInvalid, interval)
		}
		c.InventoryInterval = d
	}
	for i, p := range c.ManagedPaths { // globs are relative to the host root
		c.ManagedPaths[i] = strings.TrimPrefix(p, "/")
	}
	return nil
}
