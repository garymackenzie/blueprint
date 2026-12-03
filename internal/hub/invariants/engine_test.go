package invariants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// testRule fails every Pod whose name is banned.
func testRule() Rule {
	return builtin[testParams]{
		info:     Info{ID: "no-banned-pods", Description: "no pod has a banned name", Layer: desired.LayerWorkloads, Mode: ModeCluster, Severity: SeverityMedium},
		required: requireBanned,
		eval: func(v View, p testParams) Outcome {
			o := Outcome{Empty: "no Pods reported"}
			pods := objectsByAgent(v, "v1", "Pod")
			for _, a := range syncedAgents(v, ModeCluster, &o) {
				for _, obj := range pods[a.ID] {
					if slices.Contains(p.ExceptNamespaces, obj.Namespace) {
						o.Except()
						continue
					}
					pod, ok := decode[struct {
						Metadata struct{ Name string } `json:"metadata"`
					}](obj, &o)
					if !ok {
						continue
					}
					o.Check()
					if slices.Contains(p.Banned, pod.Metadata.Name) {
						o.Fail(Evidence{Agent: a.ID, Kind: obj.Kind, Namespace: obj.Namespace, Name: obj.Name, Path: "metadata.name", Actual: pod.Metadata.Name, Expected: "not banned"})
					}
				}
			}
			return o
		},
	}
}

func testLibrary(t *testing.T) *Library {
	t.Helper()
	l, err := NewLibrary(testRule())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

const clusterAgent = "f/s/c/"

func pod(ns, name string) Object {
	return Object{
		Agent: clusterAgent, APIVersion: "v1", Kind: "Pod", Namespace: ns, Name: name,
		Body: json.RawMessage(fmt.Sprintf(`{"metadata":{"name":%q,"namespace":%q}}`, name, ns)),
	}
}

func effective(invs map[string]*desired.Invariant) *desired.Effective {
	return &desired.Effective{Fleet: "f", Site: "s", Cluster: "c", Spec: desired.Spec{Invariants: invs}, Explain: map[string]desired.ScopeRef{}}
}

func enabled(params map[string]any) map[string]*desired.Invariant {
	return map[string]*desired.Invariant{"no-banned-pods": {Params: params}}
}

var banned = map[string]any{"banned": []any{"evil"}, "exceptNamespaces": []any{"kube-system"}}

func TestEvaluate(t *testing.T) {
	t.Parallel()
	synced := []Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true}, {ID: "f/s/c/n1", Mode: ModeNode, Synced: true}}
	tests := []struct {
		name    string
		invs    map[string]*desired.Invariant
		agents  []Agent
		objects []Object
		want    Result
	}{
		{
			"pass", enabled(banned), synced,
			[]Object{pod("pos", "api"), pod("kube-system", "evil")},
			Result{Status: StatusPass, Checked: 1, Excepted: 1},
		},
		{
			"fail", enabled(banned), synced,
			[]Object{pod("pos", "evil"), pod("pos", "api")},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 2, Evidence: []Evidence{
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "evil", Path: "metadata.name", Actual: "evil", Expected: "not banned"},
			}},
		},
		{
			"only excepted subjects pass", enabled(banned), synced,
			[]Object{pod("kube-system", "evil")},
			Result{Status: StatusPass, Excepted: 1},
		},
		{
			"nothing reported is unknown", enabled(banned), synced, nil,
			Result{Status: StatusUnknown, Reason: "no Pods reported"},
		},
		{
			"no cluster agent is unknown", enabled(banned), synced[1:],
			[]Object{pod("pos", "api")},
			Result{Status: StatusUnknown, Reason: "no Pods reported"},
		},
		{
			"an agent without a snapshot is unknown", enabled(banned),
			[]Agent{{ID: clusterAgent, Mode: ModeCluster}},
			[]Object{pod("pos", "api")},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{
				{Agent: clusterAgent, Note: "no complete report from this agent yet"},
			}},
		},
		{
			"a malformed body is unknown", enabled(banned), synced,
			[]Object{pod("pos", "api"), {Agent: clusterAgent, APIVersion: "v1", Kind: "Pod", Namespace: "pos", Name: "x", Body: json.RawMessage(`{"metadata":{"name":7}}`)}},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Checked: 1, Evidence: []Evidence{
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "x", Note: "malformed report"},
			}},
		},
		{
			"a failure outranks unknown", enabled(banned), synced,
			[]Object{pod("pos", "evil"), {Agent: clusterAgent, APIVersion: "v1", Kind: "Pod", Namespace: "pos", Name: "x", Body: json.RawMessage(`[]`)}},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{
				{Agent: clusterAgent, Kind: "Pod", Namespace: "pos", Name: "evil", Path: "metadata.name", Actual: "evil", Expected: "not banned"},
			}},
		},
		{
			"missing required params are unknown", enabled(nil), synced, nil,
			Result{Status: StatusUnknown, Reason: "invalid params: banned: want at least one name"},
		},
		{
			"unknown params are unknown", enabled(map[string]any{"banned": []any{"x"}, "colour": "red"}), synced, nil,
			Result{Status: StatusUnknown, Reason: `invalid params: json: unknown field "colour"`},
		},
		{
			"severity override",
			map[string]*desired.Invariant{"no-banned-pods": {Severity: "critical", Params: banned}},
			synced,
			[]Object{pod("pos", "api")},
			Result{Status: StatusPass, Severity: SeverityCritical, Checked: 1},
		},
		{
			"stale cluster agent", enabled(banned),
			[]Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true, Stale: true}},
			[]Object{pod("pos", "api")},
			Result{Status: StatusPass, Checked: 1, Stale: true},
		},
		{
			"a stale node agent doesn't mark a cluster rule", enabled(banned),
			[]Agent{synced[0], {ID: "f/s/c/n1", Mode: ModeNode, Synced: true, Stale: true}},
			[]Object{pod("pos", "api")},
			Result{Status: StatusPass, Checked: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := Evaluate(context.Background(), testLibrary(t), effective(tt.invs), NewView(tt.agents, tt.objects))
			if err != nil {
				t.Fatal(err)
			}
			want := tt.want
			want.Rule, want.Layer = "no-banned-pods", desired.LayerWorkloads
			if want.Severity == "" {
				want.Severity = SeverityMedium
			}
			if diff := cmp.Diff([]Result{want}, r.Results); diff != "" {
				t.Errorf("results (-want +got):\n%s", diff)
			}
		})
	}
}

func TestEvaluateReport(t *testing.T) {
	t.Parallel()
	eff := effective(map[string]*desired.Invariant{
		"no-banned-pods": {Params: banned},
		"no-such-rule":   {},
		"zz-removed":     {Remove: true},
		"also-unknown":   {Severity: "low"},
	})
	eff.Explain["invariants.no-banned-pods.params.banned"] = desired.ScopeRef{Scope: "Site s", File: "s.yaml", Line: 9}
	eff.Explain["invariants.no-banned-pods.params.exceptNamespaces"] = desired.ScopeRef{Scope: "Global", File: "g.yaml", Line: 3}
	eff.Explain["invariants.no-such-rule"] = desired.ScopeRef{Scope: "Global", File: "g.yaml", Line: 5}
	r, err := Evaluate(context.Background(), testLibrary(t), eff, NewView([]Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true}}, []Object{pod("pos", "api")}))
	if err != nil {
		t.Fatal(err)
	}
	want := &Report{Fleet: "f", Site: "s", Cluster: "c", Engine: EngineVersion, Results: []Result{
		{Rule: "also-unknown", Severity: SeverityLow, Status: StatusUnknown, Reason: "no such invariant in this hub's library"},
		{
			Rule: "no-banned-pods", Layer: desired.LayerWorkloads, Severity: SeverityMedium, Status: StatusPass, Checked: 1,
			Source: &desired.ScopeRef{Scope: "Site s", File: "s.yaml", Line: 9},
		},
		{
			Rule: "no-such-rule", Severity: SeverityHigh, Status: StatusUnknown, Reason: "no such invariant in this hub's library",
			Source: &desired.ScopeRef{Scope: "Global", File: "g.yaml", Line: 5},
		},
	}}
	if diff := cmp.Diff(want, r); diff != "" {
		t.Errorf("report (-want +got):\n%s", diff)
	}
}

func TestEvaluateIsDeterministic(t *testing.T) {
	t.Parallel()
	agents := []Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true}, {ID: "f/s/c/a", Mode: ModeNode, Synced: true}, {ID: "f/s/c/b", Mode: ModeNode}}
	var objects []Object
	for i := range 60 {
		objects = append(objects, pod(fmt.Sprintf("ns-%d", i%7), map[bool]string{true: "evil", false: fmt.Sprintf("p%d", i)}[i%3 == 0]))
	}
	eff := effective(enabled(banned))
	var first []byte
	for i := range 50 {
		rng := rand.New(rand.NewPCG(uint64(i), 1))
		rng.Shuffle(len(objects), func(a, b int) { objects[a], objects[b] = objects[b], objects[a] })
		rng.Shuffle(len(agents), func(a, b int) { agents[a], agents[b] = agents[b], agents[a] })
		r, err := Evaluate(context.Background(), testLibrary(t), eff, NewView(agents, objects))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = raw
		} else if string(raw) != string(first) {
			t.Fatalf("run %d differs:\n%s\n%s", i, raw, first)
		}
	}
}

func TestViewKinds(t *testing.T) {
	t.Parallel()
	v := NewView(nil, []Object{
		{Agent: "a", APIVersion: "v1", Kind: "Pod", Name: "p"},
		{Agent: "a", APIVersion: "apps/v1", Kind: "Deployment", Name: "d"},
		{Agent: "b", APIVersion: "v1", Kind: "Pod", Name: "q"},
	})
	want := [][2]string{{"apps/v1", "Deployment"}, {"v1", "Pod"}}
	if diff := cmp.Diff(want, v.Kinds()); diff != "" {
		t.Errorf("Kinds (-want +got):\n%s", diff)
	}
}

func TestEvaluateCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, err := Evaluate(ctx, testLibrary(t), effective(enabled(banned)), NewView(nil, nil))
	if !errors.Is(err, context.Canceled) || r != nil {
		t.Errorf("got %v, %v; want no report and context.Canceled", r, err)
	}
}
