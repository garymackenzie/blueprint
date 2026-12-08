package scenario

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Target is a site as a runner sees it: identity keys (CLAUDE.md
// invariant 8), labels, and the names of its node agents (none on a real
// k3d site).
type Target struct {
	Fleet   string            `json:"fleet"`
	Site    string            `json:"site"`
	Cluster string            `json:"cluster"`
	Labels  map[string]string `json:"labels"`
	Nodes   []string          `json:"nodes"`
}

// AgentID is the hub's agent ID of role ("cluster", "node-N", or "" for
// none): fleet/site/cluster/node, with an empty node for the cluster agent.
func (t Target) AgentID(role string) string {
	switch role {
	case "":
		return ""
	case "cluster":
		return t.Fleet + "/" + t.Site + "/" + t.Cluster + "/"
	}
	return t.Fleet + "/" + t.Site + "/" + t.Cluster + "/" + role
}

func (t Target) String() string { return t.Fleet + "/" + t.Site + "/" + t.Cluster }

// matches reports whether t has every label in want.
func (t Target) matches(want map[string]string) bool {
	for k, v := range want {
		if t.Labels[k] != v {
			return false
		}
	}
	return true
}

// Want is what one scenario needs: count sites with the profile's labels
// and at least minNodes node agents.
type Want struct {
	ID       string
	Profile  map[string]string
	MinNodes int
	Count    int
}

// Want is what s needs on simulated sites.
func (s *Scenario) Want() Want {
	return Want{ID: s.ID, Profile: s.Sites.Profile, MinNodes: s.Sites.MinNodes, Count: s.Count()}
}

// Fits reports whether t is a site w can use.
func (w Want) Fits(t Target) bool { return t.matches(w.Profile) && len(t.Nodes) >= w.MinNodes }

// ErrNoSites means there aren't enough sites for the scenarios asked for.
var ErrNoSites = errors.New("not enough sites")

// Select gives each want its own sites: no site is used twice, so every
// scenario can run at once and the rest stay clean. Wants with the fewest
// candidates choose first; within that, sites in the order given. The same
// input gives the same choice.
func Select(wants []Want, targets []Target) (map[string][]Target, error) {
	candidates := map[string]int{}
	for _, w := range wants {
		for _, t := range targets {
			if w.Fits(t) {
				candidates[w.ID]++
			}
		}
	}
	order := slices.Clone(wants)
	slices.SortStableFunc(order, func(a, b Want) int {
		return cmp.Or(cmp.Compare(candidates[a.ID], candidates[b.ID]), strings.Compare(a.ID, b.ID))
	})
	used := map[string]bool{}
	out := map[string][]Target{}
	var short []string
	for _, w := range order {
		for _, t := range targets {
			if len(out[w.ID]) == w.Count {
				break
			}
			if !used[t.String()] && w.Fits(t) {
				used[t.String()] = true
				out[w.ID] = append(out[w.ID], t)
			}
		}
		if got := len(out[w.ID]); got < w.Count {
			short = append(short, fmt.Sprintf("%s needs %d sites with %v and %d+ nodes, got %d of %d candidates",
				w.ID, w.Count, labels(w.Profile), w.MinNodes, got, candidates[w.ID]))
		}
	}
	if len(short) > 0 {
		return out, fmt.Errorf("%w: %s", ErrNoSites, strings.Join(short, "; "))
	}
	return out, nil
}

func labels(m map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}
