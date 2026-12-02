package desired

import "sort"

// index is a Set's documents by scope, with each document's tree and
// leaves, built once: resolving 20k targets must not scan every document
// or re-encode it for each one (#31).
type index struct {
	global   []*Doc
	groups   []*Doc // by ascending priority, then name
	sites    map[string][]*Doc
	clusters map[[2]string][]*Doc // by site, cluster
	trees    map[*Doc]map[string]any
	leaves   map[*Doc][]leaf
}

// index returns the set's index, building it on first use. A Set must not
// change once it has been used.
func (s *Set) index() *index {
	s.once.Do(func() {
		x := &index{
			sites:    map[string][]*Doc{},
			clusters: map[[2]string][]*Doc{},
			trees:    make(map[*Doc]map[string]any, len(s.Docs)),
			leaves:   make(map[*Doc][]leaf, len(s.Docs)),
		}
		for i := range s.Docs {
			d := &s.Docs[i]
			switch d.Kind {
			case KindGlobal:
				x.global = append(x.global, d)
			case KindGroup:
				if d.Selector != nil {
					x.groups = append(x.groups, d)
				}
			case KindSite:
				x.sites[d.Metadata.Name] = append(x.sites[d.Metadata.Name], d)
			case KindCluster:
				k := [2]string{d.Metadata.Site, d.Metadata.Name}
				x.clusters[k] = append(x.clusters[k], d)
			}
			x.trees[d] = tree(d)
			x.leaves[d] = leaves(x.trees[d], nil, nil)
		}
		sort.SliceStable(x.groups, func(i, j int) bool {
			a, b := x.groups[i], x.groups[j]
			return a.Priority < b.Priority || a.Priority == b.Priority && a.Metadata.Name < b.Metadata.Name
		})
		s.idx = x
	})
	return s.idx
}
