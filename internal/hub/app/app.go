// Package app wires the hub together: database, migrations, HTTP server and
// graceful shutdown. cmd/bp-hub is a thin wrapper around Run.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"golang.org/x/sync/errgroup"

	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/version"
)

// startupTimeout bounds connecting to and migrating the database at start-up.
const startupTimeout = 60 * time.Second

// Run listens on cfg.HTTPAddr and serves until ctx is cancelled.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.HTTPAddr, err)
	}
	return Serve(ctx, cfg, log, ln)
}

// Serve runs the hub on an existing listener until ctx is cancelled, then shuts
// down gracefully within cfg.ShutdownTimeout. It takes ownership of ln.
func Serve(ctx context.Context, cfg config.Config, log *slog.Logger, ln net.Listener) error {
	log.InfoContext(ctx, "starting bp-hub", "version", version.Get().String(), "addr", ln.Addr().String(), "database", cfg.RedactedDatabaseURL())

	startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	pool, err := store.Open(startCtx, cfg.DatabaseURL)
	if err != nil {
		_ = ln.Close()
		return err
	}
	defer pool.Close()

	migs, err := store.Migrations()
	if err != nil {
		_ = ln.Close()
		return err
	}
	applied, err := store.Migrate(startCtx, pool, migs)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("migrating database: %w", err)
	}
	log.InfoContext(ctx, "database ready", "migrations_applied", applied, "schema_version", len(migs))

	var auth server.Authenticator = server.DenyAll{}
	if cfg.DevAPIToken != "" {
		log.WarnContext(ctx, "development API token enabled; do not use in production")
		auth = server.StaticToken{Token: cfg.DevAPIToken}
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	srv := &http.Server{
		Handler: server.New(server.Options{
			Logger:    log,
			Registry:  reg,
			Auth:      auth,
			Readiness: map[string]server.ReadinessCheck{"postgres": pool.Ping},
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Requests carry ctx's values but not its cancellation: on SIGTERM, in-flight
		// requests must be allowed to finish within ShutdownTimeout.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		log.InfoContext(ctx, "shutting down", "timeout", cfg.ShutdownTimeout)
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		return nil
	})
	return g.Wait()
}
