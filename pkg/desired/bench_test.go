package desired

import (
	"fmt"
	"testing"
)

// bigSet is a fleet with a Global, 20 groups and a Site document for each
// of sites sites: resolving one target must not cost in proportion to the
// number of documents (#31).
func bigSet(b *testing.B, sites int) *Set {
	b.Helper()
	docs := []Doc{{
		APIVersion: APIVersion, Kind: KindGlobal, Metadata: Metadata{Fleet: "f"},
		Spec: Spec{OS: &OS{
			Packages: map[string]*Package{"chrony": {}, "openssh": {Version: ">= 9.6p1"}},
			Sysctls:  map[string]*Sysctl{"vm.swappiness": {Value: "10"}, "net.ipv4.ip_forward": {Value: "1"}},
		}},
	}}
	for g := range 20 {
		docs = append(docs, Doc{
			APIVersion: APIVersion, Kind: KindGroup, Metadata: Metadata{Fleet: "f", Name: fmt.Sprintf("g%02d", g)}, Priority: g,
			Selector: &Selector{MatchLabels: map[string]string{"region": fmt.Sprintf("r%d", g%5)}},
			Spec:     Spec{OS: &OS{Sysctls: map[string]*Sysctl{fmt.Sprintf("g%d.key", g): {Value: "1"}}}},
		})
	}
	for i := range sites {
		docs = append(docs, Doc{
			APIVersion: APIVersion, Kind: KindSite, Metadata: Metadata{Fleet: "f", Name: fmt.Sprintf("site-%05d", i)},
			Spec: Spec{OS: &OS{Packages: map[string]*Package{"tcpdump": {}}}},
		})
	}
	s, probs := NewSet(docs)
	if probs.Err() != nil {
		b.Fatal(probs)
	}
	return s
}

func BenchmarkResolve(b *testing.B) {
	for _, sites := range []int{100, 5000} {
		b.Run(fmt.Sprintf("site-docs=%d", sites), func(b *testing.B) {
			s := bigSet(b, sites)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				t := Target{Site: fmt.Sprintf("site-%05d", i%sites), SiteLabels: map[string]string{"region": fmt.Sprintf("r%d", i%5)}}
				if _, probs := s.Resolve(t); probs.Err() != nil {
					b.Fatal(probs)
				}
				i++
			}
		})
	}
}
