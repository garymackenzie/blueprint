// Package config loads bp-hub configuration from command-line flags and
// BP_* environment variables. Precedence: flag, then environment, then default.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/servertls"
)

// ErrInvalid is returned when configuration is missing or malformed.
var ErrInvalid = errors.New("invalid configuration")

// Config is the complete bp-hub configuration.
type Config struct {
	// HTTPAddr is where the API, health and metrics endpoints listen.
	HTTPAddr string
	// DatabaseURL is the Postgres connection string (required).
	DatabaseURL string
	// LogLevel is debug, info, warn or error.
	LogLevel string
	// LogFormat is json or text.
	LogFormat string
	// ShutdownTimeout bounds graceful shutdown.
	ShutdownTimeout time.Duration
	// DevAPIToken, when set, enables a static bearer token for /api. Development
	// only: real authentication arrives with hub RBAC (#27).
	DevAPIToken string
	// CA is the Blueprint CA that signs agent certificates (ADR-0008). Machine
	// registration is enabled when its mode is not "off".
	CA ca.Config
	// AutoApprove approves every registration not otherwise decided (lab use).
	AutoApprove bool
	// MaxOffline is how long after its certificate expires an agent may still
	// renew with its key (ADR-0008).
	MaxOffline time.Duration
	// TLS is the hub's own server certificate (ADR-0008).
	TLS servertls.Config
	// Tunnel is the agent gateway (ADR-0009), enabled with a CA mode.
	Tunnel Tunnel
	// DesiredGitConfig names the opt-in desired-state Git sync
	// configuration file (ADR-0023); empty disables Git sync.
	DesiredGitConfig string
	// Drift configures drift detection (ADR-0026).
	Drift Drift
}

// Drift configures drift detection (ADR-0026).
type Drift struct {
	// Workers is how many drift checks run at once per replica.
	Workers int
	// MinInterval is the least time between two checks of one target; a
	// trigger sooner waits for it, it isn't dropped.
	MinInterval time.Duration
	// HistoryMonths is how many months of drift report history are kept.
	HistoryMonths int
}

// maxHistoryMonths bounds the drift history kept (ten years).
const maxHistoryMonths = 120

// Tunnel configures the agent gateway listener.
type Tunnel struct {
	// Addr is where agents connect (mutual TLS); empty disables the gateway.
	Addr string
	// Hostnames for the gateway's own certificate when --tls-mode is off.
	Hostnames []string
	// Heartbeat is the ping/heartbeat interval sent to agents.
	Heartbeat time.Duration
	// Revalidate is how often open tunnels are re-checked against revocation.
	Revalidate time.Duration
	// NATSURL enables NATS events and agent routing across replicas; empty
	// runs a single replica and logs events.
	NATSURL string
	// ReplicaID names this replica in the routing table (default: hostname).
	ReplicaID string
	// NATSNamespace keeps this hub's agent state stream apart from others
	// sharing the NATS server (empty: the default stream).
	NATSNamespace string
	// NATSAuth is how the hub authenticates to NATS and checks its server.
	NATSAuth NATSAuth
	// IngestWorkers is how many workers per replica apply agent state from
	// NATS (ADR-0010).
	IngestWorkers int
	// HistoryMonths is how many months of observed-state history are kept.
	HistoryMonths int
	// Site relays (ADR-0019): how long a lost relay keeps its role
	// (RelayGrace), how long a returning cluster agent waits before taking
	// it back from a node agent (RelayReturnAfter), and the limits per relay
	// tunnel on streams and on streams still in their handshake.
	RelayGrace, RelayReturnAfter     time.Duration
	RelayMaxStreams, RelayMaxPending int
	// Registration through site relays (ADR-0022): the most registration
	// streams open at once per relay tunnel, and, for TLS terminated in
	// front of the hub, the host:port (the ingress) they are forwarded to.
	RelayMaxRegistration      int
	RelayRegistrationUpstream string
}

// NATSAuth holds the files the hub uses to authenticate to NATS and verify
// its server (ADR-0018). Every field is optional.
type NATSAuth struct {
	// Creds is a JWT credentials file (.creds); NKey an nkey seed file. At
	// most one of them.
	Creds, NKey string
	// CA verifies the NATS server's certificate (a custom CA).
	CA string
	// Cert and Key are the hub's client certificate for mutual TLS: both or
	// neither.
	Cert, Key string
}

// set reports whether any field is set.
func (a NATSAuth) set() bool { return a != NATSAuth{} }

// Validate checks the combination of files.
func (a NATSAuth) Validate() error {
	if a.Creds != "" && a.NKey != "" {
		return errors.New("NATS: use a creds file or an nkey seed, not both (BP_NATS_CREDS, BP_NATS_NKEY)")
	}
	if (a.Cert == "") != (a.Key == "") {
		return errors.New("NATS: client certificate and key go together (BP_NATS_CERT, BP_NATS_KEY)")
	}
	return nil
}

// Load parses args (without the program name) using getenv for BP_* defaults.
func Load(args []string, getenv func(string) string) (Config, error) {
	envOr := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}

	var c Config
	fs := flag.NewFlagSet("bp-hub", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.HTTPAddr, "http-addr", envOr("BP_HTTP_ADDR", ":8080"), "listen address for API, health and metrics [BP_HTTP_ADDR]")
	fs.StringVar(&c.DatabaseURL, "database-url", envOr("BP_DATABASE_URL", ""), "Postgres connection URL [BP_DATABASE_URL]")
	fs.StringVar(&c.LogLevel, "log-level", envOr("BP_LOG_LEVEL", "info"), "debug|info|warn|error [BP_LOG_LEVEL]")
	fs.StringVar(&c.LogFormat, "log-format", envOr("BP_LOG_FORMAT", "json"), "json|text [BP_LOG_FORMAT]")
	fs.StringVar(&c.DevAPIToken, "dev-api-token", envOr("BP_DEV_API_TOKEN", ""), "static bearer token for /api, development only [BP_DEV_API_TOKEN]")
	fs.StringVar(&c.DesiredGitConfig, "desired-git", envOr("BP_DESIRED_GIT", ""), "desired-state Git sync configuration file, opt-in per fleet [BP_DESIRED_GIT]")

	fs.StringVar(&c.CA.Mode, "ca-mode", envOr("BP_CA_MODE", ca.ModeOff), "agent CA: off|lab|managed|external [BP_CA_MODE]")
	fs.StringVar(&c.CA.Dir, "ca-dir", envOr("BP_CA_DIR", "/var/lib/bp-hub/ca"), "lab CA directory, created on first start [BP_CA_DIR]")
	fs.StringVar(&c.CA.CertFile, "ca-cert", envOr("BP_CA_CERT", ""), "managed/external: intermediate CA certificate bundle (PEM) [BP_CA_CERT]")
	fs.StringVar(&c.CA.KeyFile, "ca-key", envOr("BP_CA_KEY", ""), "managed/external: intermediate CA key (PKCS#8 PEM) [BP_CA_KEY]")
	autoApprove := envOr("BP_AUTO_APPROVE", "false")
	fs.StringVar(&autoApprove, "auto-approve", autoApprove, "approve every registration automatically, lab only [BP_AUTO_APPROVE]")

	fs.StringVar(&c.TLS.Mode, "tls-mode", envOr("BP_TLS_MODE", servertls.ModeOff), "hub certificate: off|blueprint|letsencrypt|provided [BP_TLS_MODE]")
	hostnames := envOr("BP_TLS_HOSTNAMES", "")
	fs.StringVar(&hostnames, "tls-hostnames", hostnames, "comma-separated DNS names/IPs for the hub certificate (blueprint, letsencrypt) [BP_TLS_HOSTNAMES]")
	fs.StringVar(&c.TLS.CacheDir, "tls-cache-dir", envOr("BP_TLS_CACHE_DIR", "/var/lib/bp-hub/acme"), "letsencrypt: ACME account and certificate cache [BP_TLS_CACHE_DIR]")
	fs.StringVar(&c.TLS.Email, "tls-email", envOr("BP_TLS_EMAIL", ""), "letsencrypt: contact email, optional [BP_TLS_EMAIL]")
	fs.StringVar(&c.TLS.CertFile, "tls-cert", envOr("BP_TLS_CERT", ""), "provided: certificate chain PEM [BP_TLS_CERT]")
	fs.StringVar(&c.TLS.KeyFile, "tls-key", envOr("BP_TLS_KEY", ""), "provided: private key PEM [BP_TLS_KEY]")

	fs.StringVar(&c.Tunnel.Addr, "tunnel-addr", envOr("BP_TUNNEL_ADDR", ":8443"), "agent tunnel listener (mutual TLS; needs a CA mode); empty disables [BP_TUNNEL_ADDR]")
	tunnelHosts := envOr("BP_TUNNEL_HOSTNAMES", "localhost,127.0.0.1")
	fs.StringVar(&tunnelHosts, "tunnel-hostnames", tunnelHosts, "names/IPs for the tunnel certificate when --tls-mode is off [BP_TUNNEL_HOSTNAMES]")
	fs.StringVar(&c.Tunnel.NATSURL, "nats-url", envOr("BP_NATS_URL", ""), "NATS for agent events and routing across replicas; empty: single replica [BP_NATS_URL]")
	host, _ := os.Hostname()
	fs.StringVar(&c.Tunnel.ReplicaID, "replica-id", envOr("BP_REPLICA_ID", host), "this replica's name in the agent routing table [BP_REPLICA_ID]")
	tunnelHeartbeat := envOr("BP_TUNNEL_HEARTBEAT", "30s")
	fs.StringVar(&tunnelHeartbeat, "tunnel-heartbeat", tunnelHeartbeat, "tunnel ping/heartbeat interval [BP_TUNNEL_HEARTBEAT]")
	tunnelRevalidate := envOr("BP_TUNNEL_REVALIDATE", "5m")
	fs.StringVar(&tunnelRevalidate, "tunnel-revalidate", tunnelRevalidate, "how often open tunnels are re-checked for revocation [BP_TUNNEL_REVALIDATE]")
	relayGrace := envOr("BP_RELAY_GRACE", "30s")
	fs.StringVar(&relayGrace, "relay-grace", relayGrace, "how long a lost site relay keeps its role before another agent takes over [BP_RELAY_GRACE]")
	relayReturn := envOr("BP_RELAY_RETURN_AFTER", "2m")
	fs.StringVar(&relayReturn, "relay-return-after", relayReturn, "how long a returning cluster agent waits before taking the relay role back [BP_RELAY_RETURN_AFTER]")
	relayStreams := envOr("BP_RELAY_MAX_STREAMS", "256")
	fs.StringVar(&relayStreams, "relay-max-streams", relayStreams, "most agents one site relay may carry [BP_RELAY_MAX_STREAMS]")
	relayPending := envOr("BP_RELAY_MAX_PENDING", "32")
	fs.StringVar(&relayPending, "relay-max-pending", relayPending, "most relayed agents in their handshake at once, per relay [BP_RELAY_MAX_PENDING]")
	relayRegistration := envOr("BP_RELAY_MAX_REGISTRATION", "8")
	fs.StringVar(&relayRegistration, "relay-max-registration", relayRegistration, "most registrations at once through one site relay [BP_RELAY_MAX_REGISTRATION]")
	fs.StringVar(&c.Tunnel.RelayRegistrationUpstream, "relay-registration-upstream", envOr("BP_RELAY_REGISTRATION_UPSTREAM", ""),
		"host:port that terminates the hub's TLS (the ingress), where registrations through site relays are forwarded; empty: the hub serves them itself when it holds its certificate [BP_RELAY_REGISTRATION_UPSTREAM]")

	fs.StringVar(&c.Tunnel.NATSAuth.Creds, "nats-creds", envOr("BP_NATS_CREDS", ""), "NATS JWT credentials file [BP_NATS_CREDS]")
	fs.StringVar(&c.Tunnel.NATSAuth.NKey, "nats-nkey", envOr("BP_NATS_NKEY", ""), "NATS nkey seed file, instead of a creds file [BP_NATS_NKEY]")
	fs.StringVar(&c.Tunnel.NATSAuth.CA, "nats-ca", envOr("BP_NATS_CA", ""), "CA certificate (PEM) that signed the NATS server's certificate [BP_NATS_CA]")
	fs.StringVar(&c.Tunnel.NATSAuth.Cert, "nats-cert", envOr("BP_NATS_CERT", ""), "client certificate (PEM) for mutual TLS with NATS [BP_NATS_CERT]")
	fs.StringVar(&c.Tunnel.NATSAuth.Key, "nats-key", envOr("BP_NATS_KEY", ""), "client certificate key (PEM) for mutual TLS with NATS [BP_NATS_KEY]")
	fs.StringVar(&c.Tunnel.NATSNamespace, "nats-namespace", envOr("BP_NATS_NAMESPACE", ""), "separate agent state stream for hubs sharing a NATS server [BP_NATS_NAMESPACE]")
	ingestWorkers := envOr("BP_INGEST_WORKERS", "8")
	fs.StringVar(&ingestWorkers, "ingest-workers", ingestWorkers, "workers per replica applying agent state from NATS [BP_INGEST_WORKERS]")
	historyMonths := envOr("BP_HISTORY_MONTHS", "3")
	fs.StringVar(&historyMonths, "history-months", historyMonths, "months of observed-state history to keep [BP_HISTORY_MONTHS]")

	driftWorkers := envOr("BP_DRIFT_WORKERS", "4")
	fs.StringVar(&driftWorkers, "drift-workers", driftWorkers, "drift checks run at once per replica [BP_DRIFT_WORKERS]")
	driftInterval := envOr("BP_DRIFT_MIN_INTERVAL", "10s")
	fs.StringVar(&driftInterval, "drift-min-interval", driftInterval, "least time between two drift checks of one target [BP_DRIFT_MIN_INTERVAL]")
	driftHistory := envOr("BP_DRIFT_HISTORY_MONTHS", "3")
	fs.StringVar(&driftHistory, "drift-history-months", driftHistory, "months of drift report history to keep, 1 to 120 [BP_DRIFT_HISTORY_MONTHS]")

	maxOffline := envOr("BP_MAX_OFFLINE", "2160h")
	fs.StringVar(&maxOffline, "max-offline", maxOffline, "how long after expiry an agent may still renew, e.g. 8760h for ships [BP_MAX_OFFLINE]")

	shutdown := envOr("BP_SHUTDOWN_TIMEOUT", "15s")
	fs.StringVar(&shutdown, "shutdown-timeout", shutdown, "graceful shutdown timeout [BP_SHUTDOWN_TIMEOUT]")

	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("%w: unexpected arguments %v", ErrInvalid, fs.Args())
	}

	d, err := time.ParseDuration(shutdown)
	if err != nil || d <= 0 {
		return Config{}, fmt.Errorf("%w: shutdown timeout %q must be a positive duration", ErrInvalid, shutdown)
	}
	c.ShutdownTimeout = d

	c.TLS.Hostnames = splitList(hostnames)
	c.Tunnel.Hostnames = splitList(tunnelHosts)
	for name, v := range map[string]struct {
		raw string
		dst *time.Duration
	}{
		"tunnel heartbeat": {tunnelHeartbeat, &c.Tunnel.Heartbeat}, "tunnel revalidate": {tunnelRevalidate, &c.Tunnel.Revalidate},
		"relay grace": {relayGrace, &c.Tunnel.RelayGrace}, "relay return-after": {relayReturn, &c.Tunnel.RelayReturnAfter},
		"drift min interval": {driftInterval, &c.Drift.MinInterval},
	} {
		if *v.dst, err = time.ParseDuration(v.raw); err != nil || *v.dst <= 0 {
			return Config{}, fmt.Errorf("%w: %s %q must be a positive duration", ErrInvalid, name, v.raw)
		}
	}
	for name, v := range map[string]struct {
		raw string
		dst *int
	}{
		"ingest workers": {ingestWorkers, &c.Tunnel.IngestWorkers}, "history months": {historyMonths, &c.Tunnel.HistoryMonths},
		"relay max streams": {relayStreams, &c.Tunnel.RelayMaxStreams}, "relay max pending": {relayPending, &c.Tunnel.RelayMaxPending},
		"relay max registration": {relayRegistration, &c.Tunnel.RelayMaxRegistration},
		"drift workers":          {driftWorkers, &c.Drift.Workers}, "drift history months": {driftHistory, &c.Drift.HistoryMonths},
	} {
		if *v.dst, err = strconv.Atoi(v.raw); err != nil || *v.dst < 1 {
			return Config{}, fmt.Errorf("%w: %s %q must be a positive number", ErrInvalid, name, v.raw)
		}
	}
	if c.Drift.HistoryMonths > maxHistoryMonths {
		return Config{}, fmt.Errorf("%w: drift history months %d must be at most %d", ErrInvalid, c.Drift.HistoryMonths, maxHistoryMonths)
	}
	if up := c.Tunnel.RelayRegistrationUpstream; up != "" {
		host, port, splitErr := net.SplitHostPort(up)
		if n, portErr := strconv.Atoi(port); splitErr != nil || host == "" || strings.Contains(host, "/") || portErr != nil || n < 1 || n > 65535 {
			return Config{}, fmt.Errorf("%w: relay registration upstream %q must be host:port", ErrInvalid, up)
		}
	}
	if c.MaxOffline, err = time.ParseDuration(maxOffline); err != nil || c.MaxOffline <= 0 {
		return Config{}, fmt.Errorf("%w: max offline %q must be a positive duration such as 2160h", ErrInvalid, maxOffline)
	}
	if c.AutoApprove, err = strconv.ParseBool(autoApprove); err != nil {
		return Config{}, fmt.Errorf("%w: auto-approve %q must be true or false", ErrInvalid, autoApprove)
	}

	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func (c Config) validate() error {
	if c.HTTPAddr == "" {
		return fmt.Errorf("%w: http address is required", ErrInvalid)
	}
	if c.DatabaseURL == "" {
		return fmt.Errorf("%w: database URL is required (--database-url or BP_DATABASE_URL)", ErrInvalid)
	}
	u, err := url.Parse(c.DatabaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return fmt.Errorf("%w: database URL must be a postgres:// URL", ErrInvalid)
	}
	if err := c.CA.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if c.AutoApprove && c.CA.Mode == ca.ModeOff {
		return fmt.Errorf("%w: auto-approve needs registration enabled (set a CA mode)", ErrInvalid)
	}
	if err := c.TLS.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := c.Tunnel.NATSAuth.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if c.Tunnel.NATSAuth.set() && c.Tunnel.NATSURL == "" {
		return fmt.Errorf("%w: NATS credentials or certificates given without a NATS URL (BP_NATS_URL)", ErrInvalid)
	}
	if c.TLS.Mode == servertls.ModeBlueprint && (c.CA.Mode == ca.ModeOff || c.CA.Mode == "") {
		return fmt.Errorf("%w: --tls-mode blueprint needs the agent CA (set --ca-mode)", ErrInvalid)
	}
	return nil
}

// RedactedDatabaseURL returns DatabaseURL with any password removed, safe to log.
func (c Config) RedactedDatabaseURL() string {
	u, err := url.Parse(c.DatabaseURL)
	if err != nil {
		return "<unparseable>"
	}
	return u.Redacted()
}

func splitList(s string) []string {
	var out []string
	for _, h := range strings.Split(s, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}
