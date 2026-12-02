package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/bmc"
	"github.com/garymackenzie/blueprint/internal/agent/bmclink"
	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// firmwareSource is the BMC helper (bmc.Client).
type firmwareSource interface {
	Firmware(ctx context.Context) (*fwinv.Report, error)
}

// linkSource is the link helper (bmclink.Client).
type linkSource interface {
	Link(ctx context.Context) (fwinv.Link, error)
}

// nodeFirmware polls the server's firmware inventory from the BMC helper
// into the observed state (#25, ADR-0017). It never talks to the BMC itself
// and never sees the BMC credential.
type nodeFirmware struct {
	src      firmwareSource // nil: turned off
	link     linkSource     // nil: turned off
	root     fs.FS          // the host filesystem, for /sys/class/dmi
	state    *observe.State
	interval time.Duration
	log      *slog.Logger
	last     string // the last state/reason logged
}

// defaultFirmwareInterval applies when none is configured: firmware rarely
// changes and BMCs are slow.
const defaultFirmwareInterval = 6 * time.Hour

// dmiDir exists on machines with SMBIOS (not on a Raspberry Pi).
const dmiDir = "sys/class/dmi/id"

func newNodeFirmware(state *observe.State, socket, linkSocket string, interval time.Duration, log *slog.Logger) *nodeFirmware {
	if interval <= 0 {
		interval = defaultFirmwareInterval
	}
	n := &nodeFirmware{root: os.DirFS("/"), state: state, interval: interval, log: log}
	if socket != "" {
		n.src = bmc.Client{Socket: socket}
		if linkSocket != "" {
			n.link = bmclink.Client{Socket: linkSocket}
		}
	}
	return n
}

// isFirmware says whether a resource belongs to the firmware layer.
func isFirmware(k *agentv1.ResourceKey) bool { return k.GetLayer() == agentv1.Layer_LAYER_FIRMWARE }

// Run collects now and then every interval until ctx ends.
func (n *nodeFirmware) Run(ctx context.Context) error {
	n.log.InfoContext(ctx, "collecting firmware inventory", "interval", n.interval)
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

// report asks the link helper to bring the Host Interface up, then the BMC
// helper for the firmware, or says why there is nothing to ask.
func (n *nodeFirmware) report(ctx context.Context) *fwinv.Report {
	if _, err := fs.Stat(n.root, dmiDir); errors.Is(err, fs.ErrNotExist) {
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonNoBMC, "no SMBIOS: this machine has no BMC")
	}
	if n.src == nil {
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonDisabled, "the BMC helper is turned off (BP_BMC_SOCKET is empty)")
	}
	link := n.ensureLink(ctx)
	r := n.firmware(ctx)
	if link != nil {
		r.Status.Link = link
		// The link helper knows why the BMC couldn't be reached.
		if r.Status.Reason == fwinv.ReasonHIDown {
			switch link.State {
			case bmclink.StateManaged:
				r.Status.Reason = fwinv.ReasonHIManagedElsewhere
			case bmclink.StateFailed:
				r.Status.Reason = fwinv.ReasonHIConfigFailed
			}
			if link.Message != "" {
				r.Status.Message += " (" + link.Message + ")"
			}
		}
	}
	return r
}

// ensureLink asks the link helper, if installed.
func (n *nodeFirmware) ensureLink(ctx context.Context) *fwinv.Link {
	if n.link == nil {
		return nil
	}
	l, err := n.link.Link(ctx)
	switch {
	case errors.Is(err, bmclink.ErrNoHelper):
		return nil
	case err != nil:
		return &fwinv.Link{State: bmclink.StateFailed, Message: err.Error()}
	}
	return &l
}

func (n *nodeFirmware) firmware(ctx context.Context) *fwinv.Report {
	r, err := n.src.Firmware(ctx)
	switch {
	case errors.Is(err, bmc.ErrNoHelper):
		msg := "the BMC helper is not installed (bp-agent-bmc.socket)"
		if v, _ := fs.ReadFile(n.root, dmiDir+"/sys_vendor"); len(v) > 0 {
			msg += " on this " + strings.TrimSpace(string(v)) + " machine"
		}
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonHelperNotInstalled, msg)
	case err != nil:
		return fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonBMCError, err.Error())
	}
	return r
}

// retainedKinds are kept while the layer is degraded: a busy BMC mustn't
// make every component vanish at the hub and come back.
var retainedKinds = map[string]bool{"FirmwareComponent": true, "BIOSSettings": true}

func (n *nodeFirmware) collect(ctx context.Context) {
	start := time.Now()
	r := n.report(ctx)
	if ctx.Err() != nil {
		return // stopping
	}
	rs, err := r.Resources()
	if err != nil {
		n.log.ErrorContext(ctx, "encoding firmware inventory", "err", err)
		return
	}
	var retain func(*agentv1.ResourceKey) bool
	if r.Status.State == fwinv.StateDegraded {
		retain = func(k *agentv1.ResourceKey) bool { return retainedKinds[k.GetKind()] }
	}
	changed := n.state.SyncScope(isFirmware, rs, retain)
	st := r.Status
	attrs := []any{"state", st.State, "components", len(r.Components), "changed", changed, "took", time.Since(start).Round(time.Millisecond)}
	if st.Reason != "" {
		attrs = append(attrs, "reason", st.Reason, "message", st.Message)
	}
	switch now := st.State + "/" + st.Reason; {
	case now != n.last && st.State == fwinv.StateDegraded:
		n.log.WarnContext(ctx, "firmware inventory degraded", attrs...)
		n.last = now
	case now != n.last:
		n.log.InfoContext(ctx, "firmware inventory collected", attrs...)
		n.last = now
	case changed > 0:
		n.log.DebugContext(ctx, "firmware inventory changed", attrs...)
	}
}

// PrintFirmware writes the firmware report as indented JSON (bp-agent
// inventory --firmware), from the helpers at socket and linkSocket.
func PrintFirmware(ctx context.Context, w io.Writer, socket, linkSocket string) error {
	n := newNodeFirmware(nil, socket, linkSocket, 0, slog.New(slog.DiscardHandler))
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(n.report(ctx)); err != nil {
		return fmt.Errorf("writing firmware report: %w", err)
	}
	return nil
}
