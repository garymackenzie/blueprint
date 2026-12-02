package desired

import (
	"encoding/json"
	"slices"
)

// approvalSetting is what decides a document's part in a site's approval
// level: the label's value and, for a group, which sites it applies to and
// how it ranks.
type approvalSetting struct {
	Value    string    `json:"value"`
	Selector *Selector `json:"selector,omitempty"`
	Priority int       `json:"priority,omitempty"`
}

// approvalSettings maps each scope that sets blueprint.io/approval to its
// setting, as JSON for comparison.
func approvalSettings(s *Set) map[string]string {
	out := map[string]string{}
	for _, d := range s.sortedDocs() {
		v, ok := d.Labels[LabelApproval]
		if !ok {
			continue
		}
		a := approvalSetting{Value: v}
		if d.Kind == KindGroup {
			a.Selector, a.Priority = d.Selector, d.Priority
		}
		raw, _ := json.Marshal(a)
		out[scopeName(d)] = string(raw)
	}
	return out
}

// NeverChanges returns the scopes whose approval settings differ between
// old and new, when new sets blueprint.io/approval: never anywhere (PLAN
// §3.4, ADR-0023). A non-empty result means the change needs an admin. It
// covers indirect widening too: removing an override that hid an
// inherited never, or widening a never group's selector. old may be nil
// (the first revision).
func NeverChanges(old, new *Set) []string {
	if !slices.ContainsFunc(new.Docs, func(d Doc) bool { return d.Labels[LabelApproval] == "never" }) {
		return nil
	}
	before, after := approvalSettings(old), approvalSettings(new)
	var out []string
	for _, d := range append(old.sortedDocs(), new.sortedDocs()...) {
		name := scopeName(d)
		if before[name] != after[name] && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	rank := scopeOrder(old, new)
	slices.SortStableFunc(out, func(a, b string) int { return rank[a] - rank[b] })
	return out
}

// scopeOrder ranks the scopes of sets in scope order.
func scopeOrder(sets ...*Set) map[string]int {
	var docs []*Doc
	for _, s := range sets {
		docs = append(docs, s.sortedDocs()...)
	}
	sortDocs(docs)
	rank := map[string]int{}
	for i, d := range docs {
		if _, ok := rank[scopeName(d)]; !ok {
			rank[scopeName(d)] = i
		}
	}
	return rank
}
