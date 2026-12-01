package observe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Kind is one watched Kubernetes kind and how it is reported.
type Kind struct {
	Group, Version, Resource, Kind string
	Layer                          agentv1.Layer
	// Normalize trims an object to what Blueprint reports (spec/status
	// fields; metadata is handled by Report). Nil reports metadata only, and
	// the watch can then be metadata-only.
	Normalize func(obj map[string]any) map[string]any
}

// MetadataOnly reports whether the kind needs only object metadata.
func (k Kind) MetadataOnly() bool { return k.Normalize == nil }

// APIVersion is the group/version, or just the version for the core group.
func (k Kind) APIVersion() string {
	if k.Group == "" {
		return k.Version
	}
	return k.Group + "/" + k.Version
}

// ErrNoName means an object has no metadata.name.
var ErrNoName = errors.New("object has no metadata.name")

// Report turns a Kubernetes object (decoded JSON: unstructured or metadata
// only) into a reported Resource: trimmed metadata plus Normalize's fields,
// redacted. Its version is a hash of that content, not the Kubernetes
// resourceVersion: an update that changes nothing reported (a node
// heartbeat, a status timestamp) changes nothing, and an agent that reports
// more fields after an upgrade changes the state hash, so the hub resyncs.
func (k Kind) Report(obj map[string]any) (*agentv1.Resource, error) {
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if name == "" {
		return nil, ErrNoName
	}
	ns, _ := meta["namespace"].(string)
	body := map[string]any{}
	if k.Normalize != nil {
		body = k.Normalize(obj)
	}
	body["metadata"] = trimMetadata(meta, k.Normalize == nil || (k.Kind == "ConfigMap" && !ConfigMapAllowlist[ns+"/"+name]))
	raw, err := json.Marshal(sanitize(body)) // map keys sorted: same content, same bytes
	if err != nil {
		return nil, fmt.Errorf("encoding %s %s: %w", k.Kind, name, err)
	}
	sum := sha256.Sum256(raw)
	return &agentv1.Resource{Key: k.Key(ns, name), ResourceVersion: hex.EncodeToString(sum[:12]), Json: raw}, nil
}

// Key is the reported key of an object of this kind.
func (k Kind) Key(namespace, name string) *agentv1.ResourceKey {
	return &agentv1.ResourceKey{Layer: k.Layer, ApiVersion: k.APIVersion(), Kind: k.Kind, Namespace: namespace, Name: name}
}

// trimMetadata keeps identifying metadata and drops managed fields, noisy
// annotations and anything not useful for drift. Annotation values are
// redacted (redactAnnotation); restricted drops them altogether (objects
// whose contents are deliberately not reported, where an annotation copy of
// the object would leak them).
func trimMetadata(meta map[string]any, restricted bool) map[string]any {
	out := map[string]any{}
	for _, f := range []string{"name", "namespace", "uid", "labels", "generation", "creationTimestamp", "deletionTimestamp"} {
		if v, ok := meta[f]; ok {
			out[f] = v
		}
	}
	if ann, ok := meta["annotations"].(map[string]any); ok && !restricted {
		kept := map[string]any{}
		for k, v := range ann {
			if droppedAnnotations[k] {
				continue
			}
			if s, isString := v.(string); isString {
				kept[k] = redactAnnotation(k, s)
			}
		}
		if len(kept) > 0 {
			out["annotations"] = kept
		}
	}
	if owners, ok := meta["ownerReferences"].([]any); ok {
		var refs []any
		for _, o := range owners {
			if m, ok := o.(map[string]any); ok {
				refs = append(refs, map[string]any{"kind": m["kind"], "name": m["name"]})
			}
		}
		out["ownerReferences"] = refs
	}
	return out
}

// get walks nested maps: get(obj, "spec", "replicas").
func get(obj map[string]any, path ...string) any {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

// pick copies the listed fields of m (those present).
func pick(m any, fields ...string) map[string]any {
	src, _ := m.(map[string]any)
	out := map[string]any{}
	for _, f := range fields {
		if v, ok := src[f]; ok && v != nil {
			out[f] = v
		}
	}
	return out
}

// containers trims a container list to what drift and invariants need,
// redacting env values and credential-like arguments.
func containers(list any) []any {
	items, _ := list.([]any)
	var out []any
	for _, it := range items {
		c := pick(it, "name", "image", "imagePullPolicy", "resources", "securityContext", "ports")
		m, _ := it.(map[string]any)
		if env := redactEnv(m["env"]); env != nil {
			c["env"] = env
		}
		if args := redactArgs(m["args"]); args != nil {
			c["args"] = args
		}
		if cmd := redactArgs(m["command"]); cmd != nil {
			c["command"] = cmd
		}
		out = append(out, c)
	}
	return out
}

// podSpec trims a pod spec (pods and workload templates).
func podSpec(spec any) map[string]any {
	out := pick(spec, "nodeName", "serviceAccountName", "hostNetwork", "hostPID", "hostIPC",
		"securityContext", "priorityClassName", "runtimeClassName", "tolerations", "nodeSelector")
	m, _ := spec.(map[string]any)
	if c := containers(m["containers"]); c != nil {
		out["containers"] = c
	}
	if c := containers(m["initContainers"]); c != nil {
		out["initContainers"] = c
	}
	return out
}

func normalizePod(obj map[string]any) map[string]any {
	status := pick(get(obj, "status"), "phase", "qosClass", "podIP", "hostIP", "startTime")
	if cs, ok := get(obj, "status", "containerStatuses").([]any); ok {
		var out []any
		for _, c := range cs {
			s := pick(c, "name", "image", "imageID", "ready", "started", "restartCount")
			cm, _ := c.(map[string]any)
			if st, ok := get(cm, "state").(map[string]any); ok {
				for state, detail := range st { // running | waiting | terminated, with its reason
					s["state"] = state
					if r := pick(detail, "reason"); len(r) > 0 {
						s["reason"] = r["reason"]
					}
				}
			}
			out = append(out, s)
		}
		status["containerStatuses"] = out
	}
	if conds := conditions(get(obj, "status", "conditions")); conds != nil {
		status["conditions"] = conds
	}
	return map[string]any{"spec": podSpec(get(obj, "spec")), "status": status}
}

// conditions keeps each condition's type, status and reason (not the
// ever-changing timestamps and messages).
func conditions(list any) []any {
	items, ok := list.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(items))
	for _, c := range items {
		out = append(out, pick(c, "type", "status", "reason"))
	}
	return out
}

func normalizeWorkload(obj map[string]any) map[string]any {
	spec := pick(get(obj, "spec"), "replicas", "selector", "strategy", "updateStrategy", "serviceName", "minReadySeconds")
	spec["template"] = map[string]any{
		"metadata": pick(get(obj, "spec", "template", "metadata"), "labels"),
		"spec":     podSpec(get(obj, "spec", "template", "spec")),
	}
	status := pick(get(obj, "status"), "replicas", "readyReplicas", "updatedReplicas", "availableReplicas",
		"observedGeneration", "desiredNumberScheduled", "numberReady", "numberAvailable", "updatedNumberScheduled", "currentRevision", "updateRevision")
	if conds := conditions(get(obj, "status", "conditions")); conds != nil {
		status["conditions"] = conds
	}
	return map[string]any{"spec": spec, "status": status}
}

func normalizeNode(obj map[string]any) map[string]any {
	status := pick(get(obj, "status"), "nodeInfo", "capacity", "allocatable")
	if conds := conditions(get(obj, "status", "conditions")); conds != nil {
		status["conditions"] = conds
	}
	return map[string]any{"spec": pick(get(obj, "spec"), "unschedulable", "taints", "podCIDR"), "status": status}
}

// ConfigMapAllowlist names the ConfigMaps whose data is reported (namespace/
// name): CNI configuration. Any other ConfigMap is reported as metadata only,
// since ConfigMaps often hold configuration that shouldn't leave the cluster.
var ConfigMapAllowlist = map[string]bool{
	"kube-system/cilium-config":     true,
	"kube-system/calico-config":     true,
	"kube-system/canal-config":      true,
	"kube-system/kube-flannel-cfg":  true,
	"kube-flannel/kube-flannel-cfg": true,
}

func normalizeConfigMap(obj map[string]any) map[string]any {
	ns, _ := get(obj, "metadata", "namespace").(string)
	name, _ := get(obj, "metadata", "name").(string)
	if !ConfigMapAllowlist[ns+"/"+name] {
		return map[string]any{}
	}
	return map[string]any{"data": get(obj, "data")}
}

func normalizeSpecStatus(specFields, statusFields []string) func(map[string]any) map[string]any {
	return func(obj map[string]any) map[string]any {
		out := map[string]any{}
		if s := pick(get(obj, "spec"), specFields...); len(s) > 0 {
			out["spec"] = s
		}
		if s := pick(get(obj, "status"), statusFields...); len(s) > 0 {
			out["status"] = s
		}
		return out
	}
}

func normalizeStorageClass(obj map[string]any) map[string]any {
	out := pick(obj, "provisioner", "reclaimPolicy", "volumeBindingMode", "allowVolumeExpansion")
	if p, ok := obj["parameters"]; ok {
		out["parameters"] = redactSecretishKeys(p) // some provisioners take literal credentials here
	}
	return out
}

func normalizeCRD(obj map[string]any) map[string]any {
	spec := pick(get(obj, "spec"), "group", "scope")
	spec["kind"] = get(obj, "spec", "names", "kind")
	if vs, ok := get(obj, "spec", "versions").([]any); ok {
		var out []any
		for _, v := range vs {
			out = append(out, pick(v, "name", "served", "storage"))
		}
		spec["versions"] = out
	}
	return map[string]any{"spec": spec}
}

// DefaultKinds is the default watch list (PLAN §3.1): every layer the
// cluster agent reports. Kinds whose API isn't installed (Longhorn, OLM,
// helm-controller) are skipped by the watcher.
func DefaultKinds() []Kind {
	k8s, cni, ops, wl := agentv1.Layer_LAYER_KUBERNETES, agentv1.Layer_LAYER_CNI_CSI, agentv1.Layer_LAYER_OPERATORS, agentv1.Layer_LAYER_WORKLOADS
	return []Kind{
		{Version: "v1", Resource: "nodes", Kind: "Node", Layer: k8s, Normalize: normalizeNode},
		{Version: "v1", Resource: "namespaces", Kind: "Namespace", Layer: k8s},
		{Version: "v1", Resource: "configmaps", Kind: "ConfigMap", Layer: cni, Normalize: normalizeConfigMap},
		{
			Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses", Kind: "StorageClass", Layer: cni,
			Normalize: normalizeStorageClass,
		},
		{
			Group: "storage.k8s.io", Version: "v1", Resource: "csidrivers", Kind: "CSIDriver", Layer: cni,
			Normalize: normalizeSpecStatus([]string{"attachRequired", "podInfoOnMount", "volumeLifecycleModes", "storageCapacity", "fsGroupPolicy"}, nil),
		},
		{
			Group: "longhorn.io", Version: "v1beta2", Resource: "volumes", Kind: "Volume", Layer: cni,
			Normalize: normalizeSpecStatus([]string{"size", "numberOfReplicas", "frontend", "dataLocality", "accessMode"}, []string{"state", "robustness", "currentNodeID"}),
		},
		{
			Group: "longhorn.io", Version: "v1beta2", Resource: "replicas", Kind: "Replica", Layer: cni,
			Normalize: normalizeSpecStatus([]string{"volumeName", "nodeID", "diskID"}, []string{"currentState"}),
		},
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions", Kind: "CustomResourceDefinition", Layer: ops, Normalize: normalizeCRD},
		{
			Group: "helm.cattle.io", Version: "v1", Resource: "helmcharts", Kind: "HelmChart", Layer: ops,
			// valuesContent is not reported: chart values often carry credentials.
			Normalize: normalizeSpecStatus([]string{"chart", "version", "repo", "targetNamespace", "bootstrap"}, []string{"jobName"}),
		},
		{
			Group: "operators.coreos.com", Version: "v1alpha1", Resource: "subscriptions", Kind: "Subscription", Layer: ops,
			Normalize: normalizeSpecStatus([]string{"channel", "name", "source", "sourceNamespace", "startingCSV", "installPlanApproval"}, []string{"currentCSV", "installedCSV", "state"}),
		},
		{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Layer: wl, Normalize: normalizeWorkload},
		{Group: "apps", Version: "v1", Resource: "statefulsets", Kind: "StatefulSet", Layer: wl, Normalize: normalizeWorkload},
		{Group: "apps", Version: "v1", Resource: "daemonsets", Kind: "DaemonSet", Layer: wl, Normalize: normalizeWorkload},
		{Version: "v1", Resource: "pods", Kind: "Pod", Layer: wl, Normalize: normalizePod},
	}
}

// ErrUnknownKind means a watch-list setting names a kind that isn't watched.
var ErrUnknownKind = errors.New("unknown kind")

// SelectKinds returns kinds without those named in exclude (kind names, such
// as ConfigMap or Pod; case-insensitive).
func SelectKinds(kinds []Kind, exclude []string) ([]Kind, error) {
	drop := map[string]bool{}
	for _, name := range exclude {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		found := false
		for _, k := range kinds {
			if strings.EqualFold(k.Kind, name) {
				drop[k.Kind], found = true, true
			}
		}
		if !found {
			return nil, fmt.Errorf("%w %q in the watch exclude list", ErrUnknownKind, name)
		}
	}
	out := make([]Kind, 0, len(kinds))
	for _, k := range kinds {
		if !drop[k.Kind] {
			out = append(out, k)
		}
	}
	return out, nil
}
