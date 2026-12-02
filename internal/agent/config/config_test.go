package config

import (
	"errors"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

const (
	node    = agentv1.AgentMode_AGENT_MODE_NODE
	cluster = agentv1.AgentMode_AGENT_MODE_CLUSTER
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func host(name string) func() (string, error) { return func() (string, error) { return name, nil } }

func TestLoadNodeDefaults(t *testing.T) {
	t.Parallel()
	c, err := Load(node, nil, env(map[string]string{"BP_FLEET": "retail", "BP_SITE": "store-0042"}), host("Edge-Node-1.store.example"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Identity.GetNode() != "edge-node-1" {
		t.Errorf("node should default to lower-cased short hostname, got %q", c.Identity.GetNode())
	}
	if c.HTTPAddr != "127.0.0.1:9090" {
		t.Errorf("node agent should bind metrics to loopback by default, got %q", c.HTTPAddr)
	}
	if c.Identity.GetCluster() != "" {
		t.Errorf("cluster should be optional for a node agent, got %q", c.Identity.GetCluster())
	}
	if c.LogRate != 5 || c.LogBurst != 50 || c.LogLevel != "info" || c.LogFormat != "json" {
		t.Errorf("unexpected defaults: %+v", c)
	}
}

func TestLoadClusterFlagsBeatEnv(t *testing.T) {
	t.Parallel()
	e := env(map[string]string{"BP_FLEET": "retail", "BP_SITE": "store-0042", "BP_CLUSTER": "from-env", "BP_HTTP_ADDR": ":7000"})
	c, err := Load(cluster, []string{"--cluster", "edge-1", "--hub-url", "wss://hub.example/tunnel"}, e, host("ignored"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Identity.GetCluster() != "edge-1" || c.HTTPAddr != ":7000" || c.HubURL != "wss://hub.example/tunnel" {
		t.Fatalf("unexpected config: %+v identity=%v", c, c.Identity)
	}
	if c.Identity.GetNode() != "" {
		t.Fatalf("cluster agent must not have a node: %q", c.Identity.GetNode())
	}
}

func TestLoadErrors(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BP_FLEET": "retail", "BP_SITE": "store-0042", "BP_CLUSTER": "edge-1"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for kk, vv := range base {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	badHost := func() (string, error) { return "", errors.New("no hostname") }

	tests := []struct {
		name string
		mode agentv1.AgentMode
		args []string
		env  map[string]string
		host func() (string, error)
	}{
		{name: "unknown mode", mode: agentv1.AgentMode_AGENT_MODE_UNSPECIFIED, env: base, host: host("n")},
		{name: "missing fleet", mode: cluster, env: with("BP_FLEET", ""), host: host("n")},
		{name: "cluster agent missing cluster", mode: cluster, env: with("BP_CLUSTER", ""), host: host("n")},
		{name: "invalid site label", mode: cluster, env: with("BP_SITE", "Store_42"), host: host("n")},
		{name: "hostname not a label", mode: node, env: base, host: host("bad_host")},
		{name: "hostname unavailable", mode: node, env: base, host: badHost},
		{name: "node flag on cluster agent", mode: cluster, args: []string{"--node", "x"}, env: base, host: host("n")},
		{name: "stray argument", mode: cluster, args: []string{"extra"}, env: base, host: host("n")},
		{name: "empty http addr", mode: cluster, args: []string{"--http-addr", ""}, env: base, host: host("n")},
		{name: "zero log rate", mode: cluster, args: []string{"--log-rate", "0"}, env: base, host: host("n")},
		{name: "zero burst", mode: cluster, args: []string{"--log-burst", "0"}, env: base, host: host("n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(tt.mode, tt.args, env(tt.env), tt.host); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestExplicitNodeSkipsHostname(t *testing.T) {
	t.Parallel()
	failing := func() (string, error) { return "", errors.New("must not be called") }
	c, err := Load(node, []string{"--node", "node-a"}, env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s"}), failing)
	if err != nil || c.Identity.GetNode() != "node-a" {
		t.Fatalf("got %v, %v", c.Identity, err)
	}
}

func TestRegistrationSettings(t *testing.T) {
	t.Parallel()
	e := env(map[string]string{"BP_HUB_URL": "https://hub.example.com/", "BP_REGISTRATION_TOKEN": "bpr_x", "BP_HUB_CA": "/etc/blueprint/hub-ca.pem"})
	// With a hub, fleet/site aren't required: the identity comes from registration.
	c, err := Load(node, nil, e, func() (string, error) { return "", errors.New("no hostname") })
	if err != nil {
		t.Fatal(err)
	}
	if c.RegistrationToken != "bpr_x" || c.StateDir != "/var/lib/blueprint/identity" || c.HubCAFile != "/etc/blueprint/hub-ca.pem" {
		t.Fatalf("settings: %+v", c)
	}
	for in, want := range map[string]string{
		"https://hub.example.com/":     "https://hub.example.com",
		"ws://hub:8080/tunnel":         "http://hub:8080",
		"wss://hub.example.com/tunnel": "https://hub.example.com",
		"http://10.0.0.5:8080/bp/":     "http://10.0.0.5:8080/bp",
	} {
		got, urlErr := Config{HubURL: in}.RegistrationURL()
		if urlErr != nil || got != want {
			t.Errorf("%s -> %q, %v; want %q", in, got, urlErr, want)
		}
	}
	for _, bad := range []string{"ftp://hub", "not a url", ""} {
		if _, urlErr := (Config{HubURL: bad}).RegistrationURL(); !errors.Is(urlErr, ErrInvalid) {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err = Load(node, []string{"--registration-token", "bpr_x"}, env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s"}), host("h")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("token without hub: %v", err)
	}
	if c.AllowInsecureHub {
		t.Fatal("insecure hub allowed by default")
	}
	lab := env(map[string]string{"BP_HUB_URL": "http://192.168.1.10:8080", "BP_ALLOW_INSECURE_HUB": "true"})
	if c, err = Load(node, nil, lab, host("h")); err != nil || !c.AllowInsecureHub {
		t.Fatalf("lab switch: %+v %v", c, err)
	}
	if _, err = Load(node, nil, env(map[string]string{"BP_HUB_URL": "http://h", "BP_ALLOW_INSECURE_HUB": "yes please"}), host("h")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad bool accepted: %v", err)
	}
}

func TestTunnelURL(t *testing.T) {
	t.Parallel()
	for hub, want := range map[string]string{
		"https://hub.example.com":      "wss://hub.example.com:8443/v1/tunnel",
		"https://hub.example.com:9443": "wss://hub.example.com:8443/v1/tunnel",
		"ws://hub:8080/tunnel":         "wss://hub:8443/v1/tunnel",
		"http://[::1]:8080":            "wss://[::1]:8443/v1/tunnel",
	} {
		if got, err := (Config{HubURL: hub}).TunnelURL(); err != nil || got != want {
			t.Errorf("%s -> %q, %v; want %q", hub, got, err, want)
		}
	}
	if got, err := (Config{HubURL: "https://x", TunnelURLOverride: "wss://lb.example.com:443/v1/tunnel"}).TunnelURL(); err != nil || got != "wss://lb.example.com:443/v1/tunnel" {
		t.Errorf("override: %q, %v", got, err)
	}
	for _, bad := range []Config{{HubURL: "not a url"}, {HubURL: "https://x", TunnelURLOverride: "ws://plain:8443/v1/tunnel"}} {
		if _, err := bad.TunnelURL(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestWatchExclude(t *testing.T) {
	t.Parallel()
	e := env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s", "BP_CLUSTER": "c", "BP_WATCH_EXCLUDE": " ConfigMap, ,Pod "})
	c, err := Load(cluster, nil, e, nil)
	if err != nil || len(c.WatchExclude) != 2 || c.WatchExclude[0] != "ConfigMap" || c.WatchExclude[1] != "Pod" {
		t.Fatalf("from env: %q, %v", c.WatchExclude, err)
	}
	c, err = Load(cluster, []string{"--watch-exclude", "Node"}, e, nil)
	if err != nil || len(c.WatchExclude) != 1 || c.WatchExclude[0] != "Node" {
		t.Fatalf("flag over env: %q, %v", c.WatchExclude, err)
	}
	if _, err := Load(node, []string{"--watch-exclude", "Pod"}, e, func() (string, error) { return "n", nil }); !errors.Is(err, ErrInvalid) {
		t.Errorf("node agent accepted --watch-exclude: %v", err)
	}
}

func TestNodeInventorySettings(t *testing.T) {
	t.Parallel()
	hn := func() (string, error) { return "n1", nil }
	e := env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s"})
	c, err := Load(node, nil, e, hn)
	if err != nil || c.InventoryInterval != 5*time.Minute || c.ManagedPaths != nil || c.PrivSocket != "/run/bp-agent-priv.sock" {
		t.Fatalf("defaults: %v %q %q %v", c.InventoryInterval, c.ManagedPaths, c.PrivSocket, err)
	}
	off, err := Load(node, []string{"--priv-socket", ""}, e, hn)
	if err != nil || off.PrivSocket != "" {
		t.Fatalf("helper off: %q %v", off.PrivSocket, err)
	}
	e = env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s", "BP_INVENTORY_INTERVAL": "10m", "BP_MANAGED_PATHS": "/etc/a.conf, etc/b/*.conf"})
	c, err = Load(node, []string{"--inventory-interval", "2m"}, e, hn)
	if err != nil || c.InventoryInterval != 2*time.Minute || len(c.ManagedPaths) != 2 || c.ManagedPaths[0] != "etc/a.conf" || c.ManagedPaths[1] != "etc/b/*.conf" {
		t.Fatalf("set: %v %q %v", c.InventoryInterval, c.ManagedPaths, err)
	}
	c, err = Load(node, []string{"--managed-paths", "/etc/x"}, e, hn)
	if err != nil || len(c.ManagedPaths) != 1 || c.ManagedPaths[0] != "etc/x" {
		t.Fatalf("flag: %q %v", c.ManagedPaths, err)
	}
	for _, bad := range []string{"30s", "soon", "-5m"} {
		if _, err := Load(node, []string{"--inventory-interval", bad}, e, hn); !errors.Is(err, ErrInvalid) {
			t.Errorf("interval %q accepted: %v", bad, err)
		}
	}
	if c, err := Load(cluster, nil, env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s", "BP_CLUSTER": "c"}), nil); err != nil || c.InventoryInterval != 0 {
		t.Errorf("cluster agent inventory interval = %v, %v", c.InventoryInterval, err)
	}
}

func TestNodeFirmwareSettings(t *testing.T) {
	t.Parallel()
	hn := func() (string, error) { return "n1", nil }
	base := map[string]string{"BP_FLEET": "f", "BP_SITE": "s"}
	with := func(kv ...string) func(string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return env(m)
	}
	tests := []struct {
		name     string
		args     []string
		env      func(string) string
		interval time.Duration
		socket   string
		wantErr  bool
	}{
		{name: "defaults", env: with(), interval: 6 * time.Hour, socket: "/run/bp-agent-bmc.sock"},
		{name: "environment", env: with("BP_FIRMWARE_INTERVAL", "1h", "BP_BMC_SOCKET", "/tmp/b.sock"), interval: time.Hour, socket: "/tmp/b.sock"},
		{name: "flags win", args: []string{"--firmware-interval", "10m", "--bmc-socket", ""}, env: with("BP_FIRMWARE_INTERVAL", "1h"), interval: 10 * time.Minute},
		{name: "below the minimum", args: []string{"--firmware-interval", "9m"}, env: with(), wantErr: true},
		{name: "not a duration", env: with("BP_FIRMWARE_INTERVAL", "daily"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, err := Load(node, tt.args, tt.env, hn)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				if !errors.Is(err, ErrInvalid) {
					t.Errorf("error %v is not ErrInvalid", err)
				}
				return
			}
			if c.BMCLinkSocket != "/run/bp-agent-bmc-link.sock" {
				t.Errorf("BMCLinkSocket = %q", c.BMCLinkSocket)
			}
			if c.FirmwareInterval != tt.interval || c.BMCSocket != tt.socket {
				t.Errorf("FirmwareInterval, BMCSocket = %v, %q; want %v, %q", c.FirmwareInterval, c.BMCSocket, tt.interval, tt.socket)
			}
		})
	}
	if c, err := Load(cluster, nil, env(map[string]string{"BP_FLEET": "f", "BP_SITE": "s", "BP_CLUSTER": "c"}), nil); err != nil || c.FirmwareInterval != 0 || c.BMCSocket != "" {
		t.Errorf("cluster agent firmware settings = %v %q, %v", c.FirmwareInterval, c.BMCSocket, err)
	}
}

func TestMCPNeverAllowWrite(t *testing.T) {
	t.Parallel()
	for _, mode := range []agentv1.AgentMode{node, cluster} {
		base := map[string]string{"BP_FLEET": "f", "BP_SITE": "s", "BP_CLUSTER": "c", "BP_NODE": "n"}
		c, err := Load(mode, nil, env(base), host("n"))
		if err != nil || c.MCPNeverAllowWrite {
			t.Fatalf("%v default: %v %v", mode, c.MCPNeverAllowWrite, err)
		}
		base["BP_MCP_NEVER_ALLOW_WRITE"] = "true"
		if c, err = Load(mode, nil, env(base), host("n")); err != nil || !c.MCPNeverAllowWrite {
			t.Fatalf("%v from env: %v %v", mode, c.MCPNeverAllowWrite, err)
		}
		if c, err = Load(mode, []string{"--mcp-never-allow-write=false"}, env(base), host("n")); err != nil || c.MCPNeverAllowWrite {
			t.Fatalf("%v flag beats env: %v %v", mode, c.MCPNeverAllowWrite, err)
		}
		base["BP_MCP_NEVER_ALLOW_WRITE"] = "maybe"
		if _, err = Load(mode, nil, env(base), host("n")); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v invalid value: %v", mode, err)
		}
	}
}
