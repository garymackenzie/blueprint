package invariants

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/vercmp"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Kubernetes rules read the Nodes and Namespaces the cluster agent
// reports (ADR-0011).

// eachClusterObject calls check for every object of one kind from the
// target's synced cluster agents. Nothing reported is unknown.
func eachClusterObject(v View, kind string, check func(obj Object, o *Outcome)) Outcome {
	o := Outcome{Empty: "no " + kind + "s reported"}
	objs := objectsByAgent(v, "v1", kind)
	for _, a := range syncedAgents(v, ModeCluster, &o) {
		for _, obj := range objs[a.ID] {
			check(obj, &o)
		}
	}
	return o
}

type skewParams struct {
	MaxMinorSkew *int   `json:"maxMinorSkew"`
	MinVersion   string `json:"minVersion"`
}

// kubelet is one Node's kubelet version, parsed.
type kubelet struct {
	obj          Object
	version      string
	major, minor int
}

// parseMinor reads the major and minor of "v1.33.4+k3s1".
func parseMinor(v string) (major, minor int, ok bool) {
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return major, minor, err1 == nil && err2 == nil
}

func kubernetesVersionSkew() Rule {
	type nodeBody struct {
		Status struct {
			NodeInfo struct {
				KubeletVersion string `json:"kubeletVersion"`
			} `json:"nodeInfo"`
		} `json:"status"`
	}
	return builtin[skewParams]{
		info: Info{ID: "kubernetes-version-skew", Description: "Kubelet minor versions differ by at most maxMinorSkew (default 1), and are at least minVersion if set.", Layer: desired.LayerKubernetes, Mode: ModeCluster, Severity: SeverityHigh},
		required: func(p skewParams) error {
			if p.MaxMinorSkew != nil && *p.MaxMinorSkew < 0 {
				return errors.New("maxMinorSkew: want 0 or more")
			}
			return nil
		},
		eval: func(v View, p skewParams) Outcome {
			var nodes []kubelet
			o := eachClusterObject(v, "Node", func(obj Object, o *Outcome) {
				n, ok := decode[nodeBody](obj, o)
				if !ok {
					return
				}
				kv := n.Status.NodeInfo.KubeletVersion
				major, minor, ok := parseMinor(kv)
				if !ok {
					o.Unknown(noteOn(obj, fmt.Sprintf("kubelet version %q not understood", kv)))
					return
				}
				o.Check()
				nodes = append(nodes, kubelet{obj: obj, version: kv, major: major, minor: minor})
			})
			checkSkew(nodes, p, &o)
			return o
		},
	}
}

// checkSkew fails the kubelets below minVersion or too far behind the
// newest.
func checkSkew(nodes []kubelet, p skewParams, o *Outcome) {
	skew := 1
	if p.MaxMinorSkew != nil {
		skew = *p.MaxMinorSkew
	}
	var newest kubelet
	for _, n := range nodes {
		if n.major > newest.major || n.major == newest.major && n.minor > newest.minor {
			newest = n
		}
	}
	unit := "minor versions"
	if skew == 1 {
		unit = "minor version"
	}
	within := fmt.Sprintf("within %d %s of v%d.%d", skew, unit, newest.major, newest.minor)
	for _, n := range nodes {
		const path = "status.nodeInfo.kubeletVersion"
		if p.MinVersion != "" && vercmp.RPM(n.version, p.MinVersion) < 0 {
			o.Fail(nodeEvidence(n.obj, path, n.version, ">= "+p.MinVersion))
		}
		if n.major != newest.major || newest.minor-n.minor > skew {
			o.Fail(nodeEvidence(n.obj, path, n.version, within))
		}
	}
}

// podSecurityLevels are the Pod Security Standards, least strict first.
var podSecurityLevels = []string{"privileged", "baseline", "restricted"}

type podSecurityParams struct {
	Level            string   `json:"level"`
	ExceptNamespaces []string `json:"exceptNamespaces"`
}

func namespacesPodSecurity() Rule {
	const label = "pod-security.kubernetes.io/enforce"
	type namespaceBody struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	return builtin[podSecurityParams]{
		info: Info{ID: "namespaces-pod-security", Description: "Every namespace enforces a Pod Security level at least as strict as level (default baseline).", Layer: desired.LayerKubernetes, Mode: ModeCluster, Severity: SeverityMedium},
		required: func(p podSecurityParams) error {
			if p.Level != "" && !slices.Contains(podSecurityLevels, p.Level) {
				return errors.New("level: want privileged, baseline or restricted")
			}
			return nil
		},
		eval: func(v View, p podSecurityParams) Outcome {
			level := p.Level
			if level == "" {
				level = "baseline"
			}
			want := slices.Index(podSecurityLevels, level)
			expected := level
			if want < len(podSecurityLevels)-1 {
				expected += " or stricter"
			}
			return eachClusterObject(v, "Namespace", func(obj Object, o *Outcome) {
				if slices.Contains(p.ExceptNamespaces, obj.Name) {
					o.Except()
					return
				}
				ns, ok := decode[namespaceBody](obj, o)
				if !ok {
					return
				}
				o.Check()
				got := ns.Metadata.Labels[label]
				if slices.Index(podSecurityLevels, got) < want { // unset or unknown is -1
					o.Fail(nodeEvidence(obj, "metadata.labels["+label+"]", got, expected))
				}
			})
		},
	}
}
