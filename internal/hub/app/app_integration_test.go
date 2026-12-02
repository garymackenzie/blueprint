//go:build integration

package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/logging"
)

func TestServeStartsMigratesAndShutsDown(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set")
	}

	log, err := logging.New(io.Discard, "info", "json")
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, config.Config{
			HTTPAddr:        ln.Addr().String(),
			DatabaseURL:     dbURL,
			ShutdownTimeout: 5 * time.Second,
			DevAPIToken:     "it-token",
		}, log, ln)
	}()

	get := func(path, token string) (int, string) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, derr := http.DefaultClient.Do(req)
		if derr != nil {
			return 0, derr.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		code, _ := get("/readyz", "")
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("hub never became ready (last code %d); serve err: %v", code, <-done)
		}
		time.Sleep(100 * time.Millisecond)
	}

	if code, body := get("/api/v1/version", "it-token"); code != http.StatusOK || !strings.Contains(body, "version") {
		t.Fatalf("version endpoint: %d %s", code, body)
	}
	// An API token made with bp-hub admin-token works against the running hub (ADR-0014).
	viewer, _, err := CreateAdminToken(context.Background(), dbURL, "it viewer", rbac.Grant{Role: rbac.Viewer}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get("/api/v1/whoami", viewer); code != http.StatusOK || !strings.Contains(body, `"role":"viewer"`) {
		t.Fatalf("whoami with an API token: %d %s", code, body)
	}
	// The desired-state API is served (ADR-0023); this fleet has no revision.
	if code, body := get(fmt.Sprintf("/api/v1/desired/it-%d", time.Now().UnixNano()), viewer); code != http.StatusNotFound || !strings.Contains(body, `"not_found"`) {
		t.Fatalf("desired head of a new fleet: %d %s", code, body)
	}
	if code, _ := get("/api/v1/api-tokens", viewer); code != http.StatusForbidden {
		t.Fatalf("viewer on an admin route: %d", code)
	}
	if _, _, err := CreateAdminToken(context.Background(), "postgres://127.0.0.1:1/none?connect_timeout=1", "x", rbac.Grant{Role: rbac.Admin}, 0); err == nil {
		t.Fatal("CreateAdminToken against no database succeeded")
	}
	if _, _, err := CreateAdminToken(context.Background(), dbURL, "", rbac.Grant{Role: rbac.Admin}, 0); err == nil {
		t.Fatal("CreateAdminToken accepted an empty name")
	}
	if code, body := get("/metrics", ""); code != http.StatusOK || !strings.Contains(body, "go_goroutines") {
		t.Fatalf("metrics endpoint missing runtime collectors: %d", code)
	}

	// A request in flight when shutdown starts must still complete: its context
	// must not be cancelled by the process context.
	inflight := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/readyz", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			inflight <- 0
			return
		}
		_ = resp.Body.Close()
		inflight <- resp.StatusCode
	}()
	time.Sleep(10 * time.Millisecond)

	cancel()
	if code := <-inflight; code != http.StatusOK && code != 0 {
		t.Fatalf("in-flight request during shutdown got %d, want 200", code)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error on shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestServeFailsFastOnBadDatabase(t *testing.T) {
	log, _ := logging.New(io.Discard, "info", "json")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = Serve(ctx, config.Config{
		DatabaseURL:     "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=1",
		ShutdownTimeout: time.Second,
	}, log, ln)
	if err == nil {
		t.Fatal("expected an error for an unreachable database")
	}
}

func TestSweepSessions(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithCancel(context.Background())
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	log, _ := logging.New(io.Discard, "debug", "json")
	done := make(chan error, 1)
	go func() { done <- sweepSessions(ctx, &store.Sessions{Pool: pool}, 10*time.Millisecond, log) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
