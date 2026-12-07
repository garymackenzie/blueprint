package desired

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v3"
)

var update = flag.Bool("update", false, "rewrite schemas/desired/v1alpha1.schema.json")

const (
	schemaFile  = "../../schemas/desired/v1alpha1.schema.json"
	examplesDir = "../../examples/desired"
)

func TestSchemaIsCurrent(t *testing.T) {
	got, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err = os.WriteFile(schemaFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s is stale: run go test ./pkg/desired -run TestSchemaIsCurrent -update", schemaFile)
	}
}

// exampleFiles reads every YAML file under examples/desired.
func exampleFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(examplesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		files[path], err = os.ReadFile(path)
		return err
	})
	if err != nil || len(files) == 0 {
		t.Fatalf("reading examples: %v (%d files)", err, len(files))
	}
	return files
}

func TestExamplesMatchTheSchema(t *testing.T) {
	t.Parallel()
	raw, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err = json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	rs, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range exampleFiles(t) {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var doc any
			if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			b, _ := json.Marshal(doc)
			var instance any
			_ = json.Unmarshal(b, &instance)
			if err := rs.Validate(instance); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
	}
	bad := map[string]any{"apiVersion": "v1", "kind": "Global", "metadata": map[string]any{"fleet": "f"}}
	if rs.Validate(bad) == nil {
		t.Error("the schema accepts a wrong apiVersion")
	}
	bad = map[string]any{"apiVersion": APIVersion, "kind": "Global", "metadata": map[string]any{"fleet": "f"}, "os": map[string]any{"pakages": map[string]any{}}}
	if rs.Validate(bad) == nil {
		t.Error("the schema accepts an unknown field")
	}
}

// Each directory under examples/desired is one fleet's desired state.
func TestExamplesResolve(t *testing.T) {
	t.Parallel()
	byFleet := map[string][]Doc{}
	for path, data := range exampleFiles(t) {
		ds, probs := Parse(path, data)
		if probs.Err() != nil {
			t.Fatal(probs)
		}
		rel, _ := filepath.Rel(examplesDir, path)
		dir := strings.Split(filepath.ToSlash(rel), "/")[0]
		byFleet[dir] = append(byFleet[dir], ds...)
	}
	if len(byFleet) < 2 {
		t.Fatalf("examples: %d fleets", len(byFleet))
	}
	sets := map[string]*Set{}
	for dir, docs := range byFleet {
		set, probs := NewSet(docs)
		if probs.Err() != nil {
			t.Fatalf("%s: %v", dir, probs)
		}
		sets[dir] = set
		for _, target := range []Target{
			{Site: "site-0042", Cluster: "edge-1", SiteLabels: map[string]string{"region": "asia", "k8s": "k3s", "hardware": "HPE"}},
			{Site: "site-0001", Cluster: "edge-1", SiteLabels: map[string]string{"region": "europe", "k8s": "rke2", "hardware": "Dell", "source": "sim", "nodes": "3"}},
			{Site: "site-0002", SiteLabels: map[string]string{"region": "asia", "k8s": "k3s", "hardware": "Raspberry Pi", "source": "sim"}},
		} {
			if _, probs := set.Resolve(target); probs.Err() != nil {
				t.Errorf("%s %s: %v", dir, target.Site, probs)
			}
		}
	}
	eff, _ := sets["retail"].Resolve(Target{Site: "site-0042", Cluster: "edge-1", SiteLabels: map[string]string{"region": "asia", "k8s": "k3s"}})
	if eff.Spec.Kubernetes.Version != "v1.33.5+k3s1" || eff.Labels[LabelApproval] != "always" || eff.Spec.CSI["longhorn"].Version != "1.12.0" {
		t.Errorf("site-0042: %s %v %+v", eff.Spec.Kubernetes.Version, eff.Labels, eff.Spec.CSI["longhorn"])
	}
}
