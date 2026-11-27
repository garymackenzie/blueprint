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
	if c.LogLevel != "debug" || c.DevAPIToken != "from-env" {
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
