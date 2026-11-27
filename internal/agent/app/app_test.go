package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
)

func testConfig() config.Config {
	return config.Config{
		Mode:     agentv1.AgentMode_AGENT_MODE_NODE,
		Identity: &agentv1.Identity{Fleet: "retail", Site: "store-0042", Node: "node-a"},
		HTTPAddr: "127.0.0.1:0",
	}
}

func TestHandlerEndpoints(t *testing.T) {
	t.Parallel()
	h := Handler(testConfig())
	tests := []struct {
		method, path string
		wantCode     int
		wantBody     string
	}{
		{http.MethodGet, "/healthz", http.StatusOK, `"ok"`},
		{http.MethodGet, "/readyz", http.StatusOK, `"ok"`},
		{http.MethodGet, "/metrics", http.StatusOK, `bp_agent_info{mode="node"`},
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed, ""},
		{http.MethodGet, "/nope", http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+tt.path, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), tt.method, tt.path, nil))
			if rec.Code != tt.wantCode || !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("got %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestServeAndShutdown(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	log := slog.New(slog.DiscardHandler)
	go func() { done <- Serve(ctx, testConfig(), log, ln) }()

	url := "http://" + ln.Addr().String() + "/metrics"
	var body string
	for range 50 {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(b)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(body, "process_resident_memory_bytes") {
		t.Fatalf("metrics not served over the listener: %q", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
}

func TestRunListenError(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HTTPAddr = "256.0.0.1:1" // invalid address
	if err := Run(context.Background(), cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected listen error")
	}
}

func TestModeName(t *testing.T) {
	t.Parallel()
	c := testConfig()
	if got := modeName(c); got != "node" {
		t.Fatalf("modeName = %q", got)
	}
	c.Mode = agentv1.AgentMode_AGENT_MODE_CLUSTER
	if got := modeName(c); got != "cluster" {
		t.Fatalf("modeName = %q", got)
	}
}
