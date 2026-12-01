package osinv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// driver implements OSDriver; its name selects the snapshot and rollback
// rules. All three read packages with rpm when it is installed.
type driver struct {
	name string
	src  Sources

	mu       sync.Mutex
	pkgStamp string // rpm database size and time when packages were last read
	pkgs     []Package
}

func (d *driver) Name() string { return d.name }

// rpmDBs are the rpm database files whose change means packages changed.
var rpmDBs = []string{"usr/lib/sysimage/rpm/rpmdb.sqlite", "var/lib/rpm/rpmdb.sqlite", "var/lib/rpm/Packages.db", "var/lib/rpm/Packages"}

func (d *driver) Inventory(ctx context.Context) *Inventory {
	root := d.src.Root
	inv := &Inventory{Driver: d.name, Release: readRelease(root)}
	inv.Kernel = readKernel(root)

	mount, haveMount := rootMount{}, false
	if b, err := fs.ReadFile(root, "proc/mounts"); err == nil {
		mount, haveMount = parseRootMount(b)
	}
	if haveMount && mount.fstype == "btrfs" {
		inv.CurrentSnapshot = snapshotOf(mount.subvol)
	}
	inv.Rollback = d.rollback(mount, haveMount)

	d.packages(ctx, inv)
	priv := d.privileged(ctx, inv)
	if priv == nil && (d.name != "generic" || inv.CurrentSnapshot != "") {
		d.snapshots(ctx, inv)
	}
	inv.Sysctls = configuredSysctls(root)
	d.units(ctx, inv)
	if priv == nil {
		inv.ManagedFiles = managedFiles(root, d.src.ManagedPaths, nil)
	}
	d.kubernetes(ctx, inv, priv == nil)
	if priv != nil {
		mergePrivileged(inv, priv)
	}
	return inv
}

func readKernel(root fs.FS) Kernel {
	read := func(p string) string {
		b, err := fs.ReadFile(root, p)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	return Kernel{
		Release: read("proc/sys/kernel/osrelease"),
		Cmdline: observe.RedactKernelArgs(read("proc/cmdline")),
		Arch:    read("proc/sys/kernel/arch"),
	}
}

// rollback applies the driver's rule (PLAN §3.1).
func (d *driver) rollback(m rootMount, haveMount bool) Rollback {
	switch {
	case d.name == "generic":
		return Rollback{Reason: "rollback is not supported on this operating system yet"}
	case !haveMount:
		return Rollback{Reason: "the root mount could not be read"}
	case m.fstype != "btrfs":
		return Rollback{Reason: fmt.Sprintf("the root filesystem is %s, not btrfs", m.fstype)}
	}
	if d.name == "sle-micro" {
		if !m.readOnly {
			return Rollback{Reason: "the root filesystem is not read-only (not a transactional system)"}
		}
		return Rollback{Possible: true, Reason: "transactional-update snapshots on a read-only btrfs root"}
	}
	if _, err := fs.Stat(d.src.Root, "etc/snapper/configs/root"); err != nil {
		return Rollback{Reason: "btrfs root without a snapper root configuration"}
	}
	return Rollback{Possible: true, Reason: "zypper with snapper pre/post snapshots on a btrfs root"}
}

func (d *driver) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if d.src.Run == nil {
		return nil, errors.New("commands are not available")
	}
	return d.src.Run.Run(ctx, name, args...)
}

// packages reads installed packages, re-running rpm only when its database
// changed (a quiet host doesn't pay for rpm every collection).
func (d *driver) packages(ctx context.Context, inv *Inventory) {
	stamp := ""
	for _, p := range rpmDBs {
		if fi, err := fs.Stat(d.src.Root, p); err == nil {
			stamp = fmt.Sprintf("%s:%d:%d", p, fi.Size(), fi.ModTime().UnixNano())
			// SQLite in WAL mode writes to -wal first; the main file may not
			// change until a checkpoint.
			for _, side := range []string{p + "-wal", p + "-shm"} {
				if si, err := fs.Stat(d.src.Root, side); err == nil {
					stamp += fmt.Sprintf(";%d:%d", si.Size(), si.ModTime().UnixNano())
				}
			}
			break
		}
	}
	if stamp == "" {
		if d.name != "generic" {
			inv.unavailable("packages", "no rpm database found")
		}
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if stamp != d.pkgStamp {
		out, err := d.run(ctx, "rpm", "-qa", "--queryformat", rpmQueryFormat)
		if err != nil {
			inv.unavailable("packages", err.Error())
			return
		}
		d.pkgs, d.pkgStamp = parsePackages(out), stamp
	}
	inv.Packages = d.pkgs
}

// privileged asks the helper for what the agent can't read itself; nil if
// there is no helper or it failed (then noted as unavailable).
func (d *driver) privileged(ctx context.Context, inv *Inventory) *Privileged {
	if d.src.Privileged == nil {
		return nil
	}
	p, err := d.src.Privileged.Privileged(ctx)
	switch {
	case errors.Is(err, ErrNoHelper):
		return nil
	case err != nil:
		inv.unavailable("privileged helper", err.Error())
		return nil
	}
	return p
}

func (d *driver) snapshots(ctx context.Context, inv *Inventory) {
	out, err := d.run(ctx, "snapper", "--jsonout", "list", "--disable-used-space")
	if err == nil {
		inv.Snapshots, err = parseSnapper(out)
	}
	if err != nil {
		inv.unavailable("snapshots", err.Error())
		return
	}
	inv.PendingReboot = pendingReboot(inv.Snapshots)
}

func (d *driver) units(ctx context.Context, inv *Inventory) {
	types := "--type=service,timer,socket"
	files, err := d.run(ctx, "systemctl", "list-unit-files", types, "--output=json", "--no-pager")
	if err != nil {
		inv.unavailable("units", err.Error())
		return
	}
	units, err := d.run(ctx, "systemctl", "list-units", types, "--all", "--output=json", "--no-pager")
	if err != nil {
		units = nil // unit files alone still say what is enabled
		inv.unavailable("unit states", err.Error())
	}
	if inv.Units, err = parseUnits(files, units); err != nil {
		inv.Units = nil
		inv.unavailable("units", err.Error())
	}
}

// maxHashed bounds the size of a managed file that is hashed.
const maxHashed = 64 << 20

// managedFiles hashes the files matching patterns. With newMAC set (the
// privileged helper), a file that isn't world-readable gets a keyed digest
// and no size.
func managedFiles(root fs.FS, patterns []string, newMAC func() hash.Hash) []ManagedFile {
	seen := map[string]bool{}
	var out []ManagedFile
	for _, pat := range patterns {
		matches, err := fs.Glob(root, pat)
		if err != nil {
			continue
		}
		for _, p := range matches {
			if seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, hashFile(root, p, newMAC))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func hashFile(root fs.FS, p string, newMAC func() hash.Hash) ManagedFile {
	mf := ManagedFile{Path: "/" + p}
	fi, err := fs.Stat(root, p)
	if err != nil {
		mf.Error = errText(err)
		return mf
	}
	mf.Mode, mf.Size = fmt.Sprintf("%04o", fi.Mode().Perm()), fi.Size()
	switch {
	case !fi.Mode().IsRegular():
		mf.Error = "not a regular file"
		return mf
	case fi.Size() > maxHashed:
		mf.Error = "too large to hash"
		return mf
	}
	f, err := root.Open(p)
	if err != nil {
		mf.Error = errText(err)
		return mf
	}
	defer func() { _ = f.Close() }()
	private := newMAC != nil && fi.Mode().Perm()&0o004 == 0
	h := sha256.New()
	if private {
		h = newMAC()
	}
	if _, err := io.Copy(h, io.LimitReader(f, maxHashed)); err != nil {
		mf.Error = errText(err)
		return mf
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if private {
		mf.HMAC, mf.Size = sum[:32], 0
	} else {
		mf.SHA256 = sum
	}
	return mf
}

// errText is an error without the path (the path is reported already).
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// distributions are the Kubernetes distributions looked for, with their
// binaries, config and bundled containerd.
var distributions = []struct {
	name       string
	binaries   []string
	config     string
	containerd string
}{
	{"k3s", []string{"usr/local/bin/k3s", "usr/bin/k3s"}, "etc/rancher/k3s/config.yaml", "var/lib/rancher/k3s/data/current/bin/containerd"},
	{"rke2", []string{"usr/local/bin/rke2", "usr/bin/rke2", "opt/rke2/bin/rke2"}, "etc/rancher/rke2/config.yaml", "var/lib/rancher/rke2/bin/containerd"},
}

// kubernetes finds k3s/RKE2. Without the helper (own), it reads the config
// and bundled containerd itself, as far as it may.
func (d *driver) kubernetes(ctx context.Context, inv *Inventory, own bool) {
	root := d.src.Root
	for _, dist := range distributions {
		bin := firstExisting(root, dist.binaries)
		if bin == "" {
			continue
		}
		k := Distribution{Name: dist.name, Binary: "/" + bin}
		if out, err := d.run(ctx, "/"+bin, "--version"); err == nil {
			k.Version = versionField(out)
		} else {
			inv.unavailable(dist.name+" version", err.Error())
		}
		if own {
			k.Config, k.ConfigError = readConfig(root, dist.config, nil)
			d.runtime(ctx, inv, "containerd", dist.containerd)
		}
		inv.Kubernetes = append(inv.Kubernetes, k)
	}
	d.runtime(ctx, inv, "containerd", "usr/bin/containerd") // a system containerd, if any
}

func (d *driver) runtime(ctx context.Context, inv *Inventory, name, bin string) {
	if _, err := fs.Stat(d.src.Root, bin); err != nil {
		return
	}
	out, err := d.run(ctx, "/"+bin, "--version")
	if err != nil {
		inv.unavailable(name+" "+"/"+bin, err.Error())
		return
	}
	inv.Runtimes = append(inv.Runtimes, Runtime{Name: name, Binary: "/" + bin, Version: versionField(out)})
}

func firstExisting(root fs.FS, paths []string) string {
	for _, p := range paths {
		if fi, err := fs.Stat(root, p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// readConfig merges config.yaml and config.yaml.d/*.yaml (later files
// override earlier keys, as k3s and RKE2 do) and redacts the result.
func readConfig(root fs.FS, file string, fingerprint func(string) string) (map[string]any, string) {
	files := []string{file}
	if extra, err := fs.Glob(root, file+".d/*.yaml"); err == nil {
		sort.Strings(extra)
		files = append(files, extra...)
	}
	merged := map[string]any{}
	var problems []string
	for _, f := range files {
		b, err := fs.ReadFile(root, f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			problems = append(problems, path.Base(f)+": "+errText(err))
			continue
		}
		var m map[string]any
		if err := yaml.Unmarshal(b, &m); err != nil {
			problems = append(problems, path.Base(f)+": not valid YAML")
			continue
		}
		mergeConfig(merged, m)
	}
	var cfg map[string]any
	if len(merged) > 0 {
		cfg, _ = observe.RedactConfigWith(merged, fingerprint).(map[string]any)
	}
	return cfg, strings.Join(problems, "; ")
}

// mergeConfig merges one config file into the merged config: a key replaces
// the earlier value, except that "key+" appends to key's list (k3s/RKE2).
func mergeConfig(merged, m map[string]any) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys) // "key" before "key+" within one file
	for _, k := range keys {
		v := m[k]
		base, appendTo := strings.CutSuffix(k, "+")
		if !appendTo {
			merged[k] = v
			continue
		}
		prev, _ := merged[base].([]any)
		if add, ok := v.([]any); ok {
			merged[base] = append(append([]any{}, prev...), add...)
		} else {
			merged[base] = append(append([]any{}, prev...), v)
		}
	}
}
