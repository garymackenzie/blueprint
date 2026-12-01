// Command bp-hub is the Blueprint hub. See docs/PLAN.md §3.2.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/garymackenzie/blueprint/internal/hub/app"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/rbac"
	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "version") {
		fmt.Println("bp-hub", version.Get())
		return 0
	}
	if len(args) > 1 && args[0] == "admin-token" && args[1] == "create" {
		return adminToken(args[2:])
	}

	cfg, err := config.Load(args, os.Getenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, "bp-hub:", err)
		return 2
	}

	log, err := logging.New(os.Stderr, cfg.LogLevel, cfg.LogFormat)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bp-hub:", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := app.Run(ctx, cfg, log); err != nil {
		log.Error("bp-hub exited with error", "err", err)
		return 1
	}
	return 0
}

// adminToken creates an operator API token in the database: how the first
// admin gets in (ADR-0014). The token is printed once.
func adminToken(args []string) int {
	fs := flag.NewFlagSet("bp-hub admin-token create", flag.ContinueOnError)
	dbURL := fs.String("database-url", os.Getenv("BP_DATABASE_URL"), "Postgres connection URL [BP_DATABASE_URL]")
	name := fs.String("name", "", "who or what the token is for (required)")
	role := fs.String("role", "admin", "viewer|operator|approver|admin")
	fleets := fs.String("fleet", "", "comma-separated fleets the token may see; empty: all")
	expires := fs.Duration("expires-in", 0, "lifetime, e.g. 720h; 0: never expires")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, "bp-hub admin-token create:", err)
		return 2
	}
	r, err := rbac.ParseRole(*role)
	if err != nil || *dbURL == "" || *name == "" {
		fmt.Fprintln(os.Stderr, "bp-hub admin-token create: --name and --database-url are required; --role must be viewer, operator, approver or admin")
		return 2
	}
	var fl []string
	for _, f := range strings.Split(*fleets, ",") {
		if f = strings.TrimSpace(f); f != "" {
			fl = append(fl, f)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	raw, t, err := app.CreateAdminToken(ctx, *dbURL, *name, rbac.Grant{Role: r, Fleets: fl}, *expires)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bp-hub admin-token create:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "Created %s token %s for %q. It is shown once; store it safely:\n", t.Grant.Role, t.ID, t.Name)
	fmt.Println(raw)
	return 0
}
