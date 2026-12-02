// Command bp-agent is the Blueprint edge agent. It runs in one of two modes
// (ADR-0005):
//
//	bp-agent node     systemd service on every host (firmware, OS, Kubernetes install)
//	bp-agent cluster  Deployment inside Kubernetes (cluster resources)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/klog/v2"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/app"
	"github.com/garymackenzie/blueprint/internal/agent/bmc"
	"github.com/garymackenzie/blueprint/internal/agent/bmclink"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/priv"
	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/version"
)

const usage = `usage: bp-agent <command> [flags]

commands:
  node      run the node agent (systemd service on each host)
  cluster   run the cluster agent (Deployment in Kubernetes)
  inventory print this host's OS inventory (what the node agent reports) as JSON;
            --firmware prints the firmware report from the BMC helper instead
  priv      privileged helper for the node agent (run by systemd, not by hand)
  bmc       BMC helper for the node agent: firmware inventory over Redfish (run by systemd)
  bmc-link  link helper for the node agent: brings up the BMC's Host Interface (run by systemd)
  version   print version and exit

Run "bp-agent <command> --help" for flags.`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}

	var mode agentv1.AgentMode
	switch args[0] {
	case "node":
		mode = agentv1.AgentMode_AGENT_MODE_NODE
	case "cluster":
		mode = agentv1.AgentMode_AGENT_MODE_CLUSTER
	case "inventory", "priv", "bmc", "bmc-link":
		return oneShot(args)
	case "version", "--version":
		fmt.Println("bp-agent", version.Get())
		return 0
	case "help", "-h", "--help":
		fmt.Println(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "bp-agent: unknown command %q\n\n%s\n", args[0], usage)
		return 2
	}

	cfg, err := config.Load(mode, args[1:], os.Getenv, os.Hostname)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, "bp-agent:", err)
		return 2
	}

	base, err := logging.New(os.Stderr, cfg.LogLevel, cfg.LogFormat)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bp-agent:", err)
		return 2
	}
	// Rate-limit everything below error level to protect SD cards (PLAN §3.9).
	log := slog.New(logging.RateLimit(base.Handler(), cfg.LogRate, cfg.LogBurst))
	// client-go (cluster mode) logs through klog: route it here, rate-limited too.
	klog.SetSlogLogger(log.With("component", "client-go"))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := app.Run(ctx, cfg, log); err != nil {
		log.Error("bp-agent exited with error", "err", err)
		return 1
	}
	return 0
}

// oneShot runs the commands that do one job and exit: the inventory
// printers and the helpers systemd starts per connection.
func oneShot(args []string) int {
	switch args[0] {
	case "inventory":
		if len(args) > 1 && args[1] == "--firmware" {
			// The firmware report from the BMC helper (ADR-0017).
			sock, set := os.LookupEnv("BP_BMC_SOCKET")
			if !set {
				sock = bmc.DefaultSocket
			}
			linkSock, set := os.LookupEnv("BP_BMC_LINK_SOCKET")
			if !set {
				linkSock = bmclink.DefaultSocket
			}
			if err := app.PrintFirmware(context.Background(), os.Stdout, sock, linkSock); err != nil {
				fmt.Fprintln(os.Stderr, "bp-agent:", err)
				return 1
			}
			return 0
		}
		// The node agent's OS inventory as JSON (labs, debugging, CI).
		sock, set := os.LookupEnv("BP_PRIV_SOCKET")
		if !set {
			sock = priv.DefaultSocket // the helper fills in what this user can't read
		}
		if err := app.PrintInventory(context.Background(), os.Stdout, nil, sock); err != nil {
			fmt.Fprintln(os.Stderr, "bp-agent:", err)
			return 1
		}
		return 0
	case "priv":
		// The privileged helper (ADR-0013), started by systemd per connection
		// on bp-agent-priv.socket with the connection as stdout.
		if err := app.ServePrivileged(context.Background(), os.Stdout, os.Getenv); err != nil {
			fmt.Fprintln(os.Stderr, "bp-agent priv:", err)
			return 1
		}
		return 0
	case "bmc":
		// The BMC helper (ADR-0017), started by systemd per connection on
		// bp-agent-bmc.socket with the connection as stdout.
		if err := bmc.Serve(context.Background(), os.Stdout, bmc.Sources{Root: os.DirFS("/"), Getenv: os.Getenv}); err != nil {
			fmt.Fprintln(os.Stderr, "bp-agent bmc:", err)
			return 1
		}
		return 0
	case "bmc-link":
		// The link helper (ADR-0017), started by systemd per connection on
		// bp-agent-bmc-link.socket with the connection as stdout.
		src := bmclink.Sources{Root: os.DirFS("/"), Getenv: os.Getenv, Links: bmclink.HostLinks{}, Netlink: bmclink.RouteNetlink{}, DHCP: bmclink.DHCPClient{}}
		if err := bmclink.Serve(context.Background(), os.Stdout, src); err != nil {
			fmt.Fprintln(os.Stderr, "bp-agent bmc-link:", err)
			return 1
		}
		return 0
	}
	return 2
}
