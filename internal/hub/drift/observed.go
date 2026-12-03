package drift

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// objKey identifies a reported object regardless of its API version
// (ADR-0020 §7).
type objKey struct {
	agent, group, kind, ns, name string
}

// observedObject is a reported object. Its body is never decoded whole:
// fields are looked up in the raw JSON (lookup).
type observedObject struct {
	key         objKey
	raw         json.RawMessage
	valid, done bool
	// top is the body's top-level members, indexed on first use: an
	// item's fields mostly share their first segment ("spec").
	top []rawMember
}

type rawMember struct{ key, value []byte }

// rawField is the raw value at p, as lookup finds it.
func (o *observedObject) rawField(p desired.Path) (json.RawMessage, bool) {
	if len(p) == 0 {
		return o.raw, true
	}
	if o.top == nil {
		o.top = make([]rawMember, 0, 4)
		if body := bytes.TrimLeft(o.raw, " \t\r\n"); len(body) > 0 && body[0] == '{' {
			eachMember(body, func(k, v []byte) bool {
				o.top = append(o.top, rawMember{k, v})
				return true
			})
		}
	}
	for _, m := range o.top { // the first of repeated keys, as member
		if isString(m.key, p[0]) {
			return lookup(m.value, p[1:])
		}
	}
	return nil, false
}

// field is the decoded value at p, as render.Field returns it. The body
// must be valid (ok): the value isn't checked again.
func (o *observedObject) field(p desired.Path) (any, bool) {
	v, found := o.rawField(p)
	if !found {
		return nil, false
	}
	got, _ := decodeValid(v, 0)
	return got, true
}

func newObserved(k objKey, raw json.RawMessage) *observedObject {
	return &observedObject{key: k, raw: raw}
}

// ok reports whether the body is a JSON object, checked once.
func (o *observedObject) ok() bool {
	if !o.done {
		trimmed := bytes.TrimLeft(o.raw, " \t\r\n")
		o.valid = json.Valid(o.raw) && len(trimmed) > 0 && trimmed[0] == '{'
		o.done = true
	}
	return o.valid
}

// owned reports whether the object has owner references (a ReplicaSet's
// Pods): its owner is what desired state describes.
func (o *observedObject) owned() bool {
	if !bytes.Contains(o.raw, []byte(`"ownerReferences"`)) {
		return false // most objects: nothing to walk
	}
	// Not validated first: lookup is safe on any bytes, and bodies come
	// from jsonb anyway.
	refs, found := lookup(o.raw, desired.Path{"metadata", "ownerReferences"})
	return found && nonEmptyList(refs)
}

// observed is a target's reported objects, found by binary search in
// the View's sorted lists: nothing is copied or indexed per object, so a
// comparison costs what it looks at.
type observed struct {
	// byKind lists each group/kind's objects: one list per API version,
	// in Kinds order, each sorted by agent, namespace and name (View).
	byKind map[[2]string][][]invariants.Object
	// coverage is the cluster agent's watch state by "group/kind"; nil
	// when it reports none.
	coverage map[string]string
}

// The node agent's and the cluster agent's summaries.
const (
	summaryGroup = "observe.blueprint.dev"
	statusKind   = "ClusterAgentStatus" // observe.StatusKind
	statusName   = "cluster"
)

func groupOf(apiVersion string) string {
	if g, _, found := strings.Cut(apiVersion, "/"); found {
		return g
	}
	return "" // the core group: "v1"
}

func index(v invariants.View, cluster *invariants.Agent) observed {
	o := observed{byKind: map[[2]string][][]invariants.Object{}}
	for _, kind := range v.Kinds() {
		k := [2]string{groupOf(kind[0]), kind[1]}
		o.byKind[k] = append(o.byKind[k], v.Objects(kind[0], kind[1]))
	}
	if cluster != nil {
		if ob, ok := o.get(objKey{agent: cluster.ID, group: summaryGroup, kind: statusKind, name: statusName}); ok {
			o.coverage = coverageOf(ob)
		}
	}
	return o
}

func byAgentNsName(ob invariants.Object, k objKey) int {
	return cmp.Or(strings.Compare(ob.Agent, k.agent), strings.Compare(ob.Namespace, k.ns), strings.Compare(ob.Name, k.name))
}

// get finds an object under any API version: the first, in order, when
// it is reported under several.
func (o observed) get(k objKey) (*observedObject, bool) {
	for _, list := range o.byKind[[2]string{k.group, k.kind}] {
		if i, found := slices.BinarySearchFunc(list, k, byAgentNsName); found {
			return newObserved(k, list[i].Body), true
		}
	}
	return nil, false
}

// each calls fn with every object of group/kind, or only agent's if
// agent isn't "", once each whatever its API versions. fn must not keep
// the object: it is reused.
func (o observed) each(agent, group, kind string, fn func(*observedObject)) {
	lists := o.byKind[[2]string{group, kind}]
	var seen map[objKey]bool
	if len(lists) > 1 {
		seen = map[objKey]bool{}
	}
	ob := &observedObject{} // one for all: fn mustn't keep it
	for _, list := range lists {
		if agent != "" {
			lo, _ := slices.BinarySearchFunc(list, objKey{agent: agent}, byAgentNsName)
			hi, _ := slices.BinarySearchFunc(list[lo:], agent, func(ob invariants.Object, a string) int {
				if ob.Agent == a {
					return -1
				}
				return strings.Compare(ob.Agent, a)
			})
			list = list[lo : lo+hi]
		}
		for _, obj := range list {
			k := objKey{agent: obj.Agent, group: group, kind: kind, ns: obj.Namespace, name: obj.Name}
			if seen != nil {
				if seen[k] {
					continue
				}
				seen[k] = true
			}
			*ob = observedObject{key: k, raw: obj.Body}
			fn(ob)
		}
	}
}

// kinds lists the reported group/kinds, sorted.
func (o observed) kinds() [][2]string {
	out := make([][2]string, 0, len(o.byKind))
	for k := range o.byKind {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	return out
}

// coverageOf reads the cluster agent's watch coverage (ADR-0026); nil if
// it reports none or it doesn't decode.
func coverageOf(ob *observedObject) map[string]string {
	var st struct {
		Kinds []struct {
			Group string `json:"group"`
			Kind  string `json:"kind"`
			State string `json:"state"`
		} `json:"kinds"`
	}
	if json.Unmarshal(ob.raw, &st) != nil {
		return nil
	}
	out := map[string]string{}
	for _, k := range st.Kinds {
		out[k.Group+"/"+k.Kind] = k.State
	}
	return out
}

// Why a cluster kind can't be seen.
const (
	reasonNoCoverage     = "the cluster agent doesn't say which kinds it watches (upgrade it)"
	reasonExcluded       = "the site's watch list excludes this kind"
	reasonWatchFailed    = "the cluster agent couldn't watch this kind"
	reasonKindNotWatched = "the cluster agent doesn't watch this kind"
)

// covered reports whether the cluster agent would report an object of
// group/kind if it existed, and if not, why. A kind whose API isn't
// served is covered: nothing of it exists.
func (o observed) covered(group, kind string) (bool, string) {
	if o.coverage == nil {
		return false, reasonNoCoverage
	}
	switch o.coverage[group+"/"+kind] {
	case "watched", "absent":
		return true, ""
	case "excluded":
		return false, reasonExcluded
	case "unavailable":
		return false, reasonWatchFailed
	}
	return false, reasonKindNotWatched
}
