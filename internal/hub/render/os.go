package render

import (
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// OS items: what the node agent reports from the host (internal/agent/osinv),
// checked on every node of the target.

// os turns the OS section into release, kernel, package, sysctl, unit and
// file items.
func (b *builder) os(o *desired.OS) {
	if o == nil {
		return
	}
	nodeItem := func(kind, name string, from desired.Path) *Item {
		it := b.item(Key{Group: NodeGroup, Kind: kind, Name: name}, desired.LayerOS, from)
		it.Nodes = OnEachNode
		return it
	}
	if r := o.Release; r != nil {
		from := desired.Path{"os", "release"}
		it := nodeItem("OSRelease", "os", from)
		if r.ID != "" {
			b.expect(it, from.Child("id"), "release.id", OpEqual, "", r.ID)
		}
		if r.VersionID != "" {
			b.expect(it, from.Child("versionId"), "release.versionId", OpEqual, "", r.VersionID)
		}
		b.add(it)
	}
	if k := o.Kernel; k != nil && len(k.Args) > 0 {
		from := desired.Path{"os", "kernel"}
		it := nodeItem("Kernel", "kernel", from)
		b.expect(it, from.Child("args"), "cmdline", OpContainsAll, "", k.Args)
		b.add(it)
	}
	for _, name := range sortedKeys(o.Packages) {
		p, from := o.Packages[name], desired.Path{"os", "packages", name}
		it := nodeItem("Package", name, from)
		if p.Ensure == desired.EnsureAbsent {
			it.Ensure = desired.EnsureAbsent
		} else if p.Version != "" {
			b.expect(it, from.Child("version"), "versions", OpVersion, OrderRPM, p.Version)
		}
		b.add(it)
	}
	for _, key := range sortedKeys(o.Sysctls) {
		from := desired.Path{"os", "sysctls", key}
		it := nodeItem("Sysctl", key, from)
		// The agent reports multi-value keys with single spaces.
		b.expect(it, from.Child("value"), "configured", OpEqual, "", strings.Join(strings.Fields(o.Sysctls[key].Value), " "))
		b.add(it)
	}
	for _, name := range sortedKeys(o.Units) {
		u, from := o.Units[name], desired.Path{"os", "units", name}
		it := nodeItem("SystemdUnit", name, from)
		if u.Enabled != nil {
			want := any("enabled")
			op := OpEqual
			if !*u.Enabled {
				want, op = []string{"disabled", "masked"}, OpOneOf
			}
			b.expect(it, from.Child("enabled"), "state", op, "", want)
		}
		if u.Active != nil {
			want := any("active")
			op := OpEqual
			if !*u.Active {
				want, op = []string{"failed", "inactive"}, OpOneOf
			}
			b.expect(it, from.Child("active"), "active", op, "", want)
		}
		b.add(it)
	}
	for _, path := range sortedKeys(o.Files) {
		from := desired.Path{"os", "files", path}
		it := nodeItem("ManagedFile", path, from)
		// A root-only file is reported by HMAC only (ADR-0013): the drift
		// engine reports it as not checkable.
		b.expect(it, from.Child("sha256"), "sha256", OpEqual, "", o.Files[path].SHA256)
		b.add(it)
	}
}
