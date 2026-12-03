package drift

import (
	"fmt"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Checklist is a render made ready to compare: its body decoded and its
// expected fields parsed. Targets with the same documents share a render
// (ADR-0024), so the service prepares each digest once and compares every
// target that has it. Nothing changes a Checklist once prepared, so it is
// safe for concurrent use.
type Checklist struct {
	digest string
	body   *render.Rendered
	checks map[*render.Item][]check
	// described are the cluster items' keys, for exclusive namespaces.
	described map[objKey]bool
	// nsLayers is the layer of each Namespace item.
	nsLayers  map[string]desired.Layer
	unchecked map[desired.Layer]int
	// invariants are the rendered invariants, ready to evaluate.
	invariants map[string]invariants.Config
}

// check is one expected field of an item, parsed once.
type check struct {
	f       field
	path    desired.Path
	ok      bool // false: a malformed checklist entry
	ignored bool
}

// Prepare decodes and parses st, which must be a valid render.
func Prepare(st render.Stored) (*Checklist, error) {
	if st.Status != render.StatusOK {
		return nil, fmt.Errorf("%w: %v is %s", ErrNotComparable, st.ID, st.Status)
	}
	body, err := st.Decode()
	if err != nil {
		return nil, fmt.Errorf("%w: %v: %w", ErrNotComparable, st.ID, err)
	}
	l := &Checklist{
		digest: st.Digest, body: body, checks: make(map[*render.Item][]check, len(body.Items)),
		described: map[objKey]bool{}, nsLayers: map[string]desired.Layer{}, unchecked: map[desired.Layer]int{},
		invariants: make(map[string]invariants.Config, len(body.Invariants)),
	}
	for name, inv := range body.Invariants {
		source := inv.SetBy
		l.invariants[name] = invariants.Config{Params: inv.Params, Severity: invariants.Severity(inv.Severity), Source: &source}
	}
	for i := range body.Items {
		it := &body.Items[i]
		l.checks[it] = parseChecks(it)
		if it.Nodes == render.OnCluster {
			l.described[objKey{group: it.Key.Group, kind: it.Key.Kind, ns: it.Key.Namespace, name: it.Key.Name}] = true
			if it.Key.Group == "" && it.Key.Kind == "Namespace" {
				l.nsLayers[it.Key.Name] = it.Layer
			}
		}
		l.unchecked[it.Layer] += len(it.Unchecked)
	}
	for _, u := range body.Unchecked {
		if p, err := desired.ParsePath(u.From); err == nil && len(p) > 0 {
			if layer := desired.SectionLayer(p[0]); layer != desired.LayerUnspecified {
				l.unchecked[layer]++
			}
		}
	}
	return l, nil
}

// Digest is the digest of the render it was prepared from.
func (l *Checklist) Digest() string { return l.digest }

func parseChecks(it *render.Item) []check {
	var ignore []desired.Path
	for _, text := range it.Ignore {
		if p, err := desired.ParsePath(text); err == nil {
			ignore = append(ignore, p)
		}
	}
	cs := make([]check, 0, len(it.Expect))
	for _, e := range it.Expect {
		f, p, ok := newField(it.Key, e)
		f.Expect = e
		cs = append(cs, check{f: f, path: p, ok: ok, ignored: ok && ignored(p, ignore)})
	}
	return cs
}
