package invariants

import (
	"encoding/json"
	"slices"
	"strings"
)

// Agent is one agent of the target, as the store knows it.
type Agent struct {
	ID   string `json:"id"` // fleet/site/cluster/node
	Mode Mode   `json:"mode"`
	// Synced says the hub holds a complete snapshot from the agent; until
	// then everything it would report is unknown.
	Synced bool `json:"synced"`
	// Stale says the agent hasn't been heard from recently (decided by
	// whoever builds the View, which owns the clock).
	Stale bool `json:"stale,omitempty"`
}

// Object is one observed resource. Body is the agent's trimmed, redacted
// JSON: untrusted input (CLAUDE.md invariant 7).
type Object struct {
	Agent      string          `json:"agent"`
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Namespace  string          `json:"namespace,omitempty"`
	Name       string          `json:"name"`
	Body       json.RawMessage `json:"body"`
}

// View is a target's observed state. Implementations return slices in a
// deterministic order and the caller must not modify them.
type View interface {
	// Agents lists the target's agents, sorted by ID.
	Agents() []Agent
	// Objects lists the objects of one kind, sorted by agent, namespace
	// and name.
	Objects(apiVersion, kind string) []Object
	// Kinds lists the {apiVersion, kind} pairs that have objects, sorted:
	// the drift engine matches objects whatever their API version
	// (ADR-0020 §7).
	Kinds() [][2]string
}

type memView struct {
	agents  []Agent
	objects map[[2]string][]Object
	kinds   [][2]string
}

// NewView is an in-memory View of agents and objects, in any order.
func NewView(agents []Agent, objects []Object) View {
	v := &memView{agents: slices.Clone(agents), objects: map[[2]string][]Object{}}
	slices.SortFunc(v.agents, func(a, b Agent) int { return strings.Compare(a.ID, b.ID) })
	for _, o := range objects {
		k := [2]string{o.APIVersion, o.Kind}
		v.objects[k] = append(v.objects[k], o)
	}
	for k, list := range v.objects {
		slices.SortFunc(list, func(a, b Object) int {
			return slices.Compare([]string{a.Agent, a.Namespace, a.Name}, []string{b.Agent, b.Namespace, b.Name})
		})
		v.kinds = append(v.kinds, k)
	}
	slices.SortFunc(v.kinds, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	return v
}

func (v *memView) Agents() []Agent { return v.agents }

func (v *memView) Objects(apiVersion, kind string) []Object {
	return v.objects[[2]string{apiVersion, kind}]
}

func (v *memView) Kinds() [][2]string { return v.kinds }

// agentsOf lists v's agents of mode m.
func agentsOf(v View, m Mode) []Agent {
	var out []Agent
	for _, a := range v.Agents() {
		if a.Mode == m {
			out = append(out, a)
		}
	}
	return out
}

// syncedAgents lists v's agents of mode m that have a complete snapshot,
// recording the others in o as unknown.
func syncedAgents(v View, m Mode, o *Outcome) []Agent {
	var out []Agent
	for _, a := range agentsOf(v, m) {
		if a.Synced {
			out = append(out, a)
		} else {
			o.Unknown(Evidence{Agent: a.ID, Note: "no complete report from this agent yet"})
		}
	}
	return out
}

// objectsByAgent groups v's objects of one kind by agent.
func objectsByAgent(v View, apiVersion, kind string) map[string][]Object {
	out := map[string][]Object{}
	for _, o := range v.Objects(apiVersion, kind) {
		out[o.Agent] = append(out[o.Agent], o)
	}
	return out
}

// decode decodes an object's body into T. A malformed body is recorded
// in o as unknown and reported false. The decoder's message is left out:
// it names Go types and changes between Go releases.
func decode[T any](obj Object, o *Outcome) (T, bool) {
	var t T
	if err := json.Unmarshal(obj.Body, &t); err != nil {
		o.Unknown(Evidence{Agent: obj.Agent, Kind: obj.Kind, Namespace: obj.Namespace, Name: obj.Name, Note: "malformed report"})
		return t, false
	}
	return t, true
}
