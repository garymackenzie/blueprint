package desired

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// TraceAction is what one scope did to a traced path.
type TraceAction string

// Trace actions.
const (
	// TraceSet is the first value in the chain.
	TraceSet TraceAction = "set"
	// TraceOverride replaces the inherited value.
	TraceOverride TraceAction = "override"
	// TraceMerge merges a map into the inherited map.
	TraceMerge TraceAction = "merge"
	// TraceRemove drops the inherited entry (remove: true on it or on the
	// collection entry that holds it).
	TraceRemove TraceAction = "remove"
	// TraceLock locks the path, or a path above or below it, for lower scopes.
	TraceLock TraceAction = "lock"
)

// TraceStep is what one document in a target's chain did to a path, and
// where.
type TraceStep struct {
	ScopeRef
	Action TraceAction `json:"action"`
	// Value is what the document wrote at the path (set, override and
	// merge only).
	Value json.RawMessage `json:"value,omitempty"`
}

// Trace explains p for target t: every document in t's chain that set,
// overrode, merged into, removed or locked it, most general first
// (#31, "bp desired explain"). It does not report problems; Resolve does.
// The set should have passed NewSet.
func (s *Set) Trace(t Target, p Path) []TraceStep {
	x := s.index()
	var out []TraceStep
	var have, haveMap bool
	for _, step := range s.Chain(t) {
		for _, d := range step {
			tr := x.trees[d]
			if at, ok := removedAt(tr, p); ok {
				out = append(out, TraceStep{ScopeRef: ref(d, at), Action: TraceRemove})
				have, haveMap = false, false
			} else if v, ok := lookup(tr, p); ok {
				raw := rawJSON(v)
				_, isMap := v.(map[string]any)
				action := TraceSet
				switch {
				case have && haveMap && isMap:
					action = TraceMerge
				case have:
					action = TraceOverride
				}
				out = append(out, TraceStep{ScopeRef: ref(d, p), Action: action, Value: raw})
				have, haveMap = true, isMap
			}
			for i, text := range d.Locks {
				if lp, err := ParsePath(text); err == nil && overlap(lp, p) {
					out = append(out, TraceStep{ScopeRef: ref(d, Path{"locks", fmt.Sprint(i)}), Action: TraceLock})
				}
			}
		}
	}
	return out
}

// rawJSON encodes plain data without HTML escaping, so ">= 4.5" reads as
// written.
func rawJSON(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // plain data: can't fail
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// ref is the scope, file and line of p in d.
func ref(d *Doc, p Path) ScopeRef {
	return ScopeRef{Scope: scopeName(d), File: fileOf(d), Line: d.Source.At(p).Line}
}

// removedAt finds a collection entry at or above p that tr removes.
func removedAt(tr map[string]any, p Path) (Path, bool) {
	for n := 1; n <= len(p); n++ {
		if !matchesAny(p[:n-1], collections, false) {
			continue
		}
		if v, ok := lookup(tr, p[:n]); ok && removed(v) {
			return p[:n], true
		}
	}
	return nil, false
}

// lookup returns the value at p in tr.
func lookup(tr map[string]any, p Path) (any, bool) {
	var cur any = tr
	for _, seg := range p {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}
