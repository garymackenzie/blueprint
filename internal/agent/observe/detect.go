package observe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// SummaryAPIVersion is the apiVersion of the summaries the agent derives
// (they are not Kubernetes objects).
const SummaryAPIVersion = "observe.blueprint.dev/v1alpha1"

// cniDaemonSets maps the DaemonSet names of common CNIs to the CNI type and
// the container whose image carries its version.
var cniDaemonSets = map[string]struct{ cni, container string }{
	"cilium":          {"cilium", "cilium-agent"},
	"calico-node":     {"calico", "calico-node"},
	"canal":           {"canal", "calico-node"},
	"rke2-canal":      {"canal", "calico-node"},
	"kube-flannel-ds": {"flannel", "kube-flannel"},
	"kube-router":     {"kube-router", "kube-router"},
	"antrea-agent":    {"antrea", "antrea-agent"},
	"weave-net":       {"weave", "weave"},
}

// Summarizer sits in front of a State and adds summaries derived from what
// is reported, so the hub needn't re-derive them:
//
//   - CNI/<type>: the CNI, its version (image tag), image and health, from its
//     DaemonSet; or flannel embedded in k3s, from node annotations;
//   - Cluster/cluster: the Kubernetes versions and distribution, and node
//     readiness.
//
// It does no I/O: everything comes from reported Nodes and DaemonSets.
type Summarizer struct {
	State *State

	mu    sync.Mutex
	nodes map[string]nodeFacts // by name
	cnis  map[string]string    // DaemonSet namespace/name -> CNI type it reported
}

type nodeFacts struct {
	kubelet        string
	ready, flannel bool
	flannelBackend string
}

// Upsert implements the watcher's Sink.
func (s *Summarizer) Upsert(r *agentv1.Resource) bool {
	changed := s.State.Upsert(r)
	if changed {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.GetKey().GetKind() {
		case "Node":
			s.node(r)
		case "DaemonSet":
			s.daemonSet(r)
		}
	}
	return changed
}

// Delete implements the watcher's Sink.
func (s *Summarizer) Delete(k *agentv1.ResourceKey) bool {
	changed := s.State.Delete(k)
	if changed {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch k.GetKind() {
		case "Node":
			delete(s.nodes, k.GetName())
			s.summarizeNodes()
		case "DaemonSet":
			id := k.GetNamespace() + "/" + k.GetName()
			if cni, ok := s.cnis[id]; ok {
				delete(s.cnis, id)
				s.State.Delete(summaryKey(agentv1.Layer_LAYER_CNI_CSI, "CNI", cni))
				s.summarizeNodes() // embedded flannel may still be there
			}
		}
	}
	return changed
}

func (s *Summarizer) node(r *agentv1.Resource) {
	var n struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Status struct {
			NodeInfo struct {
				KubeletVersion string `json:"kubeletVersion"`
			} `json:"nodeInfo"`
			Conditions []struct{ Type, Status string } `json:"conditions"`
		} `json:"status"`
	}
	if json.Unmarshal(r.GetJson(), &n) != nil {
		return
	}
	f := nodeFacts{kubelet: n.Status.NodeInfo.KubeletVersion}
	for _, c := range n.Status.Conditions {
		if c.Type == "Ready" {
			f.ready = c.Status == "True"
		}
	}
	f.flannelBackend, f.flannel = n.Metadata.Annotations["flannel.alpha.coreos.com/backend-type"]
	if s.nodes == nil {
		s.nodes = map[string]nodeFacts{}
	}
	s.nodes[r.GetKey().GetName()] = f
	s.summarizeNodes()
}

// distribution names the Kubernetes distribution from a kubelet version
// (v1.31.4+k3s1, v1.31.4+rke2r1).
func distribution(kubelet string) string {
	switch {
	case strings.Contains(kubelet, "+k3s"):
		return "k3s"
	case strings.Contains(kubelet, "+rke2"):
		return "rke2"
	case kubelet == "":
		return ""
	default:
		return "kubernetes"
	}
}

func (s *Summarizer) summarizeNodes() {
	versions := map[string]bool{}
	dists := map[string]bool{}
	ready, flannel, flannelReady := 0, 0, 0
	backends := map[string]bool{}
	for _, f := range s.nodes {
		if f.kubelet != "" {
			versions[f.kubelet] = true
			dists[distribution(f.kubelet)] = true
		}
		if f.ready {
			ready++
		}
		if f.flannel {
			flannel++
			backends[f.flannelBackend] = true
			if f.ready {
				flannelReady++
			}
		}
	}
	s.upsertSummary(agentv1.Layer_LAYER_KUBERNETES, "Cluster", "cluster", map[string]any{
		"kubeletVersions": keys(versions), "distributions": keys(dists),
		"nodes": len(s.nodes), "readyNodes": ready,
	})
	// k3s runs flannel inside its own binary: no DaemonSet, only node
	// annotations. A flannel DaemonSet, if any, reports it instead.
	embedded := summaryKey(agentv1.Layer_LAYER_CNI_CSI, "CNI", "flannel")
	switch {
	case s.reportsCNI("flannel"):
	case flannel > 0 && (dists["k3s"] || dists["rke2"]):
		s.upsertSummary(agentv1.Layer_LAYER_CNI_CSI, "CNI", "flannel", map[string]any{
			"type": "flannel", "source": "embedded", "version": strings.Join(keys(versions), ","),
			"backends": keys(backends), "desired": flannel, "ready": flannelReady, "healthy": flannelReady == flannel,
		})
	default:
		s.State.Delete(embedded)
	}
}

func (s *Summarizer) reportsCNI(cni string) bool {
	for _, c := range s.cnis {
		if c == cni {
			return true
		}
	}
	return false
}

func (s *Summarizer) daemonSet(r *agentv1.Resource) {
	k := r.GetKey()
	known, ok := cniDaemonSets[k.GetName()]
	if !ok {
		return
	}
	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string } `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
		Status struct {
			Desired int `json:"desiredNumberScheduled"`
			Ready   int `json:"numberReady"`
		} `json:"status"`
	}
	if json.Unmarshal(r.GetJson(), &ds) != nil {
		return
	}
	image := ""
	for _, c := range ds.Spec.Template.Spec.Containers {
		if c.Name == known.container || image == "" {
			image = c.Image
		}
	}
	if s.cnis == nil {
		s.cnis = map[string]string{}
	}
	s.cnis[k.GetNamespace()+"/"+k.GetName()] = known.cni
	s.upsertSummary(agentv1.Layer_LAYER_CNI_CSI, "CNI", known.cni, map[string]any{
		"type": known.cni, "source": "daemonset/" + k.GetNamespace() + "/" + k.GetName(),
		"image": image, "version": imageTag(image),
		"desired": ds.Status.Desired, "ready": ds.Status.Ready, "healthy": ds.Status.Desired > 0 && ds.Status.Ready == ds.Status.Desired,
	})
}

// imageTag is an image reference's tag ("" if none, or only a digest).
func imageTag(image string) string {
	ref, _, _ := strings.Cut(image, "@")
	slash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > slash {
		return ref[i+1:]
	}
	return ""
}

func summaryKey(layer agentv1.Layer, kind, name string) *agentv1.ResourceKey {
	return &agentv1.ResourceKey{Layer: layer, ApiVersion: SummaryAPIVersion, Kind: kind, Name: name}
}

func (s *Summarizer) upsertSummary(layer agentv1.Layer, kind, name string, body map[string]any) {
	body["metadata"] = map[string]any{"name": name}
	raw, err := json.Marshal(body)
	if err != nil {
		return // plain strings, numbers and booleans: cannot fail
	}
	sum := sha256.Sum256(raw)
	s.State.Upsert(&agentv1.Resource{Key: summaryKey(layer, kind, name), ResourceVersion: hex.EncodeToString(sum[:12]), Json: raw})
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
