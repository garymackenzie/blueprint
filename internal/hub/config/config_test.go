package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

const dbURL = "postgres://bp:secret@db:5432/blueprint?sslmode=disable"

func TestLoadDefaults(t *testing.T) {
	t.Parallel()
	c, err := Load(nil, env(map[string]string{"BP_DATABASE_URL": dbURL}))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8080" || c.LogLevel != "info" || c.LogFormat != "json" || c.ShutdownTimeout != 15*time.Second || c.DevAPIToken != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoadPrecedence(t *testing.T) {
	t.Parallel()
	e := env(map[string]string{
		"BP_DATABASE_URL":     dbURL,
		"BP_HTTP_ADDR":        ":9000",
		"BP_LOG_LEVEL":        "debug",
		"BP_SHUTDOWN_TIMEOUT": "30s",
		"BP_DEV_API_TOKEN":    "from-env",
		"BP_DESIRED_GIT":      "/etc/blueprint/git.yaml",
	})
	c, err := Load([]string{"--http-addr", ":9100", "--shutdown-timeout", "5s"}, e)
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":9100" {
		t.Errorf("flag should beat env: HTTPAddr = %q", c.HTTPAddr)
	}
	if c.ShutdownTimeout != 5*time.Second {
		t.Errorf("flag should beat env: ShutdownTimeout = %v", c.ShutdownTimeout)
	}
	if c.LogLevel != "debug" || c.DevAPIToken != "from-env" || c.DesiredGitConfig != "/etc/blueprint/git.yaml" {
		t.Errorf("env should beat default: %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "missing database url", env: map[string]string{}},
		{name: "non-postgres url", env: map[string]string{"BP_DATABASE_URL": "mysql://x"}},
		{name: "bad shutdown", env: map[string]string{"BP_DATABASE_URL": dbURL, "BP_SHUTDOWN_TIMEOUT": "soon"}},
		{name: "zero shutdown", args: []string{"--shutdown-timeout", "0s"}, env: map[string]string{"BP_DATABASE_URL": dbURL}},
		{name: "unknown flag", args: []string{"--nope"}, env: map[string]string{"BP_DATABASE_URL": dbURL}},
		{name: "stray argument", args: []string{"extra"}, env: map[string]string{"BP_DATABASE_URL": dbURL}},
		{name: "empty http addr", args: []string{"--http-addr", ""}, env: map[string]string{"BP_DATABASE_URL": dbURL}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(tt.args, env(tt.env)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestRedactedDatabaseURL(t *testing.T) {
	t.Parallel()
	c := Config{DatabaseURL: dbURL}
	got := c.RedactedDatabaseURL()
	if strings.Contains(got, "secret") || !strings.Contains(got, "bp:xxxxx@db:5432") {
		t.Fatalf("password not redacted: %q", got)
	}
	if (Config{DatabaseURL: "postgres://%zz"}).RedactedDatabaseURL() != "<unparseable>" {
		t.Fatal("unparseable URL should be masked")
	}
}

func TestLoadCAAndAutoApprove(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BP_DATABASE_URL": dbURL}
	c, err := Load(nil, env(base))
	if err != nil || c.CA.Mode != "off" || c.AutoApprove || c.MaxOffline != 90*24*time.Hour {
		t.Fatalf("defaults: %+v, %v", c.CA, err)
	}
	c, err = Load([]string{"--ca-mode", "lab", "--ca-dir", "/tmp/ca", "--auto-approve", "true"}, env(base))
	if err != nil || c.CA.Mode != "lab" || c.CA.Dir != "/tmp/ca" || !c.AutoApprove {
		t.Fatalf("lab: %+v auto=%v, %v", c.CA, c.AutoApprove, err)
	}
	e := map[string]string{"BP_DATABASE_URL": dbURL, "BP_CA_MODE": "external", "BP_CA_CERT": "/c.pem", "BP_CA_KEY": "/k.pem"}
	if c, err = Load(nil, env(e)); err != nil || c.CA.CertFile != "/c.pem" || c.CA.KeyFile != "/k.pem" {
		t.Fatalf("external from env: %+v, %v", c.CA, err)
	}
	for name, args := range map[string][]string{
		"unknown mode":          {"--ca-mode", "acme"},
		"external without file": {"--ca-mode", "external"},
		"bad bool":              {"--ca-mode", "lab", "--auto-approve", "yes please"},
		"auto-approve with off": {"--auto-approve", "true"},
		"bad max offline":       {"--max-offline", "forever"},
		"zero max offline":      {"--max-offline", "0s"},
	} {
		if _, err := Load(args, env(base)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestLoadTLS(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BP_DATABASE_URL": dbURL}
	c, err := Load(nil, env(base))
	if err != nil || c.TLS.Mode != "off" {
		t.Fatalf("default: %+v, %v", c.TLS, err)
	}
	c, err = Load([]string{"--ca-mode", "lab", "--ca-dir", "/tmp/ca", "--tls-mode", "blueprint", "--tls-hostnames", "hub.lab, 10.0.0.5 ,"}, env(base))
	if err != nil || c.TLS.Mode != "blueprint" || len(c.TLS.Hostnames) != 2 || c.TLS.Hostnames[1] != "10.0.0.5" {
		t.Fatalf("blueprint: %+v, %v", c.TLS, err)
	}
	e := map[string]string{"BP_DATABASE_URL": dbURL, "BP_TLS_MODE": "provided", "BP_TLS_CERT": "/c", "BP_TLS_KEY": "/k"}
	if c, err = Load(nil, env(e)); err != nil || c.TLS.CertFile != "/c" {
		t.Fatalf("provided: %+v, %v", c.TLS, err)
	}
	for name, args := range map[string][]string{
		"blueprint without CA":     {"--tls-mode", "blueprint", "--tls-hostnames", "hub"},
		"blueprint without names":  {"--ca-mode", "lab", "--tls-mode", "blueprint"},
		"provided without files":   {"--tls-mode", "provided"},
		"letsencrypt without name": {"--tls-mode", "letsencrypt"},
		"unknown mode":             {"--tls-mode", "acme"},
	} {
		if _, err := Load(args, env(base)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestLoadTunnel(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BP_DATABASE_URL": dbURL}
	c, err := Load(nil, env(base))
	if err != nil || c.Tunnel.Addr != ":8443" || c.Tunnel.Heartbeat != 30*time.Second || c.Tunnel.Revalidate != 5*time.Minute ||
		strings.Join(c.Tunnel.Hostnames, ",") != "localhost,127.0.0.1" {
		t.Fatalf("defaults: %+v, %v", c.Tunnel, err)
	}
	c, err = Load([]string{"--tunnel-addr", "", "--tunnel-hostnames", "hub.lab, 10.0.0.5", "--tunnel-heartbeat", "10s"}, env(base))
	if err != nil || c.Tunnel.Addr != "" || len(c.Tunnel.Hostnames) != 2 || c.Tunnel.Heartbeat != 10*time.Second {
		t.Fatalf("flags: %+v, %v", c.Tunnel, err)
	}
	for _, args := range [][]string{{"--tunnel-heartbeat", "soon"}, {"--tunnel-revalidate", "0s"}} {
		if _, err := Load(args, env(base)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestRelaySettings(t *testing.T) {
	t.Parallel()
	c, err := Load(nil, env(map[string]string{"BP_DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tunnel.RelayGrace != 30*time.Second || c.Tunnel.RelayReturnAfter != 2*time.Minute || c.Tunnel.RelayMaxStreams != 256 || c.Tunnel.RelayMaxPending != 32 {
		t.Fatalf("defaults %+v", c.Tunnel)
	}
	c, err = Load([]string{"--relay-grace", "1m", "--relay-return-after", "5m", "--relay-max-streams", "64", "--relay-max-pending", "8"}, env(map[string]string{"BP_DATABASE_URL": "postgres://x"}))
	if err != nil || c.Tunnel.RelayGrace != time.Minute || c.Tunnel.RelayReturnAfter != 5*time.Minute || c.Tunnel.RelayMaxStreams != 64 || c.Tunnel.RelayMaxPending != 8 {
		t.Fatalf("flags: %+v %v", c.Tunnel, err)
	}
	if c.Tunnel.RelayMaxRegistration != 8 || c.Tunnel.RelayRegistrationUpstream != "" {
		t.Fatalf("registration defaults %+v", c.Tunnel)
	}
	c, err = Load([]string{"--relay-max-registration", "2", "--relay-registration-upstream", "ingress.example.com:443"}, env(map[string]string{"BP_DATABASE_URL": "postgres://x"}))
	if err != nil || c.Tunnel.RelayMaxRegistration != 2 || c.Tunnel.RelayRegistrationUpstream != "ingress.example.com:443" {
		t.Fatalf("registration flags: %+v %v", c.Tunnel, err)
	}
	for _, bad := range [][]string{
		{"--relay-grace", "0s"},
		{"--relay-max-streams", "0"},
		{"--relay-max-pending", "x"},
		{"--relay-max-registration", "0"},
		{"--relay-registration-upstream", "https://ingress.example.com"},
		{"--relay-registration-upstream", "ingress.example.com"},
	} {
		if _, err := Load(bad, env(map[string]string{"BP_DATABASE_URL": "postgres://x"})); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestLoadNATSAuth(t *testing.T) {
	t.Parallel()
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"BP_DATABASE_URL": dbURL, "BP_NATS_URL": "tls://nats:4222"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		want    NATSAuth
		wantErr string
	}{
		{name: "none", env: base(nil)},
		{
			name: "creds, CA and client certificate from the environment",
			env: base(map[string]string{
				"BP_NATS_CREDS": "/s/hub.creds", "BP_NATS_CA": "/t/ca.crt", "BP_NATS_CERT": "/t/tls.crt", "BP_NATS_KEY": "/t/tls.key",
			}),
			want: NATSAuth{Creds: "/s/hub.creds", CA: "/t/ca.crt", Cert: "/t/tls.crt", Key: "/t/tls.key"},
		},
		{
			name: "nkey from a flag beats the environment",
			args: []string{"--nats-nkey", "/f/hub.nk"},
			env:  base(map[string]string{"BP_NATS_NKEY": "/e/hub.nk"}),
			want: NATSAuth{NKey: "/f/hub.nk"},
		},
		{name: "a CA alone", env: base(map[string]string{"BP_NATS_CA": "/t/ca.crt"}), want: NATSAuth{CA: "/t/ca.crt"}},
		{
			name:    "creds and nkey",
			env:     base(map[string]string{"BP_NATS_CREDS": "/s/hub.creds", "BP_NATS_NKEY": "/s/hub.nk"}),
			wantErr: "not both",
		},
		{name: "certificate without key", env: base(map[string]string{"BP_NATS_CERT": "/t/tls.crt"}), wantErr: "together"},
		{name: "key without certificate", env: base(map[string]string{"BP_NATS_KEY": "/t/tls.key"}), wantErr: "together"},
		{
			name:    "credentials without a NATS URL",
			env:     map[string]string{"BP_DATABASE_URL": dbURL, "BP_NATS_CREDS": "/s/hub.creds"},
			wantErr: "BP_NATS_URL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, err := Load(tt.args, env(tt.env))
			if tt.wantErr != "" {
				if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want ErrInvalid mentioning %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.Tunnel.NATSAuth != tt.want {
				t.Fatalf("NATSAuth = %+v, want %+v", c.Tunnel.NATSAuth, tt.want)
			}
		})
	}
}

func TestDriftSettings(t *testing.T) {
	t.Parallel()
	c, err := Load(nil, env(map[string]string{"BP_DATABASE_URL": dbURL}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Drift != (Drift{Workers: 4, MinInterval: 10 * time.Second, HistoryMonths: 3}) {
		t.Fatalf("defaults %+v", c.Drift)
	}
	c, err = Load([]string{"--drift-workers", "8", "--drift-min-interval", "30s"},
		env(map[string]string{"BP_DATABASE_URL": dbURL, "BP_DRIFT_HISTORY_MONTHS": "12", "BP_DRIFT_WORKERS": "2"}))
	if err != nil || c.Drift != (Drift{Workers: 8, MinInterval: 30 * time.Second, HistoryMonths: 12}) {
		t.Fatalf("flags and env: %+v %v", c.Drift, err)
	}
	for _, bad := range [][]string{
		{"--drift-workers", "0"},
		{"--drift-min-interval", "0s"},
		{"--drift-min-interval", "soon"},
		{"--drift-history-months", "0"},
		{"--drift-history-months", "121"},
		{"--drift-history-months", "three"},
	} {
		if _, err := Load(bad, env(map[string]string{"BP_DATABASE_URL": dbURL})); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: err = %v, want ErrInvalid", bad, err)
		}
	}
}
