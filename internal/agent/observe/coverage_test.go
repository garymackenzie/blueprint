package observe

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestStatusResource(t *testing.T) {
	t.Parallel()
	kinds := DefaultKinds()
	a, err := StatusResource([]KindCoverage{kinds[1].Coverage(CoverageExcluded), kinds[0].Coverage(CoverageWatched)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := StatusResource([]KindCoverage{kinds[0].Coverage(CoverageWatched), kinds[1].Coverage(CoverageExcluded)})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"kinds":[{"version":"v1","kind":"Namespace","state":"excluded"},{"version":"v1","kind":"Node","state":"watched"}],"metadata":{"name":"cluster"}}`
	if string(a.GetJson()) != want || a.GetResourceVersion() != b.GetResourceVersion() {
		t.Errorf("status = %s (%s), other order %s; want %s, the same either way", a.GetJson(), a.GetResourceVersion(), b.GetResourceVersion(), want)
	}
	k := a.GetKey()
	if k.GetApiVersion() != SummaryAPIVersion || k.GetKind() != StatusKind || k.GetName() != StatusName || k.GetNamespace() != "" {
		t.Errorf("key = %v", k)
	}
	empty, err := StatusResource(nil)
	if err != nil || string(empty.GetJson()) != `{"kinds":[],"metadata":{"name":"cluster"}}` {
		t.Errorf("empty status = %s, %v", empty.GetJson(), err)
	}
}

func TestExcludedKinds(t *testing.T) {
	t.Parallel()
	all := DefaultKinds()
	selected, err := SelectKinds(all, []string{"pod", "ConfigMap"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, k := range ExcludedKinds(all, selected) {
		got = append(got, k.Kind)
	}
	if diff := cmp.Diff([]string{"ConfigMap", "Pod"}, got); diff != "" {
		t.Errorf("excluded (-want +got):\n%s", diff)
	}
}
