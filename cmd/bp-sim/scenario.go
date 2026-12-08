package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/garymackenzie/blueprint/internal/sim/scenario"
)

const scenarioUsage = `usage: bp-sim scenario <command> [ID...] [flags]

Runs the seeded drift scenarios (#37, ADR-0028) against a running dev fleet
(make dev-fleet): simulated sites through bp-sim --scenarios, real k3d sites
through kubectl, checks through the hub's drift API.

  list                       the catalogue
  clean-check                every site reports only the expected unknowns
  inject ID [--site S]       inject on S (or a free site it fits); wait until detected
  revert ID --site S         take it back off; wait until the site is clean
  run [ID...] [--all]        inject, detect, revert, clean again; no IDs: every
                             real-site scenario on the real sites and one
                             simulated scenario per layer; --all: the whole
                             catalogue on simulated sites
`

// scenarioCmd is `bp-sim scenario`.
func scenarioCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bp-sim scenario", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprint(stderr, scenarioUsage+"\nflags:\n"); fs.PrintDefaults() }
	hubURL := fs.String("hub-url", envOr("BP_HUB_URL", "http://localhost:8080"), "hub API [BP_HUB_URL]")
	token := fs.String("token", envOr("BP_DEV_API_TOKEN", ""), "hub API token, viewer or more [BP_DEV_API_TOKEN]")
	simURL := fs.String("sim-url", envOr("BP_SIM_URL", "http://localhost:9091"), "bp-sim --scenarios endpoint [BP_SIM_URL]")
	fleet := fs.String("fleet", envOr("BP_FLEET", "dev"), "fleet name [BP_FLEET]")
	real := fs.Int("real", atoiOr(os.Getenv("REAL"), 0), "number of real k3d sites: real-000N, cluster bp-dev-N [REAL]")
	kubeCtx := fs.String("kube-context-prefix", "k3d-", "a real site's kubeconfig context is this plus its cluster name")
	kubectl := fs.String("kubectl", "kubectl", "kubectl binary")
	site := fs.String("site", "", "site for inject and revert")
	all := fs.Bool("all", false, "run: the whole catalogue on simulated sites")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long each wait on the hub may take")

	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		pos, rest = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) == 0 {
		fs.Usage()
		return 2
	}
	catalog, err := scenario.Builtin()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "bp-sim scenario:", err)
		return 1
	}
	if pos[0] == "list" {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tLAYER\tREAL\tTITLE")
		for _, s := range catalog.Scenarios {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%v\t%s\n", s.ID, s.Layer, s.Real != nil, s.Title)
		}
		_ = tw.Flush()
		return 0
	}

	lab := &scenario.Lab{
		Catalog: catalog, Hub: &scenario.Hub{URL: *hubURL, Token: *token}, Sim: &scenario.Sim{URL: *simURL},
		Kubectl: scenario.ExecKubectl{Path: *kubectl}, Timeout: *timeout, Out: stdout,
		KubeContext: func(t scenario.Target) string { return *kubeCtx + t.Cluster },
	}
	for i := 1; i <= *real; i++ {
		lab.Real = append(lab.Real, scenario.Target{
			Fleet: *fleet, Site: fmt.Sprintf("real-%04d", i), Cluster: fmt.Sprintf("bp-dev-%d", i), Labels: map[string]string{"source": "real"},
		})
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	id := func() string {
		if len(pos) != 2 {
			return ""
		}
		return pos[1]
	}
	switch {
	case pos[0] == "clean-check" && len(pos) == 1:
		err = lab.CleanCheck(ctx)
	case pos[0] == "inject" && id() != "":
		err = lab.Inject(ctx, id(), *site)
	case pos[0] == "revert" && id() != "":
		err = lab.Revert(ctx, id(), *site)
	case pos[0] == "run":
		err = lab.Run(ctx, pos[1:], *all)
	default:
		fs.Usage()
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "bp-sim scenario:", err)
		return 1
	}
	return 0
}

func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}
