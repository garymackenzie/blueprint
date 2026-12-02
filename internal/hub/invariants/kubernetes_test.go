package invariants

import (
	"encoding/json"
	"testing"
)

func k8sNode(name, kubelet string) Object {
	return Object{
		Agent: clusterAgent, APIVersion: "v1", Kind: "Node", Name: name,
		Body: json.RawMessage(`{"metadata":{"name":"` + name + `"},"status":{"nodeInfo":{"kubeletVersion":"` + kubelet + `","kernelVersion":"6.4.0"}}}`),
	}
}

func namespace(name, enforce string) Object {
	labels := `{"kubernetes.io/metadata.name":"` + name + `"}`
	if enforce != "" {
		labels = `{"pod-security.kubernetes.io/enforce":"` + enforce + `"}`
	}
	return Object{
		Agent: clusterAgent, APIVersion: "v1", Kind: "Namespace", Name: name,
		Body: json.RawMessage(`{"metadata":{"name":"` + name + `","labels":` + labels + `}}`),
	}
}

// commonClusterCases are the unknown cases every cluster-agent rule shares.
func commonClusterCases(empty string, params map[string]any) []ruleCase {
	return []ruleCase{
		{"no cluster agent", params, nodesSynced, nil, Result{Status: StatusUnknown, Reason: empty}},
		{
			"cluster agent without a snapshot", params,
			[]Agent{{ID: clusterAgent, Mode: ModeCluster}},
			nil,
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: clusterAgent, Note: "no complete report from this agent yet"}}},
		},
		{"nothing reported", params, clusterSynced, nil, Result{Status: StatusUnknown, Reason: empty}},
	}
}

func TestKubernetesVersionSkew(t *testing.T) {
	t.Parallel()
	nodeEv := func(name, actual, expected string) Evidence {
		return Evidence{Agent: clusterAgent, Kind: "Node", Name: name, Path: "status.nodeInfo.kubeletVersion", Actual: actual, Expected: expected}
	}
	runRuleCases(t, "kubernetes-version-skew", append(commonClusterCases("no Nodes reported", nil),
		ruleCase{"pass", nil, clusterSynced, []Object{k8sNode("a", "v1.33.4+k3s1"), k8sNode("b", "v1.34.1+k3s1")}, Result{Status: StatusPass, Checked: 2}},
		ruleCase{
			"skew beyond the default of one minor", nil, clusterSynced,
			[]Object{k8sNode("a", "v1.32.9+k3s1"), k8sNode("b", "v1.34.1+k3s1"), k8sNode("c", "v1.33.0+k3s1")},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 3, Evidence: []Evidence{nodeEv("a", "v1.32.9+k3s1", "within 1 minor version of v1.34")}},
		},
		ruleCase{
			"zero skew and a minimum",
			map[string]any{"maxMinorSkew": 0, "minVersion": "v1.33.5"},
			clusterSynced,
			[]Object{k8sNode("a", "v1.33.4+rke2r1"), k8sNode("b", "v1.34.1+rke2r1")},
			Result{Status: StatusFail, Reason: "2 failing", Checked: 2, Evidence: []Evidence{
				nodeEv("a", "v1.33.4+rke2r1", ">= v1.33.5"),
				nodeEv("a", "v1.33.4+rke2r1", "within 0 minor versions of v1.34"),
			}},
		},
		ruleCase{
			"another major version", nil, clusterSynced,
			[]Object{k8sNode("a", "v1.34.0"), k8sNode("b", "v2.0.0")},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 2, Evidence: []Evidence{nodeEv("a", "v1.34.0", "within 1 minor version of v2.0")}},
		},
		ruleCase{
			"unreadable version", nil, clusterSynced,
			[]Object{k8sNode("a", "v1.34.0"), k8sNode("b", "latest")},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Checked: 1, Evidence: []Evidence{{Agent: clusterAgent, Kind: "Node", Name: "b", Note: `kubelet version "latest" not understood`}}},
		},
		ruleCase{"negative skew", map[string]any{"maxMinorSkew": -1}, clusterSynced, nil, Result{Status: StatusUnknown, Reason: "invalid params: maxMinorSkew: want 0 or more"}},
	))
}

func TestNamespacesPodSecurity(t *testing.T) {
	t.Parallel()
	params := map[string]any{"exceptNamespaces": []any{"kube-system"}}
	nsEv := func(name, actual, expected string) Evidence {
		return Evidence{Agent: clusterAgent, Kind: "Namespace", Name: name, Path: "metadata.labels[pod-security.kubernetes.io/enforce]", Actual: actual, Expected: expected}
	}
	runRuleCases(t, "namespaces-pod-security", append(commonClusterCases("no Namespaces reported", params),
		ruleCase{
			"pass", params, clusterSynced,
			[]Object{namespace("pos", "baseline"), namespace("pay", "restricted"), namespace("kube-system", "")},
			Result{Status: StatusPass, Checked: 2, Excepted: 1},
		},
		ruleCase{
			"fail", params, clusterSynced,
			[]Object{namespace("pos", ""), namespace("dev", "privileged"), namespace("odd", "strict")},
			Result{Status: StatusFail, Reason: "3 failing", Checked: 3, Evidence: []Evidence{
				nsEv("dev", "privileged", "baseline or stricter"),
				nsEv("odd", "strict", "baseline or stricter"),
				nsEv("pos", "", "baseline or stricter"),
			}},
		},
		ruleCase{
			"restricted",
			map[string]any{"level": "restricted"},
			clusterSynced,
			[]Object{namespace("pos", "baseline")},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{nsEv("pos", "baseline", "restricted")}},
		},
		ruleCase{
			"unknown level",
			map[string]any{"level": "strict"},
			clusterSynced, nil,
			Result{Status: StatusUnknown, Reason: "invalid params: level: want privileged, baseline or restricted"},
		},
	))
}
