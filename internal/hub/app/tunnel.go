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

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/hub/servertls"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/pki"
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
	gw  *gateway.Gateway
	bus *natsbus.Bus // nil without NATS
	srv *http.Server
	ln  net.Listener
}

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
	}
	var bus *natsbus.Bus
	if cfg.Tunnel.NATSURL != "" {
		if bus, err = natsbus.Connect(ctx, cfg.Tunnel.NATSURL, cfg.Tunnel.ReplicaID, log); err != nil {
			_ = raw.Close()
			return nil, err
		}
		gcfg.Events = bus
		log.InfoContext(ctx, "agent events and routing via NATS", "replica", cfg.Tunnel.ReplicaID)
	} else {
		log.InfoContext(ctx, "no NATS configured: single gateway replica, events logged")
	}
	gw := gateway.New(gcfg)
	if bus != nil {
		if err = bus.Attach(gw); err != nil { //nolint:contextcheck // Attach only registers NATS callbacks, which use the bus context
			bus.Close()
			_ = raw.Close()
			return nil, err
		}
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+gateway.Path, gw)
	log.InfoContext(ctx, "agent tunnel gateway listening", "addr", raw.Addr().String())
	return &tunnelServer{
		gw: gw, bus: bus, ln: tls.NewListener(raw, tlsCfg),
		// IdleTimeout closes keep-alive connections that never become tunnels;
		// no ReadTimeout, which would carry over into hijacked tunnels.
		srv: &http.Server{
			Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		},
	}, nil
}

// run serves tunnels and re-validates them until ctx ends, then closes them.
func (t *tunnelServer) run(ctx context.Context) error {
	errc := make(chan error, 2)
	go func() { errc <- t.gw.Run(ctx) }()
	go func() {
		if err := t.srv.Serve(t.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("tunnel server: %w", err)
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
	if t.bus != nil {
		t.bus.Close() // after the disconnect events have been published
	}
	return err
}
