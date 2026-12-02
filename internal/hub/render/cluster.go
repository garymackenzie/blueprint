package render

import (
	"encoding/json"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Cluster-level items: what the cluster agent reports (internal/agent/
// observe), checked once per cluster.

// cniObjects are the objects a CNI plugin runs as: the DaemonSet whose
// image tag is the plugin's version, and the ConfigMap holding its config.
type cniObjects struct {
	daemonSet Key
	container string
	configMap Key
}

// cniTable holds the upstream install of each plugin, whose ConfigMaps the
// agent reports (configMapAllowlist).
var cniTable = map[string]cniObjects{
	"cilium": {
		daemonSet: Key{Group: "apps", Kind: "DaemonSet", Namespace: "kube-system", Name: "cilium"}, container: "cilium-agent",
		configMap: Key{Kind: "ConfigMap", Namespace: "kube-system", Name: "cilium-config"},
	},
	"calico": {
		daemonSet: Key{Group: "apps", Kind: "DaemonSet", Namespace: "kube-system", Name: "calico-node"}, container: "calico-node",
		configMap: Key{Kind: "ConfigMap", Namespace: "kube-system", Name: "calico-config"},
	},
	"canal": {
		daemonSet: Key{Group: "apps", Kind: "DaemonSet", Namespace: "kube-system", Name: "canal"}, container: "calico-node",
		configMap: Key{Kind: "ConfigMap", Namespace: "kube-system", Name: "canal-config"},
	},
	"flannel": {
		daemonSet: Key{Group: "apps", Kind: "DaemonSet", Namespace: "kube-flannel", Name: "kube-flannel-ds"}, container: "kube-flannel",
		configMap: Key{Kind: "ConfigMap", Namespace: "kube-flannel", Name: "kube-flannel-cfg"},
	},
}

// cni turns the CNI section into its DaemonSet and ConfigMap items, in the
// cni/csi layer although the agent reports the DaemonSet as a workload.
func (b *builder) cni(c *desired.CNI, k *desired.Kubernetes) {
	if c == nil || c.Type == "" {
		return // Resolve reports a section without a type
	}
	from := desired.Path{"cni"}
	if c.Type == "flannel" && k != nil && k.Distribution == "k3s" {
		b.skip(from, "k3s runs flannel inside its own process; configure it with kubernetes.config (flannel-backend)")
		return
	}
	objs, ok := cniTable[c.Type]
	if !ok {
		b.skip(from, "Blueprint doesn't know which objects this CNI plugin runs as")
		return
	}
	ds := b.item(objs.daemonSet, desired.LayerCNICSI, from)
	if c.Version != "" {
		b.expect(ds, from.Child("version"), imagePath(objs.container), OpImageTag, "", c.Version)
	}
	b.add(ds)
	if len(c.Config) > 0 {
		cm := b.item(objs.configMap, desired.LayerCNICSI, from.Child("config"))
		for _, key := range sortedKeys(c.Config) {
			b.expect(cm, from.Child("config").Child(key), desired.Path{"data", key}.String(), OpEqual, "", configMapValue(c.Config[key]))
		}
		b.add(cm)
	}
}

// csiObjects are the objects a CSI driver runs as.
type csiObjects struct {
	driver    Key // the CSIDriver object
	daemonSet Key // its image tag is the driver's version
	container string
	settings  string // why its settings can't be checked
}

var csiTable = map[string]csiObjects{
	"longhorn": {
		driver:    Key{Group: "storage.k8s.io", Kind: "CSIDriver", Name: "driver.longhorn.io"},
		daemonSet: Key{Group: "apps", Kind: "DaemonSet", Namespace: "longhorn-system", Name: "longhorn-manager"},
		container: "longhorn-manager",
		settings:  "the cluster agent doesn't report Longhorn settings (settings.longhorn.io) yet",
	},
}

func (b *builder) csi(drivers map[string]*desired.CSIDriver) {
	for _, name := range sortedKeys(drivers) {
		d, from := drivers[name], desired.Path{"csi", name}
		objs, ok := csiTable[name]
		if !ok {
			b.skip(from, "Blueprint doesn't know which objects this CSI driver runs as")
			continue
		}
		b.add(b.item(objs.driver, desired.LayerCNICSI, from))
		ds := b.item(objs.daemonSet, desired.LayerCNICSI, from)
		if d.Version != "" {
			b.expect(ds, from.Child("version"), imagePath(objs.container), OpImageTag, "", d.Version)
		}
		for _, k := range sortedKeys(d.Settings) {
			ds.Unchecked = append(ds.Unchecked, Unchecked{From: from.Child("settings").Child(k).String(), Reason: objs.settings})
		}
		b.add(ds)
	}
}

// apps turns the operators or workloads section into HelmChart, manifest
// and namespace items in that section's layer.
func (b *builder) apps(section string, a *desired.Apps) {
	if a == nil {
		return
	}
	layer, base := desired.SectionLayer(section), desired.Path{section}
	for _, release := range sortedKeys(a.Charts) {
		b.chart(layer, base.Child("charts").Child(release), release, a.Charts[release])
	}
	for _, id := range sortedKeys(a.Manifests) {
		b.manifest(layer, base.Child("manifests").Child(id), a.Manifests[id])
	}
	for _, ns := range sortedKeys(a.Namespaces) {
		b.add(b.item(Key{Kind: "Namespace", Name: ns}, layer, base.Child("namespaces").Child(ns)))
	}
}

// chart is a Helm release as helm-controller's HelmChart object, compared
// at release level until chart templating arrives (ADR-0024).
func (b *builder) chart(layer desired.Layer, from desired.Path, release string, c *desired.Chart) {
	it := b.item(Key{Group: "helm.cattle.io", Kind: "HelmChart", Namespace: "kube-system", Name: release}, layer, from)
	if strings.HasPrefix(c.Repo, "oci://") {
		// helm-controller takes an OCI chart as a reference in spec.chart.
		b.expect(it, from.Child("chart"), "spec.chart", OpEqual, "", strings.TrimSuffix(c.Repo, "/")+"/"+c.Chart)
	} else {
		b.expect(it, from.Child("chart"), "spec.chart", OpEqual, "", c.Chart)
		b.expect(it, from.Child("repo"), "spec.repo", OpEqual, "", c.Repo)
	}
	b.expect(it, from.Child("version"), "spec.version", OpEqual, "", c.Version)
	if c.Namespace != "" {
		b.expect(it, from.Child("namespace"), "spec.targetNamespace", OpEqual, "", c.Namespace)
	}
	if len(c.Values) > 0 {
		it.Unchecked = append(it.Unchecked, Unchecked{
			From:   from.Child("values").String(),
			Reason: "the cluster agent doesn't report chart values (helm-controller valuesContent)",
		})
	}
	b.add(it)
}

// imagePath is the image of the named container of a DaemonSet's pods.
func imagePath(container string) string {
	return desired.Path{"spec", "template", "spec", "containers", "name=" + container, "image"}.String()
}

// configMapValue is a config value as a ConfigMap holds it: a string.
func configMapValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	default:
		return string(encode(t))
	}
}
