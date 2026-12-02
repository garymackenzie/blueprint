package app

import (
	"context"
	"crypto/x509"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/relay"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/version"
)

// relayRetry is how long to wait before restarting a relay that failed
// (say, its port was taken).
const relayRetry = time.Minute

// siteRelay wires the site relay (ADR-0019) into an agent: the path its
// tunnel takes to the hub, and the relay itself when this agent is one. A
// cluster agent always runs its relay; a node agent runs one only while
// the hub's SiteRelay says it is the site's relay.
type siteRelay struct {
	path   *relay.Path
	server *relay.Server    // nil unless this agent may be the relay
	mdns   *relay.Responder // announces the relay by mDNS while it runs; nil when off
	always bool             // cluster agent: run the relay whatever the hub says
	log    *slog.Logger

	mu   sync.Mutex
	want bool
	wake chan struct{}
}

// newSiteRelay sets up tun to use the site relay. It returns nil when the
// relay is turned off (BP_RELAY_MODE=direct).
func newSiteRelay(cfg config.Config, tun *tunnel.Client, roots *x509.CertPool, log *slog.Logger) *siteRelay {
	if cfg.Relay.Direct {
		return nil
	}
	r := &siteRelay{log: log, wake: make(chan struct{}, 1)}
	r.path = &relay.Path{
		Configured: cfg.Relay.Addr, Claimed: cfg.Identity, ProbeInterval: cfg.Relay.ProbeInterval,
		BlindOnly: cfg.Relay.TrustNever, Reconnect: tun.Reconnect, Log: log,
	}
	tun.DialTLS = r.path.DialTLS
	tun.OnSessionResult = r.path.Report
	if cfg.Relay.MDNS {
		r.path.Discover = (&relay.Discoverer{Identity: cfg.Identity}).Find
	}
	if !cfg.Relay.Eligible {
		return r
	}
	r.server = &relay.Server{
		URL: relayURL(tun.URL), RootCAs: roots, Listen: cfg.Relay.Listen, MaxStreams: cfg.Relay.MaxStreams,
		Version: version.Get().Version, Log: log,
	}
	tun.OnCredentials = r.server.SetCredentials
	advertise := cfg.Relay.Advertise
	if len(advertise) == 0 {
		_, port, _ := net.SplitHostPort(cfg.Relay.Listen)
		advertise = hostAddresses(port)
	}
	tun.RelayAddresses = func() []string { return advertise }
	if cfg.Relay.MDNS {
		r.mdns = &relay.Responder{Identity: cfg.Identity, Addresses: advertise, Log: log}
	}
	if cfg.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		r.always, r.want = true, true
	}
	return r
}

// setupSiteRelay sets up the site relay for an agent with a hub, after
// the MCP server has configured the tunnel. It returns nil without a hub
// or with the relay turned off.
func setupSiteRelay(cfg config.Config, withHub bool, tun *tunnel.Client, log *slog.Logger) *siteRelay {
	if !withHub {
		return nil
	}
	r := newSiteRelay(cfg, tun, tun.RootCAs, log)
	if r != nil {
		r.attach(tun)
	}
	return r
}

// start runs the site relay in g; a nil siteRelay does nothing.
func (r *siteRelay) start(ctx context.Context, g *errgroup.Group) {
	if r != nil {
		g.Go(func() error { return r.Run(ctx) })
	}
}

// attach adds the relay capability and SiteRelay handling to the tunnel,
// after the MCP server has set its own frame handler and capabilities.
func (r *siteRelay) attach(tun *tunnel.Client) {
	if r.server != nil && !slices.Contains(tun.Capabilities, "relay") {
		tun.Capabilities = append(tun.Capabilities, "relay")
	}
	next := tun.OnFrame
	tun.OnFrame = func(ctx context.Context, f *agentv1.Frame) {
		if sr := f.GetSiteRelay(); sr != nil {
			r.path.SetSiteRelay(sr)
			if r.server != nil && !r.always {
				r.setWant(sr.GetYouAreRelay())
			}
			return
		}
		if next != nil {
			next(ctx, f)
		}
	}
}

func (r *siteRelay) setWant(v bool) {
	r.mu.Lock()
	changed := r.want != v
	r.want = v
	r.mu.Unlock()
	if changed {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (r *siteRelay) wanted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.want
}

// Run probes the relay while direct and runs this agent's relay whenever
// it is wanted, until ctx ends.
func (r *siteRelay) Run(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return r.path.Run(gctx) })
	if r.server != nil {
		g.Go(func() error { r.supervise(gctx); return nil })
	}
	return g.Wait()
}

// supervise starts and stops the relay as wanted.
func (r *siteRelay) supervise(ctx context.Context) {
	var running *relayRun
	defer func() { running.halt() }()
	for {
		switch want := r.wanted(); {
		case want && running == nil:
			r.path.SetLocal(r.server.DialLocal, r.server.Ready)
			r.path.SetLocalRegistration(r.server.DialRegistration)
			running = r.launch(ctx)
			r.log.InfoContext(ctx, "site relay started")
		case !want && running != nil:
			r.path.SetLocal(nil, nil)
			r.path.SetLocalRegistration(nil)
			running.halt()
			running = nil
			r.log.InfoContext(ctx, "site relay stopped")
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		}
	}
}

// relayRun is a running relay: halt stops it and waits.
type relayRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (rr *relayRun) halt() {
	if rr != nil {
		rr.cancel()
		<-rr.done
	}
}

// launch runs the relay until halted, restarting it after a failure.
func (r *siteRelay) launch(ctx context.Context) *relayRun {
	ctx, cancel := context.WithCancel(ctx)
	rr := &relayRun{cancel: cancel, done: make(chan struct{})}
	go func() { // owned by rr: halt cancels and waits
		defer close(rr.done)
		if r.mdns != nil {
			var wg sync.WaitGroup
			wg.Add(1)
			defer wg.Wait()
			go func() { // the mDNS announcement lives as long as the relay
				defer wg.Done()
				if err := r.mdns.Run(ctx); err != nil {
					r.log.WarnContext(ctx, "not announcing the site relay by mDNS", "err", err)
				}
			}()
		}
		for ctx.Err() == nil {
			if err := r.server.Run(ctx); err != nil {
				r.log.ErrorContext(ctx, "site relay failed; retrying", "err", err, "retry_in", relayRetry)
			}
			t := time.NewTimer(relayRetry)
			select {
			case <-ctx.Done():
			case <-t.C:
			}
			t.Stop()
		}
	}()
	return rr
}

// relayURL is the gateway's relay endpoint next to the tunnel endpoint.
func relayURL(tunnelURL string) string {
	u, err := url.Parse(tunnelURL)
	if err != nil {
		return tunnelURL
	}
	u.Path = "/v1/relay"
	return u.String()
}

// hostAddresses lists this host's LAN addresses with port, for the hub to
// advertise: global unicast IPv4 on interfaces that are up, skipping
// container and CNI bridges. At most four.
func hostAddresses(port string) []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || virtualInterface(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || !n.IP.IsGlobalUnicast() {
				continue
			}
			out = append(out, net.JoinHostPort(n.IP.String(), port))
			if len(out) == 4 {
				return out
			}
		}
	}
	return out
}

func virtualInterface(name string) bool {
	for _, p := range []string{"docker", "cni", "flannel", "veth", "cali", "kube", "br-", "virbr", "vxlan", "tun", "wg"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
