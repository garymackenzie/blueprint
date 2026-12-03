package invariants

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Workload rules read the Pods the cluster agent reports (ADR-0011): their
// trimmed spec keeps hostNetwork/PID/IPC and each container's name, image,
// resources and securityContext.

// exceptParams is the exception every pod rule takes.
type exceptParams struct {
	ExceptNamespaces []string `json:"exceptNamespaces"`
}

type container struct {
	Name            string `json:"name"`
	Image           string `json:"image"`
	SecurityContext struct {
		Privileged *bool `json:"privileged"`
	} `json:"securityContext"`
	Resources struct {
		Limits map[string]json.RawMessage `json:"limits"`
	} `json:"resources"`
}

type podBody struct {
	Spec struct {
		HostNetwork    bool        `json:"hostNetwork"`
		HostPID        bool        `json:"hostPID"`
		HostIPC        bool        `json:"hostIPC"`
		Containers     []container `json:"containers"`
		InitContainers []container `json:"initContainers"`
	} `json:"spec"`
}

// podEvidence starts evidence about obj.
func podEvidence(obj Object, path, actual, expected string) Evidence {
	return Evidence{Agent: obj.Agent, Kind: obj.Kind, Namespace: obj.Namespace, Name: obj.Name, Path: path, Actual: actual, Expected: expected}
}

// eachPod calls check for every Pod of the target's synced cluster agents
// outside except. With no Pods at all the outcome is unknown: until the
// agent reports which kinds it watches, "no Pods" and "Pods not watched"
// look the same (ADR-0025).
func eachPod(v View, except []string, check func(obj Object, p *podBody, o *Outcome)) Outcome {
	o := Outcome{Empty: "no Pods reported"}
	pods := objectsByAgent(v, "v1", "Pod")
	var p podBody // one for every Pod: check gets its address, so it lives on the heap
	for _, a := range syncedAgents(v, ModeCluster, &o) {
		for _, obj := range pods[a.ID] {
			if slices.Contains(except, obj.Namespace) {
				o.Except()
				continue
			}
			var ok bool
			if p, ok = decodePod(obj, &o); !ok {
				continue
			}
			o.Check()
			check(obj, &p, &o)
		}
	}
	return o
}

// eachContainer calls fn for every container and init container, with
// the list it is in ("containers" or "initContainers").
func eachContainer(p *podBody, fn func(list string, c container)) {
	for _, c := range p.Spec.Containers {
		fn("containers", c)
	}
	for _, c := range p.Spec.InitContainers {
		fn("initContainers", c)
	}
}

func containerPath(list, name, field string) string {
	return fmt.Sprintf("spec.%s[%s].%s", list, name, field)
}

func noPrivilegedPods() Rule {
	return builtin[exceptParams]{
		info: Info{ID: "no-privileged-pods", Description: "No container or init container runs privileged.", Layer: desired.LayerWorkloads, Mode: ModeCluster, Severity: SeverityCritical},
		eval: func(v View, p exceptParams) Outcome {
			return eachPod(v, p.ExceptNamespaces, func(obj Object, pod *podBody, o *Outcome) {
				eachContainer(pod, func(list string, c container) {
					if priv := c.SecurityContext.Privileged; priv != nil && *priv {
						o.Fail(podEvidence(obj, containerPath(list, c.Name, "securityContext.privileged"), "true", "false"))
					}
				})
			})
		},
	}
}

func noHostNamespaces() Rule {
	return builtin[exceptParams]{
		info: Info{ID: "no-host-namespaces", Description: "No pod uses the host's network, PID or IPC namespace.", Layer: desired.LayerWorkloads, Mode: ModeCluster, Severity: SeverityHigh},
		eval: func(v View, p exceptParams) Outcome {
			return eachPod(v, p.ExceptNamespaces, func(obj Object, pod *podBody, o *Outcome) {
				for field, on := range map[string]bool{"hostNetwork": pod.Spec.HostNetwork, "hostPID": pod.Spec.HostPID, "hostIPC": pod.Spec.HostIPC} {
					if on {
						o.Fail(podEvidence(obj, "spec."+field, "true", "false"))
					}
				}
			})
		},
	}
}

type registryParams struct {
	Registries       []string `json:"registries"`
	ExceptNamespaces []string `json:"exceptNamespaces"`
}

func imagesFromAllowedRegistries() Rule {
	return builtin[registryParams]{
		info: Info{ID: "images-from-allowed-registries", Description: "Every container image comes from an allowed registry.", Layer: desired.LayerWorkloads, Mode: ModeCluster, Severity: SeverityHigh},
		required: func(p registryParams) error {
			if len(p.Registries) == 0 {
				return errors.New("registries: want at least one registry")
			}
			for _, r := range p.Registries {
				if strings.Trim(r, "/") == "" {
					return fmt.Errorf("registries: %q is not a registry", r)
				}
			}
			return nil
		},
		eval: func(v View, p registryParams) Outcome {
			allowed := make([]string, len(p.Registries))
			for i, r := range p.Registries {
				allowed[i] = strings.TrimSuffix(r, "/")
			}
			expected := "from " + strings.Join(allowed, ", ")
			return eachPod(v, p.ExceptNamespaces, func(obj Object, pod *podBody, o *Outcome) {
				eachContainer(pod, func(list string, c container) {
					image := normalizeImage(c.Image)
					ok := c.Image != "" && slices.ContainsFunc(allowed, func(r string) bool { return strings.HasPrefix(image, r+"/") })
					if !ok {
						o.Fail(podEvidence(obj, containerPath(list, c.Name, "image"), c.Image, expected))
					}
				})
			})
		},
	}
}

// normalizeImage spells out an image reference's registry the way the
// container runtime resolves it: a first component without a dot or a
// port, other than localhost, is a Docker Hub repository, and a single
// component is in its library.
func normalizeImage(image string) string {
	first, rest, found := strings.Cut(image, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return image
	}
	if !found {
		return "docker.io/library/" + image
	}
	return "docker.io/" + first + "/" + rest
}

func containersHaveLimits() Rule {
	return builtin[exceptParams]{
		info: Info{ID: "containers-have-limits", Description: "Every container sets CPU and memory limits (init containers are not checked).", Layer: desired.LayerWorkloads, Mode: ModeCluster, Severity: SeverityLow},
		eval: func(v View, p exceptParams) Outcome {
			return eachPod(v, p.ExceptNamespaces, func(obj Object, pod *podBody, o *Outcome) {
				for _, c := range pod.Spec.Containers {
					for _, res := range []string{"cpu", "memory"} {
						if _, ok := c.Resources.Limits[res]; !ok {
							o.Fail(podEvidence(obj, containerPath("containers", c.Name, "resources.limits."+res), "", "set"))
						}
					}
				}
			})
		},
	}
}
