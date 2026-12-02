package desired

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Target is what to resolve desired state for: a cluster, or a site's
// nodes that haven't joined one (Cluster empty).
type Target struct {
	Site, Cluster string
	// SiteLabels are the site's inventory labels, for group selectors.
	SiteLabels map[string]string
}

// ScopeRef says which document set a value, and where.
type ScopeRef struct {
	Scope string `json:"scope"` // "Global", "Group asia", "Site site-0042", ...
	File  string `json:"file,omitempty"`
	Line  int    `json:"line,omitempty"`
}

// Effective is the merged desired state for one target. Its JSON encoding
// is deterministic: the same set and target give the same bytes.
type Effective struct {
	Fleet   string            `json:"fleet"`
	Site    string            `json:"site"`
	Cluster string            `json:"cluster,omitempty"`
	Scopes  []string          `json:"scopes"` // the chain applied, most general first
	Labels  map[string]string `json:"labels,omitempty"`
	Spec    Spec              `json:"spec"`
	// Explain maps each value's path to the document that set it.
	Explain map[string]ScopeRef `json:"explain"`
}

// Collections: maps whose values are entries that may say remove: true.
// Free-form subtrees: Helm values, manifests and config, where a list of
// items that all have a string "name" merges by name (ADR-0020).
var (
	collections = [][]string{
		{"firmware"},
		{"firmware", "*", "components"},
		{"os", "packages|sysctls|units|files"},
		{"csi"},
		{"operators|workloads", "charts|manifests|namespaces"},
		{"invariants"},
	}
	freeForm = [][]string{
		{"kubernetes", "config"},
		{"cni", "config"},
		{"firmware", "*", "bios", "attributes"},
		{"csi", "*", "settings"},
		{"operators|workloads", "charts", "*", "values"},
		{"operators|workloads", "manifests", "*", "manifest"},
		{"invariants", "*", "params"},
	}
)

// matches reports whether p matches pattern exactly, or starts with it
// when prefix is set. A pattern segment is "*" or "a|b|...".
func matches(p Path, pattern []string, prefix bool) bool {
	if len(p) < len(pattern) || !prefix && len(p) != len(pattern) {
		return false
	}
	for i, seg := range pattern {
		if seg != "*" && !slices.Contains(strings.Split(seg, "|"), p[i]) {
			return false
		}
	}
	return true
}

func matchesAny(p Path, patterns [][]string, prefix bool) bool {
	return slices.ContainsFunc(patterns, func(pat []string) bool { return matches(p, pat, prefix) })
}

// tree is a document's labels and sections as JSON values.
func tree(d *Doc) map[string]any {
	raw, _ := json.Marshal(d.Spec) // plain data: can't fail
	t := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&t)
	if len(d.Labels) > 0 {
		labels := map[string]any{}
		for k, v := range d.Labels {
			labels[k] = v
		}
		t["labels"] = labels
	}
	return t
}

// removed reports whether v is an entry saying remove: true.
func removed(v any) bool {
	m, ok := v.(map[string]any)
	return ok && m["remove"] == true
}

// leaf is a value a document sets (or an entry it removes).
type leaf struct {
	path   Path
	value  string // JSON
	remove bool
}

// leaves lists what t sets, in path order.
func leaves(t map[string]any, p Path, out []leaf) []leaf {
	for _, k := range sortedKeys(t) {
		kp, v := p.Child(k), t[k]
		switch {
		case matchesAny(p, collections, false) && removed(v):
			out = append(out, leaf{path: kp, remove: true})
		case isMap(v) && len(v.(map[string]any)) > 0:
			out = leaves(v.(map[string]any), kp, out)
		default:
			raw, _ := json.Marshal(v)
			out = append(out, leaf{path: kp, value: string(raw)})
		}
	}
	return out
}

func isMap(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}

// overlap reports whether two paths are the same or one contains the other.
func overlap(a, b Path) bool { return a.HasPrefix(b) || b.HasPrefix(a) }

type lock struct {
	path Path
	doc  *Doc
	idx  int
}

// resolver merges a chain of documents for one target.
type resolver struct {
	result  map[string]any
	explain map[string]*Doc
	rank    map[*Doc]int // position in the chain: higher is more specific
	locks   []lock
	probs   ValidationErrors
}

// Chain returns the documents that apply to t, most general first:
// Global, the matching Groups by ascending priority (then name), the Site,
// then the Cluster. Groups of equal priority share a step.
func (s *Set) Chain(t Target) [][]*Doc {
	var global, site, cluster []*Doc
	var groups []*Doc
	for i := range s.Docs {
		d := &s.Docs[i]
		switch {
		case d.Kind == KindGlobal:
			global = append(global, d)
		case d.Kind == KindGroup && d.Selector != nil && d.Selector.Matches(t.SiteLabels):
			groups = append(groups, d)
		case d.Kind == KindSite && d.Metadata.Name == t.Site:
			site = append(site, d)
		case d.Kind == KindCluster && t.Cluster != "" && d.Metadata.Site == t.Site && d.Metadata.Name == t.Cluster:
			cluster = append(cluster, d)
		}
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		return a.Priority < b.Priority || a.Priority == b.Priority && a.Metadata.Name < b.Metadata.Name
	})
	var steps [][]*Doc
	if len(global) > 0 {
		steps = append(steps, global)
	}
	for i, g := range groups {
		if i > 0 && groups[i-1].Priority == g.Priority {
			steps[len(steps)-1] = append(steps[len(steps)-1], g)
		} else {
			steps = append(steps, []*Doc{g})
		}
	}
	for _, st := range [][]*Doc{site, cluster} {
		if len(st) > 0 {
			steps = append(steps, st)
		}
	}
	return steps
}

// Resolve merges the documents that apply to t into its effective desired
// state (ADR-0020): maps merge by key, scalars and typed lists are replaced
// by the more specific scope, remove: true drops an inherited entry, locks
// stop lower scopes, and equal-priority groups that disagree are an error.
// The set should have passed NewSet.
func (s *Set) Resolve(t Target) (*Effective, ValidationErrors) {
	r := &resolver{result: map[string]any{}, explain: map[string]*Doc{}, rank: map[*Doc]int{}}
	eff := &Effective{Fleet: s.Fleet, Site: t.Site, Cluster: t.Cluster, Explain: map[string]ScopeRef{}}
	for _, step := range s.Chain(t) {
		trees := make([]map[string]any, len(step))
		for i, d := range step {
			trees[i] = tree(d)
			r.rank[d] = len(r.rank)
			eff.Scopes = append(eff.Scopes, scopeName(d))
		}
		r.conflicts(step, trees)
		for i, d := range step {
			r.checkLocks(d, trees[i])
		}
		for i, d := range step {
			r.merge(r.result, trees[i], nil, d)
		}
		for _, d := range step {
			r.addLocks(d)
		}
	}
	if labels, ok := r.result["labels"].(map[string]any); ok {
		eff.Labels = map[string]string{}
		for k, v := range labels {
			eff.Labels[k], _ = v.(string)
		}
		delete(r.result, "labels")
	}
	raw, _ := json.Marshal(r.result)
	if err := json.Unmarshal(raw, &eff.Spec); err != nil { // merging typed trees keeps their types: a bug
		r.probs = append(r.probs, ValidationError{Msg: fmt.Sprintf("decoding the merged state: %v", err)})
	}
	for p, d := range r.explain {
		pp, _ := ParsePath(p)
		eff.Explain[p] = ScopeRef{Scope: scopeName(d), File: fileOf(d), Line: d.Source.At(pp).Line}
	}
	r.complete(&eff.Spec)
	return eff, r.probs
}

func fileOf(d *Doc) string {
	if d.Source == nil {
		return ""
	}
	return d.Source.File
}

// conflicts reports equal-priority groups that set the same path
// differently, once per pair.
func (r *resolver) conflicts(step []*Doc, trees []map[string]any) {
	ls := make([][]leaf, len(trees))
	for i, t := range trees {
		ls[i] = leaves(t, nil, nil)
	}
	for i := range step {
		for j := i + 1; j < len(step); j++ {
			if a, b, ok := firstConflict(ls[i], ls[j]); ok {
				r.probs = append(r.probs, problemAt(step[j].Source, b,
					"%s and %s (both priority %d) set %s differently; give one a higher priority",
					scopeName(step[j]), scopeName(step[i]), step[i].Priority, shorter(a, b)))
			}
		}
	}
}

func firstConflict(as, bs []leaf) (Path, Path, bool) {
	for _, a := range as {
		for _, b := range bs {
			if !overlap(a.path, b.path) {
				continue
			}
			if len(a.path) < len(b.path) && a.value == "{}" || len(b.path) < len(a.path) && b.value == "{}" {
				continue // an empty entry merges into the other without changing it
			}
			if len(a.path) != len(b.path) || a.remove != b.remove || a.value != b.value {
				return a.path, b.path, true
			}
		}
	}
	return nil, nil, false
}

func shorter(a, b Path) Path {
	if len(a) < len(b) {
		return a
	}
	return b
}

// checkLocks reports what d sets or removes under, at or above a lock
// from a more general scope, once per lock.
func (r *resolver) checkLocks(d *Doc, t map[string]any) {
	ls := leaves(t, nil, nil)
	for _, l := range r.locks {
		for _, lf := range ls {
			if lf.value != "{}" && overlap(lf.path, l.path) {
				r.probs = append(r.probs, problemAt(d.Source, lf.path, "locked by %s (%s)", lockWhere(l), l.path))
				break
			}
		}
	}
}

func lockWhere(l lock) string {
	if l.doc.Source == nil {
		return scopeName(l.doc)
	}
	pos := l.doc.Source.At(Path{"locks", fmt.Sprint(l.idx)})
	return fmt.Sprintf("%s:%d", l.doc.Source.File, pos.Line)
}

// addLocks activates d's locks for the scopes below it. A lock must name
// something d or a more general scope sets.
func (r *resolver) addLocks(d *Doc) {
	for i, text := range d.Locks {
		p, err := ParsePath(text)
		if err != nil {
			continue // Validate reports it
		}
		if !exists(r.result, p) {
			r.probs = append(r.probs, problemAt(d.Source, Path{"locks", fmt.Sprint(i)}, "%s is not set by this or a more general scope", p))
			continue
		}
		r.locks = append(r.locks, lock{path: p, doc: d, idx: i})
	}
}

func exists(t map[string]any, p Path) bool {
	var cur any = t
	for _, seg := range p {
		m, ok := cur.(map[string]any)
		if !ok {
			return false
		}
		if cur, ok = m[seg]; !ok {
			return false
		}
	}
	return true
}

// merge merges src (from document d) into dst at path p.
func (r *resolver) merge(dst, src map[string]any, p Path, d *Doc) {
	for _, k := range sortedKeys(src) {
		kp, sv := p.Child(k), src[k]
		old, had := dst[k]
		dm, dstIsMap := old.(map[string]any)
		if dstIsMap && !isMap(sv) || matchesAny(p, collections, false) && removed(sv) {
			r.forget(kp) // a replaced map's explanations go with it
		}
		if matchesAny(p, collections, false) && removed(sv) {
			delete(dst, k)
			continue
		}
		sm, srcIsMap := sv.(map[string]any)
		switch {
		case srcIsMap && dstIsMap: // an empty entry adds nothing to an inherited one
			r.merge(dm, sm, kp, d)
		case srcIsMap:
			delete(r.explain, kp.String())
			nm := map[string]any{}
			dst[k] = nm
			if len(sm) == 0 {
				r.explain[kp.String()] = d
			}
			r.merge(nm, sm, kp, d)
		default:
			if l, ok := sv.([]any); ok && had && matchesAny(kp, freeForm, true) {
				sv = mergeNamed(old, l)
			}
			dst[k] = sv
			r.explain[kp.String()] = d
		}
	}
}

// forget drops the explanations at and under p (a value being replaced).
func (r *resolver) forget(p Path) {
	text := p.String()
	for k := range r.explain {
		if k == text || strings.HasPrefix(k, text+".") || strings.HasPrefix(k, text+"[") {
			delete(r.explain, k)
		}
	}
}

// mergeNamed merges a free-form list into the inherited one by "name"
// when every item of both has a string name; otherwise src replaces it.
func mergeNamed(dstV any, src []any) []any {
	dst, ok := dstV.([]any)
	if !ok || !named(dst) || !named(src) {
		return src
	}
	out := slices.Clone(dst)
	for _, item := range src {
		sm := item.(map[string]any)
		i := slices.IndexFunc(out, func(o any) bool { return o.(map[string]any)["name"] == sm["name"] })
		if i < 0 {
			out = append(out, item)
			continue
		}
		merged := deepCopy(out[i].(map[string]any))
		deepMerge(merged, sm)
		out[i] = merged
	}
	return out
}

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

func deepCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if vm, ok := v.(map[string]any); ok {
			v = deepCopy(vm)
		}
		out[k] = v
	}
	return out
}

// deepMerge merges src into dst inside a free-form value.
func deepMerge(dst, src map[string]any) {
	for k, sv := range src {
		dm, dok := dst[k].(map[string]any)
		sm, sok := sv.(map[string]any)
		switch {
		case dok && sok:
			deepMerge(dm, sm)
		case sok:
			dst[k] = deepCopy(sm)
		default:
			if l, ok := sv.([]any); ok {
				sv = mergeNamed(dst[k], l)
			}
			dst[k] = sv
		}
	}
}
