package desired

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// step is a TraceStep in a test's shorthand: "action scope file:line value".
func step(s TraceStep) string {
	out := fmt.Sprintf("%s %s %s:%d", s.Action, s.Scope, s.File, s.Line)
	if s.Value != nil {
		out += " " + string(s.Value)
	}
	return out
}

func TestTrace(t *testing.T) {
	t.Parallel()
	files := map[string]string{}
	for k, v := range fleet {
		files[k] = v
	}
	files["global.yaml"] += "locks: [\"os.sysctls[net.ipv4.ip_forward]\"]\n"
	s := set(t, files)
	emea := Target{Site: "site-0007", SiteLabels: map[string]string{"region": "emea"}}
	tests := []struct {
		name   string
		target Target
		path   string
		want   []string
	}{
		{
			name: "set, overridden by a group, then by the cluster", target: asia, path: "kubernetes.version",
			want: []string{
				`set Global global.yaml:9 "v1.33.4+rke2r1"`,
				`override Group asia groups/asia.yaml:7 "v1.33.4+k3s1"`,
				`override Cluster site-0042/edge-1 sites/site-0042/edge-1.yaml:4 "v1.33.5+k3s1"`,
			},
		},
		{
			name: "a map merged at a lower scope", target: asia, path: "kubernetes.config",
			want: []string{
				`set Global global.yaml:9 {"disable":["traefik"]}`,
				`merge Cluster site-0042/edge-1 sites/site-0042/edge-1.yaml:4 {"disable":["servicelb"]}`,
			},
		},
		{
			name: "removed by the site", target: asia, path: "os.sysctls[vm.swappiness]",
			want: []string{
				`set Global global.yaml:8 {"value":"10"}`,
				`remove Site site-0042 sites/site-0042.yaml:8`,
			},
		},
		{
			name: "a field of a removed entry", target: asia, path: "os.sysctls[vm.swappiness].value",
			want: []string{
				`set Global global.yaml:8 "10"`,
				`remove Site site-0042 sites/site-0042.yaml:8`,
			},
		},
		{
			name: "set and locked", target: emea, path: "os.sysctls[net.ipv4.ip_forward].value",
			want: []string{
				`set Global global.yaml:8 "1"`,
				`lock Global global.yaml:18`,
			},
		},
		{
			name: "an empty entry at a lower scope", target: asia, path: "os.packages.chrony",
			want: []string{
				`set Global global.yaml:7 {"version":">= 4.5"}`,
				`merge Site site-0042 sites/site-0042.yaml:7 {}`,
			},
		},
		{name: "never set", target: asia, path: "os.sysctls[kernel.panic]"},
		{name: "a group that doesn't match is not in the chain", target: emea, path: "kubernetes.distribution", want: []string{`set Global global.yaml:9 "rke2"`}},
		{name: "a policy label", target: asia, path: "labels[blueprint.io/approval]", want: []string{
			`set Global global.yaml:4 "usually"`,
			`override Site site-0042 sites/site-0042.yaml:4 "always"`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := ParsePath(tt.path)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, st := range s.Trace(tt.target, p) {
				got = append(got, step(st))
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Trace(%s) (-want +got):\n%s", tt.path, diff)
			}
		})
	}
}

// The last step that sets a leaf names the same scope as Resolve's explain.
func TestTraceAgreesWithExplain(t *testing.T) {
	t.Parallel()
	s := set(t, fleet)
	eff, probs := s.Resolve(asia)
	if probs.Err() != nil {
		t.Fatal(probs)
	}
	for path, ref := range eff.Explain {
		p, err := ParsePath(path)
		if err != nil {
			t.Fatal(err)
		}
		steps := s.Trace(asia, p)
		if len(steps) == 0 {
			t.Errorf("Trace(%s) is empty; explain says %s", path, ref.Scope)
			continue
		}
		last := steps[len(steps)-1]
		if last.Action == TraceRemove || last.Scope != ref.Scope {
			t.Errorf("Trace(%s) ends with %s; explain says %s", path, step(last), ref.Scope)
		}
	}
}

func TestTraceWithoutSources(t *testing.T) {
	t.Parallel()
	s := &Set{Fleet: "f", Docs: []Doc{{Kind: KindGlobal, Metadata: Metadata{Fleet: "f"}, Spec: Spec{OS: &OS{Sysctls: map[string]*Sysctl{"a": {Value: "1"}}}}}}}
	got := s.Trace(Target{Site: "s"}, Path{"os", "sysctls", "a", "value"})
	want := []TraceStep{{ScopeRef: ScopeRef{Scope: "Global"}, Action: TraceSet, Value: json.RawMessage(`"1"`)}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// Resolving uses each document's cached tree; it must not change it.
func TestResolveLeavesCachedTreesAlone(t *testing.T) {
	t.Parallel()
	s := set(t, fleet)
	before := map[*Doc]string{}
	idx := s.index()
	for d, tr := range idx.trees {
		raw, _ := json.Marshal(tr)
		before[d] = string(raw)
	}
	first, _ := s.Resolve(asia)
	second, _ := s.Resolve(asia)
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	if string(a) != string(b) {
		t.Fatalf("resolving twice differs:\n%s\n%s", a, b)
	}
	for d, tr := range idx.trees {
		raw, _ := json.Marshal(tr)
		if string(raw) != before[d] {
			t.Errorf("%s's cached tree changed:\n%s\n%s", scopeName(d), before[d], raw)
		}
	}
}

func TestChainUsesTheIndex(t *testing.T) {
	t.Parallel()
	s := set(t, fleet)
	name := func(steps [][]*Doc) string {
		var out []string
		for _, st := range steps {
			var names []string
			for _, d := range st {
				names = append(names, scopeName(d))
			}
			out = append(out, strings.Join(names, "+"))
		}
		return strings.Join(out, " > ")
	}
	for target, want := range map[*Target]string{
		&asia: "Global > Group asia > Site site-0042 > Cluster site-0042/edge-1",
		{Site: "site-0042", SiteLabels: asia.SiteLabels}: "Global > Group asia > Site site-0042",
		{Site: "site-0042", Cluster: "other"}:            "Global > Site site-0042",
		{Site: "edge-1", Cluster: "site-0042"}:           "Global",
	} {
		if got := name(s.Chain(*target)); got != want {
			t.Errorf("Chain(%+v) = %s, want %s", *target, got, want)
		}
	}
}
