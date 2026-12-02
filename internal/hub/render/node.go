package render

import (
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Node-level items: what node agents report (internal/agent/osinv and
// fwinv), checked on every node of the target.

// firmware turns baselines keyed by "vendor/model" into component and BIOS
// items for nodes of that hardware.
func (b *builder) firmware(fw map[string]*desired.FirmwareBaseline) {
	for _, hwKey := range sortedKeys(fw) {
		base := fw[hwKey]
		vendor, model, _ := strings.Cut(hwKey, "/")
		hw := &Hardware{Vendor: vendor, Model: model}
		bp := desired.Path{"firmware", hwKey}
		for _, name := range sortedKeys(base.Components) {
			c, from := base.Components[name], bp.Child("components").Child(name)
			it := b.item(Key{Group: NodeGroup, Kind: "FirmwareComponent"}, desired.LayerFirmware, from)
			it.Nodes, it.Hardware, it.Match = OnEachNode, hw, &Match{Class: c.Class, Name: c.Match}
			if c.Version != "" {
				b.expect(it, from.Child("version"), "version", OpEqual, "", c.Version)
			}
			if len(c.Versions) > 0 {
				b.expect(it, from.Child("versions"), "version", OpOneOf, "", c.Versions)
			}
			b.add(it)
		}
		if base.BIOS != nil {
			b.bios(base.BIOS, hw, bp.Child("bios"))
		}
	}
}

func (b *builder) bios(s *desired.BIOS, hw *Hardware, from desired.Path) {
	it := b.item(Key{Group: NodeGroup, Kind: "BIOSSettings", Name: "bios"}, desired.LayerFirmware, from)
	it.Nodes, it.Hardware = OnEachNode, hw
	if s.SecureBoot != nil {
		b.expect(it, from.Child("secureBoot"), "secureBoot.enabled", OpEqual, "", *s.SecureBoot)
	}
	if s.BootMode != "" {
		b.expect(it, from.Child("bootMode"), "bootMode", OpEqual, "", s.BootMode)
	}
	if v := s.Virtualization; v != nil {
		vp := from.Child("virtualization")
		for _, f := range []struct {
			name string
			val  *bool
		}{{"cpu", v.CPU}, {"iommu", v.IOMMU}, {"sriov", v.SRIOV}} {
			if f.val != nil {
				b.expect(it, vp.Child(f.name), "virtualization."+f.name, OpEqual, "", *f.val)
			}
		}
	}
	if s.PowerProfile != "" {
		b.expect(it, from.Child("powerProfile"), "powerProfile.normalized", OpEqual, "", s.PowerProfile)
	}
	for _, k := range sortedKeys(s.Attributes) {
		b.expect(it, from.Child("attributes").Child(k), desired.Path{"attributes", k}.String(), OpEqual, "", s.Attributes[k])
	}
	b.add(it)
}

// kubernetes turns the distribution section into an item for the
// distribution each node agent reports.
func (b *builder) kubernetes(k *desired.Kubernetes) {
	if k == nil || k.Distribution == "" {
		return // Resolve reports a section without a distribution
	}
	from := desired.Path{"kubernetes"}
	it := b.item(Key{Group: NodeGroup, Kind: "KubernetesDistribution", Name: k.Distribution}, desired.LayerKubernetes, from)
	it.Nodes = OnEachNode
	if k.Version != "" {
		b.expect(it, from.Child("version"), "version", OpVersion, OrderKubernetes, k.Version)
	}
	for _, key := range sortedKeys(k.Config) {
		b.expect(it, from.Child("config").Child(key), desired.Path{"config", key}.String(), OpEqual, "", k.Config[key])
	}
	b.add(it)
}
