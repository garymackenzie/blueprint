package drift

import (
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Node items are checked on every node agent of the target, against what
// it reports (internal/agent/osinv and fwinv).

// nodeSections maps node kinds to the OS inventory sections that must be
// readable for "not reported" to mean "not there" (OSRelease.unavailable).
var nodeSections = map[string][]string{
	"Package":     {"packages"},
	"SystemdUnit": {"units", "unit states"},
}

// reportedFiles are the files node agents report by hash
// (osinv.DefaultManagedPaths, as absolute patterns): a file outside them
// is never reported, so its absence says nothing. A test keeps the two
// lists equal.
var reportedFiles = []string{
	"/etc/rancher/k3s/config.yaml",
	"/etc/rancher/k3s/registries.yaml",
	"/etc/rancher/rke2/config.yaml",
	"/etc/rancher/rke2/registries.yaml",
	"/etc/sysctl.conf",
	"/etc/sysctl.d/*.conf",
	"/etc/modules-load.d/*.conf",
	"/etc/systemd/system/*.service",
	"/etc/chrony.conf",
}

// Why a node item can't be decided.
const (
	reasonNoOSRelease    = "no OSRelease reported, which says what could be read"
	reasonSection        = "the node agent couldn't read its "
	reasonFileNotWatched = "the node agent doesn't report this file"
	reasonFileKeyed      = "the file is root-only: the node agent reports a keyed hash only (ADR-0013)"
	reasonFileError      = "the node agent couldn't hash the file"
	reasonNoFirmware     = "no FirmwareStatus reported"
	reasonNoInventory    = "the node reports no firmware inventory (no BMC, or not set up)"
	reasonFirmwareRead   = "the node couldn't read its firmware inventory"
	reasonBIOSRead       = "the node couldn't read its BIOS settings"
	reasonNotRead        = "the node agent doesn't report this value"
)

func (c *comparer) nodeItem(it *render.Item, agent string) {
	r := Resource{Agent: agent, Group: it.Key.Group, Kind: it.Key.Kind, Name: it.Key.Name}
	if it.Hardware != nil {
		fw, why := c.obs.firmware(agent)
		switch {
		case why != "":
			c.unknownAgent(it, agent, why)
			return
		case !strings.EqualFold(fw.Vendor, it.Hardware.Vendor) || !strings.EqualFold(fw.Model, it.Hardware.Model):
			return // other hardware: not applicable, not counted
		case it.Match != nil:
			c.components(it, r, fw)
			return
		case fw.unavailable("bios"):
			c.unknownAgent(it, agent, reasonBIOSRead)
			return
		}
	} else if why := c.obs.sectionUnreadable(agent, it.Key.Kind); why != "" {
		c.unknownAgent(it, agent, why)
		return
	}
	if it.Key.Kind == "ManagedFile" && !slices.ContainsFunc(reportedFiles, func(p string) bool {
		ok, _ := path.Match(p, it.Key.Name)
		return ok
	}) {
		c.whole(it, r, Unknown, reasonFileNotWatched)
		return
	}
	obj, found := c.obs.get(objKey{agent: agent, group: it.Key.Group, kind: it.Key.Kind, name: it.Key.Name})
	c.verdict(it, r, obj, found, true, "")
}

// components checks a firmware baseline component on a node of its
// hardware: every reported component of the class whose name matches.
// None is missing when the inventory was read (ADR-0026, Q5).
func (c *comparer) components(it *render.Item, r Resource, fw firmwareStatus) {
	if fw.State != "available" && fw.State != "degraded" || fw.unavailable("firmwareInventory") {
		c.unknownAgent(it, r.Agent, reasonFirmwareRead)
		return
	}
	state, matched := InSync, false
	c.obs.each(r.Agent, render.NodeGroup, "FirmwareComponent", func(ob *observedObject) {
		if !ob.ok() {
			return // can't tell whether it matches
		}
		class, _ := ob.field(desired.Path{"class"})
		name, _ := ob.field(desired.Path{"name"})
		n, _ := name.(string)
		if class != it.Match.Class || it.Match.Name != "" && !globMatch(it.Match.Name, n) {
			return
		}
		matched = true
		cr := r
		cr.Name = ob.key.name
		state = worse(state, c.fields(it, cr, ob))
	})
	if !matched {
		c.whole(it, r, Missing, "")
		return
	}
	c.count(it.Layer, state)
}

func globMatch(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return ok && err == nil
}

// firmwareStatus is a node's FirmwareStatus "firmware".
type firmwareStatus struct {
	State       string            `json:"state"`
	Vendor      string            `json:"vendor"`
	Model       string            `json:"model"`
	Unavailable map[string]string `json:"unavailable"`
}

func (f firmwareStatus) unavailable(section string) bool {
	_, bad := f.Unavailable[section]
	return bad
}

// firmware is agent's firmware status, or why there is none to go by.
func (o observed) firmware(agent string) (firmwareStatus, string) {
	var st firmwareStatus
	ob, ok := o.get(objKey{agent: agent, group: render.NodeGroup, kind: "FirmwareStatus", name: "firmware"})
	switch {
	case !ok:
		return st, reasonNoFirmware
	case json.Unmarshal(ob.raw, &st) != nil:
		return st, reasonMalformed
	case st.Vendor == "" || st.Model == "":
		return st, reasonNoInventory
	}
	return st, ""
}

// sectionUnreadable says why agent's objects of kind can't be trusted to
// be complete, or "" when they can.
func (o observed) sectionUnreadable(agent, kind string) string {
	sections := nodeSections[kind]
	if len(sections) == 0 {
		return ""
	}
	ob, ok := o.get(objKey{agent: agent, group: render.NodeGroup, kind: "OSRelease", name: "os"})
	if !ok {
		return reasonNoOSRelease
	}
	var rel struct {
		Unavailable map[string]string `json:"unavailable"`
	}
	if json.Unmarshal(ob.raw, &rel) != nil {
		return reasonMalformed
	}
	for _, s := range sections {
		if _, bad := rel.Unavailable[s]; bad {
			return reasonSection + s
		}
	}
	return ""
}

// unreadableField says why a field that isn't in a reported body can't
// be compared, or "" when its absence is drift. Node agents leave out
// what they couldn't read (a setting the BMC doesn't expose, a version a
// binary didn't print); a Kubernetes object without a field has it unset.
func unreadableField(k render.Key, raw []byte, p desired.Path) string {
	if k.Group != render.NodeGroup {
		return ""
	}
	switch {
	case k.Kind == "BIOSSettings",
		k.Kind == "FirmwareComponent" && slices.Equal(p, desired.Path{"version"}),
		k.Kind == "KubernetesDistribution" && slices.Equal(p, desired.Path{"version"}):
		return reasonNotRead
	case k.Kind != "ManagedFile" || !slices.Equal(p, desired.Path{"sha256"}):
		return ""
	}
	if _, keyed := lookup(raw, desired.Path{"hmac"}); keyed {
		return reasonFileKeyed
	}
	if _, failed := lookup(raw, desired.Path{"error"}); failed {
		return reasonFileError
	}
	return ""
}
