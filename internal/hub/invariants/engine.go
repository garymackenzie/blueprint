package invariants

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Evaluate checks every invariant the target's effective desired state
// enables against its observed state. The same inputs give the same
// report, byte for byte. A cancelled ctx gives an error and no report.
func Evaluate(ctx context.Context, lib *Library, eff *desired.Effective, v View) (*Report, error) {
	r := &Report{Fleet: eff.Fleet, Site: eff.Site, Cluster: eff.Cluster, Engine: EngineVersion, Results: []Result{}}
	stale := map[Mode]bool{}
	for _, a := range v.Agents() {
		stale[a.Mode] = stale[a.Mode] || a.Stale
	}
	names := make([]string, 0, len(eff.Spec.Invariants))
	for name, inv := range eff.Spec.Invariants {
		if inv != nil && !inv.Remove {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("evaluating invariants: %w", err)
		}
		r.Results = append(r.Results, evaluate(lib, eff, name, v, stale))
	}
	return r, nil
}

func evaluate(lib *Library, eff *desired.Effective, name string, v View, stale map[Mode]bool) Result {
	inv := eff.Spec.Invariants[name]
	res := Result{Rule: name, Status: StatusUnknown, Severity: Severity(inv.Severity), Source: source(eff, name)}
	rule, ok := lib.Rule(name)
	if !ok {
		if res.Severity == "" {
			res.Severity = SeverityHigh
		}
		res.Reason = "no such invariant in this hub's library"
		return res
	}
	info := rule.Info()
	res.Layer = info.Layer
	if res.Severity == "" {
		res.Severity = info.Severity
	}
	params, err := rule.Params(inv.Params, true)
	if err != nil {
		res.Reason = "invalid " + err.Error()
		return res
	}
	out := rule.Evaluate(v, params)
	out.result(&res)
	res.Stale = stale[info.Mode]
	return res
}

// source is the scope that enabled the rule: the one that wrote the entry
// itself, or else the first of the scopes that set something in it.
func source(eff *desired.Effective, name string) *desired.ScopeRef {
	key := desired.Path{"invariants", name}.String()
	if ref, ok := eff.Explain[key]; ok {
		return &ref
	}
	var keys []string
	for k := range eff.Explain {
		if strings.HasPrefix(k, key+".") || strings.HasPrefix(k, key+"[") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	ref := eff.Explain[keys[0]]
	return &ref
}
