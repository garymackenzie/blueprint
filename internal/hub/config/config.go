// Package config loads bp-hub configuration from command-line flags and
// BP_* environment variables. Precedence: flag, then environment, then default.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/ca"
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

	fs.StringVar(&c.CA.Mode, "ca-mode", envOr("BP_CA_MODE", ca.ModeOff), "agent CA: off|lab|managed|external [BP_CA_MODE]")
	fs.StringVar(&c.CA.Dir, "ca-dir", envOr("BP_CA_DIR", "/var/lib/bp-hub/ca"), "lab CA directory, created on first start [BP_CA_DIR]")
	fs.StringVar(&c.CA.CertFile, "ca-cert", envOr("BP_CA_CERT", ""), "managed/external: intermediate CA certificate bundle (PEM) [BP_CA_CERT]")
	fs.StringVar(&c.CA.KeyFile, "ca-key", envOr("BP_CA_KEY", ""), "managed/external: intermediate CA key (PKCS#8 PEM) [BP_CA_KEY]")
	autoApprove := envOr("BP_AUTO_APPROVE", "false")
	fs.StringVar(&autoApprove, "auto-approve", autoApprove, "approve every registration automatically, lab only [BP_AUTO_APPROVE]")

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
