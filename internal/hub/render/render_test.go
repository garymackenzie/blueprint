package render

import (
	"bytes"
	"encoding/json"
	"flag"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

var update = flag.Bool("update", false, "rewrite testdata/golden")

// loadDir parses every YAML file under dir into a set, files in name order.
func loadDir(t testing.TB, dir string) *desired.Set {
	t.Helper()
	var docs []desired.Doc
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		ds, probs := desired.Parse(filepath.ToSlash(rel), data)
		if probs.Err() != nil {
			t.Fatalf("parse: %v", probs)
		}
		docs = append(docs, ds...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, probs := desired.NewSet(docs)
	if probs.Err() != nil {
		t.Fatalf("NewSet: %v", probs)
	}
	return s
}

// golden is a result as a golden file shows it: the body indented.
func golden(t *testing.T, r Result) []byte {
	t.Helper()
	view := struct {
		ID       TargetID        `json:"id"`
		Status   Status          `json:"status"`
		Digest   string          `json:"digest"`
		Body     json.RawMessage `json:"body,omitempty"`
		Problems []Problem       `json:"problems,omitempty"`
	}{r.ID, r.Status, r.Digest, r.Body, r.Problems}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	return append(out.Bytes(), '\n')
}

// Golden renders: the retail examples and a fixture with overrides at
// every layer. go test ./internal/hub/render -update rewrites them.
func TestRenderGolden(t *testing.T) {
	t.Parallel()
	asiaPi := map[string]string{"region": "asia", "k8s": "k3s", "hardware": "Raspberry Pi"}
	sets := map[string]string{"retail": "../../../examples/desired/retail", "layers": "testdata/layers"}
	tests := []struct {
		name, set string
		target    desired.Target
	}{
		{"retail-asia-k3s-cluster", "retail", desired.Target{Site: "site-0042", Cluster: "edge-1", SiteLabels: map[string]string{"region": "asia", "k8s": "k3s"}}},
		{"retail-europe-rke2-cluster", "retail", desired.Target{Site: "site-0101", Cluster: "main", SiteLabels: map[string]string{"region": "europe", "k8s": "rke2"}}},
		{"retail-raspberry-pi-site", "retail", desired.Target{Site: "site-0500", SiteLabels: asiaPi}},
		{"layers-every-scope", "layers", desired.Target{Site: "site-a", Cluster: "c1", SiteLabels: map[string]string{"tier": "edge", "size": "s"}}},
		{"layers-global-only", "layers", desired.Target{Site: "site-z"}},
		{"layers-invalid-site", "layers", desired.Target{Site: "site-bad", Cluster: "c1", SiteLabels: map[string]string{"tier": "edge"}}},
	}
	loaded := map[string]*desired.Set{}
	for name, dir := range sets {
		loaded[name] = loadDir(t, dir)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := golden(t, Render(loaded[tt.set], tt.target))
			file := filepath.Join("testdata", "golden", tt.name+".json")
			if *update {
				if err := os.WriteFile(file, got, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			if diff := cmp.Diff(string(want), string(got)); diff != "" {
				t.Errorf("render differs from %s (-want +got):\n%s", file, diff)
			}
		})
	}
}

// Shuffled documents, fresh label maps and concurrent renders give the
// same bytes.
func TestRenderIsDeterministic(t *testing.T) {
	t.Parallel()
	base := loadDir(t, "testdata/layers")
	labels := func() map[string]string { return map[string]string{"size": "s", "tier": "edge"} }
	target := desired.Target{Site: "site-a", Cluster: "c1", SiteLabels: labels()}
	want := Render(base, target)
	r := rand.New(rand.NewPCG(3, 4))
	for range 30 {
		docs := append([]desired.Doc(nil), base.Docs...)
		r.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
		s, probs := desired.NewSet(docs)
		if probs.Err() != nil {
			t.Fatal(probs)
		}
		renderer := NewRenderer(s)
		var wg sync.WaitGroup
		results := make([]Result, 8)
		for i := range results {
			wg.Go(func() {
				results[i] = renderer.Render(desired.Target{Site: "site-a", Cluster: "c1", SiteLabels: labels()})
			})
		}
		wg.Wait()
		for _, got := range results {
			if got.Digest != want.Digest || !bytes.Equal(got.Body, want.Body) {
				t.Fatalf("a different document order or a concurrent render changed the output:\n%s\n%s", got.Body, want.Body)
			}
		}
	}
}

func TestRenderSharesBodiesBetweenTargetsWithTheSameChain(t *testing.T) {
	t.Parallel()
	r := NewRenderer(loadDir(t, "testdata/layers"))
	edge := map[string]string{"tier": "edge"}
	a := r.Render(desired.Target{Site: "site-x", Cluster: "c1", SiteLabels: edge})
	b := r.Render(desired.Target{Site: "site-y", SiteLabels: edge})
	if a.Digest != b.Digest || !bytes.Equal(a.Body, b.Body) {
		t.Errorf("two targets with the chain Global > Group edge differ")
	}
	if a.ID != (TargetID{Fleet: "lab", Site: "site-x", Cluster: "c1"}) || b.ID != (TargetID{Fleet: "lab", Site: "site-y"}) {
		t.Errorf("IDs = %+v, %+v", a.ID, b.ID)
	}
	if bytes.Contains(a.Body, []byte("site-x")) {
		t.Errorf("the body names the site: %s", a.Body)
	}
	other := r.Render(desired.Target{Site: "site-a", SiteLabels: edge})
	if other.Digest == a.Digest {
		t.Errorf("a site with its own document has the same digest as one without")
	}
}

func TestRenderInvalidTarget(t *testing.T) {
	t.Parallel()
	r := NewRenderer(loadDir(t, "testdata/layers"))
	bad := r.Render(desired.Target{Site: "site-bad"})
	if bad.Status != StatusInvalid || bad.Body != nil || len(bad.Problems) != 1 || bad.Digest == "" {
		t.Fatalf("site-bad = %+v", bad)
	}
	p := bad.Problems[0]
	if p.File != "sites/site-bad.yaml" || p.Line == 0 || !strings.Contains(p.Msg, "locked by global.yaml") {
		t.Errorf("problem = %+v", p)
	}
	if _, err := bad.Decode(); err == nil {
		t.Errorf("decoding an invalid result's body succeeded")
	}
	ok := r.Render(desired.Target{Site: "site-a"})
	if ok.Status != StatusOK {
		t.Errorf("another site of the same set: %+v", ok.Problems)
	}
	body, err := ok.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if body.Labels[desired.LabelApproval] != "always" || len(body.Items) == 0 {
		t.Errorf("site-a body = %+v", body)
	}
}

func TestRenderEmptyDesiredState(t *testing.T) {
	t.Parallel()
	s, probs := desired.NewSet([]desired.Doc{{APIVersion: desired.APIVersion, Kind: desired.KindGlobal, Metadata: desired.Metadata{Fleet: "f"}}})
	if probs.Err() != nil {
		t.Fatal(probs)
	}
	got := Render(s, desired.Target{Site: "s"})
	if string(got.Body) != `{"scopes":["Global"],"items":[]}` {
		t.Errorf("body = %s", got.Body)
	}
}

// An operator's severity override reaches the rendered checklist, where the
// drift engine evaluates invariants from (#33), still attributed to the
// scope that enabled the rule; a removed one is gone.
func TestRenderInvariantSeverity(t *testing.T) {
	t.Parallel()
	s := newSet(t, `kind: Global
metadata: {fleet: f}
invariants:
  secure-boot-enabled: {}
  containers-have-limits: {}
---
kind: Site
metadata: {fleet: f, name: s1}
invariants:
  secure-boot-enabled: {severity: low}
  containers-have-limits: {remove: true}
`)
	body, err := Render(s, site).Decode()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Invariant{
		"secure-boot-enabled": {Severity: "low", SetBy: desired.ScopeRef{Scope: "Global", File: "doc0.yaml", Line: 5}},
	}
	if diff := cmp.Diff(want, body.Invariants); diff != "" {
		t.Errorf("invariants (-want +got):\n%s", diff)
	}
}
