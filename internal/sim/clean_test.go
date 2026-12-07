package sim

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// demoDrift counts a fleet's built-in demo drift: nodes on the previous
// BIOS, with Secure Boot off, and behind on packages.
func demoDrift(t *testing.T, f *Fleet) (oldBIOS, sbOff, behind int) {
	t.Helper()
	for _, s := range f.Sites {
		for i, a := range s.Agents() {
			if a.Mode() != agentv1.AgentMode_AGENT_MODE_NODE {
				continue
			}
			if r := a.find("BIOSSettings", "", "bios"); r != nil {
				var bios struct {
					BIOSVersion string `json:"biosVersion"`
					SecureBoot  struct {
						Enabled bool `json:"enabled"`
					} `json:"secureBoot"`
				}
				if err := json.Unmarshal(r.GetJson(), &bios); err != nil {
					t.Fatal(err)
				}
				if bios.BIOSVersion != s.Profile.Hardware.Firmware[0].Version {
					oldBIOS++
				}
				if !bios.SecureBoot.Enabled {
					sbOff++
				}
			}
			inv, _ := nodeInventory(s, i-1)
			if !cmp.Equal(inv.Packages, packages(s.Profile, inv.Kernel.Arch, i == 1, false)) {
				behind++
			}
		}
	}
	return oldBIOS, sbOff, behind
}

// A clean fleet has none of the demo drift, and the same sites as the demo.
func TestCleanFleet(t *testing.T) {
	t.Parallel()
	demo, clean := NewFleet("dev", 200, 3), NewFleetWith("dev", 200, 3, FleetOptions{Clean: true})
	if o, s, b := demoDrift(t, demo); o == 0 || s == 0 || b == 0 {
		t.Fatalf("the demo lost its drift: %d old BIOS, %d Secure Boot off, %d behind", o, s, b)
	}
	if o, s, b := demoDrift(t, clean); o+s+b != 0 {
		t.Fatalf("clean fleet: %d old BIOS, %d Secure Boot off, %d behind", o, s, b)
	}
	for i, s := range clean.Sites {
		d := demo.Sites[i]
		if s.Name != d.Name || s.Profile.Hardware.Model != d.Profile.Hardware.Model || s.Profile.Nodes != d.Profile.Nodes || s.Place != d.Place {
			t.Fatalf("%s: Clean changed the site: %+v vs %+v", s.Name, s.Profile, d.Profile)
		}
	}
}

func TestSiteLabels(t *testing.T) {
	t.Parallel()
	for _, s := range NewFleet("dev", 20, 5).Sites {
		l := s.Labels()
		if l["source"] != "sim" || l["nodes"] != strconv.Itoa(len(s.NodeNames)) || l["k8s"] != s.Profile.K8s {
			t.Fatalf("%s: labels %v", s.Name, l)
		}
	}
}

// The cluster agent reports what the dev fleet's desired state describes:
// the same image digests on every site, and pods owned by ReplicaSets.
func TestClusterObjects(t *testing.T) {
	t.Parallel()
	images := map[string]string{}
	for _, s := range NewFleet("dev", 10, 9).Sites {
		c := s.Agents()[0]
		for _, k := range [][3]string{
			{"Namespace", "", "retail"},
			{"ConfigMap", "kube-system", "cilium-config"},
			{"DaemonSet", "longhorn-system", "longhorn-manager"},
			{"CSIDriver", "", "driver.longhorn.io"},
			{"HelmChart", "kube-system", "cert-manager"},
			{"Volume", "longhorn-system", "pvc-inventory-data"},
		} {
			if c.find(k[0], k[1], k[2]) == nil {
				t.Fatalf("%s: no %v", s.Name, k)
			}
		}
		var dep struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct{ Image string } `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(c.find("Deployment", "retail", "pos").GetJson(), &dep); err != nil {
			t.Fatal(err)
		}
		img := dep.Spec.Template.Spec.Containers[0].Image
		if prev, ok := images["pos"]; ok && prev != img {
			t.Fatalf("%s: pos image %s, another site %s", s.Name, img, prev)
		}
		images["pos"] = img
		var pod struct {
			Metadata struct {
				OwnerReferences []struct{ Kind, Name string } `json:"ownerReferences"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(c.find("Pod", "retail", "pos-0").GetJson(), &pod); err != nil {
			t.Fatal(err)
		}
		if len(pod.Metadata.OwnerReferences) != 1 || pod.Metadata.OwnerReferences[0].Kind != "ReplicaSet" {
			t.Fatalf("%s: pod owners %+v", s.Name, pod.Metadata.OwnerReferences)
		}
	}
}

// find returns the agent's resource of kind, namespace and name, or nil.
func (a *Agent) find(kind, ns, name string) *agentv1.Resource {
	a.mu.Lock()
	defer a.mu.Unlock()
	var found *agentv1.Resource
	a.each(func(_ string, r *agentv1.Resource) {
		if k := r.GetKey(); k.GetKind() == kind && k.GetNamespace() == ns && k.GetName() == name {
			found = r
		}
	})
	return found
}
