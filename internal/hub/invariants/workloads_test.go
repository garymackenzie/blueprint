package invariants

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// podObj is a reported Pod with the given spec.
func podObj(ns, name, spec string) Object {
	return Object{
		Agent: clusterAgent, APIVersion: "v1", Kind: "Pod", Namespace: ns, Name: name,
		Body: json.RawMessage(`{"metadata":{"name":"` + name + `","namespace":"` + ns + `"},"spec":` + spec + `}`),
	}
}

var clusterSynced = []Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true}}

// ruleCase is one table case for a rule: the params, what is observed and
// the expected result (rule, layer and default severity are filled in).
type ruleCase struct {
	name    string
	params  map[string]any
	agents  []Agent
	objects []Object
	want    Result
}

// runRuleCases evaluates rule id with the built-in library for each case.
func runRuleCases(t *testing.T, id string, cases []ruleCase) {
	t.Helper()
	rule, ok := Builtin().Rule(id)
	if !ok {
		t.Fatalf("no built-in rule %q", id)
	}
	info := rule.Info()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eff := effective(map[string]*desired.Invariant{id: {Params: tt.params}})
			r, err := Evaluate(context.Background(), Builtin(), eff, NewView(tt.agents, tt.objects))
			if err != nil {
				t.Fatal(err)
			}
			want := tt.want
			want.Rule, want.Layer = id, info.Layer
			if want.Severity == "" {
				want.Severity = info.Severity
			}
			if diff := cmp.Diff([]Result{want}, r.Results); diff != "" {
				t.Errorf("results (-want +got):\n%s", diff)
			}
		})
	}
}

// commonPodCases are the unknown and exception cases every pod rule shares.
func commonPodCases(bad string, params map[string]any) []ruleCase {
	return []ruleCase{
		{"no pods reported", params, clusterSynced, nil, Result{Status: StatusUnknown, Reason: "no Pods reported"}},
		{"no cluster agent", params, nil, []Object{podObj("pos", "api", bad)}, Result{Status: StatusUnknown, Reason: "no Pods reported"}},
		{
			"cluster agent without a snapshot", params,
			[]Agent{{ID: clusterAgent, Mode: ModeCluster}},
			nil,
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: clusterAgent, Note: "no complete report from this agent yet"}}},
		},
		{
			"malformed pod", params, clusterSynced,
			[]Object{podObj("pos", "api", `{"containers":"x"}`)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Note: "malformed report"}}},
		},
		{"excepted namespace", params, clusterSynced, []Object{podObj("kube-system", "cilium", bad)}, Result{Status: StatusPass, Excepted: 1}},
	}
}

func withExcept(p map[string]any) map[string]any {
	out := map[string]any{"exceptNamespaces": []any{"kube-system"}}
	for k, v := range p {
		out[k] = v
	}
	return out
}

func TestNoPrivilegedPods(t *testing.T) {
	t.Parallel()
	bad := `{"containers":[{"name":"app","securityContext":{"privileged":true}}]}`
	params := withExcept(nil)
	runRuleCases(t, "no-privileged-pods", append(commonPodCases(bad, params),
		ruleCase{"pass", params, clusterSynced, []Object{
			podObj("pos", "api", `{"containers":[{"name":"app","securityContext":{"privileged":false}},{"name":"log"}]}`),
		}, Result{Status: StatusPass, Checked: 1}},
		ruleCase{"fail", params, clusterSynced, []Object{
			podObj("pos", "api", `{"initContainers":[{"name":"init","securityContext":{"privileged":true}}],"containers":[{"name":"app","securityContext":{"privileged":true}}]}`),
			podObj("pos", "web", `{"containers":[{"name":"web"}]}`),
		}, Result{Status: StatusFail, Reason: "2 failing", Checked: 2, Evidence: []Evidence{
			{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[app].securityContext.privileged", Actual: "true", Expected: "false"},
			{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.initContainers[init].securityContext.privileged", Actual: "true", Expected: "false"},
		}}},
		ruleCase{"no exceptions by default", nil, clusterSynced, []Object{podObj("kube-system", "cilium", bad)}, Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{
			{Agent: clusterAgent, Kind: "Pod", Namespace: "kube-system", Name: "cilium", Path: "spec.containers[app].securityContext.privileged", Actual: "true", Expected: "false"},
		}}},
	))
}

func TestNoHostNamespaces(t *testing.T) {
	t.Parallel()
	bad := `{"hostNetwork":true}`
	params := withExcept(nil)
	runRuleCases(t, "no-host-namespaces", append(commonPodCases(bad, params),
		ruleCase{"pass", params, clusterSynced, []Object{podObj("pos", "api", `{"hostNetwork":false,"containers":[{"name":"app"}]}`)}, Result{Status: StatusPass, Checked: 1}},
		ruleCase{"fail", params, clusterSynced, []Object{podObj("pos", "api", `{"hostNetwork":true,"hostPID":true,"hostIPC":true}`)}, Result{Status: StatusFail, Reason: "3 failing", Checked: 1, Evidence: []Evidence{
			{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.hostIPC", Actual: "true", Expected: "false"},
			{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.hostNetwork", Actual: "true", Expected: "false"},
			{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.hostPID", Actual: "true", Expected: "false"},
		}}},
	))
}

func TestImagesFromAllowedRegistries(t *testing.T) {
	t.Parallel()
	bad := `{"containers":[{"name":"app","image":"evil.example/x:1"}]}`
	params := withExcept(map[string]any{"registries": []any{"registry.example", "docker.io/library/", "ghcr.io/acme"}})
	expected := "from registry.example, docker.io/library, ghcr.io/acme"
	runRuleCases(t, "images-from-allowed-registries", append(commonPodCases(bad, params),
		ruleCase{
			"pass, except another port of the registry", params, clusterSynced,
			[]Object{podObj("pos", "api", `{"containers":[`+
				`{"name":"a","image":"registry.example/pos/api:4.2@sha256:abc"},{"name":"b","image":"nginx:1.27"},{"name":"c","image":"ghcr.io/acme/tool"}],`+
				`"initContainers":[{"name":"i","image":"registry.example:5000/x"}]}`)},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.initContainers[i].image", Actual: "registry.example:5000/x", Expected: expected},
			}},
		},
		ruleCase{
			"fail", params, clusterSynced,
			[]Object{podObj("pos", "api", `{"containers":[`+
				`{"name":"a","image":"registry.example.evil/x"},{"name":"b","image":"acme/tool:1"},{"name":"c","image":"ghcr.io/acmeco/x"},{"name":"d"}]}`)},
			Result{Status: StatusFail, Reason: "4 failing", Checked: 1, Evidence: []Evidence{
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[a].image", Actual: "registry.example.evil/x", Expected: expected},
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[b].image", Actual: "acme/tool:1", Expected: expected},
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[c].image", Actual: "ghcr.io/acmeco/x", Expected: expected},
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[d].image", Expected: expected},
			}},
		},
		ruleCase{"registries are required", withExcept(nil), clusterSynced, nil, Result{Status: StatusUnknown, Reason: "invalid params: registries: want at least one registry"}},
		ruleCase{"empty registry", map[string]any{"registries": []any{""}}, clusterSynced, nil, Result{Status: StatusUnknown, Reason: `invalid params: registries: "" is not a registry`}},
	))
}

func TestContainersHaveLimits(t *testing.T) {
	t.Parallel()
	bad := `{"containers":[{"name":"app"}]}`
	params := withExcept(nil)
	runRuleCases(t, "containers-have-limits", append(commonPodCases(bad, params),
		ruleCase{
			"pass", params, clusterSynced,
			[]Object{podObj("pos", "api", `{"containers":[{"name":"app","resources":{"limits":{"cpu":"500m","memory":"256Mi"}}}]}`)},
			Result{Status: StatusPass, Checked: 1},
		},
		ruleCase{
			"fail", params, clusterSynced,
			[]Object{podObj("pos", "api", `{"containers":[{"name":"app","resources":{"limits":{"cpu":"1"},"requests":{"memory":"1Gi"}}},{"name":"log"}],`+
				`"initContainers":[{"name":"init"}]}`)},
			Result{Status: StatusFail, Reason: "3 failing", Checked: 1, Evidence: []Evidence{
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[app].resources.limits.memory", Expected: "set"},
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[log].resources.limits.cpu", Expected: "set"},
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "api", Path: "spec.containers[log].resources.limits.memory", Expected: "set"},
			}},
		},
	))
}

func TestImageRegistry(t *testing.T) {
	t.Parallel()
	for image, want := range map[string]string{
		"nginx":                        "docker.io/library/nginx",
		"nginx:1.27":                   "docker.io/library/nginx:1.27",
		"acme/tool":                    "docker.io/acme/tool",
		"registry.example/x":           "registry.example/x",
		"localhost/x":                  "localhost/x",
		"registry.example:5000/x":      "registry.example:5000/x",
		"docker.io/library/nginx@sha1": "docker.io/library/nginx@sha1",
	} {
		if got := normalizeImage(image); got != want {
			t.Errorf("normalizeImage(%q) = %q; want %q", image, got, want)
		}
	}
}
