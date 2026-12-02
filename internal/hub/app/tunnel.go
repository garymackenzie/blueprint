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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/ingest"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
	"github.com/garymackenzie/blueprint/internal/hub/servertls"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/version"
)

// agentDirectory answers the gateway rule from the agents table.
type agentDirectory struct{ store *store.Registrations }

func (d agentDirectory) CurrentKey(ctx context.Context, id *agentv1.Identity) (string, bool, error) {
	a, err := d.store.AgentByIdentity(ctx, id)
	if errors.Is(err, registration.ErrNotFound) {
		return "", false, gateway.ErrUnknownAgent
	}
	if err != nil {
		return "", false, err
	}
	return a.KeyFingerprint, !a.RevokedAt.IsZero(), nil
}

// tunnelServer is the agent gateway and its mutual-TLS listener.
type tunnelServer struct {
	gw       *gateway.Gateway
	assigner *relayAssigner // site relays (ADR-0019)
	bus      *natsbus.Bus   // nil without NATS
	// tools calls agents' MCP tools (ADR-0016), through NATS or this
	// gateway; policies announces tool-policy changes.
	tools    *agentmcp.Client
	policies policyChanges
	srv      *http.Server
	ln       net.Listener
	relayLn  net.Listener // relayed agents' tunnels (ADR-0019), same TLS
	// registration serves relays' registration streams in process (ADR-0022);
	// nil when they are forwarded or not accepted.
	registration *relayRegistration

	observed *store.Observed
	ingest   *ingest.Ingestor
	workers  int
	history  int           // months kept
	stale    time.Duration // last seen longer ago than this: stale
	log      *slog.Logger

	// Metrics, registered by Serve.
	staleAgents prometheus.Gauge
	lag         prometheus.Gauge
}

// collectors are the tunnel's metrics.
func (t *tunnelServer) collectors() []prometheus.Collector {
	gw := t.gw
	return []prometheus.Collector{
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "bp_hub_tunnels", Help: "Agent tunnels open on this replica.",
		}, func() float64 { return float64(gw.Connections()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "bp_hub_relay_tunnels", Help: "Site relay tunnels open on this replica.",
		}, func() float64 { return float64(gw.RelayTunnels()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "bp_hub_relayed_tunnels", Help: "Agent tunnels on this replica that arrive through a site relay.",
		}, func() float64 { return float64(gw.RelayedTunnels()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "bp_hub_dropped_frames_total", Help: "Agent frames dropped because a tunnel's frame queue was full.",
		}, func() float64 { return float64(gw.DroppedFrames()) }),
		t.ingest.Frames, t.staleAgents, t.lag,
	}
}

// stateFrame reports whether f is one ingest handles.
func stateFrame(f *agentv1.Frame) bool {
	switch f.GetBody().(type) {
	case *agentv1.Frame_Heartbeat, *agentv1.Frame_Snapshot, *agentv1.Frame_Delta:
		return true
	}
	return false
}

// agentFrames handles frames from agents' tunnels. State frames go to NATS
// for the ingest workers, or straight to ingest with one replica (no
// redelivery there, so a gap resyncs at once). MCP messages go to the
// replica whose session they belong to (NATS), or to this replica's
// sessions, stamped with the tunnel's verified identity (ADR-0016).
func agentFrames(bus func() *natsbus.Bus, local *agentmcp.LocalRouter, ing *ingest.Ingestor, log *slog.Logger) gateway.FrameHandler {
	return func(ctx context.Context, c gateway.Conn, f *agentv1.Frame) {
		b := bus()
		if m := f.GetMcp(); m != nil {
			if b == nil {
				local.Deliver(c.Identity, m)
			} else if err := b.PublishMCP(ctx, c.Identity, m); err != nil {
				log.DebugContext(ctx, "agent mcp message not published", "agent", store.AgentKey(c.Identity), "err", err)
			}
			return
		}
		if !stateFrame(f) {
			return
		}
		if b == nil {
			hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			ing.Handle(hctx, c.Identity, c.Mode, f, ingest.LastAttempt)
			return
		}
		if err := b.PublishState(ctx, c, f); err != nil {
			// The agent's next heartbeat shows the gap; the hub then resyncs.
			log.WarnContext(ctx, "agent state not queued", "agent", store.AgentKey(c.Identity), "err", err)
		}
	}
}

// routeTTL is how long an agent route outlives its last refresh: three
// re-validation intervals (#62).
func routeTTL(revalidate time.Duration) time.Duration { return 3 * revalidate }

// newTunnel builds the gateway (ADR-0009), or nil when it is disabled or
// there is no agent CA. hubTLS is the hub's own TLS config, if any.
func newTunnel(ctx context.Context, cfg config.Config, log *slog.Logger, authority *pki.CA, hubTLS *tls.Config, pool *pgxpool.Pool) (*tunnelServer, error) {
	if cfg.Tunnel.Addr == "" || authority == nil {
		return nil, nil //nolint:nilnil // gateway disabled, by design
	}
	tlsCfg := hubTLS
	if tlsCfg == nil {
		// No hub certificate configured: the gateway issues itself one from the
		// agent CA, which agents already trust through the Blueprint root.
		var err error
		if tlsCfg, err = servertls.Build(servertls.Config{Mode: servertls.ModeBlueprint, Hostnames: cfg.Tunnel.Hostnames},
			authority, time.Now, log); err != nil {
			return nil, fmt.Errorf("tunnel certificate: %w", err)
		}
	}
	tlsCfg = tlsCfg.Clone()
	// Verified by the gateway itself (anchored at the Blueprint intermediate).
	tlsCfg.ClientAuth = tls.RequireAnyClientCert
	tlsCfg.NextProtos = []string{"http/1.1"} // WebSocket upgrade needs HTTP/1.1

	var lc net.ListenConfig
	raw, err := lc.Listen(ctx, "tcp", cfg.Tunnel.Addr)
	if err != nil {
		return nil, fmt.Errorf("listening for agent tunnels on %s: %w", cfg.Tunnel.Addr, err)
	}
	gcfg := gateway.Config{
		Anchor: authority.Cert, Directory: agentDirectory{store: &store.Registrations{Pool: pool}},
		Logger: log, Heartbeat: cfg.Tunnel.Heartbeat, Revalidate: cfg.Tunnel.Revalidate,
		RelayMaxStreams: cfg.Tunnel.RelayMaxStreams, RelayMaxPending: cfg.Tunnel.RelayMaxPending,
		RelayMaxRegistration: cfg.Tunnel.RelayMaxRegistration,
	}
	// hubTLS, not tlsCfg: a relayed registration must meet the certificate
	// the agent checks for its registration URL, never the gateway's own.
	var serveRegistration *relayRegistration
	gcfg.Registration, serveRegistration = registrationBackend(cfg.Tunnel, hubTLS, log)
	observed := &store.Observed{Pool: pool}
	ing := &ingest.Ingestor{Store: observed, Log: log, Frames: ingest.NewFramesCounter()}
	var bus *natsbus.Bus
	local := &agentmcp.LocalRouter{}
	gcfg.OnFrame = agentFrames(func() *natsbus.Bus { return bus }, local, ing, log)
	if cfg.Tunnel.NATSURL != "" {
		if bus, err = natsbus.Connect(ctx, cfg.Tunnel.NATSURL, cfg.Tunnel.ReplicaID, log,
			natsbus.Namespace(cfg.Tunnel.NATSNamespace), natsbus.RouteTTL(routeTTL(cfg.Tunnel.Revalidate)),
			natsbus.Auth(natsbus.AuthConfig(cfg.Tunnel.NATSAuth))); err != nil {
			_ = raw.Close()
			return nil, err
		}
		gcfg.Events = bus
		// Frames are forwarded to NATS: accept none larger than it takes.
		if limit := bus.MaxPayload() - 16<<10; limit < gateway.DefaultMaxFrame {
			gcfg.MaxFrame = int(limit)
		}
		log.InfoContext(ctx, "agent events and routing via NATS", "replica", cfg.Tunnel.ReplicaID, "max_frame", gcfg.MaxFrame)
	} else {
		log.InfoContext(ctx, "no NATS configured: single gateway replica, events logged")
	}
	pusher := withPolicies(&gcfg, pool, log)
	assigner := withRelays(&gcfg, relays.Policy{Grace: cfg.Tunnel.RelayGrace, ReturnAfter: cfg.Tunnel.RelayReturnAfter}, &store.Relays{Pool: pool}, log)
	gw := gateway.New(gcfg)
	pusher.gw = gw
	assigner.gw = gw
	assigner.multi = bus != nil
	assigner.fleetTrust = (&store.RelayTrust{Pool: pool}).Get
	local.Tunnels = gw
	var router agentmcp.Router = local
	if bus != nil {
		router = bus
	}
	tools := agentmcp.New(agentmcp.Config{Router: router, Version: version.Get().Version, Log: log})
	ing.Resync = func(ctx context.Context, id *agentv1.Identity, req *agentv1.ResyncRequest) error {
		f := &agentv1.Frame{Body: &agentv1.Frame_Resync{Resync: req}}
		if bus != nil {
			return bus.SendTo(id, f)
		}
		return gw.Send(ctx, id, f)
	}
	policies := policyChanges{pusher: pusher, log: log}
	if bus != nil {
		if err = bus.Attach(gw); err != nil { //nolint:contextcheck // Attach only registers NATS callbacks, which use the bus context
			bus.Close()
			_ = raw.Close()
			return nil, err
		}
		policies.publish = bus.PublishPolicyChanged
		if err = bus.OnPolicyChanged(pusher.pushFleet); err != nil {
			bus.Close()
			_ = raw.Close()
			return nil, err
		}
		if err = shareRelays(ctx, assigner, bus); err != nil {
			bus.Close()
			_ = raw.Close()
			return nil, err
		}
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+gateway.Path, gw)
	mux.Handle("GET "+gateway.RelayPath, http.HandlerFunc(gw.ServeRelay))
	log.InfoContext(ctx, "agent tunnel gateway listening", "addr", raw.Addr().String())
	return &tunnelServer{
		gw: gw, assigner: assigner, bus: bus, tools: tools, policies: policies, ln: tls.NewListener(raw, tlsCfg), relayLn: tls.NewListener(gw.RelayListener(), tlsCfg),
		registration: serveRegistration,
		observed:     observed, ingest: ing, workers: cfg.Tunnel.IngestWorkers, history: cfg.Tunnel.HistoryMonths,
		stale: 3 * cfg.Tunnel.Heartbeat, log: log,
		staleAgents: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bp_hub_stale_agents", Help: "Agents not heard from within three heartbeat intervals.",
		}),
		lag: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bp_hub_ingest_lag", Help: "Agent state frames waiting for ingest (NATS only).",
		}),
		// IdleTimeout closes keep-alive connections that never become tunnels;
		// no ReadTimeout, which would carry over into hijacked tunnels.
		srv: &http.Server{
			Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, ConnContext: gateway.ConnContext,
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		},
	}, nil
}

// run serves tunnels and re-validates them until ctx ends, then closes them.
func (t *tunnelServer) run(ctx context.Context) error {
	errc := make(chan error, 8)
	go func() { errc <- t.gw.Run(ctx) }()
	if t.registration != nil {
		go func() {
			if err := t.registration.run(ctx); err != nil {
				errc <- fmt.Errorf("relayed registration: %w", err)
				return
			}
			errc <- nil
		}()
	}
	go func() { errc <- t.assigner.Run(ctx) }()
	toolsDone := make(chan struct{}) // the MCP client closes its sessions through the bus
	go func() { defer close(toolsDone); _ = t.tools.Run(ctx) }()
	go func() { errc <- t.housekeeping(ctx) }()
	if t.bus != nil {
		go func() { errc <- t.bus.RefreshRoutes(ctx) }()
		go func() {
			err := t.bus.ConsumeState(ctx, t.workers, t.ingest.Handle)
			if err != nil {
				err = fmt.Errorf("ingest workers: %w", err)
			}
			errc <- err
		}()
	}
	go func() {
		if err := t.srv.Serve(t.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("tunnel server: %w", err)
			return
		}
		errc <- nil
	}()
	go func() {
		if err := t.srv.Serve(t.relayLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("relayed tunnels: %w", err)
			return
		}
		errc <- nil
	}()
	select {
	case err := <-errc:
		if err != nil {
			return err
		}
	case <-ctx.Done():
	}
	t.gw.CloseAll(5 * time.Second)
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := t.srv.Shutdown(sctx)
	if ctx.Err() != nil {
		<-toolsDone // its sessions' end messages go out before the bus closes
	}
	if t.bus != nil {
		t.bus.Close() // after the disconnect events have been published
	}
	return err
}

// housekeeping keeps the observed-state store tidy and its metrics current
// until ctx ends: history partitions ahead of time and retention (daily),
// abandoned snapshot chunks (every 10 minutes), and the stale-agent and
// ingest-lag gauges (every minute). Failures are logged and retried.
func (t *tunnelServer) housekeeping(ctx context.Context) error {
	daily := func() {
		now := time.Now()
		if err := t.observed.EnsureHistoryPartitions(ctx, now, 2); err != nil {
			t.log.WarnContext(ctx, "creating history partitions failed", "err", err)
		}
		if dropped, err := t.observed.DropHistoryBefore(ctx, now.AddDate(0, -t.history, 0)); err != nil {
			t.log.WarnContext(ctx, "history retention failed", "err", err)
		} else if len(dropped) > 0 {
			t.log.InfoContext(ctx, "dropped old observed-state history", "partitions", dropped)
		}
	}
	minute := func(tick int) {
		now := time.Now()
		if stale, err := t.observed.StaleAgents(ctx, now.Add(-t.stale)); err == nil {
			t.staleAgents.Set(float64(stale))
		}
		if t.bus != nil {
			if lag, err := t.bus.StateLag(ctx); err == nil {
				t.lag.Set(float64(lag))
			}
		}
		if tick%10 == 0 {
			if _, err := t.observed.SweepChunks(ctx, now.Add(-time.Hour)); err != nil {
				t.log.WarnContext(ctx, "sweeping snapshot chunks failed", "err", err)
			}
		}
	}
	daily()
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			minute(n)
			if n%(24*60) == 0 {
				daily()
			}
		}
	}
}
