package sim

import (
	"crypto/sha256"
	_ "embed" // packages.txt
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

//go:embed packages.txt
var packagesTxt string

type pkgLine struct{ name, version, arch, where, previous string }

// packageLines is packages.txt, parsed once.
var packageLines = sync.OnceValue(func() []pkgLine {
	var out []pkgLine
	for _, line := range strings.Split(packagesTxt, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || strings.HasPrefix(f[0], "#") {
			continue
		}
		p := pkgLine{name: f[0], version: f[1], arch: f[2], where: f[3]}
		if len(f) > 4 {
			p.previous = f[4]
		}
		out = append(out, p)
	}
	return out
})

// seedOS reports the OS layer and the Kubernetes install through the node
// agent's own code (osinv), so kinds, apiVersion and bodies are what a real
// node reports (#114). Encoding hundreds of packages per node is most of the
// cost, so packages, and the OSRelease that counts them, are built once per
// list and shared: packages as the agent's base set.
func (a *Agent) seedOS(s *Site, node int) {
	inv, key := nodeInventory(s, node)
	pkgs := memo(s.shared, "packages/"+key, func() osResources { return resourcesOf(&osinv.Inventory{Packages: inv.Packages}, "Package") })
	rel := memo(s.shared, fmt.Sprintf("release/%s/%v/%v/%s/%v", key, inv.Release, inv.Rollback, inv.CurrentSnapshot, inv.PendingReboot), func() osResources {
		return resourcesOf(&osinv.Inventory{
			Driver: inv.Driver, Release: inv.Release, Rollback: inv.Rollback, CurrentSnapshot: inv.CurrentSnapshot, PendingReboot: inv.PendingReboot, Packages: inv.Packages,
		}, "OSRelease")
	})
	own := *inv
	own.Packages = nil
	rest := resourcesOf(&own, "")
	for _, err := range []error{pkgs.err, rel.err, rest.err} {
		if err != nil { // plain structs: can't fail; reported as the agent would
			a.put(agentv1.Layer_LAYER_OS, osinv.APIVersion, "OSRelease", "", "os", map[string]any{"unavailable": map[string]string{"inventory": err.Error()}})
			return
		}
	}
	for _, r := range append(rel.rs, rest.rs...) {
		if k := r.GetKey(); k.GetKind() != "OSRelease" || r == rel.rs[0] {
			a.store(r)
		}
	}
	a.base = memo(s.shared, "base/"+key, func() *baseSet { return newBaseSet(pkgs.rs) })
}

type osResources struct {
	rs  []*agentv1.Resource
	err error
}

// resourcesOf is inv's resources of one kind ("" for all).
func resourcesOf(inv *osinv.Inventory, kind string) osResources {
	rs, err := inv.Resources()
	if kind != "" {
		rs = slices.Clone(slices.DeleteFunc(rs, func(r *agentv1.Resource) bool { return r.GetKey().GetKind() != kind }))
	}
	return osResources{rs, err}
}

// nodeInventory is what osinv would read on one of the site's nodes. A few
// sites differ, so the demo has something to show: about one in eight is
// behind on updates (older openssh, systemd, glibc...), about one node in
// twelve has an update installed and awaits a reboot. With
// FleetOptions.Clean no site is behind.
// The second result names the package list.
func nodeInventory(s *Site, node int) (*osinv.Inventory, string) {
	p := s.Profile
	name := s.NodeNames[node]
	arch, server := "x86_64", node == 0
	if p.Hardware.Vendor == "Raspberry Pi" {
		arch = "aarch64"
	}
	behind, reboot := !s.clean && seed(s.Name, "updates")%8 == 0, seed(s.Name, name, "reboot")%12 == 3
	key := fmt.Sprint(p.OS, p.Kernel, p.K8s, p.K8sVersion, arch, server, behind)
	inv := &osinv.Inventory{
		Driver: "sle-micro", Release: osinv.Release{ID: "sl-micro", VersionID: p.OSVersion, PrettyName: "SUSE Linux Micro " + p.OSVersion, IDLike: "suse"},
		Rollback: osinv.Rollback{Possible: true, Reason: "transactional-update snapshots on a read-only btrfs root"},
		Kernel: osinv.Kernel{Release: p.Kernel, Arch: arch, Cmdline: fmt.Sprintf(
			"BOOT_IMAGE=/boot/vmlinuz-%s root=/dev/disk/by-label/ROOT rootflags=subvol=@ console=tty0 security=selinux selinux=1 quiet", p.Kernel)},
		Packages: memo(s.shared, key, func() []osinv.Package { return packages(p, arch, server, behind) }),
		Sysctls:  sysctls(),
		Units:    units(p, server),
	}
	// Snapshot dates step back from a fixed day, so the fleet is deterministic.
	day := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC).AddDate(0, 0, -int(seed(s.Name, "updated")%20))
	at := func(daysAgo int) string { return day.AddDate(0, 0, -daysAgo).Format(time.DateTime) }
	n := 20 + int(seed(s.Name, name, "snapshots")%60)
	inv.Snapshots = []osinv.Snapshot{{Number: 0, Type: "single", Description: "current"}, {Number: 1, Type: "single", Date: at(400), Description: "first root filesystem"}}
	if p.OS == "sles" {
		inv.Driver, inv.Release = "sles16", osinv.Release{ID: "sles", VersionID: p.OSVersion, PrettyName: "SUSE Linux Enterprise Server " + p.OSVersion, IDLike: "suse"}
		inv.Rollback.Reason = "zypper with snapper pre/post snapshots on a btrfs root"
		inv.Snapshots[1].Active, inv.Snapshots[1].Default, inv.CurrentSnapshot = true, true, "1"
		inv.Snapshots = append(inv.Snapshots,
			osinv.Snapshot{Number: n - 1, Type: "pre", Date: at(0), Description: "zypp(zypper)", Cleanup: "number"},
			osinv.Snapshot{Number: n, Type: "post", PreNumber: n - 1, Date: at(0), Cleanup: "number"})
	} else {
		active := n
		if reboot {
			active, inv.PendingReboot = n-1, true
		}
		inv.CurrentSnapshot = fmt.Sprint(active)
		for _, i := range []int{n - 1, n} {
			inv.Snapshots = append(inv.Snapshots, osinv.Snapshot{
				Number: i, Type: "single", Date: at(n - i), Description: fmt.Sprintf("Snapshot Update of #%d", i-1),
				Cleanup: "number", Active: i == active, Default: i == n,
			})
		}
	}
	dir, bin, cfg := "/etc/rancher/"+p.K8s, "/usr/local/bin/k3s", map[string]any{
		"token": "K10" + hex.EncodeToString(digest(s.Name, "token")[:16]) + "::server:secret", "write-kubeconfig-mode": "0644",
		"node-label": []any{"blueprint.dev/site=" + s.Name}, "selinux": true,
	}
	containerd := osinv.Runtime{Name: "containerd", Binary: "/var/lib/rancher/k3s/data/current/bin/containerd", Version: "v2.1.4-k3s1"}
	if p.K8s == "rke2" {
		bin, cfg["cni"] = "/usr/bin/rke2", p.CNI
		containerd = osinv.Runtime{Name: "containerd", Binary: "/var/lib/rancher/rke2/bin/containerd", Version: "v2.1.4-k3s1"}
	}
	if !server {
		cfg["server"] = fmt.Sprintf("https://%s:%d", s.NodeNames[0], map[bool]int{true: 9345, false: 6443}[p.K8s == "rke2"])
	}
	redacted, _ := observe.RedactConfig(cfg).(map[string]any)
	inv.Kubernetes = []osinv.Distribution{{Name: p.K8s, Binary: bin, Version: p.K8sVersion, Config: redacted}}
	inv.Runtimes = []osinv.Runtime{containerd}
	// The config holds the join token and isn't world-readable: the
	// privileged helper reports a salted digest of it, no size (ADR-0013).
	sysctlConf := digest("sysctl", fmt.Sprint(inv.Sysctls))
	inv.ManagedFiles = []osinv.ManagedFile{
		{Path: "/etc/chrony.conf", SHA256: hex.EncodeToString(digest("chrony")), Mode: "0644", Size: 1214},
		{Path: dir + "/config.yaml", HMAC: hex.EncodeToString(digest(s.Name, name, "config")[:16]), Mode: "0600"},
		{Path: "/etc/sysctl.d/90-kubernetes.conf", SHA256: hex.EncodeToString(sysctlConf), Mode: "0644", Size: 243},
	}
	return inv, key
}

func digest(parts ...string) []byte {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return sum[:]
}

// packages is the installed package list for a profile, sorted by name.
func packages(p Profile, arch string, server, behind bool) []osinv.Package {
	versioned := func(v, a string) string {
		if a == "-" {
			a = arch
		}
		return v + "." + a
	}
	kernel := strings.TrimSuffix(p.Kernel, "-default") + ".1"
	out := []osinv.Package{{Name: "kernel-default", Versions: []string{versioned(kernel, "-")}}}
	if p.K8s == "rke2" {
		role := map[bool]string{true: "rke2-server", false: "rke2-agent"}[server]
		v := strings.ReplaceAll(strings.TrimPrefix(p.K8sVersion, "v"), "+", "~") + "-0.slemicro"
		out = append(out, osinv.Package{Name: "rke2-common", Versions: []string{versioned(v, "-")}}, osinv.Package{Name: role, Versions: []string{versioned(v, "-")}})
	}
	for _, l := range packageLines() {
		if l.where != "all" && l.where != p.OS && l.where != arch && l.where != p.K8s {
			continue
		}
		v := l.version
		if behind && l.previous != "" {
			v = l.previous
		}
		out = append(out, osinv.Package{Name: l.name, Versions: []string{versioned(v, l.arch)}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func sysctls() []osinv.Sysctl {
	const src = "/etc/sysctl.d/90-kubernetes.conf"
	var out []osinv.Sysctl
	for _, kv := range [][2]string{
		{"fs.inotify.max_user_instances", "8192"},
		{"fs.inotify.max_user_watches", "524288"},
		{"kernel.panic", "10"},
		{"kernel.panic_on_oops", "1"},
		{"net.bridge.bridge-nf-call-ip6tables", "1"},
		{"net.bridge.bridge-nf-call-iptables", "1"},
		{"net.ipv4.ip_forward", "1"},
		{"net.ipv6.conf.all.forwarding", "1"},
		{"vm.overcommit_memory", "1"},
		{"vm.panic_on_oom", "0"},
		{"vm.swappiness", "10"},
	} {
		out = append(out, osinv.Sysctl{Key: kv[0], Configured: kv[1], Live: kv[1], Source: src})
	}
	return out
}

// units are the services, timers and sockets systemd lists on a node.
func units(p Profile, server bool) []osinv.Unit {
	type u = osinv.Unit
	run := func(name string) u {
		return u{Name: name, State: "enabled", Preset: "enabled", Active: "active", Sub: "running"}
	}
	timer := func(name string) u {
		return u{Name: name, State: "enabled", Preset: "enabled", Active: "active", Sub: "waiting"}
	}
	static := func(name, sub string) u { return u{Name: name, State: "static", Active: "active", Sub: sub} }
	off := func(name string) u {
		return u{Name: name, State: "disabled", Preset: "disabled", Active: "inactive", Sub: "dead"}
	}
	k8s := p.K8s + map[bool]string{true: "", false: "-agent"}[server]
	if p.K8s == "rke2" {
		k8s = "rke2-" + map[bool]string{true: "server", false: "agent"}[server]
	}
	out := []u{
		run("sshd.service"), run("chronyd.service"), run("NetworkManager.service"), run("dbus-broker.service"), run("auditd.service"),
		run("irqbalance.service"), run("iscsid.service"), run("systemd-journald.service"), run("systemd-logind.service"), run("systemd-udevd.service"),
		{Name: "NetworkManager-wait-online.service", State: "enabled", Preset: "disabled", Active: "active", Sub: "exited"},
		{Name: k8s + ".service", State: "enabled", Preset: "disabled", Active: "active", Sub: "running"},
		static("dbus.socket", "running"), static("systemd-journald.socket", "running"), static("systemd-udevd-control.socket", "listening"),
		static("systemd-tmpfiles-clean.timer", "waiting"),
		{Name: "getty@.service", State: "static"},
		timer("snapper-cleanup.timer"), timer("btrfs-balance.timer"), timer("btrfs-scrub.timer"), timer("fstrim.timer"), timer("logrotate.timer"),
		off("cockpit.socket"), off("podman.socket"), off("systemd-timesyncd.service"), off("snapper-timeline.timer"), off("nfs-server.service"),
	}
	if p.OS == "sles" {
		return append(out, run("cron.service"), run("postfix.service"), run("tuned.service"), off("firewalld.service"),
			u{Name: "kdump.service", State: "enabled", Preset: "enabled", Active: "active", Sub: "exited"}, u{Name: "purge-kernels.service", State: "enabled", Preset: "enabled", Active: "inactive", Sub: "dead"})
	}
	return append(out, run("rebootmgr.service"), timer("transactional-update.timer"), timer("transactional-update-cleanup.timer"),
		u{Name: "health-checker.service", State: "enabled", Preset: "enabled", Active: "active", Sub: "exited"})
}
