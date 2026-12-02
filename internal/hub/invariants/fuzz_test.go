package invariants

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// fuzzKinds are the kinds the built-in rules read, as observed objects.
var fuzzKinds = [][2]string{
	{"v1", "Pod"},
	{"v1", "Node"},
	{"v1", "Namespace"},
	{nodeAPIVersion, "FirmwareStatus"},
	{nodeAPIVersion, "BIOSSettings"},
	{nodeAPIVersion, "FirmwareComponent"},
	{nodeAPIVersion, "OSRelease"},
	{nodeAPIVersion, "Kernel"},
}

// allParams enables every built-in rule with params that pass its
// required checks.
var allParams = map[string]map[string]any{
	"images-from-allowed-registries": {"registries": []any{"registry.example"}},
	"kubernetes-version-skew":        {"minVersion": "v1.33.0"},
	"kernel-min-version":             {"minVersion": "6.4", "byOS": map[string]any{"sles": "6.12"}},
	"os-release-allowed":             {"allowed": []any{"sles"}},
}

// FuzzRules feeds arbitrary bodies to every built-in rule: observed state
// is untrusted (CLAUDE.md invariant 7), so no body may panic a rule or
// give a status outside pass, fail and unknown.
func FuzzRules(f *testing.F) {
	for _, seed := range []string{
		`{}`, `[]`, `null`, `{"spec":{"containers":[{"name":"a","securityContext":{"privileged":true}}]}}`,
		`{"spec":{"containers":[{"resources":{"limits":{"cpu":1}}}],"hostPID":"yes"}}`, `{"spec":{"containers":[null]}}`,
		`{"state":"available","secureBoot":{"enabled":false},"status":{"health":"Critical"}}`,
		`{"status":{"nodeInfo":{"kubeletVersion":"v1.9999999999999999999.0"}}}`, `{"metadata":{"labels":{"pod-security.kubernetes.io/enforce":1}}}`,
		`{"release":"6.4.0-1","rollback":null}`, `{"release":{"id":"sles","versionId":"16"},"rollback":{"possible":false}}`,
	} {
		f.Add(seed)
	}
	lib := Builtin()
	invs := map[string]*desired.Invariant{}
	for _, id := range lib.IDs() {
		invs[id] = &desired.Invariant{Params: allParams[id]}
	}
	f.Fuzz(func(t *testing.T, body string) {
		var objects []Object
		for _, k := range fuzzKinds {
			objects = append(objects, Object{Agent: clusterAgent, APIVersion: k[0], Kind: k[1], Namespace: "ns", Name: "x", Body: json.RawMessage(body)},
				Object{Agent: "f/s/c/n1", APIVersion: k[0], Kind: k[1], Name: "x", Body: json.RawMessage(body)})
		}
		agents := []Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true}, {ID: "f/s/c/n1", Mode: ModeNode, Synced: true}}
		r, err := Evaluate(context.Background(), lib, effective(invs), NewView(agents, objects))
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Results) != len(invs) {
			t.Fatalf("%d results for %d rules", len(r.Results), len(invs))
		}
		for _, res := range r.Results {
			switch res.Status {
			case StatusPass, StatusFail, StatusUnknown:
			default:
				t.Errorf("%s: status %q", res.Rule, res.Status)
			}
			if res.Status == StatusUnknown && res.Reason == "" {
				t.Errorf("%s: unknown without a reason", res.Rule)
			}
		}
	})
}
