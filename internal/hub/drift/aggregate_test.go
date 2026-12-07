package drift

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// cells is six empty cells with clean set to n.
func cells(n int) []HeatCell {
	out := make([]HeatCell, len(heatLayers))
	for i, l := range heatLayers {
		out[i] = HeatCell{Layer: l, Clean: n}
	}
	return out
}

func TestBuildHeatmap(t *testing.T) {
	t.Parallel()
	tallies := []HeatTally{
		{Key: "asia", Targets: 10},
		{Key: "asia", Layer: desired.LayerOS, Drifted: 3, UnknownOnly: 1, Items: 7, InvariantsFailed: 1, WorstSeverity: invariants.SeverityMedium},
		{Key: "asia", Layer: desired.LayerOperators, UnknownOnly: 2},
		{Key: "europe", Targets: 12},
		{Key: "europe", Layer: desired.LayerFirmware, Drifted: 1, Items: 1},
		{Key: NoGroupKey, None: true, Targets: 10},
		{Key: "tiny", Targets: 1},
		{Key: "tiny", Layer: desired.LayerOS, Drifted: 1, Items: 2, InvariantsFailed: 2, WorstSeverity: invariants.SeverityCritical},
		{Key: "odd", Layer: desired.Layer(9), Drifted: 5}, // not a column: ignored
	}

	europe := HeatRow{Key: "europe", Targets: 12, Cells: cells(12)}
	europe.Cells[0] = HeatCell{Layer: desired.LayerFirmware, Drifted: 1, Items: 1, Clean: 11}
	asia := HeatRow{Key: "asia", Targets: 10, Cells: cells(10)}
	asia.Cells[1] = HeatCell{Layer: desired.LayerOS, Drifted: 3, UnknownOnly: 1, Clean: 6, Items: 7, InvariantsFailed: 1, WorstSeverity: invariants.SeverityMedium}
	asia.Cells[4] = HeatCell{Layer: desired.LayerOperators, UnknownOnly: 2, Clean: 8}
	none := HeatRow{Key: NoGroupKey, None: true, Targets: 10, Cells: cells(10)}

	rows, truncated := BuildHeatmap(tallies, 0)
	tiny := HeatRow{Key: "tiny", Targets: 1, Cells: cells(1)}
	tiny.Cells[1] = HeatCell{Layer: desired.LayerOS, Drifted: 1, Items: 2, InvariantsFailed: 2, WorstSeverity: invariants.SeverityCritical}
	odd := HeatRow{Key: "odd", Cells: cells(0)}
	if diff := cmp.Diff([]HeatRow{europe, asia, none, tiny, odd}, rows); diff != "" || truncated != 0 {
		t.Errorf("rows (-want +got):\n%s, truncated %d", diff, truncated)
	}

	// Three rows at most: the third sums the rest, keeping the worst
	// severity.
	rows, truncated = BuildHeatmap(tallies, 3)
	other := HeatRow{Key: OtherKey, Other: true, Targets: 11, Cells: cells(11)}
	other.Cells[1] = HeatCell{Layer: desired.LayerOS, Drifted: 1, Items: 2, Clean: 10, InvariantsFailed: 2, WorstSeverity: invariants.SeverityCritical}
	if diff := cmp.Diff([]HeatRow{europe, asia, other}, rows); diff != "" || truncated != 3 {
		t.Errorf("truncated rows (-want +got):\n%s, truncated %d", diff, truncated)
	}

	if rows, truncated = BuildHeatmap(nil, MaxHeatmapRows); len(rows) != 0 || truncated != 0 {
		t.Errorf("no tallies: %v, %d", rows, truncated)
	}
}

func TestAddCellKeepsWorseSeverity(t *testing.T) {
	t.Parallel()
	c := HeatCell{WorstSeverity: invariants.SeverityHigh}
	addCell(&c, HeatCell{WorstSeverity: invariants.SeverityLow})
	addCell(&c, HeatCell{})
	if c.WorstSeverity != invariants.SeverityHigh {
		t.Errorf("worst = %q", c.WorstSeverity)
	}
	addCell(&c, HeatCell{WorstSeverity: invariants.SeverityCritical})
	if c.WorstSeverity != invariants.SeverityCritical {
		t.Errorf("worst = %q", c.WorstSeverity)
	}
}
