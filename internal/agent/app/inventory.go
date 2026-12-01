package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/garymackenzie/blueprint/internal/agent/hostexec"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
	"github.com/garymackenzie/blueprint/internal/agent/priv"
)

// PrintInventory writes the host's OS inventory as indented JSON: what the
// node agent reports (bp-agent inventory, for labs and debugging), using the
// privileged helper at privSocket if one is installed.
func PrintInventory(ctx context.Context, w io.Writer, managedPaths []string, privSocket string) error {
	d := osinv.New(osinv.Sources{Root: os.DirFS("/"), Run: hostexec.New(), ManagedPaths: managedPaths, Privileged: privSource(privSocket)})
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d.Inventory(ctx)); err != nil {
		return fmt.Errorf("writing inventory: %w", err)
	}
	return nil
}

// defaultPrivStateDir holds the helper's salt when systemd doesn't say
// (STATE_DIRECTORY, from StateDirectory= in bp-agent-priv@.service).
const defaultPrivStateDir = "/var/lib/bp-agent-priv"

// ServePrivileged runs the privileged helper (bp-agent priv, ADR-0013): it
// writes its report to w (the socket connection systemd passes as stdout).
// Settings come from the environment: BP_MANAGED_PATHS, as for the agent.
func ServePrivileged(ctx context.Context, w io.Writer, getenv func(string) string) error {
	stateDir := getenv("STATE_DIRECTORY")
	if stateDir == "" {
		stateDir = defaultPrivStateDir
	}
	var managed []string
	for _, p := range strings.Split(getenv("BP_MANAGED_PATHS"), ",") {
		if p = strings.TrimPrefix(strings.TrimSpace(p), "/"); p != "" {
			managed = append(managed, p)
		}
	}
	src := osinv.Sources{Root: os.DirFS("/"), Run: hostexec.New(), ManagedPaths: managed}
	return priv.Serve(ctx, w, src, stateDir)
}
