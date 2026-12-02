package render

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

func TestManifestItems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		yaml string
		want []string
	}{
		{
			name: "manifests and namespaces",
			yaml: `kind: Global
metadata: {fleet: f}
workloads:
  namespaces: {pos: {exclusive: true}}
  manifests:
    api:
      manifest:
        apiVersion: apps/v1
        kind: Deployment
        metadata: {name: api, namespace: pos, labels: {app: api}}
        spec:
          replicas: 2
          paused: false
          template:
            spec:
              containers:
                - {name: api, image: "api:1", env: [{name: MODE, value: shop}]}
                - {name: sidecar}
      ignore: [spec.replicas]
    svc:
      manifest: {apiVersion: v1, kind: Service, metadata: {name: api, namespace: pos}, spec: {type: ClusterIP}}
    settings:
      manifest: {apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: pos}, data: {mode: shop}}
`,
			want: []string{
				`/ConfigMap/pos/settings layer=6 present | unchecked workloads.manifests.settings.manifest.data.mode`,
				`/Namespace//pos layer=6 present`,
				`/Service/pos/api layer=6 present | not reported`,
				`apps/Deployment/pos/api layer=6 present | metadata.labels.app equal "api"` +
					` | spec.template.spec.containers[name=api].image equal "api:1"` +
					` | spec.template.spec.containers[name=sidecar].name equal "sidecar" | ignore spec.replicas` +
					` | unchecked workloads.manifests.api.manifest.spec.paused` +
					` | unchecked workloads.manifests.api.manifest.spec.template.spec.containers @ spec.template.spec.containers[name=api].env[name=MODE].value`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, summaries(items(t, resolve(t, tt.yaml, site)))); diff != "" {
				t.Errorf("items (-want +got):\n%s", diff)
			}
		})
	}
}

// The render tables say what the cluster agent reports; the agent's own
// report functions decide it. Every path a cluster item expects must be in
// what the agent reports for that object, every watched kind must be in
// the table, and the ConfigMap allowlists must agree.
func TestClusterItemPathsExistInReports(t *testing.T) {
	t.Parallel()
	watched := map[string]observe.Kind{}
	for _, k := range observe.DefaultKinds() {
		watched[k.Group+"/"+k.Kind] = k
	}
	if diff := cmp.Diff(slices.Sorted(maps.Keys(watched)), slices.Sorted(maps.Keys(reported))); diff != "" {
		t.Errorf("watched kinds and render table differ (-agent +render):\n%s", diff)
	}
	if diff := cmp.Diff(observe.ConfigMapAllowlist, configMapAllowlist); diff != "" {
		t.Errorf("ConfigMap allowlists differ (-agent +render):\n%s", diff)
	}

	raw, err := os.ReadFile("testdata/kinds.yaml")
	if err != nil {
		t.Fatal(err)
	}
	eff := resolve(t, string(raw), site)
	its, _ := Items(eff)
	seen := map[string]bool{}
	for _, it := range its {
		id := strings.TrimPrefix(it.From, "workloads.manifests.")
		m := eff.Spec.Workloads.Manifests[id]
		kind := watched[it.Key.Group+"/"+it.Key.Kind]
		obj, err := json.Marshal(m.Manifest) // through JSON, as the agent gets it
		if err != nil {
			t.Fatal(err)
		}
		var o map[string]any
		if err = json.Unmarshal(obj, &o); err != nil {
			t.Fatal(err)
		}
		res, err := kind.Report(o)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		var body any
		if err = json.Unmarshal(res.GetJson(), &body); err != nil {
			t.Fatal(err)
		}
		if len(it.Unchecked) > 0 || it.NotReported != "" {
			t.Errorf("%s: the fixture sets only reported fields; unchecked %+v %s", id, it.Unchecked, it.NotReported)
		}
		for _, e := range it.Expect {
			got, ok := Field(body, e.Path)
			if !ok {
				t.Errorf("%s: %s is not in the report %s", id, e.Path, res.GetJson())
				continue
			}
			if want := string(e.Value); string(encode(got)) != want {
				t.Errorf("%s: %s reported as %s, want %s", id, e.Path, encode(got), want)
			}
		}
		seen[it.Key.Group+"/"+it.Key.Kind] = true
	}
	for k := range reported {
		if !seen[k] {
			t.Errorf("testdata/kinds.yaml has no manifest of %s", k)
		}
	}
}
