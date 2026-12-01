// Package osinv is the node agent's read-only view of its host operating
// system: the OSDriver interface (PLAN §3.1) and drivers for SL Micro
// ("sle-micro"), SLES 16 ("sles16") and anything else ("generic").
//
// Drivers read files through an fs.FS rooted at "/" and run read-only
// commands through a Runner, so they are tested with recorded outputs. A
// section that can't be read (the agent runs unprivileged) is reported as
// unavailable with the reason, never as a failed inventory.
package osinv

import (
	"context"
	"io/fs"
	"strings"
)

// Runner runs a read-only command and returns its standard output.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Sources are where a driver reads from.
type Sources struct {
	// Root is the host filesystem (os.DirFS("/") in production).
	Root fs.FS
	// Run runs commands; nil skips everything that needs one.
	Run Runner
	// Privileged, if set, is the privileged helper (ADR-0013): it reads what
	// the unprivileged agent can't (snapshot list, root-only files).
	Privileged PrivilegedSource
	// ManagedPaths are files (fs.Glob patterns relative to Root, e.g.
	// "etc/rancher/k3s/config.yaml") reported by hash; DefaultManagedPaths
	// if nil.
	ManagedPaths []string
}

// DefaultManagedPaths are the files reported by hash until desired state
// says which files are managed (P2).
var DefaultManagedPaths = []string{
	"etc/rancher/k3s/config.yaml",
	"etc/rancher/k3s/registries.yaml",
	"etc/rancher/rke2/config.yaml",
	"etc/rancher/rke2/registries.yaml",
	"etc/sysctl.conf",
	"etc/sysctl.d/*.conf",
	"etc/modules-load.d/*.conf",
	"etc/systemd/system/*.service",
	"etc/chrony.conf",
}

// OSDriver reads an operating system's state. Write methods (apply,
// snapshot, rollback, reboot) arrive in P4.
type OSDriver interface {
	// Name is the driver: "sle-micro", "sles16" or "generic".
	Name() string
	// Inventory reads the host's current state.
	Inventory(ctx context.Context) *Inventory
}

// Inventory is a host's OS state.
type Inventory struct {
	Driver   string   `json:"driver"`
	Release  Release  `json:"release"`
	Kernel   Kernel   `json:"kernel"`
	Rollback Rollback `json:"rollback"`
	// CurrentSnapshot is the snapshot the root filesystem is booted from
	// (btrfs + snapper), PendingReboot whether a newer default snapshot
	// awaits a reboot (an update applied, not yet booted).
	CurrentSnapshot string         `json:"currentSnapshot,omitempty"`
	PendingReboot   bool           `json:"pendingReboot,omitempty"`
	Packages        []Package      `json:"packages,omitempty"`
	Snapshots       []Snapshot     `json:"snapshots,omitempty"`
	Sysctls         []Sysctl       `json:"sysctls,omitempty"`
	Units           []Unit         `json:"units,omitempty"`
	ManagedFiles    []ManagedFile  `json:"managedFiles,omitempty"`
	Kubernetes      []Distribution `json:"kubernetes,omitempty"`
	Runtimes        []Runtime      `json:"runtimes,omitempty"`
	// Unavailable names sections that couldn't be read, with the reason.
	Unavailable map[string]string `json:"unavailable,omitempty"`
}

func (inv *Inventory) unavailable(section, reason string) {
	if inv.Unavailable == nil {
		inv.Unavailable = map[string]string{}
	}
	inv.Unavailable[section] = reason
}

// Release is /etc/os-release.
type Release struct {
	ID         string `json:"id"`
	VersionID  string `json:"versionId,omitempty"`
	PrettyName string `json:"prettyName,omitempty"`
	IDLike     string `json:"idLike,omitempty"`
	Variant    string `json:"variant,omitempty"`
}

// Kernel is the running kernel.
type Kernel struct {
	Release string `json:"release,omitempty"`
	// Cmdline is the boot command line, credentials redacted.
	Cmdline string `json:"cmdline,omitempty"`
	Arch    string `json:"arch,omitempty"`
}

// Rollback says whether the OS can roll back a change (PLAN §3.4: a step
// without a reliable rollback moves up one risk class).
type Rollback struct {
	Possible bool   `json:"possible"`
	Reason   string `json:"reason"`
}

// Package is an installed package, with every installed version (several
// kernels, for example).
type Package struct {
	Name     string   `json:"name"`
	Versions []string `json:"versions"` // [epoch:]version-release.arch
}

// Snapshot is a snapper snapshot of the root filesystem.
type Snapshot struct {
	Number      int    `json:"number"`
	Type        string `json:"type"`
	PreNumber   int    `json:"preNumber,omitempty"`
	Date        string `json:"date,omitempty"`
	Description string `json:"description,omitempty"`
	Cleanup     string `json:"cleanup,omitempty"`
	Active      bool   `json:"active,omitempty"`
	Default     bool   `json:"default,omitempty"`
}

// Sysctl is a kernel parameter someone configured, with its live value.
type Sysctl struct {
	Key        string `json:"key"`
	Configured string `json:"configured"`
	Live       string `json:"live,omitempty"`
	Source     string `json:"source"` // the file that set it last
}

// Unit is a systemd service, timer or socket.
type Unit struct {
	Name   string `json:"name"`
	State  string `json:"state,omitempty"`  // unit file state: enabled, disabled, static, masked...
	Preset string `json:"preset,omitempty"` // vendor preset
	Active string `json:"active,omitempty"` // active, inactive, failed (loaded units only)
	Sub    string `json:"sub,omitempty"`    // running, exited, dead...
}

// ManagedFile is a file reported by hash: never its contents, which may hold
// credentials (a k3s token, say). A file that isn't world-readable, hashed by
// the privileged helper, gets a salted HMAC and no size instead: its plain
// hash would let anyone who sees the report test guesses at the secrets in
// it, offline (ADR-0013).
type ManagedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
	HMAC   string `json:"hmac,omitempty"`
	Mode   string `json:"mode,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Error  string `json:"error,omitempty"` // why it couldn't be hashed
}

// Distribution is an installed Kubernetes distribution (k3s or RKE2).
type Distribution struct {
	Name    string `json:"name"`
	Binary  string `json:"binary"`
	Version string `json:"version,omitempty"`
	// Config is the merged config.yaml (and config.yaml.d), redacted.
	Config      map[string]any `json:"config,omitempty"`
	ConfigError string         `json:"configError,omitempty"`
}

// Runtime is a container runtime.
type Runtime struct {
	Name    string `json:"name"`
	Binary  string `json:"binary"`
	Version string `json:"version"`
}

// New returns the driver for the host's /etc/os-release.
func New(src Sources) OSDriver {
	if src.ManagedPaths == nil {
		src.ManagedPaths = DefaultManagedPaths
	}
	rel := readRelease(src.Root)
	return &driver{name: driverFor(rel), src: src}
}

// driverFor picks the driver for a release: SL Micro and openSUSE Leap
// Micro are transactional; SLES and other zypper-based SUSE systems use
// zypper and snapper; anything else gets the generic read-only driver.
func driverFor(r Release) string {
	switch r.ID {
	case "sl-micro", "sle-micro", "suse-microos", "opensuse-leap-micro", "opensuse-microos":
		return "sle-micro"
	case "sles", "sled", "sles_sap", "opensuse-leap", "opensuse-tumbleweed", "opensuse-slowroll":
		return "sles16"
	}
	for _, like := range strings.Fields(r.IDLike) {
		if like == "suse" || like == "opensuse" {
			return "sles16"
		}
	}
	return "generic"
}
