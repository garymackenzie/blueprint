package app

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// Registration through site relays (ADR-0022). A relay carries an agent's
// own HTTPS to the registration API, blind; the hub either serves it here,
// with its own certificate, or forwards it to whatever terminates its TLS.

// upstreamDialTimeout bounds connecting to the registration upstream.
const upstreamDialTimeout = 10 * time.Second

// registrationBackend picks how registration streams are handled: forwarded
// to the configured upstream; else served in process when the hub holds its
// certificate (serve is then the backend too); else not accepted (nil).
func registrationBackend(cfg config.Tunnel, hubTLS *tls.Config, log *slog.Logger) (gateway.RegistrationBackend, *relayRegistration) {
	switch {
	case cfg.RelayRegistrationUpstream != "":
		log.Info("registration through site relays: forwarded to the hub's TLS front end", "upstream", cfg.RelayRegistrationUpstream)
		return forwardRegistration{addr: cfg.RelayRegistrationUpstream, log: log}, nil
	case hubTLS != nil:
		log.Info("registration through site relays: served by the hub")
		rr := newRelayRegistration(hubTLS, log)
		return rr, rr
	default:
		log.Info("registration through site relays is off: the hub's TLS is terminated in front of it; set --relay-registration-upstream to the front end's host:port")
		return nil, nil
	}
}

// relayRegistration serves registration streams in process, with the hub's
// own TLS configuration and only the machine routes (server.MachineHandler).
type relayRegistration struct {
	ln  *streamListener
	srv *http.Server
}

func newRelayRegistration(hubTLS *tls.Config, log *slog.Logger) *relayRegistration {
	cfg := hubTLS.Clone()
	cfg.ClientAuth = tls.NoClientCert // a new agent has no certificate; renewal proves itself
	cfg.NextProtos = []string{"http/1.1"}
	return &relayRegistration{
		ln: newStreamListener(),
		srv: &http.Server{
			Handler:           http.NotFoundHandler(), // until setHandler
			TLSConfig:         cfg,
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second,
			IdleTimeout: 30 * time.Second,
			ConnContext: func(ctx context.Context, c net.Conn) context.Context {
				if tc, ok := c.(*tls.Conn); ok {
					c = tc.NetConn()
				}
				if vc, ok := c.(*viaConn); ok {
					return server.WithRelay(ctx, vc.via)
				}
				return ctx
			},
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		},
	}
}

// setHandler installs the machine routes, once the hub's server options
// exist; before run.
func (r *relayRegistration) setHandler(h http.Handler) { r.srv.Handler = h }

// ServeRegistration implements gateway.RegistrationBackend: the HTTP server
// takes the stream and closes it when done.
func (r *relayRegistration) ServeRegistration(_ context.Context, conn net.Conn, via gateway.Conn) {
	if !r.ln.offer(&viaConn{Conn: conn, via: via.Identity}, time.Second) {
		_ = conn.Close()
	}
}

// run serves registration streams until ctx ends.
func (r *relayRegistration) run(ctx context.Context) error {
	errc := make(chan error, 1)
	go func() { errc <- r.srv.ServeTLS(r.ln, "", "") }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := r.srv.Shutdown(sctx)
	if serveErr := <-errc; !errors.Is(serveErr, http.ErrServerClosed) && err == nil {
		err = serveErr
	}
	return err
}

// viaConn is a registration stream with the relay that carried it.
type viaConn struct {
	net.Conn
	via *agentv1.Identity
}

// streamListener is a net.Listener fed by ServeRegistration.
type streamListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newStreamListener() *streamListener {
	return &streamListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Accept implements net.Listener.
func (l *streamListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *streamListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *streamListener) Addr() net.Addr { return relaymux.Addr("relay-registration") }

func (l *streamListener) offer(c net.Conn, wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case l.conns <- c:
		return true
	case <-l.done:
	case <-t.C:
	}
	return false
}

// forwardRegistration pipes registration streams to the host:port that
// terminates the hub's TLS (the ingress), so TLS ends where it does for a
// direct registration. The hub's configuration picks the address, never
// the relay or the agent.
type forwardRegistration struct {
	addr string
	log  *slog.Logger
}

// ServeRegistration implements gateway.RegistrationBackend; it returns when
// either side ends.
func (f forwardRegistration) ServeRegistration(ctx context.Context, conn net.Conn, via gateway.Conn) {
	defer func() { _ = conn.Close() }()
	d := net.Dialer{Timeout: upstreamDialTimeout}
	up, err := d.DialContext(ctx, "tcp", f.addr)
	if err != nil {
		f.log.WarnContext(ctx, "registration through a site relay: upstream unreachable", "upstream", f.addr,
			"relay", via.Identity.String(), "err", err)
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, conn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
	running := 2
	select {
	case <-done:
		running--
	case <-ctx.Done():
	}
	_ = conn.Close()
	_ = up.Close()
	for ; running > 0; running-- { // both copies end once both sides are closed
		<-done
	}
}
