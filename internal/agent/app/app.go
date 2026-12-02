// Package app runs a bp-agent in node or cluster mode: health and metrics
// endpoints, registration, the tunnel to the hub and, in cluster mode, the
// read-only watch of the cluster whose state it reports (#23), the node's OS
// inventory (#24) and firmware inventory (#25), and the MCP tools the hub
// calls over the tunnel (#21).
package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/agent/metrics"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/observe/k8s"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/version"
)

// shutdownTimeout bounds graceful shutdown. Agents have no long requests.
const shutdownTimeout = 5 * time.Second

// Run listens on cfg.HTTPAddr and serves until ctx is cancelled.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.HTTPAddr, err)
	}
	return Serve(ctx, cfg, log, ln)
}

// Handler returns the agent's HTTP handler: /healthz, /readyz and /metrics.
func Handler(cfg config.Config) http.Handler {
	id := cfg.Identity
	col := metrics.New(metrics.Info{
		Mode:    modeName(cfg),
		Version: version.Get().Version,
		Fleet:   id.GetFleet(),
		Site:    id.GetSite(),
		Cluster: id.GetCluster(),
		Node:    id.GetNode(),
	})
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", ok)
	// Readiness will depend on the hub tunnel once it exists (#20).
	mux.HandleFunc("GET /readyz", ok)
	mux.Handle("GET /metrics", col)
	return mux
}

// Serve runs the agent on ln until ctx is cancelled. It takes ownership of ln.
func Serve(ctx context.Context, cfg config.Config, log *slog.Logger, ln net.Listener) error {
	id := cfg.Identity
	log.InfoContext(ctx, "starting bp-agent",
		"mode", modeName(cfg), "version", version.Get().String(), "addr", ln.Addr().String(),
		"fleet", id.GetFleet(), "site", id.GetSite(), "cluster", id.GetCluster(), "node", id.GetNode())
	if cfg.HubURL == "" {
		log.InfoContext(ctx, "no hub URL configured; running without a hub")
	}
	mgr, tun, err := identityManager(cfg, log)
	if err != nil {
		_ = ln.Close()
		return err
	}

	srv := &http.Server{
		Handler:           Handler(cfg),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	var watcher *k8s.Watcher
	var state *observe.State
	if mgr != nil && cfg.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		state = observe.NewState()
		if watcher, err = clusterWatcher(state, cfg.WatchExclude, log); err != nil {
			_ = ln.Close()
			return err
		}
		tun.State = state
	}
	var inventory *nodeInventory
	var firmware *nodeFirmware
	if mgr != nil && cfg.Mode == agentv1.AgentMode_AGENT_MODE_NODE {
		state = observe.NewState()
		inventory = newNodeInventory(state, cfg.ManagedPaths, cfg.PrivSocket, cfg.InventoryInterval, log)
		firmware = newNodeFirmware(state, cfg.BMCSocket, cfg.BMCLinkSocket, cfg.FirmwareInterval, log)
		tun.State = state
	}

	var mcpServer *tools.Server
	if state != nil {
		if mcpServer, err = toolServer(cfg, state, watcher, tun, log); err != nil {
			_ = ln.Close()
			return err
		}
	}

	site := setupSiteRelay(cfg, mgr != nil, tun, log)
	routeRegistration(mgr, site, log)

	elector, err := leaderElector(cfg, mgr != nil, log)
	if err != nil {
		_ = ln.Close()
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	if mgr != nil {
		// With leader election only the leader connects (ADR-0019 §4).
		hub := hubConnection(mgr, tun, site, watcher, inventory, log)
		g.Go(func() error { return elector.run(gctx, hub) })
	}
	if watcher != nil {
		g.Go(func() error { return watcher.Run(gctx) })
	}
	if inventory != nil {
		g.Go(func() error { return inventory.Run(gctx) })
	}
	if firmware != nil {
		// Not waited for before the first snapshot: BMCs are slow, and the
		// firmware layer arrives as a delta (ADR-0017).
		g.Go(func() error { return firmware.Run(gctx) })
	}
	if state != nil {
		g.Go(func() error { return flushLoop(gctx, state, tun, flushInterval, log) })
	}
	if mcpServer != nil {
		g.Go(func() error { return mcpServer.Run(gctx) })
	}
	g.Go(func() error {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		log.InfoContext(ctx, "shutting down")
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		return nil
	})
	return g.Wait()
}

// hubConnection runs the agent's connection to the hub: identity, tunnel
// and site relay.
func hubConnection(mgr *identity.Manager, tun *tunnel.Client, site *siteRelay, watcher *k8s.Watcher, inventory *nodeInventory, log *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		g, gctx := errgroup.WithContext(ctx)
		site.start(gctx, g)
		g.Go(func() error { return runIdentity(gctx, mgr, log) })
		g.Go(func() error {
			// The hub replaces its copy with the first snapshot: don't send
			// one of a half-listed cluster or a half-read host.
			switch {
			case watcher != nil:
				waitSynced(gctx, watcher.Synced, initialSyncTimeout, log)
			case inventory != nil:
				waitSynced(gctx, inventory.collected, initialSyncTimeout, log)
			}
			return tun.Run(gctx)
		})
		return g.Wait()
	}
}

// identityManager returns the identity manager for a node agent with a hub, or
// nil. The cluster agent's Secret-backed store arrives with the chart changes.
func identityManager(cfg config.Config, log *slog.Logger) (*identity.Manager, *tunnel.Client, error) {
	if cfg.HubURL == "" {
		return nil, nil, nil //nolint:nilnil // no hub: nothing to register with
	}
	base, err := cfg.RegistrationURL()
	if err != nil {
		return nil, nil, err
	}
	var caPEM []byte
	if cfg.HubCAFile != "" {
		if caPEM, err = os.ReadFile(cfg.HubCAFile); err != nil {
			return nil, nil, fmt.Errorf("reading hub CA bundle: %w", err)
		}
	}
	client, err := identity.NewClient(base, caPEM, cfg.AllowInsecureHub)
	if err == nil && cfg.AllowInsecureHub && strings.HasPrefix(base, "http://") {
		log.Warn("LAB MODE: registering over plain http; the registration token travels unencrypted. Use https outside a lab.", "hub", base)
	}
	if errors.Is(err, identity.ErrInsecureHub) && cfg.RegistrationToken != "" {
		// A token was given, so registration was intended: fail loudly rather
		// than run unregistered (the token is never sent in clear text).
		return nil, nil, err
	}
	if errors.Is(err, identity.ErrInsecureHub) {
		// Never send a token in clear text, but keep running (health and
		// metrics) so the operator sees the warning.
		log.Warn("not registering with the hub", "reason", err.Error())
		return nil, nil, nil //nolint:nilnil // insecure hub URL: registration disabled (warned); the agent keeps running
	}
	if err != nil {
		return nil, nil, err
	}
	var store identity.KeyStore = identity.FileStore{Dir: cfg.StateDir}
	facts := func() identity.Facts {
		return identity.CollectFacts(identity.FactSources{
			Root: os.DirFS("/"), Hostname: os.Hostname, Interfaces: identity.SystemInterfaces,
		})
	}
	if cfg.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		secretStore, storeErr := identity.InClusterSecretStore(cfg.IdentitySecret)
		if storeErr != nil {
			return nil, nil, storeErr
		}
		store = secretStore
		requested := cfg.Identity.GetCluster() // the cluster name this agent asks for
		facts = func() identity.Facts { return identity.Facts{Cluster: requested} }
	}
	tunnelURL, err := cfg.TunnelURL()
	if err != nil {
		return nil, nil, err
	}
	var roots *x509.CertPool
	if len(caPEM) > 0 {
		roots = x509.NewCertPool()
		roots.AppendCertsFromPEM(caPEM)
	}
	tun := &tunnel.Client{URL: tunnelURL, RootCAs: roots, Version: version.Get().Version, Log: log}
	return &identity.Manager{
		Store: store,
		Hub:   client,
		Mode:  cfg.Mode,
		Token: cfg.RegistrationToken,
		Facts: facts,
		OnIdentity: func(st identity.State) {
			id, mode, ok := st.Identity()
			if !ok {
				return
			}
			log.Info("agent identity ready", "fleet", id.GetFleet(), "site", id.GetSite(),
				"cluster", id.GetCluster(), "node", id.GetNode(), "not_after", st.Chain[0].NotAfter)
			// The tunnel connects (or, after a renewal, reconnects) with this certificate.
			raw := make([][]byte, 0, len(st.Chain))
			for _, c := range st.Chain {
				raw = append(raw, c.Raw)
			}
			tun.SetCredentials(tunnel.Credentials{
				Certificate: tls.Certificate{Certificate: raw, PrivateKey: st.Key, Leaf: st.Chain[0]},
				Identity:    id, Mode: mode, HubRoots: hubRoots(caPEM, st.Chain),
			})
		},
		Log: log,
	}, tun, nil
}

// routeRegistration sends the agent's registration and renewal the way
// its tunnel goes, through the site relay or directly (ADR-0022). Not over
// plain http or through an HTTP proxy: the client refuses those routes.
func routeRegistration(mgr *identity.Manager, site *siteRelay, log *slog.Logger) {
	if mgr == nil || site == nil {
		return
	}
	if c, ok := mgr.Hub.(*identity.Client); ok && !c.UseRoute(site.path) {
		log.Info("registration goes directly to the hub, never through the site relay", "reason", "plain http or an HTTP proxy")
	}
}

// identityRetry is how long to wait before retrying after an identity error.
const identityRetry = time.Minute

// runIdentity keeps the identity manager running. Without a token it stops
// quietly; other failures (say, the Secret's RBAC is wrong) are logged and
// retried, so the agent keeps serving health and metrics meanwhile.
func runIdentity(ctx context.Context, mgr *identity.Manager, log *slog.Logger) error {
	for {
		err := mgr.Run(ctx)
		switch {
		case ctx.Err() != nil:
			return nil //nolint:nilerr // shutting down: the manager's context error isn't a failure
		case errors.Is(err, identity.ErrNoToken):
			log.WarnContext(ctx, "not registering with the hub", "reason", err.Error())
			return nil
		}
		log.ErrorContext(ctx, "agent identity failed; retrying", "err", err, "retry_in", identityRetry)
		t := time.NewTimer(identityRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

func modeName(cfg config.Config) string {
	return strings.ToLower(strings.TrimPrefix(cfg.Mode.String(), "AGENT_MODE_"))
}

// hubRoots is what the tunnel trusts for the gateway when no BP_HUB_CA is
// given: the system roots (a Let's Encrypt or company certificate) plus the
// anchor at the end of the agent's own chain, the Blueprint CA that issues
// the gateway's lab certificate. The identity manager verified that chain as
// one path and pins its anchor across renewals. With BP_HUB_CA the tunnel
// already trusts exactly that, so this returns nil.
func hubRoots(caPEM []byte, chain []*x509.Certificate) *x509.CertPool {
	if len(caPEM) > 0 || len(chain) == 0 {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	pool.AddCert(chain[len(chain)-1])
	return pool
}
