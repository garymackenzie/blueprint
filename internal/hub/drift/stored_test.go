package drift

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

func TestReportCounts(t *testing.T) {
	t.Parallel()
	r := &Report{Layers: []LayerSummary{
		{Layer: desired.LayerOS, InSync: 9, Drifted: 1, Missing: 2, Unexpected: 3, Unknown: 4, InvariantsFailed: 1},
		{Layer: desired.LayerWorkloads, Drifted: 1, Unchecked: 5, InvariantsFailed: 2},
	}}
	if d, u, f := r.Counts(); d != 7 || u != 4 || f != 3 {
		t.Errorf("Counts() = %d, %d, %d; want 7, 4, 3", d, u, f)
	}
}

func TestInvalidEncodesEmptyLists(t *testing.T) {
	t.Parallel()
	r := Invalid(render.TargetID{Fleet: "retail", Site: "s1"}, 4, "abc")
	if d, u, f := r.Counts(); d+u+f != 0 {
		t.Errorf("an invalid target's report counts %d, %d, %d", d, u, f)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"target":{"fleet":"retail","site":"s1"},"engine":` + strconv.Itoa(EngineVersion) +
		`,"revision":4,"render":"abc","agents":[],"layers":[],"entries":[],"invariants":[]}`
	if string(raw) != want {
		t.Errorf("Invalid encodes as\n%s\nwant\n%s", raw, want)
	}
}

func TestFilterMatches(t *testing.T) {
	t.Parallel()
	e := Entry{Layer: desired.LayerOS, State: Drifted}
	for _, tc := range []struct {
		f    Filter
		want bool
	}{
		{Filter{}, true},
		{Filter{Layer: desired.LayerOS}, true},
		{Filter{State: Drifted}, true},
		{Filter{Layer: desired.LayerOS, State: Drifted}, true},
		{Filter{Layer: desired.LayerFirmware}, false},
		{Filter{State: Unknown}, false},
		{Filter{Layer: desired.LayerOS, State: Missing}, false},
		{Filter{Groups: []string{"asia"}}, true}, // lists only
	} {
		if got := tc.f.Matches(e); got != tc.want {
			t.Errorf("%+v.Matches = %v", tc.f, got)
		}
		if got := tc.f.NarrowsEntries(); got != (tc.f.Layer != 0 || tc.f.State != "") {
			t.Errorf("%+v.NarrowsEntries = %v", tc.f, got)
		}
	}
	if len(States()) != 5 {
		t.Errorf("States() = %v", States())
	}
}
