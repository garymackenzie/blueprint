package render

import (
	"maps"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// manifest is one Kubernetes object: every field it sets is compared, or
// listed as unchecked when the agent doesn't report it.
func (b *builder) manifest(layer desired.Layer, from desired.Path, m *desired.Manifest) {
	key := manifestKey(m.Manifest)
	it := b.item(key, layer, from)
	it.Ignore = m.Ignore
	if _, watched := reported[key.Group+"/"+key.Kind]; !watched {
		it.NotReported = reasonNotWatched
		b.add(it)
		return
	}
	var ignored []desired.Path
	for _, text := range m.Ignore {
		if p, err := desired.ParsePath(text); err == nil { // Validate reports a malformed one
			ignored = append(ignored, p)
		}
	}
	mp := from.Child("manifest")
	for _, l := range manifestLeaves(m.Manifest, nil, nil) {
		if slices.ContainsFunc(ignored, l.path.HasPrefix) {
			continue // not compared: someone else owns it
		}
		if len(l.path) == 2 && l.path[0] == "metadata" && (l.path[1] == "name" || l.path[1] == "namespace") ||
			len(l.path) == 1 && (l.path[0] == "apiVersion" || l.path[0] == "kind") {
			continue // the key
		}
		src := slices.Concat(mp, l.desired)
		if ok, why := checkable(key, l.path); !ok {
			u := Unchecked{From: src.String(), Reason: why}
			if len(l.desired) < len(l.path) { // under a named list: say which item
				u.Path = l.path.String()
			}
			it.Unchecked = append(it.Unchecked, u)
			continue
		}
		b.expect(it, src, l.path.String(), OpEqual, "", l.value)
	}
	b.add(it)
}

// manifestKey is a manifest's reported key: API group, kind, namespace and
// name (Resolve checks they are there).
func manifestKey(m map[string]any) Key {
	av, _ := m["apiVersion"].(string)
	group, _, found := strings.Cut(av, "/")
	if !found {
		group = "" // the core group: "v1"
	}
	kind, _ := m["kind"].(string)
	meta, _ := m["metadata"].(map[string]any)
	ns, _ := meta["namespace"].(string)
	name, _ := meta["name"].(string)
	return Key{Group: group, Kind: kind, Namespace: ns, Name: name}
}

// manifestLeaf is a value a manifest sets: its path in the object (with
// name=x for named list items), the part of that path the desired state
// can address (up to the first list), and the value.
type manifestLeaf struct {
	path    desired.Path
	desired desired.Path
	value   any
}

func manifestLeaves(v any, p desired.Path, inList desired.Path) []manifestLeaf {
	switch t := v.(type) {
	case map[string]any:
		var out []manifestLeaf
		for _, k := range sortedKeys(t) {
			out = append(out, manifestLeaves(t[k], p.Child(k), inList)...)
		}
		return out
	case []any:
		if named(t) {
			if inList == nil {
				inList = p
			}
			var out []manifestLeaf
			for _, item := range t {
				m := item.(map[string]any)
				ip := p.Child("name=" + m["name"].(string))
				if len(m) == 1 { // only a name: the item must be there
					out = append(out, manifestLeaf{path: ip.Child("name"), desired: inList, value: m["name"]})
					continue
				}
				rest := maps.Clone(m)
				delete(rest, "name") // the path says it
				out = append(out, manifestLeaves(rest, ip, inList)...)
			}
			return out
		}
	}
	d := p
	if inList != nil {
		d = inList
	}
	return []manifestLeaf{{path: p, desired: d, value: v}}
}

// named reports whether every item of a list is a map with a string name
// (ADR-0020: such lists merge, and are compared, by name).
func named(l []any) bool {
	for _, it := range l {
		m, ok := it.(map[string]any)
		if !ok {
			return false
		}
		if _, ok := m["name"].(string); !ok {
			return false
		}
	}
	return len(l) > 0
}
