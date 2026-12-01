package osinv

import (
	"context"
	"errors"
	"hash"
	"io/fs"
	"sort"
)

// PrivilegedVersion is the version of the Privileged report format.
const PrivilegedVersion = 1

// Privileged is what the privileged helper reads for the unprivileged agent
// (ADR-0013): the sections an unprivileged process can't. Secrets in it are
// already redacted (fingerprinted) by the helper.
type Privileged struct {
	Version   int        `json:"version"`
	Snapshots []Snapshot `json:"snapshots,omitempty"`
	// Configs are the k3s/RKE2 configs found, by distribution name.
	Configs      map[string]DistConfig `json:"configs,omitempty"`
	ManagedFiles []ManagedFile         `json:"managedFiles,omitempty"`
	Runtimes     []Runtime             `json:"runtimes,omitempty"`
	// Unavailable names sections even the helper couldn't read.
	Unavailable map[string]string `json:"unavailable,omitempty"`
}

// DistConfig is a distribution's merged, redacted config.
type DistConfig struct {
	Config map[string]any `json:"config,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// PrivilegedSource asks the privileged helper for its report.
type PrivilegedSource interface {
	Privileged(ctx context.Context) (*Privileged, error)
}

// ErrNoHelper means no privileged helper is installed: the agent reports
// what it can read itself.
var ErrNoHelper = errors.New("no privileged helper installed")

// Redaction is how the helper hides secrets: Fingerprint replaces secret
// config values, NewMAC digests files that aren't world-readable (nil: plain
// redaction and plain hashes, for tests).
type Redaction struct {
	Fingerprint func(string) string
	NewMAC      func() hash.Hash
}

// CollectPrivileged reads the privileged sections (run by the helper, as
// root).
func CollectPrivileged(ctx context.Context, src Sources, red Redaction) *Privileged {
	if src.ManagedPaths == nil {
		src.ManagedPaths = DefaultManagedPaths
	}
	d := &driver{src: src}
	inv := &Inventory{}
	p := &Privileged{Version: PrivilegedVersion}
	if _, err := fs.Stat(src.Root, "etc/snapper/configs/root"); err == nil {
		d.snapshots(ctx, inv)
		p.Snapshots = inv.Snapshots
	}
	for _, dist := range distributions {
		if _, err := fs.Stat(src.Root, dist.config); err != nil {
			if extra, _ := fs.Glob(src.Root, dist.config+".d/*.yaml"); len(extra) == 0 {
				continue
			}
		}
		cfg, cerr := readConfig(src.Root, dist.config, red.Fingerprint)
		if p.Configs == nil {
			p.Configs = map[string]DistConfig{}
		}
		p.Configs[dist.name] = DistConfig{Config: cfg, Error: cerr}
		d.runtime(ctx, inv, "containerd", dist.containerd)
	}
	p.ManagedFiles = managedFiles(src.Root, src.ManagedPaths, red.NewMAC)
	p.Runtimes = inv.Runtimes
	p.Unavailable = inv.Unavailable
	return p
}

// mergePrivileged folds the helper's report into an unprivileged inventory:
// its sections replace the agent's own, which may be incomplete.
func mergePrivileged(inv *Inventory, p *Privileged) {
	if p.Snapshots != nil {
		inv.Snapshots = p.Snapshots
		delete(inv.Unavailable, "snapshots")
		inv.PendingReboot = pendingReboot(p.Snapshots)
	}
	for i := range inv.Kubernetes {
		if c, ok := p.Configs[inv.Kubernetes[i].Name]; ok {
			inv.Kubernetes[i].Config, inv.Kubernetes[i].ConfigError = c.Config, c.Error
		}
	}
	if p.ManagedFiles != nil {
		inv.ManagedFiles = p.ManagedFiles
	}
	seen := map[string]bool{}
	for _, r := range inv.Runtimes {
		seen[r.Binary] = true
	}
	for _, r := range p.Runtimes {
		if !seen[r.Binary] {
			inv.Runtimes = append(inv.Runtimes, r)
			delete(inv.Unavailable, r.Name+" "+r.Binary)
		}
	}
	sort.Slice(inv.Runtimes, func(i, j int) bool { return inv.Runtimes[i].Binary < inv.Runtimes[j].Binary })
	for k, v := range p.Unavailable {
		inv.unavailable(k, v)
	}
	if len(inv.Unavailable) == 0 {
		inv.Unavailable = nil
	}
}

func pendingReboot(snaps []Snapshot) bool {
	for _, s := range snaps {
		if s.Default && !s.Active {
			return true // a new default snapshot is waiting for the next boot
		}
	}
	return false
}
