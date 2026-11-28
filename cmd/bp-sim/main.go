// Command bp-sim runs a fleet of simulated Blueprint agents for development and
// load tests (#17). Until the tunnel exists (#20) frames are counted, not sent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("bp-sim", flag.ContinueOnError)
	fleet := fs.String("fleet", envOr("BP_FLEET", "dev"), "fleet name [BP_FLEET]")
	sites := fs.Int("sites", 18, "number of simulated sites")
	seed := fs.Uint64("seed", 1, "random seed (same seed, same fleet)")
	tick := fs.Duration("tick", 10*time.Second, "simulation tick")
	churn := fs.Float64("churn", 0.05, "fraction of agents changing state per tick (0 disables)")
	addr := fs.String("http-addr", envOr("BP_HTTP_ADDR", ":9091"), "metrics listen address [BP_HTTP_ADDR]")
	hubURL := fs.String("hub-url", envOr("BP_HUB_URL", ""), "hub tunnel URL (used from #20) [BP_HUB_URL]")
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
	runner := sim.NewRunner(sim.NewFleet(*fleet, *sites, *seed), sim.NewCountingSink(),
		sim.Options{Tick: *tick, ChurnPerTick: churnOpt, Seed: *seed})
	log.Info("starting bp-sim", "version", version.Get().Version, "fleet", *fleet, "sites", *sites,
		"agents", len(runner.Agents()), "seed", *seed, "tick", *tick)
	if *hubURL == "" {
		log.Info("no hub URL: frames are counted locally until the tunnel lands (#20)")
	}

	if err := serve(ctx, *addr, runner, log); err != nil {
		log.Error("bp-sim exited with error", "err", err)
		return 1
	}
	return 0
}

func serve(ctx context.Context, addr string, runner *sim.Runner, log *slog.Logger) error {
	mux := http.NewServeMux()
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
		err := runner.Run(gctx)
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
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
