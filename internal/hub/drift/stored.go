package drift

import (
	"errors"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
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

// Summary is a target's current report without its entries, for lists.
type Summary struct {
	Target render.TargetID `json:"target"`
	Status ReportStatus    `json:"status"`
	Digest string          `json:"digest"`
	Layers []LayerSummary  `json:"layers"`
	// Drifted counts drifted, missing and unexpected items together.
	Drifted          int       `json:"drifted"`
	Unknown          int       `json:"unknown"`
	FailedInvariants int       `json:"failedInvariants"`
	Stale            bool      `json:"stale"`
	ComputedAt       time.Time `json:"computedAt"`
	ChangedAt        time.Time `json:"changedAt"`
}

// Filter narrows a list of reports, or a report's entries; zero values
// match everything. Layer and State apply to both; the rest only to lists
// of reports (ADR-0027).
type Filter struct {
	Layer desired.Layer
	State State
	// Groups: targets whose current render includes any of these
	// desired-state groups.
	Groups []string
	// Labels: targets whose site has all of these labels.
	Labels map[string]string
	// Status, if set: only reports with this status.
	Status ReportStatus
	// Stale, if set: only reports that are (or aren't) stale.
	Stale *bool
	// Fingerprint is reserved for #34; until then a store refuses it with
	// ErrFingerprints.
	Fingerprint string
}

// ErrFingerprints means a filter asked for a fingerprint, which arrives
// with #34.
var ErrFingerprints = errors.New("fingerprints arrive with #34")

// NarrowsEntries reports whether f narrows a report's entries (a layer or
// a state).
func (f Filter) NarrowsEntries() bool {
	return f.Layer != desired.LayerUnspecified || f.State != ""
}

// States lists the item states.
func States() []State { return []State{InSync, Drifted, Missing, Unexpected, Unknown} }

// Matches reports whether e is in f's layer and state.
func (f Filter) Matches(e Entry) bool {
	return (f.Layer == desired.LayerUnspecified || e.Layer == f.Layer) && (f.State == "" || e.State == f.State)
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
