package observe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// The cluster agent's watch coverage (ADR-0026): the summary
// ClusterAgentStatus "cluster" lists every kind the agent knows and
// whether it watches it, so the hub's drift engine can tell an object that
// isn't there (missing) from one the agent can't see (unknown).
const (
	StatusKind = "ClusterAgentStatus"
	StatusName = "cluster"
)

// Coverage states.
const (
	// CoverageWatched: the kind is watched; an object not reported isn't there.
	CoverageWatched = "watched"
	// CoverageExcluded: the site's watch exclude list leaves the kind out.
	CoverageExcluded = "excluded"
	// CoverageAbsent: the cluster doesn't serve the kind's API (a CRD not
	// installed), so no object of it exists.
	CoverageAbsent = "absent"
	// CoverageUnavailable: discovery failed or the watch couldn't start.
	CoverageUnavailable = "unavailable"
)

// KindCoverage is whether one kind is watched.
type KindCoverage struct {
	Group   string `json:"group,omitempty"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
}

// Coverage is k with a state.
func (k Kind) Coverage(state string) KindCoverage {
	return KindCoverage{Group: k.Group, Version: k.Version, Kind: k.Kind, State: state}
}

// StatusResource is the ClusterAgentStatus summary for kinds, in any
// order. Its version is a hash of its content, so an unchanged coverage
// is no change.
func StatusResource(kinds []KindCoverage) (*agentv1.Resource, error) {
	kinds = slices.Clone(kinds)
	slices.SortFunc(kinds, func(a, b KindCoverage) int {
		return strings.Compare(a.Group+"/"+a.Kind, b.Group+"/"+b.Kind)
	})
	if kinds == nil {
		kinds = []KindCoverage{}
	}
	raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"name": StatusName}, "kinds": kinds})
	if err != nil {
		return nil, fmt.Errorf("encoding the watch coverage: %w", err)
	}
	sum := sha256.Sum256(raw)
	return &agentv1.Resource{
		Key:             summaryKey(agentv1.Layer_LAYER_KUBERNETES, StatusKind, StatusName),
		ResourceVersion: hex.EncodeToString(sum[:12]), Json: raw,
	}, nil
}

// ExcludedKinds returns the kinds of all that selected leaves out.
func ExcludedKinds(all, selected []Kind) []Kind {
	var out []Kind
	for _, k := range all {
		if !slices.ContainsFunc(selected, func(s Kind) bool { return s.Kind == k.Kind && s.Group == k.Group }) {
			out = append(out, k)
		}
	}
	return out
}
