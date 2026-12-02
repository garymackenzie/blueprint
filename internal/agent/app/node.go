package app

import (
	"context"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/hostexec"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
	"github.com/garymackenzie/blueprint/internal/agent/priv"
)

// nodeInventory polls the host's OS inventory into the observed state
// (#24). Commands only read, and nothing is written to disk.
type nodeInventory struct {
	driver   osinv.OSDriver
	state    *observe.State
	interval time.Duration
	log      *slog.Logger
	done     atomic.Bool // the first collection finished
}

// defaultInventoryInterval applies when none is configured.
const defaultInventoryInterval = 5 * time.Minute

func newNodeInventory(state *observe.State, managed []string, privSocket string, interval time.Duration, log *slog.Logger) *nodeInventory {
	if interval <= 0 {
		interval = defaultInventoryInterval
	}
	d := osinv.New(osinv.Sources{Root: os.DirFS("/"), Run: hostexec.New(), ManagedPaths: managed, Privileged: privSource(privSocket)})
	return &nodeInventory{driver: d, state: state, interval: interval, log: log}
}

// collected reports whether the first collection has finished (the tunnel
// waits for it, so the first snapshot is complete).
func (n *nodeInventory) collected() bool { return n.done.Load() }

// Run collects now and then every interval until ctx ends.
func (n *nodeInventory) Run(ctx context.Context) error {
	n.log.InfoContext(ctx, "collecting OS inventory", "driver", n.driver.Name(), "interval", n.interval)
	t := time.NewTicker(n.interval)
	defer t.Stop()
	for {
		n.collect(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (n *nodeInventory) collect(ctx context.Context) {
	start := time.Now()
	inv := n.driver.Inventory(ctx)
	if ctx.Err() != nil {
		return // stopping: a partial inventory would delete what wasn't read
	}
	rs, err := inv.Resources()
	if err != nil {
		n.log.ErrorContext(ctx, "encoding OS inventory", "err", err)
		return
	}
	// The firmware layer is the firmware loop's (firmware.go).
	changed := n.state.SyncScope(func(k *agentv1.ResourceKey) bool { return !isFirmware(k) }, rs, retainUnavailable(inv.Unavailable))
	first := !n.done.Swap(true)
	attrs := []any{"resources", len(rs), "changed", changed, "took", time.Since(start).Round(time.Millisecond)}
	if len(inv.Unavailable) > 0 {
		attrs = append(attrs, "unavailable", inv.Unavailable)
	}
	if first {
		n.log.InfoContext(ctx, "OS inventory collected", attrs...)
	} else if changed > 0 {
		n.log.DebugContext(ctx, "OS inventory changed", attrs...)
	}
}

// sectionKinds maps inventory sections that can be unavailable to the kinds
// they report.
var sectionKinds = map[string]string{
	"packages":    "Package",
	"snapshots":   "Snapshot",
	"units":       "SystemdUnit",
	"unit states": "SystemdUnit",
}

// retainUnavailable keeps the last-reported items of a section that couldn't
// be read this time: a command failing once (rpm busy, D-Bus restarting)
// mustn't delete every package or unit at the hub and add them back on the
// next collection. A section still unavailable says so in OSRelease.
func retainUnavailable(unavailable map[string]string) func(*agentv1.ResourceKey) bool {
	kinds := map[string]bool{}
	for section := range unavailable {
		if k, ok := sectionKinds[section]; ok {
			kinds[k] = true
		}
	}
	if len(kinds) == 0 {
		return nil
	}
	return func(k *agentv1.ResourceKey) bool { return kinds[k.GetKind()] }
}

// privSource is the privileged helper at socket, or nil if it is turned off.
func privSource(socket string) osinv.PrivilegedSource {
	if socket == "" {
		return nil
	}
	return priv.Client{Socket: socket}
}
