// Package drift compares a target's rendered desired state (ADR-0024) with
// what its agents report, layer by layer, and produces a drift report
// (ADR-0026): every item in sync, drifted, missing, unexpected or unknown,
// with what was wanted, what was found and which file set the wanted
// value, plus the target's invariant results (ADR-0025).
//
// The comparison is deterministic: the same inputs give the same report,
// byte for byte. It does no I/O, reads no clock and never calls a model
// (ADR-0003, CLAUDE.md invariant 1); depguard's deterministic-core rule
// covers the package. Observed bodies are untrusted input (invariant 7):
// values are copied out capped and never interpreted.
package drift

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// EngineVersion changes whenever a verdict for the same input can change,
// so stored reports from another version are recomputed (ADR-0026).
const EngineVersion = 1

// State is one item's verdict on one agent.
type State string

// States (ADR-0026). Missing data is never drift and never in sync.
const (
	// InSync: every expected field matches.
	InSync State = "in-sync"
	// Drifted: the object is there, but at least one field differs.
	Drifted State = "drifted"
	// Missing: wanted, not reported, and the agent would report it.
	Missing State = "missing"
	// Unexpected: reported, but it shouldn't exist.
	Unexpected State = "unexpected"
	// Unknown: can't be decided from what the agents report.
	Unknown State = "unknown"
)

// Resource is the observed object an entry is about. Agent is the
// fleet/site/cluster/node key (CLAUDE.md invariant 8): the cluster agent
// for cluster items, each node agent for node items. An entry about a
// whole agent (it can't be read) names only the agent.
type Resource struct {
	Agent     string `json:"agent"`
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

// Entry is one finding: {layer, resource, path, expected, actual}, plus
// where the expected value came from. In-sync items are counted, not
// listed.
type Entry struct {
	Layer    desired.Layer `json:"layer"`
	State    State         `json:"state"`
	Resource Resource      `json:"resource"`
	// Path is the observed field; empty for a whole object.
	Path     string          `json:"path,omitempty"`
	Op       render.Op       `json:"op,omitempty"`
	Order    render.Order    `json:"order,omitempty"`
	Expected json.RawMessage `json:"expected,omitempty"`
	// Actual is the reported value: untrusted cluster data, cut to
	// MaxValueBytes. JSON null when the field is absent.
	Actual    json.RawMessage `json:"actual,omitempty"`
	Truncated bool            `json:"truncated,omitempty"` // Actual or Expected was cut
	// Reason says why an entry is unknown or unexpected, in fixed wording
	// from code.
	Reason string `json:"reason,omitempty"`
	// From is the desired-state path that set the expected value; SetBy the
	// scope, file and line that won (the explain API gives the chain).
	From  string           `json:"from,omitempty"`
	SetBy desired.ScopeRef `json:"setBy"`
}

// LayerSummary counts one layer's results, per item and agent. The
// heatmap (#36) reads these.
type LayerSummary struct {
	Layer      desired.Layer `json:"layer"`
	InSync     int           `json:"inSync"`
	Drifted    int           `json:"drifted"`
	Missing    int           `json:"missing"`
	Unexpected int           `json:"unexpected"`
	Unknown    int           `json:"unknown"`
	// Unchecked counts desired values the renderer marked not checked.
	Unchecked        int                 `json:"unchecked"`
	InvariantsFailed int                 `json:"invariantsFailed"`
	WorstSeverity    invariants.Severity `json:"worstSeverity,omitempty"` // of failed invariants
}

// AgentStatus is how far an agent's data can be trusted.
type AgentStatus struct {
	ID     string          `json:"id"`
	Mode   invariants.Mode `json:"mode"`
	Synced bool            `json:"synced"`
	Stale  bool            `json:"stale,omitempty"`
}

// Report is one target's drift. It holds no timestamps, so the same
// inputs give the same bytes and digest. Entries are sorted by layer
// (bottom-up), state, resource and path.
type Report struct {
	Target   render.TargetID `json:"target"`
	Engine   int             `json:"engine"`
	Revision int64           `json:"revision"`
	// Render is the digest of the checklist compared.
	Render string        `json:"render"`
	Agents []AgentStatus `json:"agents"`
	// Stale says an agent compared hasn't been heard from recently: its
	// part of the report is on its last report (ADR-0026, Q2).
	Stale  bool           `json:"stale,omitempty"`
	Layers []LayerSummary `json:"layers"`
	// Entries holds at most MaxEntries; Truncated counts the rest.
	Entries    []Entry             `json:"entries"`
	Truncated  int                 `json:"truncated,omitempty"`
	Invariants []invariants.Result `json:"invariants"`
}

// Bounds (ADR-0026).
const (
	// MaxEntries is the most entries a report keeps.
	MaxEntries = 1000
	// MaxValueBytes bounds each entry's actual and expected value.
	MaxValueBytes = 1024
)

// Encode returns the report's JSON and its digest, the hex SHA-256 of
// those bytes: the same report, the same digest. A new history entry is
// written whenever the digest changes (ADR-0026, Q4).
func (r *Report) Encode() (json.RawMessage, string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, "", fmt.Errorf("encoding the drift report: %w", err)
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}
