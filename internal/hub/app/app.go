// Package app wires the hub together: database, migrations, HTTP server and
// graceful shutdown. cmd/bp-hub is a thin wrapper around Run.
package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"golang.org/x/sync/errgroup"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/servertls"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/hub/webui"
	"github.com/garymackenzie/blueprint/internal/pki"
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

	tokens, sessions := &store.APITokens{Pool: pool}, &store.Sessions{Pool: pool}
	auth := server.Chain{server.TokenAuth{Store: tokens}, server.SessionAuth{Store: sessions}}
	if cfg.DevAPIToken != "" {
		log.WarnContext(ctx, "development API token enabled; do not use in production")
		auth = append(server.Chain{server.StaticToken{Token: cfg.DevAPIToken}}, auth...)
	}

	registrar, authority, err := newRegistrar(ctx, cfg, log, pool)
	if err != nil {
		_ = ln.Close()
		return err
	}
	tlsCfg, err := servertls.Build(cfg.TLS, authority, time.Now, log)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("configuring hub TLS: %w", err)
	}
	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
		log.InfoContext(ctx, "serving HTTPS", "tls_mode", cfg.TLS.Mode, "hostnames", cfg.TLS.Hostnames)
	} else if registrar != nil {
		log.WarnContext(ctx, "machine registration over plain HTTP: tokens and certificates travel unencrypted; "+
			"terminate TLS in front of the hub or set --tls-mode")
	}

	tunnel, err := newTunnel(ctx, cfg, log, authority, tlsCfg, pool)
	if err != nil {
		_ = ln.Close()
		return err
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if tunnel != nil {
		reg.MustRegister(tunnel.collectors()...)
	}

	var bus *natsbus.Bus
	if tunnel != nil {
		bus = tunnel.bus
	}
	// Head changes reach the render service through NATS on every replica,
	// or on triggers directly without it.
	triggers := newRenderTriggers(log)
	desiredSvc := newDesired(pool, bus, triggers, log)
	revisions := headRevisions{heads: desiredSvc, fleets: &store.DesiredRevisions{Pool: pool}}
	renderSt := newDesiredState(pool, revisions, bus, triggers, log)
	// Drift detection compares renders with the agents' observed state, so
	// it runs where the gateway ingests that state (ADR-0026).
	driftEng, err := wireDrift(ctx, cfg.Drift, pool, tunnel, renderSt, reg, log)
	if err != nil {
		return err
	}
	defer driftEng.close()

	opts := server.Options{
		Logger:    log,
		Registry:  reg,
		Auth:      auth,
		Readiness: map[string]server.ReadinessCheck{"postgres": pool.Ping},
		Registrar: registrar,
		Tokens:    tokens,
		Inventory: inventoryReader{Inventory: &store.Inventory{Pool: pool}, labelsChanged: renderSt.labelsChanged},
		Rendered:  renderSt.api,
		Drift:     driftAPI{reports: &store.DriftReports{Pool: pool}},
		Sessions:  sessions,
		UI:        webui.Handler(),
	}
	opts.Desired = desiredSvc
	gitSync, err := newGitSync(cfg.DesiredGitConfig, desiredSvc, pool, reg, log)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("desired-state Git sync: %w", err)
	}
	if gitSync != nil {
		opts.DesiredGit = gitAPI{runner: gitSync, states: &store.DesiredGitSync{Pool: pool}}
	}
	if tunnel != nil { // agents' tools are reached through the gateway (ADR-0016)
		opts.Tools = toolCaller{client: tunnel.tools}
		opts.ToolAudit = toolAudit{calls: &store.ToolCalls{Pool: pool}}
		opts.Policies = policyAPI{store: &store.ToolPolicies{Pool: pool}, changes: tunnel.policies}
		opts.RelayTrust = relayTrustAPI{store: &store.RelayTrust{Pool: pool}, consistent: tunnel.relaysConsistent, changed: tunnel.assigner.trustChanged}
	}
	if tunnel != nil && tunnel.registration != nil && registrar != nil {
		// Relayed registration streams reach the machine routes only (ADR-0022).
		tunnel.registration.setHandler(server.MachineHandler(opts))
	}
	srv := &http.Server{
		Handler:           server.New(opts),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Requests carry ctx's values but not its cancellation: on SIGTERM, in-flight
		// requests must be allowed to finish within ShutdownTimeout.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return sweepSessions(gctx, sessions, sessionSweepEvery, log) })
	g.Go(func() error { return renderSt.run(gctx) })
	if tunnel != nil {
		g.Go(func() error { return tunnel.run(gctx) })
	}
	if driftEng != nil {
		g.Go(func() error { return driftEng.run(gctx) })
	}
	if gitSync != nil {
		g.Go(func() error { return gitSync.Run(gctx) })
	}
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

// newRegistrar loads the agent CA and returns the registration service and the
// CA, or nils when registration is off.
func newRegistrar(ctx context.Context, cfg config.Config, log *slog.Logger, pool *pgxpool.Pool) (server.Registrar, *pki.CA, error) {
	authority, err := ca.Load(cfg.CA, time.Now())
	if err != nil {
		return nil, nil, fmt.Errorf("loading agent CA: %w", err)
	}
	if authority == nil {
		log.InfoContext(ctx, "machine registration disabled (no CA mode set)")
		return nil, nil, nil // nil Registrar disables the routes, by design
	}
	if cfg.CA.Mode == ca.ModeLab {
		log.WarnContext(ctx, "LAB CA in use: generated and stored on this hub; do not use in production", "dir", cfg.CA.Dir)
	}
	if cfg.AutoApprove {
		log.WarnContext(ctx, "AUTO-APPROVE enabled: any machine with a registration token gets an identity; lab use only")
	}
	if authority.Root == nil {
		log.WarnContext(ctx, "the CA bundle has no root above the agent CA: agents will pin the CA itself and must re-register when it is replaced; add the root to the bundle (after the CA and any intermediates)")
	}
	if left := time.Until(authority.Cert.NotAfter); left < 30*24*time.Hour {
		log.WarnContext(ctx, "agent CA expires soon: rotate the intermediate", "ca_not_after", authority.Cert.NotAfter, "left", left.Round(time.Hour))
	}
	log.InfoContext(ctx, "machine registration enabled", "ca_mode", cfg.CA.Mode, "ca", authority.Cert.Subject.CommonName,
		"ca_not_after", authority.Cert.NotAfter, "max_offline", cfg.MaxOffline)
	return &registration.Service{
		Store: &store.Registrations{Pool: pool}, CA: authority, Lab: cfg.AutoApprove, MaxOffline: cfg.MaxOffline,
	}, authority, nil
}

// CreateAdminToken creates an operator API token straight in the database
// (bp-hub admin-token create): how the first admin gets in. It migrates the
// schema first, so it works before the hub has ever started.
func CreateAdminToken(ctx context.Context, databaseURL, name string, grant rbac.Grant, expiresIn time.Duration) (string, rbac.Token, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return "", rbac.Token{}, fmt.Errorf("connecting to the database: %w", err)
	}
	defer pool.Close()
	migs, err := store.Migrations()
	if err != nil {
		return "", rbac.Token{}, err
	}
	if _, err = store.Migrate(ctx, pool, migs); err != nil {
		return "", rbac.Token{}, fmt.Errorf("migrating database: %w", err)
	}
	raw, t, err := server.IssueToken(name, grant, expiresIn, "bp-hub admin-token", time.Now())
	if err != nil {
		return "", rbac.Token{}, err
	}
	if err := (&store.APITokens{Pool: pool}).Create(ctx, t); err != nil {
		return "", rbac.Token{}, err
	}
	return raw, t, nil
}
