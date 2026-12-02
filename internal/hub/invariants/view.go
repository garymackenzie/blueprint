package invariants

import "encoding/json"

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
}
