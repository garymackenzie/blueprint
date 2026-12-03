package drift

import (
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// ReportStatus is whether a target's report could be computed.
type ReportStatus string

// Report statuses.
const (
	// StatusOK: the report compares the target's render.
	StatusOK ReportStatus = "ok"
	// StatusDesiredInvalid: the target's desired state doesn't render, so
	// there is no drift to report (ADR-0024); the report is empty.
	StatusDesiredInvalid ReportStatus = "desired-invalid"
)

// Stored is a target's current report as kept: the report, and when it
// was computed and last changed. The service owns the clock and sets the
// times; the store derives Digest from the report's bytes.
type Stored struct {
	Report *Report      `json:"report"`
	Status ReportStatus `json:"status"`
	Digest string       `json:"digest"`
	// InputDigest is what it was computed from (InputDigest).
	InputDigest string    `json:"-"`
	ComputedAt  time.Time `json:"computedAt"`
	ChangedAt   time.Time `json:"changedAt"`
}

// Previous is what the store remembers of a target's last run, enough to
// decide whether to run again.
type Previous struct {
	Found       bool
	Status      ReportStatus
	Engine      int
	InputDigest string
	Digest      string
	ComputedAt  time.Time
}

// HistoryEntry is one past report of a target, without its entries.
type HistoryEntry struct {
	RecordedAt time.Time      `json:"recordedAt"`
	Status     ReportStatus   `json:"status"`
	Revision   int64          `json:"revision"`
	Digest     string         `json:"digest"`
	Layers     []LayerSummary `json:"layers"`
}

// Invalid is the report kept for a target whose desired state doesn't
// render: no layers, no entries.
func Invalid(id render.TargetID, revision int64, renderDigest string) *Report {
	return &Report{
		Target: id, Engine: EngineVersion, Revision: revision, Render: renderDigest,
		Agents: []AgentStatus{}, Layers: []LayerSummary{}, Entries: []Entry{}, Invariants: []invariants.Result{},
	}
}

// Counts sums r's layers: drifted, missing and unexpected items together,
// unknown items, and failed invariants.
func (r *Report) Counts() (drifted, unknown, failed int) {
	for _, l := range r.Layers {
		drifted += l.Drifted + l.Missing + l.Unexpected
		unknown += l.Unknown
		failed += l.InvariantsFailed
	}
	return drifted, unknown, failed
}
