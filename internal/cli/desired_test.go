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

func TestDesiredExplainLocal(t *testing.T) {
	t.Parallel()
	none := http.NotFoundHandler()
	code, out, errOut, _ := runWith(t, none, nil, "", "desired", "explain", "retail/site-0042/edge-1", "kubernetes.version", examples,
		"--label", "region=asia", "--label", "k8s=k3s")
	for _, want := range []string{"ACTION", "set       Global", "override  Group asia-k3s", `override  Cluster site-0042/edge-1`, `"v1.33.5+k3s1"`} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("explain: %d %q %q; want %q", code, out, errOut, want)
		}
	}
	code, out, _, _ = runWith(t, none, nil, "", "desired", "explain", "retail/site-0042", "os.sysctls[vm.swappiness]", examples, "-o", "json")
	if code != 0 || !strings.Contains(out, `"action": "remove"`) || !strings.Contains(out, `"path": "os.sysctls[vm.swappiness]"`) {
		t.Errorf("json: %d %q", code, out)
	}
	if code, out, _, _ = runWith(t, none, nil, "", "desired", "explain", "retail/site-0042", "os.nothing", examples); code != 0 || !strings.Contains(out, "no scope sets it") {
		t.Errorf("unset: %d %q", code, out)
	}
	if code, _, errOut, _ = runWith(t, none, nil, "", "desired", "explain", "lab/site-0042", "os", examples); code != 1 || !strings.Contains(errOut, "for fleet retail, not lab") {
		t.Errorf("another fleet: %d %q", code, errOut)
	}
	for _, args := range [][]string{
		{"desired", "explain", "retail/site-0042"},
		{"desired", "explain", "retail", "os"},
		{"desired", "explain", "retail/site-0042", "os["},
		{"desired", "explain", "retail/site-0042", "os", "-o", "yaml"},
	} {
		if code, _, _, _ = runWith(t, none, nil, "", args...); code != 2 {
			t.Errorf("%q: %d, want a usage error", args, code)
		}
	}
}

func TestDesiredExplainFromTheHub(t *testing.T) {
	t.Parallel()
	var got string
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path + "?" + r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"target":{"fleet":"retail","site":"lyon"},"path":"os.sysctls[vm.swappiness].value",` +
			`"steps":[{"scope":"Global","file":"global.yaml","line":30,"action":"set","value":"10"},{"scope":"Group pi","action":"lock"}]}`))
	})
	code, out, errOut, _ := runWith(t, hub, map[string]string{"BP_API_TOKEN": "t"}, "", "desired", "explain", "retail/lyon/edge", "os.sysctls[vm.swappiness].value")
	if code != 0 || !strings.Contains(out, `set     Global    global.yaml:30  "10"`) || !strings.Contains(out, "lock    Group pi") {
		t.Errorf("explain: %d %q %q", code, out, errOut)
	}
	if want := "/api/v1/desired/retail/sites/lyon/explain?cluster=edge&path=os.sysctls%5Bvm.swappiness%5D.value"; got != want {
		t.Errorf("request = %s, want %s", got, want)
	}
}
