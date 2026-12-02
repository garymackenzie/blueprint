package desired

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestCheckLabel(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ k, v, want string }{
		{"region", "asia", ""},
		{LabelApproval, "never", ""},
		{LabelMaintenanceWindow, "mon-fri 22:00-02:00 UTC", ""},
		{LabelApproval, "maybe", "want one of always, usually, rarely, never"},
		{LabelMaintenanceWindow, "nightly", `maintenance window "nightly": want "DAYS HH:MM-HH:MM ZONE", e.g. "sat,sun 01:00-05:00 Europe/Berlin"`},
		{"blueprint.io/tier", "x", "unknown label; blueprint.io/* is reserved for blueprint.io/approval and blueprint.io/maintenance-window"},
		{"-x", "y", "label keys are 1-63 letters, digits and ._/-"},
		{"x", strings.Repeat("v", 257), "label values are at most 256 characters"},
	} {
		if got := checkLabel(tt.k, tt.v); got != tt.want {
			t.Errorf("checkLabel(%q, %q) = %q, want %q", tt.k, tt.v, got, tt.want)
		}
	}
}

func TestParseWindows(t *testing.T) {
	t.Parallel()
	ws, err := ParseWindows("sat,sun 01:00-05:00 Europe/Berlin; fri-mon 22:30-02:00 UTC")
	if err != nil {
		t.Fatal(err)
	}
	want := []Window{
		{Days: [7]bool{true, false, false, false, false, false, true}, Start: 60, End: 300, Zone: "Europe/Berlin"},
		{Days: [7]bool{true, true, false, false, false, true, true}, Start: 22*60 + 30, End: 120, Zone: "UTC"},
	}
	if diff := cmp.Diff(want, ws); diff != "" {
		t.Errorf("windows (-want +got):\n%s", diff)
	}
	for _, bad := range []string{"", "sat 1:00-2:00 UTC", "sat 24:00-02:00 UTC", "sat 01:60-02:00 UTC", "sat,funday 01:00-02:00 UTC", "sat 01:00-02:00 Europe/", "sat 01:00-02:00 UTC;"} {
		if _, err := ParseWindows(bad); !errors.Is(err, ErrWindow) {
			t.Errorf("ParseWindows(%q) = %v, want ErrWindow", bad, err)
		}
	}
}

func TestSelectorMatches(t *testing.T) {
	t.Parallel()
	sel := Selector{
		MatchLabels: map[string]string{"region": "asia"},
		MatchExpressions: []Requirement{
			{Key: "k8s", Operator: OpIn, Values: []string{"k3s", "rke2"}},
			{Key: "tier", Operator: OpNotIn, Values: []string{"lab"}},
			{Key: "hardware", Operator: OpExists},
			{Key: "frozen", Operator: OpDoesNotExist},
		},
	}
	base := map[string]string{"region": "asia", "k8s": "k3s", "hardware": "HPE"}
	for _, tt := range []struct {
		change map[string]string
		drop   string
		want   bool
	}{
		{nil, "", true},
		{map[string]string{"tier": "prod"}, "", true},
		{map[string]string{"tier": "lab"}, "", false},
		{map[string]string{"region": "emea"}, "", false},
		{nil, "region", false},
		{map[string]string{"k8s": "eks"}, "", false},
		{nil, "k8s", false},
		{nil, "hardware", false},
		{map[string]string{"frozen": ""}, "", false},
	} {
		labels := map[string]string{}
		for k, v := range base {
			labels[k] = v
		}
		for k, v := range tt.change {
			labels[k] = v
		}
		delete(labels, tt.drop)
		if got := sel.Matches(labels); got != tt.want {
			t.Errorf("Matches(%v) = %v, want %v", labels, got, tt.want)
		}
	}
}
