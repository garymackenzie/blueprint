// Package config loads bp-agent configuration for the node and cluster modes
// from flags and BP_* environment variables (flag > environment > default).
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// ErrInvalid is returned when configuration is missing or malformed.
var ErrInvalid = errors.New("invalid configuration")

// Config is the complete bp-agent configuration for one mode.
type Config struct {
	Mode     agentv1.AgentMode
	Identity *agentv1.Identity
	// HubURL is where the tunnel will connect (#20). Optional until then.
	HubURL string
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
	fs.StringVar(&c.HubURL, "hub-url", envOr("BP_HUB_URL", ""), "hub tunnel URL (used from #20) [BP_HUB_URL]")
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

	if mode == agentv1.AgentMode_AGENT_MODE_NODE && c.Identity.Node == "" {
		h, err := hostname()
		if err != nil {
			return Config{}, fmt.Errorf("%w: no --node given and hostname unavailable: %w", ErrInvalid, err)
		}
		c.Identity.Node = strings.ToLower(strings.SplitN(h, ".", 2)[0])
	}

	if err := protocol.ValidateIdentity(c.Identity, mode); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if c.HTTPAddr == "" {
		return Config{}, fmt.Errorf("%w: http address is required", ErrInvalid)
	}
	if c.LogRate <= 0 || c.LogBurst < 1 {
		return Config{}, fmt.Errorf("%w: log rate and burst must be positive", ErrInvalid)
	}
	return c, nil
}
