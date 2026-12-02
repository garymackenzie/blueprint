package invariants

import "testing"

func osRelease(agent, id, version, rollback string) Object {
	return nodeObj(agent, "OSRelease", "os", `{"driver":"sle-micro","release":{"id":"`+id+`","versionId":"`+version+`"},"rollback":`+rollback+`}`)
}

func kernel(agent, release string) Object {
	return nodeObj(agent, "Kernel", "kernel", `{"release":"`+release+`","arch":"x86_64"}`)
}

func TestKernelMinVersion(t *testing.T) {
	t.Parallel()
	params := map[string]any{"minVersion": "6.4.0-150600.23.25", "byOS": map[string]any{"sles": "6.12.0-160000.5"}}
	rb := `{"possible":true}`
	runRuleCases(t, "kernel-min-version", append(commonNodeCases(params),
		ruleCase{"pass", params, nodesSynced, []Object{
			osRelease(node1, "sle-micro", "6.1", rb), kernel(node1, "6.4.0-150600.23.25-default"),
			osRelease(node2, "sles", "16.0", rb), kernel(node2, "6.12.0-160000.10-default"),
		}, Result{Status: StatusPass, Checked: 2}},
		ruleCase{"fail", params, nodesSynced, []Object{
			osRelease(node1, "sle-micro", "6.1", rb), kernel(node1, "6.4.0-150600.23.9-default"),
			osRelease(node2, "sles", "16.0", rb), kernel(node2, "6.4.0-150600.23.30-default"),
		}, Result{Status: StatusFail, Reason: "2 failing", Checked: 2, Evidence: []Evidence{
			{Agent: node1, Kind: "Kernel", Name: "kernel", Path: "release", Actual: "6.4.0-150600.23.9-default", Expected: ">= 6.4.0-150600.23.25"},
			{Agent: node2, Kind: "Kernel", Name: "kernel", Path: "release", Actual: "6.4.0-150600.23.30-default", Expected: ">= 6.12.0-160000.5 (sles)"},
		}}},
		ruleCase{"no minimum for this OS", map[string]any{"byOS": map[string]any{"sles": "6.12"}}, nodesSynced[:1], []Object{
			osRelease(node1, "sle-micro", "6.1", rb), kernel(node1, "6.4.0"),
		}, Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "OSRelease", Name: "os", Note: `no minimum kernel for OS "sle-micro"`}}}},
		ruleCase{
			"no kernel report", params, nodesSynced[:1],
			[]Object{osRelease(node1, "sle-micro", "6.1", rb)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "Kernel", Note: "no Kernel reported"}}},
		},
		ruleCase{
			"kernel release unread", params, nodesSynced[:1],
			[]Object{osRelease(node1, "sle-micro", "6.1", rb), kernel(node1, "")},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "Kernel", Name: "kernel", Note: "kernel release not reported"}}},
		},
		ruleCase{"a minimum is required", nil, nodesSynced, nil, Result{Status: StatusUnknown, Reason: "invalid params: set minVersion or byOS"}},
		ruleCase{"an empty minimum", map[string]any{"byOS": map[string]any{"sles": ""}}, nodesSynced, nil, Result{Status: StatusUnknown, Reason: `invalid params: byOS[sles]: want a version`}},
	))
}

func TestOSReleaseAllowed(t *testing.T) {
	t.Parallel()
	params := map[string]any{"allowed": []any{"sle-micro 6.1", "sles"}}
	rb := `{"possible":true}`
	runRuleCases(t, "os-release-allowed", append(commonNodeCases(params),
		ruleCase{
			"pass", params, nodesSynced,
			[]Object{osRelease(node1, "sle-micro", "6.1", rb), osRelease(node2, "sles", "16.1", rb)},
			Result{Status: StatusPass, Checked: 2},
		},
		ruleCase{
			"fail", params, nodesSynced,
			[]Object{osRelease(node1, "sle-micro", "6.0", rb), osRelease(node2, "ubuntu", "24.04", rb)},
			Result{Status: StatusFail, Reason: "2 failing", Checked: 2, Evidence: []Evidence{
				{Agent: node1, Kind: "OSRelease", Name: "os", Path: "release", Actual: "sle-micro 6.0", Expected: "one of sle-micro 6.1, sles"},
				{Agent: node2, Kind: "OSRelease", Name: "os", Path: "release", Actual: "ubuntu 24.04", Expected: "one of sle-micro 6.1, sles"},
			}},
		},
		ruleCase{
			"no OS report", params, nodesSynced[:1], nil,
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "OSRelease", Note: "no OSRelease reported"}}},
		},
		ruleCase{
			"release unread", params, nodesSynced[:1],
			[]Object{osRelease(node1, "", "", rb)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "OSRelease", Name: "os", Note: "OS release not reported"}}},
		},
		ruleCase{"allowed is required", nil, nodesSynced, nil, Result{Status: StatusUnknown, Reason: "invalid params: allowed: want at least one release"}},
		ruleCase{"malformed entry", map[string]any{"allowed": []any{"a b c"}}, nodesSynced, nil, Result{Status: StatusUnknown, Reason: `invalid params: allowed: "a b c": want "ID" or "ID VERSION"`}},
	))
}

func TestOSRollbackAvailable(t *testing.T) {
	t.Parallel()
	runRuleCases(t, "os-rollback-available", append(commonNodeCases(nil),
		ruleCase{
			"pass", nil, nodesSynced[:1],
			[]Object{osRelease(node1, "sle-micro", "6.1", `{"possible":true,"reason":"snapshots"}`)},
			Result{Status: StatusPass, Checked: 1},
		},
		ruleCase{
			"fail", nil, nodesSynced[:1],
			[]Object{osRelease(node1, "sles", "16.0", `{"possible":false,"reason":"the root filesystem is xfs, not btrfs"}`)},
			Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{
				{Agent: node1, Kind: "OSRelease", Name: "os", Path: "rollback.possible", Actual: "false", Expected: "true", Note: "the root filesystem is xfs, not btrfs"},
			}},
		},
		ruleCase{
			"not reported", nil, nodesSynced[:1],
			[]Object{osRelease(node1, "sles", "16.0", `null`)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "OSRelease", Name: "os", Note: "rollback not reported"}}},
		},
	))
}

func TestCompareVersions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b string
		want int
	}{
		{"6.4.0", "6.4.0", 0},
		{"6.4.0-150600.23.25-default", "6.4.0-150600.23.25", 1},
		{"6.4.0-150600.23.9", "6.4.0-150600.23.25", -1},
		{"6.12.0", "6.4.0", 1},
		{"1.0a", "1.0b", -1},
		{"1.0", "1.0a", -1},
		{"1.0.1", "1.0a", 1}, // a number is newer than letters
		{"v1.33.4+k3s1", "v1.33.10+k3s1", -1},
		{"1.0", "1.0.0", -1},
		{"007", "7", 0},
		{"", "1", -1},
	}
	for _, tt := range tests {
		if got := compareVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("compareVersions(%q, %q) = %d; want %d", tt.a, tt.b, got, tt.want)
		}
		if got := compareVersions(tt.b, tt.a); got != -tt.want {
			t.Errorf("compareVersions(%q, %q) = %d; want %d", tt.b, tt.a, got, -tt.want)
		}
	}
}
