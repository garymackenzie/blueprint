package invariants

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// The drift engine evaluates invariants from the rendered checklist (#33):
// EvaluateConfig on what the renderer keeps must give the same report as
// Evaluate on the effective desired state it came from, severity
// overrides and sources included.
func TestEvaluateConfigMatchesEvaluateOnARender(t *testing.T) {
	t.Parallel()
	var docs []desired.Doc
	for i, body := range strings.Split(`kind: Global
metadata: {fleet: f}
invariants:
  no-banned-pods: {params: {banned: [evil]}}
  containers-have-limits: {}
  secure-boot-enabled: {}
---
kind: Site
metadata: {fleet: f, name: s}
invariants:
  no-banned-pods: {severity: critical, params: {banned: [evil, worse], exceptNamespaces: [kube-system]}}
  secure-boot-enabled: {remove: true}
`, "---\n") {
		ds, probs := desired.Parse(fmt.Sprintf("doc%d.yaml", i), []byte("apiVersion: "+desired.APIVersion+"\n"+body))
		if probs.Err() != nil {
			t.Fatal(probs)
		}
		docs = append(docs, ds...)
	}
	set, probs := desired.NewSet(docs)
	if probs.Err() != nil {
		t.Fatal(probs)
	}
	target := desired.Target{Site: "s", Cluster: "c"}
	eff, probs := set.Resolve(target)
	if probs.Err() != nil {
		t.Fatal(probs)
	}
	body, err := render.Render(set, target).Decode()
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]Config{}
	for name, inv := range body.Invariants {
		src := inv.SetBy
		cfg[name] = Config{Params: inv.Params, Severity: Severity(inv.Severity), Source: &src}
	}

	lib, err := NewLibrary(testRule(), containersHaveLimits())
	if err != nil {
		t.Fatal(err)
	}
	v := NewView([]Agent{{ID: clusterAgent, Mode: ModeCluster, Synced: true}},
		[]Object{pod("default", "evil"), pod("kube-system", "worse"), pod("default", "fine")})
	want, err := Evaluate(context.Background(), lib, eff, v)
	if err != nil {
		t.Fatal(err)
	}
	got, err := EvaluateConfig(context.Background(), lib, Target{Fleet: "f", Site: "s", Cluster: "c"}, cfg, v)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("EvaluateConfig differs from Evaluate (-Evaluate +EvaluateConfig):\n%s", diff)
	}
	if len(got.Results) != 2 || got.Results[1].Severity != SeverityCritical || got.Results[1].Status != StatusFail {
		t.Errorf("results = %+v; want two, no-banned-pods failing at critical", got.Results)
	}
}
