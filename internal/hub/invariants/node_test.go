package invariants

import (
	"encoding/json"
	"testing"
)

const (
	node1 = "f/s/c/n1"
	node2 = "f/s/c/n2"
)

var nodesSynced = []Agent{{ID: node1, Mode: ModeNode, Synced: true}, {ID: node2, Mode: ModeNode, Synced: true}}

// nodeObj is a node agent's reported object.
func nodeObj(agent, kind, name, body string) Object {
	return Object{Agent: agent, APIVersion: nodeAPIVersion, Kind: kind, Name: name, Body: json.RawMessage(body)}
}

func fwStatus(agent, state, reason string) Object {
	return nodeObj(agent, "FirmwareStatus", "firmware", `{"state":"`+state+`","reason":"`+reason+`"}`)
}

func bios(agent, secureBoot string) Object {
	return nodeObj(agent, "BIOSSettings", "bios", `{"biosVersion":"U54","secureBoot":`+secureBoot+`}`)
}

// commonNodeCases are the unknown cases every node rule shares.
func commonNodeCases(params map[string]any) []ruleCase {
	return []ruleCase{
		{"no node agents", params, clusterSynced, nil, Result{Status: StatusUnknown, Reason: "no node agents reported"}},
		{
			"node agent without a snapshot", params,
			[]Agent{{ID: node1, Mode: ModeNode}},
			nil,
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Note: "no complete report from this agent yet"}}},
		},
	}
}

func TestSecureBootEnabled(t *testing.T) {
	t.Parallel()
	on, off := `{"enabled":true,"currentBoot":"Enabled"}`, `{"enabled":false,"currentBoot":"Disabled"}`
	runRuleCases(t, "secure-boot-enabled", append(commonNodeCases(nil),
		ruleCase{
			"pass", nil, nodesSynced,
			[]Object{fwStatus(node1, "available", ""), bios(node1, on), fwStatus(node2, "available", ""), bios(node2, on)},
			Result{Status: StatusPass, Checked: 2},
		},
		ruleCase{"fail", nil, nodesSynced, []Object{
			fwStatus(node1, "available", ""), bios(node1, off),
			fwStatus(node2, "available", ""), bios(node2, `{"enabled":true,"currentBoot":"Disabled"}`),
		}, Result{Status: StatusFail, Reason: "3 failing", Checked: 2, Evidence: []Evidence{
			{Agent: node1, Kind: "BIOSSettings", Name: "bios", Path: "secureBoot.currentBoot", Actual: "Disabled", Expected: "Enabled"},
			{Agent: node1, Kind: "BIOSSettings", Name: "bios", Path: "secureBoot.enabled", Actual: "false", Expected: "true"},
			{Agent: node2, Kind: "BIOSSettings", Name: "bios", Path: "secureBoot.currentBoot", Actual: "Disabled", Expected: "Enabled"},
		}}},
		ruleCase{"no BMC is unknown, never pass", nil, nodesSynced, []Object{
			fwStatus(node1, "not-available", "no-bmc"), fwStatus(node2, "available", ""), bios(node2, on),
		}, Result{Status: StatusUnknown, Reason: "1 could not be checked", Checked: 1, Evidence: []Evidence{
			{Agent: node1, Kind: "FirmwareStatus", Name: "firmware", Note: "firmware not available: no-bmc"},
		}}},
		ruleCase{
			"no firmware report", nil, nodesSynced[:1], nil,
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "FirmwareStatus", Note: "no FirmwareStatus reported"}}},
		},
		ruleCase{
			"secure boot not reported", nil, nodesSynced[:1],
			[]Object{fwStatus(node1, "available", ""), bios(node1, `null`)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "BIOSSettings", Name: "bios", Note: "Secure Boot state not reported"}}},
		},
		ruleCase{
			"degraded BMC without settings", nil, nodesSynced[:1],
			[]Object{fwStatus(node1, "degraded", "auth-failed")},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "FirmwareStatus", Name: "firmware", Note: "firmware not available: auth-failed"}}},
		},
		ruleCase{
			"malformed settings", nil, nodesSynced[:1],
			[]Object{fwStatus(node1, "available", ""), bios(node1, `"on"`)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "BIOSSettings", Name: "bios", Note: "malformed report"}}},
		},
	))
}

func component(agent, key, class, health string) Object {
	status := ""
	if health != "" {
		status = `,"status":{"state":"Enabled","health":"` + health + `"}`
	}
	return nodeObj(agent, "FirmwareComponent", key, `{"class":"`+class+`","id":"`+key+`","version":"1"`+status+`}`)
}

func TestFirmwareComponentsHealthy(t *testing.T) {
	t.Parallel()
	params := map[string]any{"exceptClasses": []any{"psu"}}
	runRuleCases(t, "firmware-components-healthy", append(commonNodeCases(params),
		ruleCase{"pass", params, nodesSynced[:1], []Object{
			fwStatus(node1, "available", ""), component(node1, "bios", "bios", "OK"), component(node1, "psu1", "psu", "Critical"), component(node1, "nic", "nic", ""),
		}, Result{Status: StatusPass, Checked: 1}},
		ruleCase{"fail", params, nodesSynced[:1], []Object{
			fwStatus(node1, "available", ""), component(node1, "bios", "bios", "OK"), component(node1, "drive0", "drive", "Warning"),
		}, Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{
			{Agent: node1, Kind: "FirmwareComponent", Name: "drive0", Path: "status.health", Actual: "Warning", Expected: "OK"},
		}}},
		ruleCase{
			"no BMC", params, nodesSynced[:1],
			[]Object{fwStatus(node1, "not-available", "no-bmc")},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "FirmwareStatus", Name: "firmware", Note: "firmware not available: no-bmc"}}},
		},
		ruleCase{
			"no health reported", params, nodesSynced[:1],
			[]Object{fwStatus(node1, "available", ""), component(node1, "nic", "nic", "")},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "FirmwareComponent", Note: "no component reports its health"}}},
		},
		ruleCase{
			"malformed component", params, nodesSynced[:1],
			[]Object{fwStatus(node1, "available", ""), nodeObj(node1, "FirmwareComponent", "x", `[]`)},
			Result{Status: StatusUnknown, Reason: "1 could not be checked", Evidence: []Evidence{{Agent: node1, Kind: "FirmwareComponent", Name: "x", Note: "malformed report"}}},
		},
	))
}
