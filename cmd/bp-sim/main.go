// Command bp-sim runs a fleet of simulated Blueprint agents for development and
// load tests (#17). With a hub URL, every simulated agent registers with a lab
// hub and keeps its own tunnel (#20); without one, frames are only counted.
// `bp-sim scenario` runs the seeded drift scenarios against a dev fleet (#37).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/internal/sim/scenario"
	"github.com/garymackenzie/blueprint/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 && args[0] == "scenario" {
		return scenarioCmd(args[1:], os.Stdout, os.Stderr)
	}
	fs := flag.NewFlagSet("bp-sim", flag.ContinueOnError)
	fleet := fs.String("fleet", envOr("BP_FLEET", "dev"), "fleet name [BP_FLEET]")
	sites := fs.Int("sites", 18, "number of simulated sites")
	seed := fs.Uint64("seed", 1, "random seed (same seed, same fleet)")
	tick := fs.Duration("tick", 10*time.Second, "simulation tick")
	churn := fs.Float64("churn", 0.05, "fraction of agents changing state per tick (0 disables)")
	addr := fs.String("http-addr", envOr("BP_HTTP_ADDR", ":9091"), "metrics listen address [BP_HTTP_ADDR]")
	hubURL := fs.String("hub-url", envOr("BP_HUB_URL", ""), "hub machine API, e.g. http://hub:8080; empty: count frames locally [BP_HUB_URL]")
	tunnelURL := fs.String("tunnel-url", envOr("BP_TUNNEL_URL", ""), "gateway; empty: wss://<hub host>:8443/v1/tunnel [BP_TUNNEL_URL]")
	devToken := fs.String("dev-api-token", envOr("BP_DEV_API_TOKEN", ""), "hub dev API token, to create registration tokens [BP_DEV_API_TOKEN]")
	hubCA := fs.String("hub-ca", envOr("BP_HUB_CA", ""), "PEM bundle trusted for the hub [BP_HUB_CA]")
	insecure := fs.Bool("allow-insecure-hub", envOr("BP_ALLOW_INSECURE_HUB", "") == "true", "lab only: allow an http:// hub URL [BP_ALLOW_INSECURE_HUB]")
	parallel := fs.Int("register-parallel", 16, "concurrent requests to the hub's machine API")
	stateDir := fs.String("state-dir", envOr("BP_SIM_STATE_DIR", ""), "keep simulated agents' keys here so a restart resumes their identities; empty: in memory (use a new --fleet each run) [BP_SIM_STATE_DIR]")
	relayOn := fs.Bool("relay", envOr("BP_SIM_RELAY", "") == "true", "each simulated cluster agent relays its site's node agents (ADR-0019) [BP_SIM_RELAY]")
	clean := fs.Bool("clean", envOr("BP_SIM_CLEAN", "") == "true", "no demo drift: every site starts in sync with examples/desired/dev-fleet (#37) [BP_SIM_CLEAN]")
	scenarios := fs.Bool("scenarios", envOr("BP_SIM_SCENARIOS", "") == "true",
		"lab only: serve the seeded drift scenarios' unauthenticated control endpoints (/scenarios) on --http-addr (#37) [BP_SIM_SCENARIOS]")
	allowRemote := fs.Bool("scenarios-allow-remote", envOr("BP_SIM_SCENARIOS_ALLOW_REMOTE", "") == "true",
		"with --scenarios, allow an --http-addr that isn't loopback, such as the default :9091 in a container whose port is published on 127.0.0.1 only [BP_SIM_SCENARIOS_ALLOW_REMOTE]")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Println("bp-sim", version.Get())
		return 0
	}
	if *sites < 1 {
		fmt.Fprintln(os.Stderr, "bp-sim: --sites must be at least 1")
		return 2
	}

	log, err := logging.New(os.Stderr, envOr("BP_LOG_LEVEL", "info"), envOr("BP_LOG_FORMAT", "json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "bp-sim:", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	churnOpt := *churn
	if churnOpt == 0 {
		churnOpt = -1 // sim.Options treats 0 as "default"; negative disables churn
	}
	fl := sim.NewFleetWith(*fleet, *sites, *seed, sim.FleetOptions{Clean: *clean})
	opts := sim.Options{Tick: *tick, ChurnPerTick: churnOpt, Seed: *seed}
	var sink sim.Sink = sim.NewCountingSink()
	var ts *sim.TunnelSink
	if *hubURL != "" {
		ts, err = tunnelSink(*hubURL, *tunnelURL, *devToken, *hubCA, *insecure, *parallel, log)
		if ts != nil {
			ts.StateDir, ts.Relay = *stateDir, *relayOn
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "bp-sim:", err)
			return 2
		}
		sink = ts
	}
	runner := sim.NewRunner(fl, sink, opts)
	log.Info("starting bp-sim", "version", version.Get().Version, "fleet", *fleet, "sites", *sites,
		"agents", len(runner.Agents()), "seed", *seed, "clean", *clean, "tick", *tick, "hub", *hubURL, "relay", *relayOn)
	if ts == nil {
		log.Info("no hub URL: frames are counted locally")
	}

	var extra func(*http.ServeMux)
	if *scenarios {
		catalog, cerr := scenario.Builtin()
		if cerr != nil {
			fmt.Fprintln(os.Stderr, "bp-sim:", cerr)
			return 1
		}
		if !scenario.LoopbackAddr(*addr) && !*allowRemote {
			fmt.Fprintf(os.Stderr, "bp-sim: --scenarios on %q, which isn't loopback: listen on 127.0.0.1, or add --scenarios-allow-remote\n", *addr)
			return 2
		}
		ctl := scenario.NewControl(catalog, fl, runner.Agents(), runner.Apply)
		if host, _, herr := net.SplitHostPort(*addr); herr == nil && host != "" {
			ctl.AllowHost(host)
		}
		extra = ctl.Register
		log.Warn("scenario control endpoints enabled: anyone who reaches --http-addr can inject drift; lab use only", "addr", *addr)
	}
	if err := serve(ctx, *addr, runner, ts, extra, log); err != nil {
		log.Error("bp-sim exited with error", "err", err)
		return 1
	}
	return 0
}

// tunnelSink builds the sink that sends to a real hub.
func tunnelSink(hubURL, tunnelURL, devToken, caFile string, insecure bool, parallel int, log *slog.Logger) (*sim.TunnelSink, error) {
	if devToken == "" {
		return nil, errors.New("--dev-api-token (BP_DEV_API_TOKEN) is needed to create registration tokens")
	}
	u, err := url.Parse(hubURL)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("hub URL %q is not a URL", hubURL)
	}
	if tunnelURL == "" {
		tunnelURL = "wss://" + net.JoinHostPort(u.Hostname(), "8443") + "/v1/tunnel"
	}
	var ca []byte
	if caFile != "" {
		if ca, err = os.ReadFile(caFile); err != nil { //nolint:gosec // operator-supplied path
			return nil, fmt.Errorf("reading hub CA: %w", err)
		}
	}
	return &sim.TunnelSink{
		HubURL: hubURL, TunnelURL: tunnelURL, DevToken: devToken, HubCA: ca,
		AllowInsecure: insecure, Parallel: parallel, Log: log,
	}, nil
}

func serve(ctx context.Context, addr string, runner *sim.Runner, ts *sim.TunnelSink, extra func(*http.ServeMux), log *slog.Logger) error {
	mux := http.NewServeMux()
	if extra != nil {
		extra(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = runner.WriteMetrics(w)
	})
	srv := &http.Server{
		Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error {
		defer func() { // whatever ends the simulation also stops the metrics server
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
		if ts != nil {
			began := time.Now()
			ready := make(chan struct{})
			g.Go(func() error { return ts.Run(gctx, runner.Agents(), ready) })
			select {
			case <-ready:
			case <-gctx.Done():
				return nil
			}
			up := ts.WaitConnected(gctx, 2*time.Minute)
			log.InfoContext(ctx, "simulated agents registered and connected",
				"agents", len(runner.Agents()), "tunnels", up, "took", time.Since(began).Round(time.Millisecond))
			if up < len(runner.Agents()) && gctx.Err() == nil {
				log.WarnContext(ctx, "some simulated agents have no tunnel yet: if they registered before without --state-dir, the hub holds them for review "+
					"(new keys for known machines); use --state-dir, or a new --fleet", "missing", len(runner.Agents())-up)
			}
		}
		err := runner.Run(gctx)
		log.InfoContext(ctx, "bp-sim stopped")
		return err
	})
	return g.Wait()
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
