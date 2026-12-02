package desired

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestCanonicalIgnoresOrderLayoutAndComments(t *testing.T) {
	t.Parallel()
	a := set(t, fleet)

	// The same documents, reformatted, commented, in other files and in
	// another order.
	var docs []Doc
	var b strings.Builder
	for _, name := range sortedKeys(fleet) {
		b.WriteString("---\n# moved here from " + name + "\n" + header + fleet[name])
	}
	docs = append(docs, mustParse(t, "all.yaml", b.String())...)
	rand.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
	other, probs := NewSet(docs)
	if probs.Err() != nil {
		t.Fatal(probs)
	}

	if diff := cmp.Diff(string(a.Canonical()), string(other.Canonical())); diff != "" {
		t.Errorf("canonical forms differ (-a +b):\n%s", diff)
	}
	if a.Digest() != other.Digest() {
		t.Errorf("digests differ: %s %s", a.Digest(), other.Digest())
	}
	if !strings.HasPrefix(a.Digest(), "sha256:") || len(a.Digest()) != len("sha256:")+64 {
		t.Errorf("digest = %q", a.Digest())
	}
}

func TestCanonicalForm(t *testing.T) {
	t.Parallel()
	s := set(t, map[string]string{
		"b.yaml": "kind: Site\nmetadata: {fleet: lab, name: s1}\nos: {sysctls: {vm.swappiness: {value: \"1\"}}}\n",
		"a.yaml": "kind: Global\nmetadata: {fleet: lab}\n",
		"c.yaml": "kind: Cluster\nmetadata: {fleet: lab, name: c1, site: s1}\n",
		"d.yaml": "kind: Group\nmetadata: {fleet: lab, name: g}\nselector: {matchLabels: {x: y}}\n",
	})
	var got struct {
		Fleet string `json:"fleet"`
		Docs  []struct {
			Kind     Kind     `json:"kind"`
			Metadata Metadata `json:"metadata"`
		} `json:"docs"`
	}
	if err := json.Unmarshal(s.Canonical(), &got); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, d := range got.Docs {
		order = append(order, string(d.Kind)+" "+d.Metadata.Name)
	}
	want := []string{"Global ", "Group g", "Site s1", "Cluster c1"}
	if got.Fleet != "lab" || !cmp.Equal(order, want) {
		t.Errorf("fleet %q, order %q; want lab, %q", got.Fleet, order, want)
	}
	if strings.Contains(string(s.Canonical()), "a.yaml") {
		t.Error("the canonical form carries source files")
	}
}

func TestDigestChangesWithContent(t *testing.T) {
	t.Parallel()
	changed := cloneFiles(fleet)
	changed["groups/emea.yaml"] = strings.Replace(changed["groups/emea.yaml"], "v1.32.0", "v1.32.1", 1)
	if set(t, fleet).Digest() == set(t, changed).Digest() {
		t.Error("a changed version kept the digest")
	}
}

func TestParseFiles(t *testing.T) {
	t.Parallel()
	s, probs := ParseFiles([]SourceFile{
		{Path: "global.yaml", Data: []byte(header + "kind: Global\nmetadata: {fleet: lab}\n")},
		{Path: "sites/s1.yaml", Data: []byte(header + "kind: Site\nmetadata: {fleet: lab, name: s1}\nos: {sysctls: {a: {value: 1}}}\n")},
	})
	if probs.Err() != nil || s.Fleet != "lab" || len(s.Docs) != 2 {
		t.Fatalf("ParseFiles = %+v, %v", s, probs)
	}

	_, probs = ParseFiles([]SourceFile{
		{Path: "global.yaml", Data: []byte(header + "kind: Global\nmetadata: {fleet: lab}\n")},
		{Path: "sites/bad.yaml", Data: []byte(header + "kind: Site\nmetadata: {fleet: lab, name: s1}\nos: {nope: 1}\n")},
		{Path: "other.yaml", Data: []byte(header + "kind: Global\nmetadata: {fleet: other}\n")},
	})
	var where []string
	for _, p := range probs {
		where = append(where, p.File)
	}
	if !cmp.Equal(where, []string{"sites/bad.yaml", "other.yaml", "other.yaml"}) {
		t.Errorf("problems in %q:\n%v", where, probs)
	}
	if probs[0].Line != 4 {
		t.Errorf("first problem at line %d, want 4: %v", probs[0].Line, probs[0])
	}
}

func cloneFiles(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestDiff(t *testing.T) {
	t.Parallel()
	next := cloneFiles(fleet)
	next["groups/emea.yaml"] = strings.Replace(next["groups/emea.yaml"], "v1.32.0+rke2r1", "v1.33.4+rke2r1", 1)
	next["global.yaml"] = strings.Replace(next["global.yaml"], "telnet: {ensure: absent}", "telnet: {ensure: absent}, vim: {}", 1)
	next["global.yaml"] = strings.Replace(next["global.yaml"], `, vm.swappiness: {value: "10"}`, "", 1)
	delete(next, "sites/site-0042.yaml")
	next["sites/site-0043.yaml"] = "kind: Site\nmetadata: {fleet: retail, name: site-0043}\n"

	got := Diff(set(t, fleet), set(t, next))
	type row struct{ Scope, Op, Path, Old, New, File string }
	var rows []row
	for _, c := range got {
		rows = append(rows, row{c.Scope, string(c.Op), c.Path.String(), string(c.Old), string(c.New), c.File})
	}
	want := []row{
		{"Global", "add", "os.packages.vim", "", "{}", "global.yaml"},
		{"Global", "remove", "os.sysctls[vm.swappiness].value", `"10"`, "", "global.yaml"},
		{"Group emea", "change", "kubernetes.version", `"v1.32.0+rke2r1"`, `"v1.33.4+rke2r1"`, "groups/emea.yaml"},
		{"Site site-0042", "remove", "", rows0(t, got, "Site site-0042"), "", "sites/site-0042.yaml"},
		{"Site site-0043", "add", "", "", rows1(t, got, "Site site-0043"), "sites/site-0043.yaml"},
	}
	if diff := cmp.Diff(want, rows); diff != "" {
		t.Errorf("Diff (-want +got):\n%s", diff)
	}
	if got[2].Line != 5 {
		t.Errorf("change at line %d, want 5", got[2].Line)
	}
	if d := Diff(set(t, fleet), set(t, fleet)); len(d) != 0 {
		t.Errorf("Diff of equal sets = %v", d)
	}
}

// rows0 and rows1 return the whole-document value of a removed or added
// scope, and check it is the document's canonical JSON.
func rows0(t *testing.T, cs []Change, scope string) string {
	t.Helper()
	for _, c := range cs {
		if c.Scope == scope {
			if !json.Valid(c.Old) || !strings.Contains(string(c.Old), `"kind":"Site"`) {
				t.Errorf("removed document = %s", c.Old)
			}
			return string(c.Old)
		}
	}
	return ""
}

func rows1(t *testing.T, cs []Change, scope string) string {
	t.Helper()
	for _, c := range cs {
		if c.Scope == scope {
			if !json.Valid(c.New) || !strings.Contains(string(c.New), `"name":"site-0043"`) {
				t.Errorf("added document = %s", c.New)
			}
			return string(c.New)
		}
	}
	return ""
}

func TestDiffFromNothing(t *testing.T) {
	t.Parallel()
	got := Diff(nil, set(t, fleet))
	if len(got) != len(fleet) {
		t.Fatalf("Diff(nil, set) has %d changes, want one per document", len(got))
	}
	for _, c := range got {
		if c.Op != OpAdd || c.Path != nil {
			t.Errorf("change %+v, want a whole-document add", c)
		}
	}
}

func TestNeverChanges(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"global.yaml":   "kind: Global\nmetadata: {fleet: f}\nlabels: {blueprint.io/approval: usually}\n",
		"groups/l.yaml": "kind: Group\nmetadata: {fleet: f, name: lab}\nselector: {matchLabels: {env: lab}}\nlabels: {blueprint.io/approval: never}\n",
		"groups/o.yaml": "kind: Group\nmetadata: {fleet: f, name: other}\nselector: {matchLabels: {env: prod}}\n",
		"sites/s1.yaml": "kind: Site\nmetadata: {fleet: f, name: s1}\nlabels: {blueprint.io/approval: rarely}\n",
	}
	edit := func(name, body string) map[string]string {
		m := cloneFiles(base)
		if body == "" {
			delete(m, name)
		} else {
			m[name] = body
		}
		return m
	}
	noNever := cloneFiles(base)
	delete(noNever, "groups/l.yaml")
	globalNever := cloneFiles(noNever)
	globalNever["global.yaml"] = "kind: Global\nmetadata: {fleet: f}\nlabels: {blueprint.io/approval: never}\n"

	tests := []struct {
		name     string
		old, new map[string]string
		want     []string
	}{
		{"unrelated change", base, edit("groups/o.yaml", "kind: Group\nmetadata: {fleet: f, name: other}\nselector: {matchLabels: {env: qa}}\n"), nil},
		{"comment only", base, edit("sites/s1.yaml", "# hi\n"+base["sites/s1.yaml"]), nil},
		{"never added", noNever, base, []string{"Group lab"}},
		{"first revision with never", nil, base, []string{"Global", "Group lab", "Site s1"}},
		{"first revision without never", nil, noNever, nil},
		{"never removed", base, noNever, nil},
		{"usually changed to never", noNever, globalNever, []string{"Global"}},
		{"never group selector widened", base, edit("groups/l.yaml", "kind: Group\nmetadata: {fleet: f, name: lab}\nselector: {matchLabels: {env: prod}}\nlabels: {blueprint.io/approval: never}\n"), []string{"Group lab"}},
		{"never group priority raised", base, edit("groups/l.yaml", "kind: Group\nmetadata: {fleet: f, name: lab}\nselector: {matchLabels: {env: lab}}\npriority: 5\nlabels: {blueprint.io/approval: never}\n"), []string{"Group lab"}},
		{"override hiding never removed", base, edit("sites/s1.yaml", "kind: Site\nmetadata: {fleet: f, name: s1}\n"), []string{"Site s1"}},
		{"override's whole file removed", base, edit("sites/s1.yaml", ""), []string{"Site s1"}},
		{"override relaxed", base, edit("sites/s1.yaml", "kind: Site\nmetadata: {fleet: f, name: s1}\nlabels: {blueprint.io/approval: usually}\n"), []string{"Site s1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var old *Set
			if tt.old != nil {
				old = set(t, tt.old)
			}
			if got := NeverChanges(old, set(t, tt.new)); !cmp.Equal(got, tt.want) {
				t.Errorf("NeverChanges = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPathJSON(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(Change{Scope: "Global", Op: OpChange, Path: Path{"os", "sysctls", "vm.swappiness"}})
	if err != nil || !strings.Contains(string(raw), `"path":"os.sysctls[vm.swappiness]"`) {
		t.Fatalf("%s %v", raw, err)
	}
	var c Change
	if err = json.Unmarshal(raw, &c); err != nil || !cmp.Equal(c.Path, Path{"os", "sysctls", "vm.swappiness"}) {
		t.Errorf("round trip = %q, %v", c.Path, err)
	}
	if err = json.Unmarshal([]byte(`{"path":"a[b"}`), &c); err == nil {
		t.Error("a malformed path was accepted")
	}
}
