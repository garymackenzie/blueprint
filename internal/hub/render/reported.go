package render

import (
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// What the cluster agent reports of each kind it watches
// (internal/agent/observe, DefaultKinds): the paths of the reported body,
// as patterns where "*" matches one segment (a list item's name=x too). A
// desired field outside them can't be compared, so it is listed as
// unchecked instead of becoming false drift (ADR-0020, ADR-0024). A test
// runs the agent's own report functions to keep this table honest.

var (
	podSpecFields = []string{
		"nodeName", "serviceAccountName", "hostNetwork", "hostPID", "hostIPC", "securityContext",
		"priorityClassName", "runtimeClassName", "tolerations", "nodeSelector",
	}
	containerFields = []string{"name", "image", "imagePullPolicy", "resources", "securityContext", "ports"}
)

func under(prefix []string, fields ...string) [][]string {
	out := make([][]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, append(slices.Clone(prefix), strings.Split(f, ".")...))
	}
	return out
}

func podSpec(prefix ...string) [][]string {
	out := under(prefix, podSpecFields...)
	for _, list := range []string{"containers", "initContainers"} {
		out = append(out, under(append(slices.Clone(prefix), list, "*"), containerFields...)...)
	}
	return out
}

func workload() [][]string {
	out := under([]string{"spec"}, "replicas", "selector", "strategy", "updateStrategy", "serviceName", "minReadySeconds",
		"template.metadata.labels")
	return append(out, podSpec("spec", "template", "spec")...)
}

// reported maps "group/kind" to its reported paths, besides metadata
// labels and annotations, which every kind reports.
var reported = map[string][][]string{
	"/Node":                       under([]string{"spec"}, "unschedulable", "taints", "podCIDR"),
	"/Namespace":                  nil,
	"/ConfigMap":                  {{"data", "*"}}, // only for configMapAllowlist
	"/Pod":                        podSpec("spec"),
	"apps/Deployment":             workload(),
	"apps/StatefulSet":            workload(),
	"apps/DaemonSet":              workload(),
	"storage.k8s.io/StorageClass": under(nil, "provisioner", "reclaimPolicy", "volumeBindingMode", "allowVolumeExpansion", "parameters.*"),
	"storage.k8s.io/CSIDriver": under([]string{"spec"},
		"attachRequired", "podInfoOnMount", "volumeLifecycleModes", "storageCapacity", "fsGroupPolicy"),
	"longhorn.io/Volume":  under([]string{"spec"}, "size", "numberOfReplicas", "frontend", "dataLocality", "accessMode"),
	"longhorn.io/Replica": under([]string{"spec"}, "volumeName", "nodeID", "diskID"),
	// The agent reports a CRD's group and scope as written; names and
	// versions are reshaped.
	"apiextensions.k8s.io/CustomResourceDefinition": under([]string{"spec"}, "group", "scope"),
	// valuesContent is not reported: chart values often carry credentials.
	"helm.cattle.io/HelmChart": under([]string{"spec"}, "chart", "version", "repo", "targetNamespace", "bootstrap"),
	"operators.coreos.com/Subscription": under([]string{"spec"},
		"channel", "name", "source", "sourceNamespace", "startingCSV", "installPlanApproval"),
}

// configMapAllowlist names the ConfigMaps whose data the agent reports
// (namespace/name); any other ConfigMap is reported as metadata only.
var configMapAllowlist = map[string]bool{
	"kube-system/cilium-config":     true,
	"kube-system/calico-config":     true,
	"kube-system/canal-config":      true,
	"kube-system/kube-flannel-cfg":  true,
	"kube-flannel/kube-flannel-cfg": true,
}

// Reasons a desired value can't be checked.
const (
	reasonNotWatched  = "the cluster agent doesn't watch this kind"
	reasonNotReported = "the cluster agent doesn't report this field"
	reasonRedacted    = "the cluster agent redacts this field"
)

// checkable says whether the agent reports path p of an object of key k,
// and if not, why.
func checkable(k Key, p desired.Path) (bool, string) {
	fields, watched := reported[k.Group+"/"+k.Kind]
	if !watched {
		return false, reasonNotWatched
	}
	if k.Kind == "ConfigMap" && k.Group == "" && !configMapAllowlist[k.Namespace+"/"+k.Name] {
		fields = nil
	}
	if len(p) >= 2 && p[0] == "metadata" && (p[1] == "labels" || p[1] == "annotations") {
		return true, ""
	}
	if redactedField(p) {
		return false, reasonRedacted
	}
	for _, f := range fields {
		if matchPrefix(f, p) {
			return true, ""
		}
	}
	return false, reasonNotReported
}

// redactedField: container env values and arguments are redacted by the
// agent (internal/agent/observe/redact.go).
func redactedField(p desired.Path) bool {
	for i, seg := range p {
		if (seg == "containers" || seg == "initContainers") && i+2 < len(p) {
			switch p[i+2] {
			case "env", "args", "command", "envFrom":
				return true
			}
		}
	}
	return false
}

// matchPrefix reports whether pattern is p or an ancestor of it.
func matchPrefix(pattern []string, p desired.Path) bool {
	if len(pattern) > len(p) {
		return false
	}
	for i, seg := range pattern {
		if seg != "*" && seg != p[i] {
			return false
		}
	}
	return true
}
