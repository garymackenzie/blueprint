package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const examples = "../../examples/desired/retail"

func TestDesiredValidate(t *testing.T) {
	t.Parallel()
	none := http.NotFoundHandler()
	if code, out, errOut, _ := runWith(t, none, nil, "", "desired", "validate", examples); code != 0 || out != "5 document(s) for fleet retail: valid\n" {
		t.Errorf("examples: %d %q %q", code, out, errOut)
	}

	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bad := write("bad.yaml", "apiVersion: desired.blueprint.dev/v1alpha1\nkind: Global\nmetadata: {fleet: f}\nos: {pakages: {}}\n")
	write("notes.txt", "ignored")
	code, _, errOut, _ := runWith(t, none, nil, "", "desired", "validate", dir)
	if code != 1 || !strings.Contains(errOut, "1 problem(s) in the desired state:\n"+bad+":4:6: os.pakages: unknown field") {
		t.Errorf("bad file: %d %q", code, errOut)
	}
	invs := write("invariants.yaml", "apiVersion: desired.blueprint.dev/v1alpha1\nkind: Global\nmetadata: {fleet: f}\ninvariants:\n"+
		"  no-such-rule: {}\n  no-privileged-pods: {params: {exceptNamespace: [kube-system]}}\n")
	code, _, errOut, _ = runWith(t, none, nil, "", "desired", "validate", invs)
	if code != 1 || !strings.Contains(errOut, invs+`:6:3: invariants.no-privileged-pods: params: json: unknown field "exceptNamespace"`) ||
		!strings.Contains(errOut, invs+`:5:3: invariants.no-such-rule: unknown invariant "no-such-rule"; known: containers-have-limits,`) {
		t.Errorf("invariants: %d %q", code, errOut)
	}
	empty := write("empty.yml", "# nothing yet\n")
	if code, _, errOut, _ = runWith(t, none, nil, "", "desired", "validate", empty); code != 1 || !strings.Contains(errOut, "no desired-state documents") {
		t.Errorf("empty: %d %q", code, errOut)
	}
	if code, _, errOut, _ = runWith(t, none, nil, "", "desired", "validate", filepath.Join(dir, "missing")); code != 1 || !strings.Contains(errOut, "no such file") {
		t.Errorf("missing: %d %q", code, errOut)
	}
	for _, args := range [][]string{{"desired", "validate"}, {"desired"}, {"desired", "lint"}} {
		if code, _, _, _ = runWith(t, none, nil, "", args...); code != 2 {
			t.Errorf("%q: %d, want a usage error", args, code)
		}
	}
	big := write("big.yaml", strings.Repeat("#", maxDesiredFile+1))
	if code, _, errOut, _ = runWith(t, none, nil, "", "desired", "validate", big); code != 1 || !strings.Contains(errOut, "larger than 8 MiB") {
		t.Errorf("big: %d %q", code, errOut)
	}
}

func TestDesiredRender(t *testing.T) {
	t.Parallel()
	none := http.NotFoundHandler()
	code, out, errOut, _ := runWith(t, none, nil, "", "desired", "render", examples,
		"--site", "site-0042", "--cluster", "edge-1", "--label", "region=asia", "--label", "k8s=k3s")
	if code != 0 || !strings.Contains(out, `"version": "v1.33.5+k3s1"`) || !strings.Contains(out, `"scope": "Cluster site-0042/edge-1"`) ||
		!strings.Contains(out, `"Group asia-k3s"`) {
		t.Errorf("render: %d %q %q", code, out, errOut)
	}
	if code, _, _, _ = runWith(t, none, nil, "", "desired", "render", examples); code != 2 {
		t.Errorf("no --site: %d", code)
	}
	if code, _, _, _ = runWith(t, none, nil, "", "desired", "render", "--label", "novalue", "--site", "s", examples); code != 2 {
		t.Errorf("bad --label: %d", code)
	}

	dir := t.TempDir()
	body := "apiVersion: desired.blueprint.dev/v1alpha1\nkind: Global\nmetadata: {fleet: f}\nlocks: [cni.type]\n"
	if err := os.WriteFile(filepath.Join(dir, "g.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut, _ = runWith(t, none, nil, "", "desired", "render", "--site", "s", dir); code != 1 || !strings.Contains(errOut, "cni.type is not set") {
		t.Errorf("render problems: %d %q", code, errOut)
	}
}
