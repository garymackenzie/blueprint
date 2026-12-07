package drift

import (
	"cmp"
	"slices"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Fleet-wide aggregates for the drift heatmap (#36, ADR-0027). The store
// counts; BuildHeatmap shapes the counts into rows.

// HeatmapBy is what a heatmap's rows are.
type HeatmapBy string

// Row kinds.
const (
	// ByGroup: one row per desired-state group; a target in two groups
	// counts in both.
	ByGroup HeatmapBy = "group"
	// ByLabel: one row per value of a site label.
	ByLabel HeatmapBy = "label"
	// ByNone: one row, the fleet.
	ByNone HeatmapBy = "none"
)

// MaxHeatmapRows is how many rows a heatmap has at most; the rest are
// summed into one "(other)" row.
const MaxHeatmapRows = 200

// Row keys that aren't a group or label value. Group names are DNS labels
// and can't look like these; a label value can, so rows also say which
// they are (HeatRow.None, HeatRow.Other).
const (
	NoGroupKey = "(no group)"
	NoLabelKey = "(no label)"
	OtherKey   = "(other)"
)

// Heatmap is a fleet's drift by row and layer.
type Heatmap struct {
	By HeatmapBy `json:"by"`
	// Label is the site label of a ByLabel heatmap.
	Label string `json:"label,omitempty"`
	// Targets counts the targets the filter matched; Invalid those of them
	// with invalid desired state, which a ByGroup heatmap leaves out of
	// its rows (they have no render, so no groups).
	Targets int       `json:"targets"`
	Invalid int       `json:"invalid"`
	Rows    []HeatRow `json:"rows"`
	// TruncatedRows counts the rows summed into the "(other)" row.
	TruncatedRows int `json:"truncatedRows"`
}

// HeatRow is one row of a heatmap: its targets, and a cell per layer,
// firmware to workloads.
type HeatRow struct {
	Key string `json:"key"`
	// None marks the row of targets in no group, or without the label.
	None bool `json:"none,omitempty"`
	// Other marks the row that sums the rows past MaxHeatmapRows.
	Other   bool       `json:"other,omitempty"`
	Targets int        `json:"targets"`
	Cells   []HeatCell `json:"cells"`
}

// HeatCell counts a row's targets in one layer: with drift (drifted,
// missing or unexpected items), with unknown items only, and the rest.
type HeatCell struct {
	Layer       desired.Layer `json:"layer"`
	Drifted     int           `json:"drifted"`
	UnknownOnly int           `json:"unknownOnly"`
	Clean       int           `json:"clean"`
	// Items is the drift items of all the row's targets in the layer.
	Items            int                 `json:"items"`
	InvariantsFailed int                 `json:"invariantsFailed"`
	WorstSeverity    invariants.Severity `json:"worstSeverity,omitempty"`
}

// HeatTally is what the store counts for one row key and layer. Layer
// LayerUnspecified carries the row's target count in Targets; the others
// carry a layer's counts.
type HeatTally struct {
	Key              string
	None             bool
	Layer            desired.Layer
	Targets          int
	Drifted          int
	UnknownOnly      int
	Items            int
	InvariantsFailed int
	WorstSeverity    invariants.Severity
}

// heatLayers are a heatmap's columns.
var heatLayers = []desired.Layer{
	desired.LayerFirmware, desired.LayerOS, desired.LayerKubernetes,
	desired.LayerCNICSI, desired.LayerOperators, desired.LayerWorkloads,
}

// BuildHeatmap shapes tallies into rows, largest first (then by key), at
// most maxRows; the rest are summed into an "(other)" row.
func BuildHeatmap(tallies []HeatTally, maxRows int) (rows []HeatRow, truncated int) {
	type rowKey struct {
		key  string
		none bool
	}
	byKey := map[rowKey]*HeatRow{}
	var order []rowKey
	row := func(t HeatTally) *HeatRow {
		k := rowKey{t.Key, t.None}
		r, ok := byKey[k]
		if !ok {
			r = newHeatRow(t.Key)
			r.None = t.None
			byKey[k] = r
			order = append(order, k)
		}
		return r
	}
	for _, t := range tallies {
		r := row(t)
		if t.Layer == desired.LayerUnspecified {
			r.Targets += t.Targets
			continue
		}
		if i := slices.Index(heatLayers, t.Layer); i >= 0 {
			addCell(&r.Cells[i], HeatCell{
				Drifted: t.Drifted, UnknownOnly: t.UnknownOnly, Items: t.Items,
				InvariantsFailed: t.InvariantsFailed, WorstSeverity: t.WorstSeverity,
			})
		}
	}
	rows = make([]HeatRow, 0, len(order))
	for _, k := range order {
		rows = append(rows, *byKey[k])
	}
	slices.SortFunc(rows, func(a, b HeatRow) int {
		if c := cmp.Compare(b.Targets, a.Targets); c != 0 {
			return c
		}
		if a.None != b.None { // "(no group)" after a group of the same size
			if a.None {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.Key, b.Key)
	})
	if maxRows > 0 && len(rows) > maxRows {
		other := newHeatRow(OtherKey)
		other.Other = true
		for _, r := range rows[maxRows-1:] {
			other.Targets += r.Targets
			for i := range other.Cells {
				addCell(&other.Cells[i], r.Cells[i])
			}
		}
		truncated = len(rows) - (maxRows - 1)
		rows = append(rows[:maxRows-1], *other)
	}
	for i := range rows {
		for j := range rows[i].Cells {
			c := &rows[i].Cells[j]
			c.Clean = max(rows[i].Targets-c.Drifted-c.UnknownOnly, 0)
		}
	}
	return rows, truncated
}

func newHeatRow(key string) *HeatRow {
	r := &HeatRow{Key: key, Cells: make([]HeatCell, len(heatLayers))}
	for i, l := range heatLayers {
		r.Cells[i].Layer = l
	}
	return r
}

// addCell adds b's counts to a, keeping the worse severity.
func addCell(a *HeatCell, b HeatCell) {
	a.Drifted += b.Drifted
	a.UnknownOnly += b.UnknownOnly
	a.Items += b.Items
	a.InvariantsFailed += b.InvariantsFailed
	if b.WorstSeverity != "" && (a.WorstSeverity == "" || severityRank(b.WorstSeverity) < severityRank(a.WorstSeverity)) {
		a.WorstSeverity = b.WorstSeverity
	}
}

// Facets are the values a fleet's drift can be filtered by, with how many
// targets have each.
type Facets struct {
	Groups []GroupFacet `json:"groups"`
	Labels []LabelFacet `json:"labels"`
	// Truncated: there were more groups, label keys or values than shown
	// (MaxFacetGroups, MaxFacetKeys, MaxFacetValues).
	Truncated bool `json:"truncated"`
}

// Facet limits.
const (
	MaxFacetGroups = 200
	MaxFacetKeys   = 20
	MaxFacetValues = 50
)

// GroupFacet is a desired-state group: its targets, and how many of them
// have drift.
type GroupFacet struct {
	Name    string `json:"name"`
	Targets int    `json:"targets"`
	Drifted int    `json:"drifted"`
}

// LabelFacet is a site label key and its most common values.
type LabelFacet struct {
	Key    string       `json:"key"`
	Values []LabelValue `json:"values"`
}

// LabelValue is a label value and its targets.
type LabelValue struct {
	Value   string `json:"value"`
	Targets int    `json:"targets"`
}

// FleetTotals counts a fleet's targets: with drift, with unknown items
// only, with failed invariants, stale, and with invalid desired state.
type FleetTotals struct {
	Fleet            string `json:"fleet"`
	Targets          int    `json:"targets"`
	Drifted          int    `json:"drifted"`
	UnknownOnly      int    `json:"unknownOnly"`
	FailedInvariants int    `json:"failedInvariants"`
	Stale            int    `json:"stale"`
	Invalid          int    `json:"invalid"`
}
